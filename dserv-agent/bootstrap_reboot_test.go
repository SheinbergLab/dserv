package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// --allow-reboot is opt-in: parsed, and forwarded through the sudo re-fetch
// like every other flag (a dropped one would silently leave reboot off).
func TestAllowRebootFlag(t *testing.T) {
	script := renderPlainScript(t, "")
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	block, _ := exec.Command("sed", "-n", "/^REGISTRY_URL=/,/^fi$/p", script).Output()
	for args, want := range map[string]string{"": "reboot=false", "--allow-reboot": "reboot=true"} {
		cmd := exec.Command(bash, "-c", string(block)+"\necho \"reboot=$ALLOW_REBOOT\"\n", "--")
		if args != "" {
			cmd.Args = append(cmd.Args, args)
		}
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), want) {
			t.Errorf("args %q: want %s: %v\n%s", args, want, err, out)
		}
	}
	if out, _ := exec.Command("bash", script, "--help").CombinedOutput(); !strings.Contains(string(out), "--allow-reboot") {
		t.Errorf("--help does not list --allow-reboot:\n%s", out)
	}
	fn, _ := exec.Command("sed", "-n", "/^check_root() {/,/^}/p", script).Output()
	if !strings.Contains(string(fn), "$ALLOW_REBOOT         && fwd+=(--allow-reboot)") {
		t.Errorf("check_root does not forward --allow-reboot")
	}
}

// A new unit carries the switch only when asked.
func TestAgentUnitAllowReboot(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	if _, err := os.Stat("/etc/systemd/system/dserv-agent.service"); err == nil {
		t.Skip("this machine has a real agent unit")
	}
	script := renderPlainScript(t, "")
	stubs := `
SKIP_AGENT=false; DRY_RUN=true; COMPONENTS_JSON='{"components":[]}'
primary_service() { echo dserv; }; profile_services() { :; }; run() { :; }
write_file() { echo "== $1"; cat; }
`
	for on, want := range map[string]bool{"true": true, "false": false} {
		out := runScriptFns(t, script, []string{"step_configure_agent"},
			stubs+"ALLOW_REBOOT="+on+"\nstep_configure_agent\n")
		if got := strings.Contains(out, "components.json \\\n    --allow-reboot \\\n    --listen"); got != want {
			t.Errorf("ALLOW_REBOOT=%s: switch in unit = %v:\n%s", on, got, out)
		}
	}
}

// Adding to a unit that exists, in both layouts. The one-line layout is
// officepi's, and names /etc/dserv-agent/ after the binary: the old greedy
// append put the flag inside that path.
func TestAgentUnitArgsAppend(t *testing.T) {
	script := renderPlainScript(t, "")
	fns := []string{"sed_inplace", "agent_flag_value", "add_agent_arg", "set_agent_flag", "agent_has_switch"}
	pre := `run() { "$@"; }
if sed --version &>/dev/null; then SED_INPLACE=(sed -i); else SED_INPLACE=(sed -i ''); fi
`
	oneLine := "[Service]\nExecStart=/usr/local/bin/dserv-agent --components /etc/dserv-agent/components.json --service dserv --registry https://dserv.net --listen 0.0.0.0:80\nRestart=always\n"
	multi := "[Service]\nExecStart=/usr/local/bin/dserv-agent \\\n    --registry https://dserv.net \\\n    --service dserv \\\n    --components /etc/dserv-agent/components.json \\\n    --listen 0.0.0.0:80\nRestart=always\n"
	for name, unit := range map[string]string{"one-line": oneLine, "multi-line": multi} {
		path := filepath.Join(t.TempDir(), "dserv-agent.service")
		os.WriteFile(path, []byte(unit), 0o644)
		body := pre + `f=` + path + `
agent_has_switch --allow-reboot "$f" && echo "has-before"
add_agent_arg "$f" --allow-reboot
agent_has_switch --allow-reboot "$f" && echo "has-after"
set_agent_flag "$f" --workgroup mylab
echo "wg=[$(agent_flag_value --workgroup "$f")]"
`
		out := runScriptFns(t, script, fns, body)
		if strings.Contains(out, "has-before") || !strings.Contains(out, "has-after") {
			t.Errorf("%s: switch detection:\n%s", name, out)
		}
		if !strings.Contains(out, "wg=[mylab]") {
			t.Errorf("%s: --workgroup not added:\n%s", name, out)
		}
		got, _ := os.ReadFile(path)
		s := string(got)
		if !strings.Contains(s, "ExecStart=/usr/local/bin/dserv-agent --workgroup mylab --allow-reboot ") {
			t.Errorf("%s: args not right after the binary:\n%s", name, s)
		}
		if !strings.Contains(s, "/etc/dserv-agent/components.json") || strings.Count(s, "--allow-reboot") != 1 {
			t.Errorf("%s: unit mangled:\n%s", name, s)
		}
	}

	// Commented out is off; --allow-reboot=true is on.
	for unit, want := range map[string]bool{
		"#ExecStart=/usr/local/bin/dserv-agent --allow-reboot\n":     false,
		"ExecStart=/usr/local/bin/dserv-agent --allow-reboot=true\n": true,
		"ExecStart=/usr/local/bin/dserv-agent --allow-rebooting\n":   false,
	} {
		path := filepath.Join(t.TempDir(), "u")
		os.WriteFile(path, []byte(unit), 0o644)
		out := runScriptFns(t, script, fns, pre+`agent_has_switch --allow-reboot `+path+` && echo yes || echo no`)
		if got := strings.Contains(out, "yes"); got != want {
			t.Errorf("%q: has switch = %v, want %v", unit, got, want)
		}
	}
}
