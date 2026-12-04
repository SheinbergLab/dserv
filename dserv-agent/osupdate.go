package main

// OS package updates from the management panel (Debian, Raspberry Pi OS,
// Ubuntu): check what apt would upgrade, then upgrade in a transient unit.
//
// The shape, and why:
//
//   - CHECK runs here, in the agent: apt-get update, then a simulated upgrade
//     parsed into a package list. Killing it halfway is harmless, so it needs
//     no unit of its own. The result is kept on disk (osCheckPath) so the
//     panel shows "12 pending, checked 3 h ago" without running apt.
//
//   - UPGRADE runs in its own transient unit (osUpgradeUnit), as retype and
//     the agent's self-update do. As a child of the agent it would die with
//     the agent -- Restart=always, a click on the agent's own Update, or
//     needrestart -- possibly halfway through dpkg, and it would run inside
//     the agent's sandbox (ProtectHome, PrivateTmp). In a unit it outlives
//     all that, its state is systemd's (a reloaded panel sees it), and its
//     output is the journal's.
//
//   - It is `apt-get upgrade --with-new-pkgs`, never full-upgrade. Our own
//     packages are installed with dpkg -i, so apt knows no source for them,
//     and full-upgrade may REMOVE them to settle a changed dependency.
//     upgrade never removes anything; --with-new-pkgs lets the new packages
//     a kernel update arrives as (linux-image-<version>) install.
//
//   - It never reboots. Nothing here can tell whether an experiment is
//     running, so the person who clicks is the only guard, and a reboot that
//     lands half an hour after that click is exactly when a session may have
//     started. The panel shows why a reboot is needed (rebootNeeded) and
//     offers the agent's own reboot, which honours --allow-reboot.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// osUpgradeUnit is the transient unit an upgrade runs in. Started without
// --collect, as retype is: a success collects itself, a failure stays
// loaded (and readable in the journal) until the next run resets it.
const osUpgradeUnit = "dserv-os-upgrade"

// osCheckPath holds the last check. A var so the tests can move it.
var osCheckPath = "/var/lib/dserv-agent/os-check.json"

// osRunDir is where packages ask for a reboot (reboot-required and
// reboot-required.pkgs, from update-notifier-common's helper). A var for
// the tests.
var osRunDir = "/run"

// Debian and Raspberry Pi OS kernel packages append the build day as
// (YYYY-MM-DD). That is the date the panel reports. A hand-built kernel or an
// Ubuntu package prints a weekday timestamp instead, and then there is no date
// to report.
var procVersionDate = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)

// apt-get -s upgrade ends with "N upgraded, …". The last such line is the
// summary; earlier copies can appear in the simulation preamble.
var aptUpgradedLine = regexp.MustCompile(`(?m)^(\d+) upgraded,`)

// One simulated action per line:
//
//	Inst libc6 [2.36-9+deb12u7] (2.36-9+deb12u8 Debian-Security:12/stable-security [arm64]) []
//	Inst linux-image-6.12.25+rpt-rpi-2712 (1:6.12.25-1+rpt1 Raspberry Pi Foundation:stable [arm64])
//	Remv foo [1.2-1]
//
// An Inst with no [old version] is a package new to the box.
var (
	aptInstLine = regexp.MustCompile(`(?m)^Inst (\S+) (?:\[([^\]]*)\] )?\((\S+)`)
	aptRemvLine = regexp.MustCompile(`(?m)^Remv (\S+)`)
)

// OSPackage is one package a check found: an upgrade (From set) or a
// package new to the box (From empty).
type OSPackage struct {
	Name string `json:"name"`
	From string `json:"from,omitempty"`
	To   string `json:"to"`
	// Note marks the packages a timing-validated rig cares about: kernel,
	// firmware, graphics, timing, system, tcl. Empty for the rest.
	Note string `json:"note,omitempty"`
}

// OSCheck is the result of a check, as kept in osCheckPath.
type OSCheck struct {
	Checked  time.Time   `json:"checked"` // how fresh the package lists are
	Packages []OSPackage `json:"packages"`
	// Basis is aptStamp() when the check was made: lists or installed
	// packages newer than this make it out of date (refreshOSCheck).
	Basis time.Time `json:"basis,omitempty"`
	Remove   []string    `json:"remove,omitempty"` // never expected from upgrade; refused if seen
	Held     []string    `json:"held,omitempty"`   // kept back by apt
	// Warnings are apt-get update's W:/E: lines: a mirror that could not be
	// reached leaves the lists (and so this check) stale, while apt-get
	// itself still exits 0.
	Warnings []string `json:"warnings,omitempty"`
}

