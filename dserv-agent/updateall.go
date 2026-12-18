package main

// Update all, and Repair packages: the panel's one-click "bring every
// installed component up to date" and "finish what an interrupted install
// left behind".
//
// The shape, and why:
//
//   - The work runs in its own transient unit (updateAllUnit), as the OS
//     upgrade, retype and self-update do -- never as the agent's child. dserv's
//     postinst restarts the agent (through its deferred agent migration), the
//     batch installs the agent itself, and Restart=always restarts it after a
//     crash. Any of those would kill a child apt halfway through dpkg, which is
//     how a box ends up needing `dpkg --configure -a`. In a unit, the batch
//     outlives the agent, and nothing has to be paused or raced.
//
//   - The agent only PLANS. It picks the components, resolves their release
//     URLs, and writes a plan into updateAllDir; update_all.sh (embedded here,
//     written beside the plan, so it can be rerun by hand) does the rest:
//     repair, download everything, stop services, ONE apt transaction, restart
//     services, agent last. See the script's header for the order.
//
//   - Progress is state, not time. The script writes small files (phase,
//     result) into the run directory; the agent reads them with systemd's view
//     of the unit. A unit that is gone with no result was interrupted. Nothing
//     waits for a timer to decide that something finished.
//
//   - dserv's postinst does not schedule its agent migration while this unit
//     runs: it would fire mid-transaction. The script runs the migration itself
//     at the end, when dserv was in the batch.

import (
	"bufio"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed update_all.sh
var updateAllScript string

// updateAllUnit is the transient unit a batch runs in. Started without
// --collect, as the OS upgrade is: a success collects itself, a failure stays
// loaded until the next run resets it. dpkg/postinst checks it by name.
const updateAllUnit = "dserv-update-all"

// updateAllDir holds the current (or last) run: plan, script, downloads and
// the script's status files. Replaced at the start of every run. A var so the
// tests can move it.
var updateAllDir = "/var/lib/dserv-agent/update-all"

// updateAllOrder is the order the panel lists the plan in, and the order
// non-deb installs (the dlsh zip) run before the apt transaction. apt orders
// the .debs itself, by their Depends.
var updateAllOrder = []string{
	"dlsh", "dlsh-interp", "dserv", "stim2", "dserv-camera", "stim2-render", agentComponentID,
}

// UpdateAllItem is one entry of the plan as the panel sees it.
type UpdateAllItem struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	From  string `json:"from"`
	To    string `json:"to"`
	Asset string `json:"asset"`
}

// UpdateAllState rides on the status payload while a run exists.
type UpdateAllState struct {
	Mode    string          `json:"mode"` // "update" | "repair"
	Items   []UpdateAllItem `json:"items,omitempty"`
	Started time.Time       `json:"started"`

	Running bool   `json:"running"`
	Phase   string `json:"phase,omitempty"`  // preflight|repair|fetch|stop|install|post|start|agent
	Detail  string `json:"detail,omitempty"` // e.g. "2/5 dserv_0.80.0_arm64.deb"

	// Result is "" while running, then "ok", "failed", or "interrupted" (the
	// unit ended without the script reporting: killed, or the box went down).
	Result       string    `json:"result,omitempty"`
	Error        string    `json:"error,omitempty"`
	Code         string    `json:"code,omitempty"` // the unit's exit status, when it failed
	Finished     time.Time `json:"finished,omitempty"`
	NotRestarted []string  `json:"notRestarted,omitempty"`
	Repaired     string    `json:"repaired,omitempty"` // what dpkg reported before a repair
}

// updateAllMeta is what the agent records about a run when it starts it.
type updateAllMeta struct {
	Mode    string          `json:"mode"`
	Items   []UpdateAllItem `json:"items"`
	Started time.Time       `json:"started"`
}

