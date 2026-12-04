package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// renderRebootScript renders the template with the profile's reboot default.
func renderRebootScript(t *testing.T, profileDefault bool) string {
	t.Helper()
	var b strings.Builder
	if err := bootstrapTmpl.Execute(&b, BootstrapConfig{
		ServerURL: "https://dserv.net", Version: "test", ProfileName: "incage",
		AllowReboot:      profileDefault,
		ComponentsJSON:   shellQuote(`{"components":[]}`),
		AgentReleaseJSON: shellQuote(`{"tag":"0.0.0","assets":[]}`),
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "setup.sh")
	os.WriteFile(path, []byte(b.String()), 0o644)
	if out, err := exec.Command("bash", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("not valid bash: %v\n%s", err, out)
	}
	return path
}

// incage turns panel reboot on by default; nothing else does, and an
// explicit ?components= list does not either.
func TestRebootProfileDefault(t *testing.T) {
	for _, p := range defaultProfiles {
		if p.AllowReboot != (p.Name == "incage") {
			t.Errorf("profile %s: AllowReboot %v", p.Name, p.AllowReboot)
		}
	}
	a := embeddedAgent(t)
	for q, want := range map[string]bool{
		"profile=incage": true, "profile=dev": false, "profile=server": false,
		"profile=companion&mirror=officepi.local": false, "components=dserv,dlsh": false,
	} {
		code, plan, e := getPlan(t, a, q)
		if code != 200 {
			t.Fatalf("%s: %d %v", q, code, e)
		}
		if plan.AllowReboot != want {
			t.Errorf("%s: plan allowReboot %v, want %v", q, plan.AllowReboot, want)
		}
	}
	if !strings.Contains(readFile(t, renderRebootScript(t, true)), "PROFILE_REBOOT=true") ||
		!strings.Contains(readFile(t, renderRebootScript(t, false)), "PROFILE_REBOOT=false") {
		t.Error("template does not carry the profile's reboot default")
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Both flags parse, and both survive the sudo re-fetch.
func TestAllowRebootFlags(t *testing.T) {
	script := renderRebootScript(t, false)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	block, _ := exec.Command("sed", "-n", "/^REGISTRY_URL=/,/^fi$/p", script).Output()
	for args, want := range map[string]string{
		"": "arg=[]", "--allow-reboot": "arg=[on]", "--no-allow-reboot": "arg=[off]",
	} {
		cmd := exec.Command(bash, "-c", string(block)+"\necho \"arg=[$REBOOT_ARG]\"\n", "--")
		if args != "" {
			cmd.Args = append(cmd.Args, args)
		}
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), want) {
			t.Errorf("args %q: want %s: %v\n%s", args, want, err, out)
		}
	}
	if out, _ := exec.Command("bash", script, "--help").CombinedOutput(); !strings.Contains(string(out), "--no-allow-reboot") {
		t.Errorf("--help does not list the reboot flags:\n%s", out)
	}
	fn, _ := exec.Command("sed", "-n", "/^check_root() {/,/^}/p", script).Output()
	for _, f := range []string{"fwd+=(--allow-reboot)", "fwd+=(--no-allow-reboot)"} {
		if !strings.Contains(string(fn), f) {
			t.Errorf("check_root does not forward: %s", f)
		}
	}
}

// A new unit: the run's word, else the profile's default.
func TestAgentUnitAllowReboot(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	if _, err := os.Stat("/etc/systemd/system/dserv-agent.service"); err == nil {
		t.Skip("this machine has a real agent unit")
	}
	stubs := `
SKIP_AGENT=false; DRY_RUN=true; COMPONENTS_JSON='{"components":[]}'
primary_service() { echo dserv; }; profile_services() { :; }; run() { :; }
write_file() { echo "== $1"; cat; }
`
	fns := []string{"agent_reboot_state", "reboot_wanted", "step_configure_agent"}
	for _, c := range []struct {
		profileDefault bool
		arg, want      string
	}{
		{false, "", ""},
		{false, "on", "--allow-reboot"},
		{true, "", "--allow-reboot"},
		{true, "off", "--allow-reboot=false"},
		{false, "off", "--allow-reboot=false"},
	} {
		out := runScriptFns(t, renderRebootScript(t, c.profileDefault), fns,
			stubs+"PROFILE_REBOOT="+map[bool]string{true: "true", false: "false"}[c.profileDefault]+
				"; REBOOT_ARG="+c.arg+"\nstep_configure_agent\n")
		got := ""
		if i := strings.Index(out, "components.json \\\n    "); i >= 0 {
			rest := out[i+len("components.json \\\n    "):]
			if tok := strings.Fields(rest)[0]; strings.HasPrefix(tok, "--allow-reboot") {
				got = tok
			}
		}
		if got != c.want {
			t.Errorf("default %v arg %q: unit has %q, want %q:\n%s", c.profileDefault, c.arg, got, c.want, out)
		}
	}
}

// An existing unit, both layouts. The one-line layout is officepi's and
// names /etc/dserv-agent/ after the binary: the old greedy append put a
// flag inside that path.
func TestAgentUnitRebootExisting(t *testing.T) {
	fns := []string{"sed_inplace", "agent_flag_value", "add_agent_arg", "set_agent_flag",
		"agent_reboot_state", "reboot_wanted", "set_agent_reboot"}
	pre := `run() { "$@"; }
if sed --version &>/dev/null; then SED_INPLACE=(sed -i); else SED_INPLACE=(sed -i ''); fi
`
	oneLine := "[Service]\nExecStart=/usr/local/bin/dserv-agent --components /etc/dserv-agent/components.json --service dserv --registry https://dserv.net --listen 0.0.0.0:80\nRestart=always\n"
	multi := "[Service]\nExecStart=/usr/local/bin/dserv-agent \\\n    --registry https://dserv.net \\\n    --service dserv \\\n    --components /etc/dserv-agent/components.json \\\n    --listen 0.0.0.0:80\nRestart=always\n"

	for name, unit := range map[string]string{"one-line": oneLine, "multi-line": multi} {
		// The profile's default reaches a unit with no choice; a recorded
		// off survives a later profile-default run; flags flip it in place.
		path := filepath.Join(t.TempDir(), "dserv-agent.service")
		os.WriteFile(path, []byte(unit), 0o644)
		script := renderRebootScript(t, true)
		step := func(arg string) string {
			out := runScriptFns(t, script, fns, pre+`PROFILE_REBOOT=true; REBOOT_ARG=`+arg+`; f=`+path+`
w=$(reboot_wanted "$f"); [[ -n "$w" ]] && set_agent_reboot "$f" "$w"
echo "state=[$(agent_reboot_state "$f")]"`)
			i := strings.Index(out, "state=[")
			return out[i+7 : i+strings.Index(out[i:], "]")]
		}
		for i, c := range []struct{ arg, want string }{
			{"", "on"}, {"", "on"}, {"off", "off"}, {"", "off"}, {"on", "on"}, {"", "on"},
		} {
			if got := step(c.arg); got != c.want {
				t.Errorf("%s step %d (arg %q): %s, want %s\n%s", name, i, c.arg, got, c.want, readFile(t, path))
			}
		}
		s := readFile(t, path)
		if strings.Count(s, "--allow-reboot") != 1 || !strings.Contains(s, "/etc/dserv-agent/components.json") ||
			!strings.Contains(s, "\nRestart=always\n") {
			t.Errorf("%s: unit mangled:\n%s", name, s)
		}

		// A missing flag goes right after the binary.
		os.WriteFile(path, []byte(unit), 0o644)
		runScriptFns(t, script, fns, pre+`set_agent_flag `+path+` --workgroup mylab`)
		if s := readFile(t, path); !strings.Contains(s, "ExecStart=/usr/local/bin/dserv-agent --workgroup mylab ") ||
			!strings.Contains(s, "/etc/dserv-agent/components.json") {
			t.Errorf("%s: --workgroup not right after the binary:\n%s", name, s)
		}
	}

	// What a unit says, read the way the agent's flag package would.
	script := renderRebootScript(t, false)
	for unit, want := range map[string]string{
		"ExecStart=/usr/local/bin/dserv-agent --listen :80\n":                     "unset",
		"#ExecStart=/usr/local/bin/dserv-agent --allow-reboot\n":                  "unset",
		"ExecStart=/usr/local/bin/dserv-agent --allow-reboot\n":                   "on",
		"ExecStart=/usr/local/bin/dserv-agent --allow-reboot=true --listen :80\n": "on",
		"ExecStart=/usr/local/bin/dserv-agent --allow-reboot=false\n":             "off",
		"ExecStart=/usr/local/bin/dserv-agent --allow-reboot=0 --listen :80\n":    "off",
		"ExecStart=/usr/local/bin/dserv-agent --allow-rebooting\n":                "unset",
	} {
		path := filepath.Join(t.TempDir(), "u")
		os.WriteFile(path, []byte(unit), 0o644)
		out := runScriptFns(t, script, fns, pre+`echo "state=[$(agent_reboot_state `+path+`)]"`)
		if !strings.Contains(out, "state=["+want+"]") {
			t.Errorf("%q: want %s, got %s", unit, want, out)
		}
	}
}
