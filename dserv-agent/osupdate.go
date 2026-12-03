package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Debian and Raspberry Pi OS kernel packages append the build day as
// (YYYY-MM-DD). That is the date the panel reports. A hand-built kernel or an
// Ubuntu package prints a weekday timestamp instead, and then there is no date
// to report.
var procVersionDate = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)

// apt-get -s full-upgrade ends with "N upgraded, …". The last such line is the
// summary; earlier copies can appear in the simulation preamble.
var aptUpgradedLine = regexp.MustCompile(`(?m)^(\d+) upgraded,`)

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
// line because sudo's env reset would drop it. stdbuf, when present, flushes
// each line so the panel log moves while apt is still working.
func aptCommand(ctx context.Context, args ...string) *exec.Cmd {
	argv := []string{"env", "DEBIAN_FRONTEND=noninteractive"}
	if _, err := exec.LookPath("stdbuf"); err == nil {
		argv = append([]string{"stdbuf", "-oL", "-eL"}, argv...)
	}
	argv = append(argv, "apt-get")
	argv = append(argv, args...)
	return exec.CommandContext(ctx, "sudo", argv...)
}

func (a *Agent) startOSCheck() error {
	if _, err := exec.LookPath("apt-get"); err != nil {
		return fmt.Errorf("apt-get is not available on this system")
	}
	if !a.beginOS() {
		return fmt.Errorf("an OS update is already running")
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
		a.broadcast(WSResponse{Type: "os_check_result", Error: cmdFailure("apt-get update failed", out, err)})
		return
	}

	simCtx, simCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer simCancel()
	simOut, simErr := aptCommand(simCtx, "-s", "full-upgrade").CombinedOutput()
	n, ok := parseAptUpgraded(string(simOut))
	if !ok {
		msg := "could not read the apt upgrade summary"
		if simErr != nil {
			msg = cmdFailure(msg, simOut, simErr)
		} else if tail := strings.TrimSpace(string(simOut)); tail != "" {
			msg = msg + ": " + tail
		}
		a.broadcast(WSResponse{Type: "os_check_result", Error: msg})
		return
	}
	a.broadcast(WSResponse{Type: "os_check_result", Success: true, Data: map[string]int{"updates": n}})
}

func (a *Agent) startOSUpgrade() error {
	if _, err := exec.LookPath("apt-get"); err != nil {
		return fmt.Errorf("apt-get is not available on this system")
	}
	if !a.beginOS() {
		return fmt.Errorf("an OS update is already running")
	}
	go a.runOSUpgrade()
	return nil
}

func (a *Agent) runOSUpgrade() {
	// Held until the machine reboots, or until a finished upgrade releases it.
	// A second apt-get while this one holds the dpkg lock would fail, and a
	// reboot must not start twice.
	rebootBefore := rebootRequiredStamp()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	cmd := aptCommand(ctx, "full-upgrade", "-y",
		"-o", "Dpkg::Options::=--force-confold",
		"-o", "DPkg::Lock::Timeout=300")
	r, w := io.Pipe()
	cmd.Stdout = w
	cmd.Stderr = w
	if err := cmd.Start(); err != nil {
		w.Close()
		a.endOS()
		a.broadcast(WSResponse{Type: "os_upgrade_error", Error: err.Error()})
		return
	}
	done := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			a.broadcast(WSResponse{Type: "os_upgrade_output", Data: map[string]string{"line": sc.Text()}})
		}
		close(done)
	}()
	err := cmd.Wait()
	w.Close()
	<-done
	if err != nil {
		a.endOS()
		msg := err.Error()
		if ctx.Err() != nil {
			msg = "upgrade timed out after 45 minutes"
		}
		a.broadcast(WSResponse{Type: "os_upgrade_error", Error: msg})
		return
	}

	// A userspace upgrade (libraries, tools) does not need a reboot. Reboot
	// only when a kernel image newer than the one running was installed, or
	// when a package asked for one by creating /var/run/reboot-required
	// during this run.
	if reason := rebootReason(rebootBefore); reason != "" {
		a.broadcast(WSResponse{Type: "os_upgrade_output", Data: map[string]string{"line": "Rebooting now: " + reason}})
		time.Sleep(time.Second)
		if out, err := exec.Command("sudo", "reboot").CombinedOutput(); err != nil {
			a.endOS()
			a.broadcast(WSResponse{Type: "os_upgrade_error", Error: "upgrade finished, reboot failed: " + cmdFailure("", out, err)})
		}
		return
	}
	a.endOS()
	a.broadcast(WSResponse{Type: "os_upgrade_output", Data: map[string]string{"line": "Upgrade finished. No reboot is required."}})
	a.broadcast(WSResponse{Type: "os_upgrade_done", Success: true})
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

// rebootRequiredStamp is the mtime of /var/run/reboot-required, or the zero
// time when the file is absent. Packages that need a reboot (Debian and
// Ubuntu, when update-notifier is installed) create or touch that file.
func rebootRequiredStamp() time.Time {
	st, err := os.Stat("/var/run/reboot-required")
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// rebootReason says why this upgrade should reboot, or "" when the machine
// can keep running. A kernel image newer than the one actually running counts
// even on Raspberry Pi OS, which does not ship the reboot-required helper.
func rebootReason(before time.Time) string {
	st, err := os.Stat("/var/run/reboot-required")
	if err == nil && (before.IsZero() || st.ModTime().After(before)) {
		return "a package requested a reboot"
	}
	running, err := exec.Command("uname", "-r").Output()
	if err != nil {
		return ""
	}
	pkgs, err := exec.Command("dpkg-query", "-W", "-f", "${Package}\n", "linux-image-*").Output()
	if err != nil {
		return ""
	}
	if newerKernelInstalled(strings.TrimSpace(string(running)), strings.Split(string(pkgs), "\n"), dpkgVersionLess) {
		return "a newer kernel is installed"
	}
	return ""
}

func dpkgVersionLess(a, b string) bool {
	return exec.Command("dpkg", "--compare-versions", a, "lt", b).Run() == nil
}

// newerKernelInstalled reports whether an installed linux-image package for
// the same board as the running kernel is a newer release. Metapackages
// (linux-image-rpi-2712, linux-image-amd64) have no dot in the name and are
// ignored. On a Pi, only images for the running flavor (rpi-2712, rpi-v8)
// count, so the other model's kernel does not force a reboot.
func newerKernelInstalled(running string, packages []string, less func(a, b string) bool) bool {
	running = strings.TrimSpace(running)
	if running == "" || less == nil {
		return false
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
	if best == "" || best == running {
		return false
	}
	return less(running, best)
}
