package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// semverLess stands in for dpkg --compare-versions on dotted numbers.
func semverLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			for _, c := range pa[i] {
				x = x*10 + int(c-'0')
			}
		}
		if i < len(pb) {
			for _, c := range pb[i] {
				y = y*10 + int(c-'0')
			}
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func st(id, cur, latest string, installed bool, extra ...func(*ComponentStatus)) ComponentStatus {
	s := ComponentStatus{
		Component:      Component{ID: id, Name: id},
		Installed:      installed,
		CurrentVersion: cur,
		LatestVersion:  latest,
		UpdateAvail:    installed && cur != latest,
		Assets:         []string{id + "_" + latest + "_arm64.deb"},
	}
	for _, f := range extra {
		f(&s)
	}
	return s
}

func TestUpdateAllPlan(t *testing.T) {
	statuses := []ComponentStatus{
		st("dserv-agent", "0.79.0", "0.80.0", true, func(s *ComponentStatus) { s.Component.FollowsComponent = "dserv" }),
		st("stim2-render", "1.0.0", "1.1.0", true),
		st("stim2", "2.0.0", "2.0.0", true),       // current
		st("dserv-camera", "", "0.80.0", false),   // not installed: never added
		st("dserv", "0.79.0", "v0.80.0", true),    // v-prefixed tag still compares
		st("dlsh-interp", "0.9.0", "0.8.0", true), // installed is newer: no downgrade
		st("dlsh", "0.8.0", "0.9.0", true, func(s *ComponentStatus) { s.Assets = []string{"dlsh-0.9.0.zip"} }), // zip, no installCmd
		st("odd", "1.0", "2.0", true, func(s *ComponentStatus) { s.Migrating = true }),
	}
	var got []string
	for _, s := range updateAllPlan(statuses, semverLess) {
		got = append(got, s.Component.ID)
	}
	// dlsh is left out only because this one has no installCmd.
	want := []string{"dserv", "stim2-render", "dserv-agent"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("plan = %v, want %v", got, want)
	}

	statuses[6].Component.InstallCmd = "cp {file} /usr/local/dlsh/dlsh.zip"
	got = nil
	for _, s := range updateAllPlan(statuses, semverLess) {
		got = append(got, s.Component.ID)
	}
	want = []string{"dlsh", "dserv", "stim2-render", "dserv-agent"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("plan with dlsh installCmd = %v, want %v", got, want)
	}
}

func TestServicesToStopFor(t *testing.T) {
	all := []Component{
		{ID: "dlsh"},
		{ID: "dserv", Service: "dserv", Depends: []string{"dlsh"}},
		{ID: "stim2", Service: "stim2", Depends: []string{"dlsh"}},
		{ID: "stim2-render", Service: "stim2-render", Depends: []string{"dserv", "stim2"}},
		{ID: "dserv-agent"},
	}
	got := servicesToStopFor(all, []string{"dlsh", "dserv"})
	want := []string{"dserv", "stim2", "stim2-render"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestBuildPlan(t *testing.T) {
	entries := []planEntry{
		{Comp: Component{ID: "dlsh", InstallCmd: "cp {file} /usr/local/dlsh/dlsh.zip && echo {version} > /usr/local/dlsh/VERSION"},
			Asset: "dlsh-0.9.0.zip", URL: "https://example/dlsh-0.9.0.zip", Version: "v0.9.0"},
		{Comp: Component{ID: "dserv"}, Asset: "dserv_0.80.0_arm64.deb", URL: "https://example/dserv.deb", Version: "0.80.0"},
		{Comp: Component{ID: "dlsh-interp", PostInstall: []string{"systemctl try-restart stim2-render"}},
			Asset: "dlsh-interp_0.9.0_arm64.deb", URL: "https://example/interp.deb", Version: "0.9.0"},
		{Comp: Component{ID: "dserv-agent"}, Asset: "dserv-agent_0.80.0_arm64.deb", URL: "https://example/agent.deb", Version: "0.80.0", Self: true},
	}
	plan, cmds, err := buildPlan("/run/x", "update", "dserv-agent", entries, []string{"dserv", "stim2"})
	if err != nil {
		t.Fatal(err)
	}
	want := `mode update
agent_unit dserv-agent
stop dserv
stop stim2
fetch dlsh-0.9.0.zip https://example/dlsh-0.9.0.zip
cmd 00-dlsh-install.sh
fetch dserv_0.80.0_arm64.deb https://example/dserv.deb
deb dserv_0.80.0_arm64.deb
migrate 1
fetch dlsh-interp_0.9.0_arm64.deb https://example/interp.deb
deb dlsh-interp_0.9.0_arm64.deb
post 02-dlsh-interp-post0.sh
fetch dserv-agent_0.80.0_arm64.deb https://example/agent.deb
deb dserv-agent_0.80.0_arm64.deb
restart_agent 1
`
	if plan != want {
		t.Fatalf("plan:\n%s\nwant:\n%s", plan, want)
	}
	if got := cmds["00-dlsh-install.sh"]; got != "cp '/run/x/dl/dlsh-0.9.0.zip' /usr/local/dlsh/dlsh.zip && echo '0.9.0' > /usr/local/dlsh/VERSION\n" {
		t.Fatalf("install cmd = %q", got)
	}

	for _, bad := range []planEntry{
		{Comp: Component{ID: "x"}, Asset: "a b.deb", URL: "https://e/a"},
		{Comp: Component{ID: "x"}, Asset: "../x.deb", URL: "https://e/a"},
		{Comp: Component{ID: "x"}, Asset: "x.deb", URL: "https://e/a b"},
	} {
		if _, _, err := buildPlan("/run/x", "update", "dserv-agent", []planEntry{bad}, nil); err == nil {
			t.Errorf("buildPlan accepted %+v", bad)
		}
	}
	if _, _, err := buildPlan("/run/x", "update", "dserv-agent", nil, []string{"dserv;reboot"}); err == nil {
		t.Error("buildPlan accepted a bad service name")
	}
}

func TestReadUpdateAllState(t *testing.T) {
	dir := t.TempDir()
	if readUpdateAllState(dir, nil, false) != nil {
		t.Fatal("state without a run")
	}
	items := []UpdateAllItem{{ID: "dserv", From: "1", To: "2"}}
	if err := writeRunDir(dir, "mode update\n", nil, updateAllMeta{Mode: "update", Items: items, Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	active := &RetypeState{Active: true}

	write("phase", "fetch 2/3 dserv_2_arm64.deb\n")
	s := readUpdateAllState(dir, active, false)
	if !s.Running || s.Phase != "fetch" || s.Detail != "2/3 dserv_2_arm64.deb" || s.Result != "" {
		t.Fatalf("running: %+v", s)
	}
	// Launching: the unit is not up yet, but this is not an interruption.
	os.Remove(filepath.Join(dir, "phase"))
	if s := readUpdateAllState(dir, nil, true); !s.Running || s.Result != "" {
		t.Fatalf("launching: %+v", s)
	}

	write("phase", "install 3 packages\n")
	if s := readUpdateAllState(dir, nil, false); s.Running || s.Result != "interrupted" {
		t.Fatalf("killed: %+v", s)
	}
	if s := readUpdateAllState(dir, &RetypeState{Failed: true, Code: "9"}, false); s.Result != "interrupted" || s.Code != "9" {
		t.Fatalf("failed unit, no result: %+v", s)
	}

	write("not-restarted", "stim2\n")
	write("result", "failed installed, but did not restart: stim2 \n")
	s = readUpdateAllState(dir, &RetypeState{Failed: true, Code: "1"}, false)
	if s.Result != "failed" || s.Error != "installed, but did not restart: stim2" || !reflect.DeepEqual(s.NotRestarted, []string{"stim2"}) {
		t.Fatalf("failed: %+v", s)
	}

	write("result", "ok\n")
	write("repaired", "The following packages are only half configured:\n dserv\n")
	s = readUpdateAllState(dir, nil, false)
	if s.Result != "ok" || s.Running || s.Finished.IsZero() || !strings.Contains(s.Repaired, "half configured") {
		t.Fatalf("ok: %+v", s)
	}
	if len(s.Items) != 1 || s.Items[0].ID != "dserv" {
		t.Fatalf("items: %+v", s.Items)
	}
}

func TestLocksHoldInode(t *testing.T) {
	locks := "1: POSIX  ADVISORY  WRITE 812 b3:02:524301 0 EOF\n2: FLOCK  ADVISORY  WRITE 99 00:1a:77 0 EOF\n"
	if !locksHoldInode(locks, 524301) {
		t.Error("missed the held lock")
	}
	if locksHoldInode(locks, 24301) || locksHoldInode(locks, 5243011) {
		t.Error("matched a different inode")
	}
}

// --- the script itself, against stand-in tools -----------------------------

type scriptRig struct {
	t     *testing.T
	stubs string // stand-in tools and their state files
	run   string // the run directory
}

func newScriptRig(t *testing.T) *scriptRig {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	r := &scriptRig{t: t, stubs: t.TempDir(), run: filepath.Join(t.TempDir(), "run")}
	D := r.stubs
	tools := map[string]string{
		"systemctl": `case "$1" in
  show) [ -e "$D/$5.loaded" ] && echo loaded || echo not-found ;;
  is-active) [ -e "$D/$3.active" ] ;;
  stop) rm -f "$D/$2.active" ;;
  start) [ -e "$D/$2.nostart" ] || touch "$D/$2.active" ;;
esac`,
		"curl": `[ -e "$D/curl.fail" ] && exit 22
while [ $# -gt 0 ]; do [ "$1" = -o ] && { echo pkg > "$2"; shift; }; shift; done`,
		"dpkg-deb": `exit 0`,
		"dpkg": `case "$1" in
  --audit) [ -e "$D/audit" ] && cat "$D/audit" ;;
  --configure) rm -f "$D/audit" ;;
esac
exit 0`,
		"apt-get": `case "$*" in
  check) [ -e "$D/check.fail" ] && { echo "E: Unmet dependencies"; exit 100; } ;;
  "-s -f install") [ -e "$D/sim" ] && cat "$D/sim" ;;
  *--download-only*) ;;
  *-f\ install*) rm -f "$D/check.fail" ;;
  install*) [ -e "$D/apt.fail" ] && exit 100 ;;
esac
exit 0`,
	}
	for name, body := range tools {
		script := "#!/bin/sh\nD=\"" + D + "\"\necho \"" + name + " $*\" >> \"$D/calls\"\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(D, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(D, "migrate.sh"), []byte("echo \"migrate\" >> \""+D+"/calls\"\n"), 0644)
	return r
}

func (r *scriptRig) touch(names ...string) {
	for _, n := range names {
		os.WriteFile(filepath.Join(r.stubs, n), nil, 0644)
	}
}

func (r *scriptRig) exec(plan string, cmds map[string]string) (string, error) {
	r.t.Helper()
	if err := writeRunDir(r.run, plan, cmds, updateAllMeta{Mode: "update", Started: time.Now()}); err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", filepath.Join(r.run, "update-all.sh"), r.run)
	cmd.Env = append(os.Environ(),
		"PATH="+r.stubs+":"+os.Getenv("PATH"),
		"DSERV_AGENT_MIGRATE="+filepath.Join(r.stubs, "migrate.sh"),
		"DSERV_DPKG_LOCK="+filepath.Join(r.stubs, "no-such-lock"),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r *scriptRig) calls() []string {
	b, _ := os.ReadFile(filepath.Join(r.stubs, "calls"))
	var keep []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		// The read-only probes are noise for ordering checks.
		if strings.HasPrefix(l, "systemctl show") || strings.HasPrefix(l, "systemctl is-active") ||
			strings.HasPrefix(l, "dpkg-deb") || l == "dpkg --audit" || l == "apt-get check" {
			continue
		}
		keep = append(keep, l)
	}
	return keep
}

func (r *scriptRig) file(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.run, name))
	return strings.TrimSpace(string(b))
}

func testPlan(r *scriptRig) (string, map[string]string) {
	entries := []planEntry{
		{Comp: Component{ID: "dlsh", InstallCmd: "echo {version} > " + filepath.Join(r.stubs, "dlsh-version")},
			Asset: "dlsh-0.9.0.zip", URL: "https://example/dlsh.zip", Version: "0.9.0"},
		{Comp: Component{ID: "dserv"}, Asset: "dserv_0.80.0_arm64.deb", URL: "https://example/dserv.deb", Version: "0.80.0"},
		{Comp: Component{ID: "dserv-agent"}, Asset: "dserv-agent_0.80.0_arm64.deb", URL: "https://example/agent.deb", Version: "0.80.0", Self: true},
	}
	plan, cmds, err := buildPlan(r.run, "update", "dserv-agent", entries, []string{"dserv", "stim2", "ghost"})
	if err != nil {
		r.t.Fatal(err)
	}
	return plan, cmds
}

func TestUpdateAllScriptSuccess(t *testing.T) {
	r := newScriptRig(t)
	r.touch("dserv.loaded", "dserv.active", "stim2.loaded") // stim2 installed but not running
	plan, cmds := testPlan(r)
	out, err := r.exec(plan, cmds)
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	dl := filepath.Join(r.run, "dl")
	want := []string{
		"curl -fsSL --retry 3 --connect-timeout 20 -o " + dl + "/dlsh-0.9.0.zip.part https://example/dlsh.zip",
		"curl -fsSL --retry 3 --connect-timeout 20 -o " + dl + "/dserv_0.80.0_arm64.deb.part https://example/dserv.deb",
		"curl -fsSL --retry 3 --connect-timeout 20 -o " + dl + "/dserv-agent_0.80.0_arm64.deb.part https://example/agent.deb",
		"apt-get update",
		"apt-get install -y --download-only -o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold " +
			dl + "/dserv_0.80.0_arm64.deb " + dl + "/dserv-agent_0.80.0_arm64.deb",
		"systemctl stop dserv", // stim2 not running, ghost not loaded: neither touched
		"apt-get install -y -o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold " +
			dl + "/dserv_0.80.0_arm64.deb " + dl + "/dserv-agent_0.80.0_arm64.deb",
		"systemctl start dserv",
		"migrate", // dserv in the batch; it restarts dserv-agent, so no second restart
	}
	if got := r.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls:\n  %s\nwant:\n  %s\noutput:\n%s", strings.Join(got, "\n  "), strings.Join(want, "\n  "), out)
	}
	if got := r.file("result"); got != "ok" {
		t.Fatalf("result = %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(r.stubs, "dlsh-version")); strings.TrimSpace(string(b)) != "0.9.0" {
		t.Fatalf("dlsh install cmd did not run: %q", b)
	}
}

func TestUpdateAllScriptDownloadFailureStopsNothing(t *testing.T) {
	r := newScriptRig(t)
	r.touch("dserv.loaded", "dserv.active", "curl.fail")
	plan, cmds := testPlan(r)
	if out, err := r.exec(plan, cmds); err == nil {
		t.Fatalf("script succeeded with no network:\n%s", out)
	}
	for _, c := range r.calls() {
		if strings.HasPrefix(c, "systemctl stop") || strings.HasPrefix(c, "apt-get install") {
			t.Fatalf("ran %q after a failed download", c)
		}
	}
	if got := r.file("result"); !strings.HasPrefix(got, "failed could not download dlsh-0.9.0.zip") {
		t.Fatalf("result = %q", got)
	}
}

func TestUpdateAllScriptInstallFailureRestartsServices(t *testing.T) {
	r := newScriptRig(t)
	r.touch("dserv.loaded", "dserv.active", "apt.fail")
	plan, cmds := testPlan(r)
	if out, err := r.exec(plan, cmds); err == nil {
		t.Fatalf("script succeeded through a failed apt:\n%s", out)
	}
	calls := strings.Join(r.calls(), "\n")
	if !strings.Contains(calls, "systemctl start dserv") {
		t.Fatalf("dserv was not restarted after the failure:\n%s", calls)
	}
	if strings.Contains(calls, "migrate") {
		t.Fatalf("ran the agent step after a failed install:\n%s", calls)
	}
	if got := r.file("result"); got != "failed apt-get install failed" {
		t.Fatalf("result = %q", got)
	}
}

func TestUpdateAllScriptNotRestarted(t *testing.T) {
	r := newScriptRig(t)
	r.touch("dserv.loaded", "dserv.active", "dserv.nostart")
	plan, cmds := testPlan(r)
	if _, err := r.exec(plan, cmds); err == nil {
		t.Fatal("script reported success with dserv down")
	}
	if got := r.file("not-restarted"); got != "dserv" {
		t.Fatalf("not-restarted = %q", got)
	}
	if got := r.file("result"); !strings.HasPrefix(got, "failed installed, but did not restart: dserv") {
		t.Fatalf("result = %q", got)
	}
}

func TestUpdateAllScriptRepairsFirst(t *testing.T) {
	r := newScriptRig(t)
	os.WriteFile(filepath.Join(r.stubs, "audit"), []byte("The following packages are only half configured:\n dserv\n"), 0644)
	plan, cmds := testPlan(r)
	out, err := r.exec(plan, cmds)
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	calls := r.calls()
	if len(calls) < 2 || calls[0] != "dpkg --configure -a" || calls[1] != "apt-get -s -f install" {
		t.Fatalf("repair did not come first: %v", calls)
	}
	if got := r.file("repaired"); !strings.Contains(got, "half configured") {
		t.Fatalf("repaired = %q", got)
	}
}

func TestUpdateAllScriptRepairRefusesRemovals(t *testing.T) {
	r := newScriptRig(t)
	r.touch("check.fail")
	os.WriteFile(filepath.Join(r.stubs, "sim"), []byte("Remv dserv [0.79.0]\n"), 0644)
	plan, _, _ := buildPlan(r.run, "repair", "dserv-agent", nil, nil)
	if out, err := r.exec(plan, nil); err == nil {
		t.Fatalf("repair went ahead with a removal:\n%s", out)
	}
	for _, c := range r.calls() {
		if strings.HasPrefix(c, "apt-get -y") {
			t.Fatalf("ran %q despite the removal", c)
		}
	}
	if got := r.file("result"); !strings.Contains(got, "would remove packages") {
		t.Fatalf("result = %q", got)
	}
}

func TestUpdateAllScriptRepairMode(t *testing.T) {
	r := newScriptRig(t)
	r.touch("check.fail", "dserv.loaded", "dserv.active")
	plan, _, _ := buildPlan(r.run, "repair", "dserv-agent", nil, nil)
	out, err := r.exec(plan, nil)
	if err != nil {
		t.Fatalf("repair failed: %v\n%s", err, out)
	}
	want := []string{
		"dpkg --configure -a",
		"apt-get -s -f install",
		"apt-get -y -o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold -f install",
		"migrate",
	}
	if got := r.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if r.file("result") != "ok" {
		t.Fatalf("result = %q", r.file("result"))
	}
}