// updateAllPlan picks what Update all installs: every installed component
// with a NEWER release (never a downgrade, never anything not installed), in
// updateAllOrder. Unlike a single click, the agent is included even when it
// follows dserv: in one transaction they land together, which is what the
// migration exists to bring about.
//
// less is dpkg's version order (a var in the tests). Assets that only the
// agent itself can install (a zip with installPath and no installCmd) are left
// out; no shipped component has one.
func updateAllPlan(statuses []ComponentStatus, less func(a, b string) bool) []ComponentStatus {
	norm := func(v string) string { return strings.TrimPrefix(strings.TrimSpace(v), "v") }
	var plan []ComponentStatus
	for _, st := range statuses {
		if !st.Installed || !st.UpdateAvail || len(st.Assets) == 0 || st.Migrating {
			continue
		}
		if !less(norm(st.CurrentVersion), norm(st.LatestVersion)) {
			continue
		}
		asset := st.Assets[0]
		if st.Component.InstallCmd == "" && !strings.HasSuffix(asset, ".deb") {
			continue
		}
		plan = append(plan, st)
	}
	rank := func(st ComponentStatus) int {
		for i, id := range updateAllOrder {
			if id == st.Component.ID {
				return i
			}
		}
		return len(updateAllOrder)
	}
	// Stable insertion sort: a handful of items, and unknown IDs keep their
	// roster order among themselves.
	for i := 1; i < len(plan); i++ {
		for j := i; j > 0 && rank(plan[j]) < rank(plan[j-1]); j-- {
			plan[j], plan[j-1] = plan[j-1], plan[j]
		}
	}
	return plan
}

// servicesToStopFor is the agent-side version of the panel's
// getServicesToStop, applied to a whole batch: for each component, the
// services of what depends on it plus its own, de-duplicated in first-seen
// order. The script skips any that are absent or not running.
func servicesToStopFor(all []Component, ids []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(svc string) {
		if svc != "" && !seen[svc] {
			seen[svc] = true
			out = append(out, svc)
		}
	}
	for _, id := range ids {
		for _, c := range all {
			for _, dep := range c.Depends {
				if dep == id {
					add(c.Service)
				}
			}
		}
		for _, c := range all {
			if c.ID == id {
				add(c.Service)
			}
		}
	}
	return out
}

// planEntry is one component of a batch, resolved to a download.
type planEntry struct {
	Comp    Component
	Asset   string
	URL     string
	Version string // the release tag
	Self    bool   // the agent's own package
}

