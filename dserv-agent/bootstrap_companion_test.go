package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The companion profile: a box beside a rig that is both its compute host
// (dserv, with the workgroup's scripts synced by default) and a live mirror
// of its display (StimMode "mirror", ?mirror=RIG).

func TestCompanionProfile(t *testing.T) {
	var p *BootstrapProfile
	for i := range defaultProfiles {
		if defaultProfiles[i].Name == "companion" {
			p = &defaultProfiles[i]
		}
	}
	if p == nil {
		t.Fatal("no companion profile")
	}
	if p.StimMode != "mirror" || !p.Scripts {
		t.Errorf("companion: StimMode %q Scripts %v, want mirror + scripts", p.StimMode, p.Scripts)
	}
	want := map[string]bool{"dserv": true, "dlsh": true, "stim2": true, "dlsh-interp": true}
	for _, c := range p.Components {
		delete(want, c)
	}
	if len(want) != 0 {
		t.Errorf("companion lacks %v", want)
	}
	// Syncing unzips over the tree: no other profile may do it unasked.
	for _, q := range defaultProfiles {
		if q.Scripts && q.Name != "companion" {
			t.Errorf("profile %s syncs scripts by default", q.Name)
		}
	}
}

func TestCompanionPlan(t *testing.T) {
	a := embeddedAgent(t)
	code, plan, e := getPlan(t, a, "profile=companion&mirror=officepi.local")
	if code != 200 {
		t.Fatalf("companion plan: %d %v", code, e)
	}
	if !plan.Scripts || plan.StimMode != "mirror" || plan.Mirror != "officepi.local" {
		t.Errorf("companion plan = %+v", plan)
	}
	if !has(planIDs(plan.Install), "dserv") || !has(planIDs(plan.Install), "stim2") {
		t.Errorf("companion installs %v", planIDs(plan.Install))
	}
	if has(plan.Retire, "dserv") {
		t.Errorf("companion retires dserv: %v", plan.Retire)
	}
	for _, q := range []string{"profile=incage", "profile=server", "profile=mirror", "components=dserv,dlsh"} {
		if _, plan, _ := getPlan(t, a, q); plan.Scripts {
			t.Errorf("%s: scripts synced by default", q)
		}
	}
}

// renderCompanionScript renders the real template as /setup?profile=companion
// would, without release lookups.
func renderCompanionScript(t *testing.T, sync bool) string {
	t.Helper()
	comps, _ := json.Marshal(map[string]any{"components": []map[string]any{
		{"id": "dlsh"},
		{"id": "dlsh-interp", "package": "dlsh-interp"},
		{"id": "dserv", "package": "dserv", "service": "dserv"},
		{"id": "stim2", "package": "stim2", "service": "stim2"},
		{"id": "dserv-agent", "package": "dserv-agent"},
	}})
	profile := "companion"
	if !sync {
		profile = "incage"
	}
	var b strings.Builder
	cfg := BootstrapConfig{
		ServerURL:        "https://dserv.net",
		DefaultWG:        "test-wg",
		Version:          "test",
		ProfileName:      profile,
		StimMode:         "mirror",
		MirrorRig:        "officepi.local",
		SyncScripts:      sync,
		ComponentsJSON:   shellQuote(string(comps)),
		AgentReleaseJSON: shellQuote(`{"tag":"0.0.0","assets":[]}`),
	}
	if err := bootstrapTmpl.Execute(&b, cfg); err != nil {
		t.Fatalf("template execute: %v", err)
	}
	path := filepath.Join(t.TempDir(), "setup.sh")
	os.WriteFile(path, []byte(b.String()), 0o644)
	if out, err := exec.Command("bash", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("served companion bootstrap is not valid bash: %v\n%s", err, out)
	}
	return path
}