// OSUpdateState rides on every status payload where apt exists.
type OSUpdateState struct {
	Running string   `json:"running,omitempty"` // "check" | "upgrade"
	Failed  bool     `json:"failed,omitempty"`  // the last upgrade failed (held until the next)
	Code    string   `json:"code,omitempty"`    // its exit status
	Check   *OSCheck `json:"check,omitempty"`   // the last check, if any
	Reboot  string   `json:"reboot,omitempty"`  // why a reboot is needed; "" when not
}

// osNotes classify the packages worth calling out, first match wins.
var osNotes = []struct {
	note string
	re   *regexp.Regexp
}{
	{"kernel", regexp.MustCompile(`^(linux-image-|raspberrypi-kernel)`)},
	{"firmware", regexp.MustCompile(`^(raspi-firmware|raspberrypi-bootloader|rpi-eeprom|linux-firmware|firmware-)`)},
	{"graphics", regexp.MustCompile(`^(mesa-|libgl1|libglx|libegl|libgles|libgbm|libdrm|libglapi|libvulkan|xserver-xorg|cage$|libwlroots)`)},
	{"timing", regexp.MustCompile(`^(chrony|linuxptp|ntpsec|ntp)$`)},
	{"system", regexp.MustCompile(`^(systemd|libsystemd|udev$|libudev|libc6$|libc-bin$)`)},
	{"tcl", regexp.MustCompile(`^(tcl|libtcl|tk$|libtk)`)},
}

func osPackageNote(name string) string {
	name = strings.SplitN(name, ":", 2)[0] // libfoo:armhf
	for _, n := range osNotes {
		if n.re.MatchString(name) {
			return n.note
		}
	}
	return ""
}

// parseProcVersion reads the running kernel release and, when the version
// string carries one, the build day and how many midnights have passed since
// that day in the local timezone.
func parseProcVersion(text string, now time.Time) (release, built string, ageDays int, ok bool) {
	const prefix = "Linux version "
	if strings.HasPrefix(text, prefix) {
		rest := text[len(prefix):]
		if i := strings.IndexAny(rest, " \n\t"); i >= 0 {
			release = rest[:i]
		} else {
			release = strings.TrimSpace(rest)
		}
	}
	dates := procVersionDate.FindAllString(text, -1)
	if len(dates) == 0 {
		return release, "", 0, false
	}
	built = dates[len(dates)-1]
	when, err := time.ParseInLocation("2006-01-02", built, now.Location())
	if err != nil {
		return release, "", 0, false
	}
	ageDays = int(now.Sub(when) / (24 * time.Hour))
	if ageDays < 0 {
		ageDays = 0
	}
	return release, built, ageDays, true
}

// parseAptUpgraded returns the package count from the last "N upgraded,"
// summary. ok is false when apt did not print one.
func parseAptUpgraded(out string) (int, bool) {
	matches := aptUpgradedLine.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(matches[len(matches)-1][1])
	if err != nil {
		return 0, false
	}
	return n, true
}

// parseAptSim reads a simulated upgrade into what it would install, remove
// and keep back. Packages are sorted: noted ones first, then by name.
func parseAptSim(out string) (pkgs []OSPackage, remove, held []string) {
	for _, m := range aptInstLine.FindAllStringSubmatch(out, -1) {
		pkgs = append(pkgs, OSPackage{Name: m[1], From: m[2], To: m[3], Note: osPackageNote(m[1])})
	}
	for _, m := range aptRemvLine.FindAllStringSubmatch(out, -1) {
		remove = append(remove, m[1])
	}
	inHeld := false
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "The following packages have been kept back"):
			inHeld = true
		case inHeld && strings.HasPrefix(line, " "):
			held = append(held, strings.Fields(line)...)
		default:
			inHeld = false
		}
	}
	sort.SliceStable(pkgs, func(i, j int) bool {
		if (pkgs[i].Note != "") != (pkgs[j].Note != "") {
			return pkgs[i].Note != ""
		}
		return pkgs[i].Name < pkgs[j].Name
	})
	return pkgs, remove, held
}