// safeName: asset and unit names go into a line-oriented plan the script
// splits on whitespace, and asset names become paths.
var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+~@-]*$`)

// buildPlan renders a batch as the script's plan file plus the command files
// it names (cmd/<name>). dir is the run directory the files will live in.
func buildPlan(dir, mode, agentUnit string, entries []planEntry, stop []string) (string, map[string]string, error) {
	var b strings.Builder
	cmds := map[string]string{}
	fmt.Fprintf(&b, "mode %s\n", mode)
	if agentUnit != "" {
		if !safeName.MatchString(agentUnit) {
			return "", nil, fmt.Errorf("bad agent unit name %q", agentUnit)
		}
		fmt.Fprintf(&b, "agent_unit %s\n", agentUnit)
	}
	for _, svc := range stop {
		if !safeName.MatchString(svc) {
			return "", nil, fmt.Errorf("bad service name %q", svc)
		}
		fmt.Fprintf(&b, "stop %s\n", svc)
	}
	restartAgent := false
	for i, e := range entries {
		if !safeName.MatchString(e.Asset) {
			return "", nil, fmt.Errorf("bad asset name %q", e.Asset)
		}
		if e.URL == "" || strings.ContainsAny(e.URL, " \t\r\n") {
			return "", nil, fmt.Errorf("bad download URL for %s", e.Asset)
		}
		fmt.Fprintf(&b, "fetch %s %s\n", e.Asset, e.URL)

		file := filepath.Join(dir, "dl", e.Asset)
		if e.Comp.InstallCmd != "" {
			ver := strings.TrimPrefix(e.Version, "v")
			c := strings.ReplaceAll(e.Comp.InstallCmd, "{file}", shellQuote(file))
			c = strings.ReplaceAll(c, "{version}", shellQuote(ver))
			name := fmt.Sprintf("%02d-%s-install.sh", i, e.Comp.ID)
			cmds[name] = c + "\n"
			fmt.Fprintf(&b, "cmd %s\n", name)
		} else {
			fmt.Fprintf(&b, "deb %s\n", e.Asset)
		}
		for k, p := range e.Comp.PostInstall {
			name := fmt.Sprintf("%02d-%s-post%d.sh", i, e.Comp.ID, k)
			cmds[name] = p + "\n"
			fmt.Fprintf(&b, "post %s\n", name)
		}
		if e.Comp.ID == "dserv" {
			fmt.Fprintf(&b, "migrate 1\n")
			restartAgent = true
		}
		if e.Self {
			restartAgent = true
		}
	}
	if restartAgent {
		fmt.Fprintf(&b, "restart_agent 1\n")
	}
	return b.String(), cmds, nil
}

// updateAllMu serializes starting a run (the unit is the lock after that)
// and guards the watcher flag.
var (
	updateAllMu        sync.Mutex
	updateAllLaunching bool
	updateAllWatching  bool
)

// startUpdateAll plans and launches a batch. mode "repair" runs only the
// script's preflight: finish an interrupted dpkg run and settle broken
// dependencies. The plan is returned at once so the panel can draw it; an
// empty plan in update mode starts nothing.
func (a *Agent) startUpdateAll(mode string) ([]UpdateAllItem, error) {
	if mode != "repair" {
		mode = "update"
	}
	for _, tool := range []string{"apt-get", "systemd-run", "dpkg"} {
		if _, err := exec.LookPath(tool); err != nil {
			return nil, fmt.Errorf("%s is not available on this system", tool)
		}
	}
	updateAllMu.Lock()
	if updateAllLaunching {
		updateAllMu.Unlock()
		return nil, errors.New("an update is already starting")
	}
	updateAllLaunching = true
	updateAllMu.Unlock()
	defer func() {
		updateAllMu.Lock()
		updateAllLaunching = false
		updateAllMu.Unlock()
	}()

	switch {
	case unitActive(updateAllUnit):
		return nil, errors.New("an update is already running")
	case unitActive(osUpgradeUnit):
		return nil, errors.New("an OS upgrade is running; wait for it to finish")
	case unitActive(retypeUnit):
		return nil, errors.New("a retype is running; wait for it to finish")
	case mode == "update" && migrationScheduled():
		return nil, errors.New("the agent update from the last dserv install is still pending; try again in a minute")
	}

	var entries []planEntry
	var items []UpdateAllItem
	var stop []string
	if mode == "update" {
		statuses := make([]ComponentStatus, 0, len(a.components))
		for _, comp := range a.components {
			statuses = append(statuses, a.getComponentStatus(comp))
		}
		var ids []string
		for _, st := range updateAllPlan(statuses, dpkgVersionLess) {
			release := a.getLatestRelease(st.Component.Repo)
			if release == nil {
				return nil, fmt.Errorf("no release information for %s", st.Component.ID)
			}
			url := assetURL(release, st.Assets[0])
			if url == "" {
				return nil, fmt.Errorf("%s: asset %s not in release %s", st.Component.ID, st.Assets[0], release.TagName)
			}
			self := a.isSelfComponent(st.Component)
			entries = append(entries, planEntry{Comp: st.Component, Asset: st.Assets[0],
				URL: url, Version: release.TagName, Self: self})
			items = append(items, UpdateAllItem{ID: st.Component.ID, Name: st.Component.Name,
				From: st.CurrentVersion, To: st.LatestVersion, Asset: st.Assets[0]})
			if !self {
				ids = append(ids, st.Component.ID)
			}
		}
		if len(entries) == 0 {
			return []UpdateAllItem{}, nil
		}
		stop = servicesToStopFor(a.components, ids)
	}

	agentUnit := strings.TrimSuffix(detectSelfService(), ".service")
	plan, cmds, err := buildPlan(updateAllDir, mode, agentUnit, entries, stop)
	if err != nil {
		return nil, err
	}
	if err := writeRunDir(updateAllDir, plan, cmds, updateAllMeta{Mode: mode, Items: items, Started: time.Now()}); err != nil {
		return nil, fmt.Errorf("could not prepare %s: %v", updateAllDir, err)
	}

	exec.Command("sudo", "systemctl", "reset-failed", updateAllUnit).Run()
	desc := "Update all (dserv-agent)"
	if mode == "repair" {
		desc = "Repair packages (dserv-agent)"
	}
	argv := []string{"systemd-run", "--unit", updateAllUnit, "--description", desc,
		"--setenv=DEBIAN_FRONTEND=noninteractive"}
	// Line-buffered, so apt's output reaches the journal (and the panel's
	// log) as it happens rather than in 4 KB blocks.
	if stdbuf, err := exec.LookPath("stdbuf"); err == nil {
		argv = append(argv, stdbuf, "-oL", "-eL")
	}
	argv = append(argv, "/bin/sh", filepath.Join(updateAllDir, "update-all.sh"), updateAllDir)
	if out, err := exec.Command("sudo", argv...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("could not start the update: %s", cmdFailure("", out, err))
	}
	log.Printf("update all (%s, %d components) handed off to %s.service", mode, len(entries), updateAllUnit)
	a.invalidateDpkgHealth()
	go a.watchUpdateAll(true)
	return items, nil
}

func writeRunDir(dir, plan string, cmds map[string]string, meta updateAllMeta) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "cmd"), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "update-all.sh"), []byte(updateAllScript), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "plan"), []byte(plan), 0644); err != nil {
		return err
	}
	for name, body := range cmds {
		if err := os.WriteFile(filepath.Join(dir, "cmd", name), []byte(body), 0644); err != nil {
			return err
		}
	}
	mj, _ := json.Marshal(meta)
	return os.WriteFile(filepath.Join(dir, "meta.json"), mj, 0644)
}

// readUpdateAllState assembles a run's state from its directory and systemd's
// view of the unit (nil: not loaded -- never started, or succeeded and was
// collected). nil when there has never been a run.
func readUpdateAllState(dir string, unit *RetypeState, launching bool) *UpdateAllState {
	mj, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil
	}
	var meta updateAllMeta
	if json.Unmarshal(mj, &meta) != nil {
		return nil
	}
	st := &UpdateAllState{Mode: meta.Mode, Items: meta.Items, Started: meta.Started}
	st.Running = launching || (unit != nil && unit.Active)

	read := func(name string) (string, time.Time, bool) {
		p := filepath.Join(dir, name)
		b, err := os.ReadFile(p)
		if err != nil {
			return "", time.Time{}, false
		}
		var mt time.Time
		if fi, err := os.Stat(p); err == nil {
			mt = fi.ModTime()
		}
		return strings.TrimSpace(string(b)), mt, true
	}
	phase, phaseAt, _ := read("phase")
	st.Phase, st.Detail, _ = strings.Cut(phase, " ")
	if r, _, ok := read("not-restarted"); ok && r != "" {
		st.NotRestarted = strings.Fields(r)
	}
	st.Repaired, _, _ = read("repaired")

	if r, at, ok := read("result"); ok {
		st.Finished = at
		if r == "ok" {
			st.Result = "ok"
		} else {
			st.Result = "failed"
			st.Error = strings.TrimSpace(strings.TrimPrefix(r, "failed"))
		}
		// The script writes its result just before it exits.
		return st
	}
	if st.Running {
		return st
	}
	st.Result = "interrupted"
	st.Error = "the update stopped before it finished (killed, or the box went down)"
	if unit != nil && unit.Failed && unit.Code != "" {
		st.Code = unit.Code
	}
	st.Finished = phaseAt
	return st
}

func (a *Agent) updateAllStatus() *UpdateAllState {
	updateAllMu.Lock()
	launching := updateAllLaunching
	updateAllMu.Unlock()
	return readUpdateAllState(updateAllDir, transientUnitState(updateAllUnit), launching)
}

// resumeUpdateAll follows a batch that outlived the agent -- the usual case,
// since the batch restarts the agent near its end.
func (a *Agent) resumeUpdateAll() {
	if unitActive(updateAllUnit) {
		log.Printf("update all %s.service is running; following it", updateAllUnit)
		go a.watchUpdateAll(false)
	}
}

// updateAllLog is the current (or last) run's output.
func updateAllLog() string {
	id := strings.TrimSpace(readFileString(filepath.Join(updateAllDir, "invocation")))
	if id == "" {
		id = unitInvocationID(updateAllUnit)
	}
	if id == "" {
		return ""
	}
	out, _ := exec.Command("journalctl", "_SYSTEMD_INVOCATION_ID="+id,
		"-o", "cat", "--no-pager", "-n", "3000").Output()
	return string(out)
}

func readFileString(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

// watchUpdateAll streams the run's output to the panels and reports each
// phase and the end. fromStart replays the run so far (one this agent just
// started); a resumed watch starts at the end -- a panel that reconnects asks
// for the log itself.
func (a *Agent) watchUpdateAll(fromStart bool) {
	updateAllMu.Lock()
	if updateAllWatching {
		updateAllMu.Unlock()
		return
	}
	updateAllWatching = true
	updateAllMu.Unlock()
	defer func() {
		updateAllMu.Lock()
		updateAllWatching = false
		updateAllMu.Unlock()
	}()

	var jc *exec.Cmd
	if id := unitInvocationID(updateAllUnit); id != "" {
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
					a.broadcast(WSResponse{Type: "update_all_output", Data: map[string]string{"line": sc.Text()}})
				}
			}()
		} else {
			jc = nil
		}
	}

	last := ""
	var st *UpdateAllState
	for {
		st = a.updateAllStatus()
		if st == nil {
			break
		}
		if key := st.Phase + "|" + st.Detail + "|" + st.Result; key != last {
			last = key
			a.broadcast(WSResponse{Type: "update_all_progress", Data: st})
		}
		if !st.Running {
			break
		}
		time.Sleep(time.Second)
	}
	time.Sleep(time.Second) // the journal's last lines
	if jc != nil {
		jc.Process.Kill()
		jc.Wait()
	}
	a.invalidateDpkgHealth()
	if st == nil {
		return
	}
	resp := WSResponse{Type: "update_all_done", Success: st.Result == "ok", Data: st}
	if st.Result != "ok" {
		resp.Error = st.Error
	}
	a.broadcast(resp)
}

// DpkgState rides on the status payload when dpkg has unfinished work and
// nothing is installing: the panel offers Repair packages.
type DpkgState struct {
	Audit string `json:"audit"`
}

var (
	dpkgHealthMu   sync.Mutex
	dpkgHealthAt   time.Time
	dpkgHealthLast *DpkgState
)

const dpkgHealthTTL = 30 * time.Second

func (a *Agent) invalidateDpkgHealth() {
	dpkgHealthMu.Lock()
	dpkgHealthAt = time.Time{}
	dpkgHealthMu.Unlock()
}

// dpkgHealth runs dpkg --audit (read-only, takes no lock) at most every
// dpkgHealthTTL. A transaction in progress looks exactly like an interrupted
// one to --audit, so nothing is reported while dpkg holds its lock or one of
// our install units runs.
func (a *Agent) dpkgHealth() *DpkgState {
	if _, err := exec.LookPath("dpkg"); err != nil {
		return nil
	}
	dpkgHealthMu.Lock()
	defer dpkgHealthMu.Unlock()
	if time.Since(dpkgHealthAt) < dpkgHealthTTL {
		return dpkgHealthLast
	}
	dpkgHealthAt = time.Now()
	dpkgHealthLast = nil
	if dpkgBusy() || unitActive(updateAllUnit) || unitActive(osUpgradeUnit) || unitActive(retypeUnit) {
		dpkgHealthAt = time.Time{} // look again next time
		return nil
	}
	out, _ := exec.Command("dpkg", "--audit").CombinedOutput()
	if s := strings.TrimSpace(string(out)); s != "" {
		dpkgHealthLast = &DpkgState{Audit: s}
	}
	return dpkgHealthLast
}

// assetURL returns the download URL of the named asset in a release, or ""
// when the release has no such asset.
func assetURL(release *ReleaseInfo, assetName string) string {
	for _, asset := range release.Assets {
		if asset.Name == assetName {
			return asset.DownloadURL
		}
	}
	return ""
}

// isDpkgInterrupted recognizes apt refusing to run until dpkg is repaired.
func isDpkgInterrupted(out string) bool {
	return strings.Contains(out, "dpkg was interrupted") || strings.Contains(out, "dpkg --configure -a")
}
