package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The deskrig profile: ?desk=OUTPUT&stim=OUTPUT land unquoted in the served
// script, stim2.service stays the box's display service, stim2's own
// install-dualhead.sh does the work after stim2 is installed, and a re-run
// without outputs keeps the ones the box already has.

func TestOutputNameValidation(t *testing.T) {
	for _, ok := range []string{"DP-1", "HDMI-1", "HDMI-A-0", "eDP-1", "DisplayPort-0", "VGA-1"} {
		if !outputNameRe.MatchString(ok) {
			t.Errorf("%q should be accepted", ok)
		}
	}
	for _, bad := range []string{"", "-1", "1DP", "DP 1", "DP-1;reboot", "$(id)", "`id`", "a\"b", "a'b", "HDMI.1", "DP/1"} {
		if outputNameRe.MatchString(bad) {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestSetupRefusesBadOutputs(t *testing.T) {
	a := embeddedAgent(t)
	for _, q := range []string{
		"profile=deskrig&desk=DP-1%3Breboot&stim=HDMI-1",
		"profile=deskrig&desk=DP-1&stim=%24(id)",
		"profile=deskrig&desk=DP%201&stim=HDMI-1",
		"profile=deskrig&desk=DP-1&stim=DP-1",
	} {
		code, _, e := getPlan(t, a, q)
		if code != 400 || e["error"] == "" {
			t.Errorf("plan %s: status %d %v, want 400 with an error", q, code, e)
		}
		rec := httptest.NewRecorder()
		a.handleBootstrap(rec, httptest.NewRequest("GET", "/setup?"+q, nil))
		if rec.Code != 400 {
			t.Errorf("/setup?%s: status %d, want 400", q, rec.Code)
		}
	}
}

func TestSetupPlanDeskrig(t *testing.T) {
	a := embeddedAgent(t)
	code, plan, e := getPlan(t, a, "profile=deskrig&desk=DP-1&stim=HDMI-1")
	if code != 200 {
		t.Fatalf("status %d %v", code, e)
	}
	if plan.StimMode != "dualhead" || plan.Desk != "DP-1" || plan.Stim != "HDMI-1" {
		t.Errorf("plan = %+v", plan)
	}
	got := strings.Join(planIDs(plan.Install), " ")
	for _, id := range []string{"dserv", "stim2", "dlsh", "dlsh-interp"} {
		if !strings.Contains(" "+got+" ", " "+id+" ") {
			t.Errorf("deskrig installs %q, missing %s", got, id)
		}
	}
	// stim2.service is the desk rig's display: never retired.
	for _, svc := range plan.Retire {
		if svc == "stim2" || svc == "dserv" {
			t.Errorf("deskrig retires %s", svc)
		}
	}
	// No outputs is still a plan: the script provisions and says how to finish.
	if code, plan, _ := getPlan(t, a, "profile=deskrig"); code != 200 || plan.Desk != "" || plan.Stim != "" {
		t.Errorf("deskrig with no outputs: %d %+v", code, plan)
	}
}

func TestBoxIdentityDualhead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "box.conf")
	os.WriteFile(path, []byte("profile=deskrig\nstim_mode=dualhead\ndesk_output=DP-1\nstim_output=HDMI-1\n"), 0o644)
	id := readBoxIdentity(path)
	if id == nil || id.StimMode != "dualhead" || id.DeskOutput != "DP-1" || id.StimOutput != "HDMI-1" {
		t.Errorf("readBoxIdentity = %+v", id)
	}
}

func TestDeskrigProfile(t *testing.T) {
	var p *BootstrapProfile
	for i := range defaultProfiles {
		if defaultProfiles[i].Name == "deskrig" {
			p = &defaultProfiles[i]
		}
	}
	if p == nil {
		t.Fatal("no deskrig profile")
	}
	if p.StimMode != "dualhead" || p.Title == "" {
		t.Errorf("deskrig profile = %+v", p)
	}
	want := map[string]bool{"dserv": true, "stim2": true, "dlsh": true, "dlsh-interp": true}
	for _, c := range p.Components {
		delete(want, c)
	}
	if len(want) != 0 {
		t.Errorf("deskrig profile lacks %v", want)
	}
}

// renderDeskrigScript renders the real template as /setup?profile=deskrig would.
func renderDeskrigScript(t *testing.T, desk, stim string) string {
	t.Helper()
	comps, _ := json.Marshal(map[string]any{"components": []map[string]any{
		{"id": "dlsh"},
		{"id": "dlsh-interp", "package": "dlsh-interp"},
		{"id": "dserv", "package": "dserv", "service": "dserv"},
		{"id": "stim2", "package": "stim2", "service": "stim2"},
		{"id": "dserv-agent", "package": "dserv-agent"},
	}})
	var b strings.Builder
	cfg := BootstrapConfig{
		ServerURL:        "https://dserv.net",
		DefaultWG:        "test-wg",
		Version:          "test",
		ProfileName:      "deskrig",
		StimMode:         "dualhead",
		DeskOutput:       desk,
		StimOutput:       stim,
		ComponentsJSON:   shellQuote(string(comps)),
		AgentReleaseJSON: shellQuote(`{"tag":"0.0.0","assets":[]}`),
	}
	if err := bootstrapTmpl.Execute(&b, cfg); err != nil {
		t.Fatalf("template execute: %v", err)
	}
	path := filepath.Join(t.TempDir(), "setup.sh")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

// runDualheadFunctions runs the script's own variable block and dual-head
// functions (not main) under bash, with dpkg answering arch and run echoing.
// body runs after the variables, so it can point them at a temp dir.
func runDualheadFunctions(t *testing.T, script, arch, env, body string) (string, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	extract := func(fn string) string {
		out, err := exec.Command("sed", "-n", "/^"+fn+"() {/,/^}/p", script).Output()
		if err != nil || len(out) == 0 {
			t.Fatalf("could not extract %s from the script", fn)
		}
		return string(out)
	}
	vars, _ := exec.Command("sed", "-En",
		`/^(COMPONENTS_JSON|PROFILE|REGISTRY_URL|STIM_MODE|STIM_COMPONENT_ID|AGENT_COMPONENT_ID|DUALHEAD_[A-Z_]*)=/p`, script).Output()
	if !strings.Contains(string(vars), "STIM_MODE=") || !strings.Contains(string(vars), "DUALHEAD_DROPIN=") {
		t.Fatalf("could not extract the script's variables:\n%s", vars)
	}
	prog := `
set -euo pipefail
info() { echo "info: $*"; }; ok() { echo "ok: $*"; }; warn() { echo "warn: $*"; }
fail() { echo "fail: $*"; exit 1; }
run() { echo "run: $*"; }
dpkg() { echo ` + arch + `; }
DRY_RUN=false
LOG_FILE=/dev/null
ESS_USER_ARG=""
id() { case "$1" in -*) command id "$@" ;; nobody-here) return 1 ;; *) return 0 ;; esac; }
` + env + "\n" + string(vars) +
		extract("has_component") + extract("profile_services") + extract("resolve_ess_user") +
		extract("check_dualhead") + extract("dualhead_list_outputs") + extract("step_stim_dualhead") + body
	out, err := exec.Command(bash, "-c", prog).CombinedOutput()
	return string(out), err
}

func TestDualheadScript(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	script := renderDeskrigScript(t, "DP-1", "HDMI-1")
	if out, err := exec.Command("bash", "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("served deskrig bootstrap is not valid bash: %v\n%s", err, out)
	}
	raw, _ := os.ReadFile(script)
	for _, want := range []string{
		`DUALHEAD_DESK="DP-1"`, `DUALHEAD_STIM="HDMI-1"`,
		`fwd+=(--desk "$DUALHEAD_DESK")`, `fwd+=(--stim "$DUALHEAD_STIM")`,
		"desk_output=${desk_output}", "stim_output=${stim_output}",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("served script lacks %s", want)
		}
	}

	dir := t.TempDir()
	none := "DSERV_BOX_CONF=" + filepath.Join(dir, "none.conf")
	// Point the files the step reads at the temp dir.
	paths := `DUALHEAD_DEFAULTS=` + filepath.Join(dir, "defaults") +
		`; DUALHEAD_XCONF=` + filepath.Join(dir, "xconf") +
		`; DUALHEAD_DROPIN=` + filepath.Join(dir, "dropin") +
		`; DUALHEAD_TOOLS=` + filepath.Join(dir, "tools") + "; "

	// stim2.service stays the box's display service.
	out, err := runDualheadFunctions(t, script, "amd64", none, `profile_services`)
	if err != nil || strings.Join(strings.Fields(out), " ") != "dserv stim2" {
		t.Errorf("profile_services = %q (%v), want dserv stim2", out, err)
	}

	// The outputs from the URL.
	out, err = runDualheadFunctions(t, script, "amd64", none, paths+`check_dualhead; echo "desk=$DUALHEAD_DESK stim=$DUALHEAD_STIM skip=$DUALHEAD_SKIP"`)
	if err != nil || !strings.Contains(out, "desk=DP-1 stim=HDMI-1 skip=false") {
		t.Errorf("check_dualhead with ?desk=&stim=: %v\n%s", err, out)
	}

	// amd64 only: refused before anything is installed.
	out, err = runDualheadFunctions(t, script, "arm64", none, paths+`check_dualhead`)
	if err == nil || !strings.Contains(out, "arm64") {
		t.Errorf("check_dualhead on arm64 should fail: %v\n%s", err, out)
	}

	// --desk/--stim are checked as the URL's are, and must differ.
	for _, flags := range []string{
		`DUALHEAD_DESK='DP-1;reboot'`,
		`DUALHEAD_STIM='$(id)'`,
		`DUALHEAD_STIM=DP-1`,
	} {
		out, err = runDualheadFunctions(t, script, "amd64", none, paths+flags+`; check_dualhead`)
		if err == nil || !strings.Contains(out, "fail:") {
			t.Errorf("check_dualhead with %s should fail: %v\n%s", flags, err, out)
		}
	}

	// The step runs stim2's installer with the outputs.
	tools := filepath.Join(dir, "tools")
	os.MkdirAll(tools, 0o755)
	os.WriteFile(filepath.Join(tools, "install-dualhead.sh"),
		[]byte("echo \"installer: $*\"\n[ \"$2\" = FAIL-1 ] && { echo \"no output 'FAIL-1' on this GPU\"; exit 1; }\nexit 0\n"), 0o644)
	out, err = runDualheadFunctions(t, script, "amd64", none, paths+`check_dualhead; step_stim_dualhead`)
	if err != nil || !strings.Contains(out, "installer: --desk DP-1 --stim HDMI-1") || !strings.Contains(out, "ok: two monitors") {
		t.Errorf("step_stim_dualhead: %v\n%s", err, out)
	}
	// The desktop runs as the ESS tree's owner: --user, else whoever ran sudo.
	out, err = runDualheadFunctions(t, script, "amd64", none, paths+`ESS_USER_ARG=lab; check_dualhead; step_stim_dualhead`)
	if err != nil || !strings.Contains(out, "installer: --desk DP-1 --stim HDMI-1 --desk-user lab") {
		t.Errorf("step_stim_dualhead with --user: %v\n%s", err, out)
	}
	out, err = runDualheadFunctions(t, script, "amd64", none, paths+`SUDO_USER=dev; check_dualhead; step_stim_dualhead`)
	if err != nil || !strings.Contains(out, "--desk-user dev") {
		t.Errorf("step_stim_dualhead under sudo: %v\n%s", err, out)
	}
	// A user with no account is not passed; the installer keeps its own.
	out, err = runDualheadFunctions(t, script, "amd64", none, paths+`ESS_USER_ARG=nobody-here; check_dualhead; step_stim_dualhead`)
	if err != nil || strings.Contains(out, "--desk-user") || !strings.Contains(out, "installer: --desk DP-1 --stim HDMI-1") {
		t.Errorf("step_stim_dualhead with no such user: %v\n%s", err, out)
	}
	// A refusal is shown and warned about, not fatal.
	out, err = runDualheadFunctions(t, script, "amd64", none, paths+`DUALHEAD_DESK=FAIL-1; check_dualhead; step_stim_dualhead`)
	if err != nil || !strings.Contains(out, "no output 'FAIL-1'") || !strings.Contains(out, "did not complete") {
		t.Errorf("step_stim_dualhead with a refusing installer: %v\n%s", err, out)
	}

	// A re-run with no outputs keeps the box's own, from box.conf ...
	bare := renderDeskrigScript(t, "", "")
	conf := filepath.Join(dir, "box.conf")
	os.WriteFile(conf, []byte("profile=deskrig\nstim_mode=dualhead\ndesk_output=DP-2\nstim_output=HDMI-3\n"), 0o644)
	out, err = runDualheadFunctions(t, bare, "amd64", "DSERV_BOX_CONF="+conf, paths+`check_dualhead; echo "desk=$DUALHEAD_DESK stim=$DUALHEAD_STIM"`)
	if err != nil || !strings.Contains(out, "desk=DP-2 stim=HDMI-3") {
		t.Errorf("check_dualhead should keep box.conf's outputs: %v\n%s", err, out)
	}
	// ... and one flag changes one of them.
	out, err = runDualheadFunctions(t, bare, "amd64", "DSERV_BOX_CONF="+conf, paths+`DUALHEAD_STIM=HDMI-1; check_dualhead; echo "desk=$DUALHEAD_DESK stim=$DUALHEAD_STIM"`)
	if err != nil || !strings.Contains(out, "desk=DP-2 stim=HDMI-1") {
		t.Errorf("check_dualhead should take --stim over box.conf's: %v\n%s", err, out)
	}

	// ... else from a dual-head finished by hand (its X config is there) ...
	os.WriteFile(filepath.Join(dir, "defaults"), []byte("DESK_OUTPUT=DP-1\nSTIM_OUTPUT=HDMI-1\nGPU_BUSID=\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "xconf"), nil, 0o644)
	out, err = runDualheadFunctions(t, bare, "amd64", none, paths+`check_dualhead; echo "desk=$DUALHEAD_DESK stim=$DUALHEAD_STIM"`)
	if err != nil || !strings.Contains(out, "desk=DP-1 stim=HDMI-1") {
		t.Errorf("check_dualhead should keep a hand-run install's outputs: %v\n%s", err, out)
	}

	// ... but not from the seeded defaults a failed run leaves: with nothing
	// named, provisioning goes on and the step says how to finish.
	os.Remove(filepath.Join(dir, "xconf"))
	out, err = runDualheadFunctions(t, bare, "amd64", none, paths+`check_dualhead; step_stim_dualhead`)
	if err != nil || !strings.Contains(out, "profile=deskrig&desk=OUTPUT&stim=OUTPUT") || strings.Contains(out, "installer:") {
		t.Errorf("deskrig with no outputs should skip and say how to finish: %v\n%s", err, out)
	}

	// Half a pair stops at the top.
	out, err = runDualheadFunctions(t, bare, "amd64", none, paths+`DUALHEAD_DESK=DP-1; check_dualhead`)
	if err == nil || !strings.Contains(out, "both") {
		t.Errorf("check_dualhead with only --desk should fail: %v\n%s", err, out)
	}
}

// Leaving the desk-rig class takes the dual-head away only where the
// bootstrap put it; a hand-made one on an incage box is kept.
func TestDualheadReverse(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	comps, _ := json.Marshal(map[string]any{"components": []map[string]any{
		{"id": "stim2", "package": "stim2", "service": "stim2"},
	}})
	var b strings.Builder
	if err := bootstrapTmpl.Execute(&b, BootstrapConfig{
		ServerURL: "https://dserv.net", Version: "test", ProfileName: "incage",
		ComponentsJSON:   shellQuote(string(comps)),
		AgentReleaseJSON: shellQuote(`{"tag":"0.0.0","assets":[]}`),
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "setup.sh")
	os.WriteFile(script, []byte(b.String()), 0o644)
	xconf := filepath.Join(dir, "xconf")
	os.WriteFile(xconf, nil, 0o644)
	tools := filepath.Join(dir, "tools")
	os.MkdirAll(tools, 0o755)
	os.WriteFile(filepath.Join(tools, "install-dualhead.sh"), nil, 0o644)
	paths := `DUALHEAD_XCONF=` + xconf + `; DUALHEAD_DROPIN=` + filepath.Join(dir, "dropin") +
		`; DUALHEAD_TOOLS=` + tools + "; "

	conf := filepath.Join(dir, "box.conf")
	os.WriteFile(conf, []byte("profile=deskrig\nstim_mode=dualhead\n"), 0o644)
	out, err := runDualheadFunctions(t, script, "amd64", "DSERV_BOX_CONF="+conf, paths+`step_stim_dualhead`)
	if err != nil || !strings.Contains(out, "install-dualhead.sh --remove") {
		t.Errorf("leaving deskrig should remove the dual-head: %v\n%s", err, out)
	}

	os.WriteFile(conf, []byte("profile=incage\nstim_mode=\n"), 0o644)
	out, err = runDualheadFunctions(t, script, "amd64", "DSERV_BOX_CONF="+conf, paths+`step_stim_dualhead`)
	if err != nil || strings.Contains(out, "run: ") || !strings.Contains(out, "kept") {
		t.Errorf("a hand-made dual-head on incage should be kept: %v\n%s", err, out)
	}
}