// aptWarnings collects apt-get update's W: and E: lines.
func aptWarnings(out string) []string {
	var w []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "W: ") || strings.HasPrefix(line, "E: ") {
			w = append(w, line)
		}
	}
	return w
}

func readOSCheck() *OSCheck {
	data, err := os.ReadFile(osCheckPath)
	if err != nil {
		return nil
	}
	var c OSCheck
	if json.Unmarshal(data, &c) != nil {
		return nil
	}
	return &c
}

func writeOSCheck(c *OSCheck) error {
	if err := os.MkdirAll(filepath.Dir(osCheckPath), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp := osCheckPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, osCheckPath)
}

func (a *Agent) beginOS() bool {
	a.osMu.Lock()
	defer a.osMu.Unlock()
	if a.osBusy {
		return false
	}
	a.osBusy = true
	return true
}

func (a *Agent) endOS() {
	a.osMu.Lock()
	a.osBusy = false
	a.osMu.Unlock()
}

// aptCommand runs apt-get under sudo. DEBIAN_FRONTEND is passed on the command
// line because sudo's env reset would drop it.
func aptCommand(ctx context.Context, args ...string) *exec.Cmd {
	argv := []string{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get"}
	argv = append(argv, args...)
	return exec.CommandContext(ctx, "sudo", argv...)
}

func (a *Agent) startOSCheck() error {
	if _, err := exec.LookPath("apt-get"); err != nil {
		return fmt.Errorf("apt-get is not available on this system")
	}
	if unitActive(osUpgradeUnit) {
		return fmt.Errorf("an OS upgrade is running")
	}
	if !a.beginOS() {
		return fmt.Errorf("a check is already running")
	}
	go a.runOSCheck()
	return nil
}

func (a *Agent) runOSCheck() {
	defer a.endOS()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	out, err := aptCommand(ctx, "update").CombinedOutput()
	if err != nil {
		msg := cmdFailure("apt-get update failed", out, err)
		if offline(string(out)) {
			msg = "Can't reach the package mirrors (is this box offline?)\n\n" + msg
		}
		a.broadcast(WSResponse{Type: "os_check_result", Error: msg})
		return
	}
	chk, err := simulate()
	if err != nil {
		a.broadcast(WSResponse{Type: "os_check_result", Error: err.Error()})
		return
	}
	chk.Warnings = aptWarnings(string(out))
	_, chk.Basis = aptStamp()
	a.noteBasis(chk.Basis)
	if err := writeOSCheck(chk); err != nil {
		log.Printf("os check: could not save %s: %v", osCheckPath, err)
	}
	a.invalidateReboot()
	a.broadcast(WSResponse{Type: "os_check_result", Success: true, Data: chk})
	a.reportOSChange()
}

// offline recognizes apt-get update failing to reach any mirror.
func offline(out string) bool {
	for _, s := range []string{"Temporary failure resolving", "Could not resolve", "Network is unreachable", "Could not connect to"} {
		if strings.Contains(out, s) {
			return true
		}
	}
	return false
}

// simulateUpgrade asks apt what the upgrade would do, against the lists
// already on disk (no network).
func simulateUpgrade() (*OSCheck, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := aptCommand(ctx, "-s", "upgrade", "--with-new-pkgs").CombinedOutput()
	if _, ok := parseAptUpgraded(string(out)); !ok {
		msg := "could not read the apt upgrade summary"
		if err != nil {
			msg = cmdFailure(msg, out, err)
		} else if tail := strings.TrimSpace(string(out)); tail != "" {
			msg = msg + ": " + tail
		}
		return nil, fmt.Errorf("%s", msg)
	}
	pkgs, remove, held := parseAptSim(string(out))
	if pkgs == nil {
		pkgs = []OSPackage{}
	}
	return &OSCheck{Checked: time.Now(), Packages: pkgs, Remove: remove, Held: held}, nil
}

// osUpgradeArgs is the upgrade itself. confdef+confold keep a config file
// the box has edited (a package's new default lands beside it as
// .dpkg-dist); the lock timeout waits out an unattended-upgrades run rather
// than failing on it.
var osUpgradeArgs = []string{
	"upgrade", "--with-new-pkgs", "-y",
	"-o", "Dpkg::Options::=--force-confdef",
	"-o", "Dpkg::Options::=--force-confold",
	"-o", "DPkg::Lock::Timeout=300",
}

// osUpgradeArgv is the systemd-run command line. NEEDRESTART_MODE=l: where
// needrestart is installed (Ubuntu) it LISTS services to restart instead of
// restarting them -- dserv and stim2 keep running on the old libraries until
// someone restarts them. stdbuf, when present, makes apt's output reach the
// journal line by line instead of in 4 KB blocks.
func osUpgradeArgv(aptPath, stdbufPath string) []string {
	argv := []string{"systemd-run",
		"--unit", osUpgradeUnit,
		"--description", "OS package upgrade (dserv-agent)",
		"--setenv=DEBIAN_FRONTEND=noninteractive",
		"--setenv=NEEDRESTART_MODE=l",
		"--setenv=APT_LISTCHANGES_FRONTEND=none",
	}
	if stdbufPath != "" {
		argv = append(argv, stdbufPath, "-oL", "-eL")
	}
	argv = append(argv, aptPath)
	return append(argv, osUpgradeArgs...)
}

func (a *Agent) startOSUpgrade() error {
	aptPath, err := exec.LookPath("apt-get")
	if err != nil {
		return fmt.Errorf("apt-get is not available on this system")
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return fmt.Errorf("systemd-run is not available on this system")
	}
	// Held only while the unit is launched: the unit is the lock after that.
	if !a.beginOS() {
		return fmt.Errorf("a check is running; wait for it to finish")
	}
	defer a.endOS()
	if unitActive(osUpgradeUnit) {
		return fmt.Errorf("an OS upgrade is already running")
	}
	if chk := readOSCheck(); chk != nil && len(chk.Remove) > 0 {
		return fmt.Errorf("refusing: apt would remove %s", strings.Join(chk.Remove, ", "))
	}

	// A failed run is held for the panel to read; clear it to reuse the name.
	exec.Command("sudo", "systemctl", "reset-failed", osUpgradeUnit).Run()
	stdbuf, _ := exec.LookPath("stdbuf")
	if out, err := exec.Command("sudo", osUpgradeArgv(aptPath, stdbuf)...).CombinedOutput(); err != nil {
		return fmt.Errorf("could not start the upgrade: %s", cmdFailure("", out, err))
	}
	log.Printf("os upgrade handed off to %s.service", osUpgradeUnit)
	go a.watchOSUpgrade(true)
	a.reportOSChange()
	return nil
}

// resumeOSUpgrade picks up an upgrade that outlived the agent (an agent
// restart mid-upgrade), so its end is still reported and the check
// refreshed.
func (a *Agent) resumeOSUpgrade() {
	if unitActive(osUpgradeUnit) {
		log.Printf("os upgrade %s.service is running; following it", osUpgradeUnit)
		go a.watchOSUpgrade(false)
	}
}

func unitInvocationID(unit string) string {
	out, err := exec.Command("systemctl", "show", "--property=InvocationID", "--value", unit).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// osUpgradeLog is the current (or failed and held) run's output, for a
// panel that opens the log partway through or after a failure.
func osUpgradeLog() string {
	id := unitInvocationID(osUpgradeUnit)
	if id == "" {
		return ""
	}
	out, _ := exec.Command("journalctl", "_SYSTEMD_INVOCATION_ID="+id,
		"-o", "cat", "--no-pager", "-n", "2000").Output()
	return string(out)
}

// watchOSUpgrade streams the unit's output to the panels and reports its
// end. fromStart replays the run so far (a run this agent just started);
// a resumed watch starts at the end, since a panel that reconnects asks for
// the log itself.
func (a *Agent) watchOSUpgrade(fromStart bool) {
	a.osMu.Lock()
	if a.osWatching {
		a.osMu.Unlock()
		return
	}
	a.osWatching = true
	a.osMu.Unlock()
	defer func() {
		a.osMu.Lock()
		a.osWatching = false
		a.osMu.Unlock()
	}()

	var jc *exec.Cmd
	if id := unitInvocationID(osUpgradeUnit); id != "" {
		n := "0"
		if fromStart {
			n = "all"
		}
		jc = exec.Command("journalctl", "_SYSTEMD_INVOCATION_ID="+id, "-f", "-o", "cat", "--no-pager", "-n", n)
		if pipe, err := jc.StdoutPipe(); err == nil && jc.Start() == nil {
			go func() {
				sc := bufio.NewScanner(pipe)
				sc.Buffer(make([]byte, 64*1024), 1024*1024)
				for sc.Scan() {
					a.broadcast(WSResponse{Type: "os_upgrade_output", Data: map[string]string{"line": sc.Text()}})
				}
			}()
		} else {
			jc = nil
		}
	}

	// Not unitActive: is-active calls an "activating" unit inactive, which
	// would end the watch before the run did.
	for {
		if st := transientUnitState(osUpgradeUnit); st == nil || !st.Active {
			break
		}
		time.Sleep(2 * time.Second)
	}
	time.Sleep(time.Second) // the journal's last lines
	if jc != nil {
		jc.Process.Kill()
		jc.Wait()
	}

	st := transientUnitState(osUpgradeUnit) // nil: succeeded and collected
	if chk, err := simulate(); err == nil {
		// Same lists, so the check keeps its date and warnings.
		if old := readOSCheck(); old != nil {
			chk.Checked, chk.Warnings = old.Checked, old.Warnings
		}
		_, chk.Basis = aptStamp()
		a.noteBasis(chk.Basis)
		writeOSCheck(chk)
	}
	a.invalidateReboot()
	reboot := a.rebootNeeded()
	a.reportOSChange()

	if st != nil && st.Failed {
		msg := "the upgrade failed"
		if st.Code != "" {
			msg += " (apt-get exit " + st.Code + ")"
		}
		a.broadcast(WSResponse{Type: "os_upgrade_done", Error: msg, Data: map[string]string{"reboot": reboot}})
		return
	}
	a.broadcast(WSResponse{Type: "os_upgrade_done", Success: true, Data: map[string]string{"reboot": reboot}})
}

// osUpdateStatus is the status payload's OS section, nil where there is no
// apt.
func (a *Agent) osUpdateStatus() *OSUpdateState {
	if _, err := exec.LookPath("apt-get"); err != nil {
		return nil
	}
	st := &OSUpdateState{Check: readOSCheck(), Reboot: a.rebootNeeded()}
	a.osMu.Lock()
	if a.osBusy {
		st.Running = "check"
	}
	a.osMu.Unlock()
	if u := transientUnitState(osUpgradeUnit); u != nil {
		if u.Active {
			st.Running = "upgrade"
		} else if u.Failed {
			st.Failed, st.Code = true, u.Code
		}
	}
	return st
}

// simulate is simulateUpgrade, a var so the tests can stand in for apt.
var simulate = simulateUpgrade

// What the pending list depends on: apt's package lists (replaced by any
// apt-get update, whoever runs it) and the installed packages. Vars for the
// tests.
var (
	aptListsDir    = "/var/lib/apt/lists"
	dpkgStatusPath = "/var/lib/dpkg/status"
)

// aptStamp returns when the lists last changed, and the later of that and
// when the installed packages last changed. A directory's mtime moves when
// apt renames a fetched list into it, and stays put when an update found
// nothing new -- which is exactly when the pending list cannot have changed.
func aptStamp() (lists, basis time.Time) {
	if st, err := os.Stat(aptListsDir); err == nil {
		lists = st.ModTime()
	}
	basis = lists
	if st, err := os.Stat(dpkgStatusPath); err == nil && st.ModTime().After(basis) {
		basis = st.ModTime()
	}
	return lists, basis
}

func (a *Agent) noteBasis(b time.Time) {
	a.osMu.Lock()
	if b.After(a.osBasisSeen) {
		a.osBasisSeen = b
	}
	a.osMu.Unlock()
}

// osRefreshInterval: how often the agent looks at aptStamp. Two stats; the
// simulation itself (a second or two of one core, no network) runs only
// when something changed.
const osRefreshInterval = 5 * time.Minute

// osRefreshLoop keeps the check current without anyone clicking: an
// apt-get update by hand, the agent's own component installs (which update
// the lists), an apt install over ssh -- each leaves the pending list
// stale, and each moves aptStamp. It never runs apt-get update itself:
// Raspberry Pi OS ships no APT::Periodic settings, so apt-daily does
// nothing there, and fetching lists on a rig is a decision for a person
// (Check now), not a timer.
func (a *Agent) osRefreshLoop() {
	if _, err := exec.LookPath("apt-get"); err != nil {
		return
	}
	time.Sleep(30 * time.Second) // out of the boot rush
	for {
		a.refreshOSCheck()
		time.Sleep(osRefreshInterval)
	}
}

// refreshOSCheck re-simulates when the lists or the installed packages are
// newer than the last check, and reports whether it did. A box never
// checked gets its first check here, from whatever lists it has -- dated by
// those lists, so an old one says so.
func (a *Agent) refreshOSCheck() bool {
	lists, basis := aptStamp()
	if basis.IsZero() {
		return false
	}
	old := readOSCheck()
	if old != nil && !basis.After(old.Basis) {
		return false
	}
	// Tried at this basis already: a cache that cannot be written must not
	// mean a simulation every five minutes.
	a.osMu.Lock()
	seen := a.osBasisSeen
	a.osMu.Unlock()
	if !basis.After(seen) {
		return false
	}
	if !a.beginOS() {
		return false
	}
	defer a.endOS()
	if unitActive(osUpgradeUnit) {
		return false // its end re-simulates
	}
	chk, err := simulate()
	a.noteBasis(basis)
	if err != nil {
		log.Printf("os check refresh: %v", err)
		return false
	}
	chk.Basis = basis
	chk.Checked = lists
	if old != nil {
		if old.Checked.After(chk.Checked) {
			chk.Checked = old.Checked
		}
		// Same lists as that check: its warnings still describe them.
		// Newer lists came from an update this agent did not see.
		if !lists.After(old.Checked) {
			chk.Warnings = old.Warnings
		}
	}
	if err := writeOSCheck(chk); err != nil {
		log.Printf("os check refresh: could not save %s: %v", osCheckPath, err)
	}
	a.invalidateReboot()
	a.broadcast(WSResponse{Type: "os_check_result", Success: true, Data: chk})
	a.reportOSChange()
	return true
}

// OSSummary is the OS section of the agent's report to the registry: what
// the fleet page needs to say "12 pending · kernel" per box. Not the
// package list -- that stays on the box (the panel's review dialog), and
// the registry caps a report at 64 KB.
type OSSummary struct {
	Pending int       `json:"pending"`
	Notes   []string  `json:"notes,omitempty"`   // kinds among the pending (kernel, graphics, ...)
	Checked time.Time `json:"checked,omitempty"` // zero: never checked
	Stale   bool      `json:"stale,omitempty"`   // apt-get update warned: lists may be old
	Running string    `json:"running,omitempty"` // "check" | "upgrade"
	Failed  bool      `json:"failed,omitempty"`
	Reboot  string    `json:"reboot,omitempty"`

	Kernel        string `json:"kernel,omitempty"`
	KernelAgeDays *int   `json:"kernelAgeDays,omitempty"`
}

// osSummary condenses osUpdateStatus for the report; nil where there is
// no apt.
func (a *Agent) osSummary(sys SystemInfo) *OSSummary {
	return summarizeOS(a.osUpdateStatus(), sys)
}

func summarizeOS(st *OSUpdateState, sys SystemInfo) *OSSummary {
	if st == nil {
		return nil
	}
	s := &OSSummary{
		Running: st.Running, Failed: st.Failed, Reboot: st.Reboot,
		Kernel: sys.Kernel, KernelAgeDays: sys.KernelAgeDays,
	}
	if c := st.Check; c != nil {
		s.Pending, s.Checked, s.Stale = len(c.Packages), c.Checked, len(c.Warnings) > 0
		for _, p := range c.Packages {
			if p.Note != "" && !containsString(s.Notes, p.Note) {
				s.Notes = append(s.Notes, p.Note)
			}
		}
	}
	return s
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// reportOSChange sends the registry a fresh report after a check or an
// upgrade, so the fleet page moves now rather than at the next minute.
func (a *Agent) reportOSChange() {
	if len(a.cfg.RegistryURLs) > 0 && a.cfg.Workgroup != "" {
		go a.sendBoxReports()
	}
}

// rebootNeeded is computeRebootReason, kept for five minutes: status calls
// are frequent and the answer changes only when packages do (a check or an
// upgrade invalidates it) or at a reboot (which restarts the agent).
func (a *Agent) rebootNeeded() string {
	a.rebootMu.Lock()
	defer a.rebootMu.Unlock()
	if !a.rebootAt.IsZero() && time.Since(a.rebootAt) < 5*time.Minute {
		return a.rebootWhy
	}
	a.rebootWhy, a.rebootAt = computeRebootReason(), time.Now()
	return a.rebootWhy
}

func (a *Agent) invalidateReboot() {
	a.rebootMu.Lock()
	a.rebootAt = time.Time{}
	a.rebootMu.Unlock()
}

// computeRebootReason says why this box should reboot, or "". A package
// asking (reboot-required, which Debian and Ubuntu packages create through
// update-notifier-common) or a kernel image newer than the running one
// (which Raspberry Pi OS installs without asking).
func computeRebootReason() string {
	if why := rebootRequiredReason(osRunDir); why != "" {
		return why
	}
	running, err := exec.Command("uname", "-r").Output()
	if err != nil {
		return ""
	}
	out, err := exec.Command("dpkg-query", "-W", "-f", "${db:Status-Abbrev} ${Package}\n", "linux-image-*").Output()
	if err != nil {
		return ""
	}
	run := strings.TrimSpace(string(running))
	if best := newestKernel(run, installedPackages(string(out)), dpkgVersionLess); best != "" {
		return "kernel " + best + " is installed; " + run + " is running"
	}
	return ""
}

func rebootRequiredReason(dir string) string {
	if _, err := os.Stat(filepath.Join(dir, "reboot-required")); err != nil {
		return ""
	}
	var pkgs []string
	seen := map[string]bool{}
	if data, err := os.ReadFile(filepath.Join(dir, "reboot-required.pkgs")); err == nil {
		for _, p := range strings.Fields(string(data)) {
			if !seen[p] {
				seen[p] = true
				pkgs = append(pkgs, p)
			}
		}
	}
	if len(pkgs) == 0 {
		return "a package asked for a reboot"
	}
	return "requested by " + strings.Join(pkgs, ", ")
}

// installedPackages reads `dpkg-query -f '${db:Status-Abbrev} ${Package}'`
// and keeps the installed ones ("ii "). A removed kernel whose config
// files remain ("rc ") is not one the box could boot.
func installedPackages(out string) []string {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "ii" {
			names = append(names, f[1])
		}
	}
	return names
}

func dpkgVersionLess(a, b string) bool {
	return exec.Command("dpkg", "--compare-versions", a, "lt", b).Run() == nil
}

// newestKernel returns the release of an installed linux-image package for
// the same board as the running kernel that is newer than it, or "".
// Metapackages (linux-image-rpi-2712, linux-image-amd64) have no dot in the
// name and are ignored. On a Pi, only images for the running flavor
// (rpi-2712, rpi-v8) count, so the other model's kernel does not ask for a
// reboot.
//
// Only when the running kernel is itself a package's (linux-image-<running>
// installed). A box booting its own build -- officepi runs
// 6.18.33-v8-16k-SheinbergLab+ through kernel= in config.txt -- never boots
// the packaged images, so no reboot would pick one up, and "reboot needed"
// would sit there through every reboot. apt keeps the running kernel's
// package installed, so a packaged box always passes this.
func newestKernel(running string, packages []string, less func(a, b string) bool) string {
	running = strings.TrimSpace(running)
	if running == "" || less == nil || !containsString(packages, "linux-image-"+running) {
		return ""
	}
	flavor := ""
	if i := strings.Index(running, "rpi-"); i >= 0 {
		flavor = running[i:]
	}
	best := ""
	for _, name := range packages {
		rel := strings.TrimPrefix(strings.TrimSpace(name), "linux-image-")
		if rel == strings.TrimSpace(name) || !strings.Contains(rel, ".") {
			continue
		}
		if flavor != "" && !strings.HasSuffix(rel, flavor) {
			continue
		}
		if best == "" || less(best, rel) {
			best = rel
		}
	}
	if best == "" || best == running || !less(running, best) {
		return ""
	}
	return best
}

func cmdFailure(prefix string, out []byte, err error) string {
	msg := strings.TrimSpace(string(out))
	if msg == "" {
		msg = err.Error()
	}
	if prefix == "" {
		return msg
	}
	return prefix + ": " + msg
}