// parseFlags runs the script's configuration and argument parsing (from
// REGISTRY_URL= through the post-loop opt-out) with args, and reports
// SYNC_SCRIPTS and anything printed.
func parseFlags(t *testing.T, script string, args ...string) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	block, err := exec.Command("sed", "-n", "/^REGISTRY_URL=/,/^fi$/p", script).Output()
	if err != nil || !strings.Contains(string(block), "SKIP_SCRIPTS=false") {
		t.Fatalf("could not extract the parse block:\n%s", block)
	}
	prog := string(block) + "\necho \"sync=$SYNC_SCRIPTS skip=$SKIP_SCRIPTS\"\n"
	out, err := exec.Command(bash, append([]string{"-c", prog, "--"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("parse %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestCompanionScriptSyncDefault(t *testing.T) {
	comp := renderCompanionScript(t, true)
	plain := renderCompanionScript(t, false)
	for _, c := range []struct {
		script string
		args   []string
		want   string
	}{
		{comp, nil, "sync=true"},
		{comp, []string{"--skip-scripts"}, "sync=false"},
		{comp, []string{"--skip-scripts", "--scripts"}, "sync=false"},
		{comp, []string{"--skip-scripts", "--scripts-only"}, "sync=true"},
		{plain, nil, "sync=false"},
		{plain, []string{"--scripts"}, "sync=true"},
		{plain, []string{"--skip-scripts"}, "sync=false skip=false"},
	} {
		if out := parseFlags(t, c.script, c.args...); !strings.Contains(out, c.want) {
			t.Errorf("%s %v: want %q:\n%s", filepath.Base(filepath.Dir(c.script)), c.args, c.want, out)
		}
	}
	// On a profile that does not sync, --skip-scripts is the old inert flag.
	if out := parseFlags(t, plain, "--skip-scripts"); !strings.Contains(out, "default now") {
		t.Errorf("--skip-scripts on incage should print the note:\n%s", out)
	}
}

// An opt-out survives the sudo re-fetch, whose script carries the profile's
// default (sync) again.
func TestCompanionRefetchForwardsSkip(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("check_root does not re-fetch as root")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	script := renderCompanionScript(t, true)
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "curl"), []byte("#!/bin/sh\nprintf '#!/bin/bash\\n'\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\nshift 3\necho \"SUDO $*\"\n"), 0o755)

	block, _ := exec.Command("sed", "-n", "/^REGISTRY_URL=/,/^fi$/p", script).Output()
	fn, _ := exec.Command("sed", "-n", "/^check_root() {/,/^}/p", script).Output()
	if len(fn) == 0 {
		t.Fatal("could not extract check_root")
	}
	prog := "set -u\ninfo() { :; }; fail() { echo \"fail: $*\"; exit 1; }\n" +
		string(block) + "\n" + string(fn) + "check_root\n"
	for args, want := range map[string]bool{"--skip-scripts": true, "": false} {
		cmd := exec.Command(bash, "-c", prog, "--")
		if args != "" {
			cmd.Args = append(cmd.Args, args)
		}
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, _ := cmd.CombinedOutput()
		if !strings.Contains(string(out), "SUDO") {
			t.Fatalf("args %q: did not reach sudo:\n%s", args, out)
		}
		if got := strings.Contains(string(out), "--skip-scripts"); got != want {
			t.Errorf("args %q: forwarded --skip-scripts = %v, want %v:\n%s", args, got, want, out)
		}
		// A default sync is the re-fetched profile's, not a flag to forward.
		if strings.Contains(string(out), "--scripts ") || strings.HasSuffix(strings.TrimSpace(string(out)), "--scripts") {
			t.Errorf("args %q: forwarded --scripts for the profile default:\n%s", args, out)
		}
	}
}

// The box runs dserv AND the mirror's two units; stim2.service is not one.
func TestCompanionServices(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	script := renderCompanionScript(t, true)
	out, err := runMirrorFunctions(t, script, "amd64", "", `profile_services`)
	if err != nil {
		t.Fatalf("profile_services: %v\n%s", err, out)
	}
	if got := strings.Join(strings.Fields(out), " "); got != "dserv stim2-mirror-display stim2-mirror" {
		t.Errorf("profile_services = %q, want dserv + the mirror's two units", got)
	}
}
