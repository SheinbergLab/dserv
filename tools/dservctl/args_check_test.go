package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// Every command that writes must refuse arguments it does not know before
// it contacts anything, and must still accept its documented ones.
func TestWriteCommandsRefuseUnknownArgs(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()

	root := t.TempDir()
	file := filepath.Join(root, "f.js")
	if err := os.WriteFile(file, []byte("// x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Host never resolves: a command that talks to a dserv or an agent
	// instead of the registry must not reach a real one from this test.
	cfg := &Config{Host: "dserv.invalid", AgentPort: 80, Registry: srv.URL,
		Workgroup: "wg", User: "tester", ResourceToken: "test"}

	type cmd struct {
		name  string
		run   func(*Config, []string) int
		good  []string // a complete, documented call
		value string   // one of its options that takes a value
		local bool     // goes to cfg.Host, so the good call is not run
	}
	cmds := []cmd{
		{"push", runPush, []string{"sys", "--dir", root, "-n"}, "--dir", false},
		{"libs", runLibs, []string{"push", "--dir", root, "-n"}, "--dir", false},
		{"libs", runLibs, []string{"sync", "--dir", root, "-n"}, "--dir", false},
		{"sandbox", runSandbox, []string{"create", "sys", "v", "--from", "main", "-m", "x"}, "--from", false},
		{"sandbox", runSandbox, []string{"promote", "sys", "--from", "v", "--to", "main"}, "--to", false},
		{"sandbox", runSandbox, []string{"sync", "sys", "v", "--from", "main"}, "--from", false},
		{"sandbox", runSandbox, []string{"delete", "sys", "v"}, "", false},
		{"systems", runSystems, []string{"delete", "sys"}, "", false},
		{"scripts", runScripts, []string{"delete-protocol", "sys", "p"}, "", false},
		{"script", runScript, []string{"save", "sys", "p", "stim", "-f", file, "-m", "x"}, "--version", false},
		{"script", runScript, []string{"delete", "sys", "p", "stim", "--dir", root}, "--dir", false},
		{"templates", runTemplates, []string{"add", "tmpl"}, "", false},
		{"templates", runTemplates, []string{"seed", root, "a", "b"}, "", false},
		{"resources", runResources, []string{"rm", "sys/p/x.dgz", "-m", "x"}, "-m", false},
		{"resources", runResources, []string{"rm", "-m", "x", "sys/p/x.dgz"}, "-m", false},
		{"resources", runResources, []string{"push", file, "sys/p", "-m", "x", "--name", "y"}, "--name", false},
		{"retired", runRetired, []string{"list", "sys"}, "", false},
		{"retired", runRetired, []string{"add", "sys/p/*_x.tcl", "-m", "x", "--yes"}, "-m", false},
		{"retired", runRetired, []string{"restore", "sys/p/p_x.tcl"}, "", false},
		{"viewer", runViewer, []string{"push", "sys", "p", "-f", file}, "--file", false},
		{"viewer", runViewer, []string{"delete", "sys", "p"}, "", false},
		{"viewer", runViewer, []string{"sync", "sys", "--dir", root, "-n"}, "--dir", false},
		{"users", runUsers, []string{"add", "u", "--role", "viewer"}, "--role", false},
		{"users", runUsers, []string{"remove", "u"}, "", false},
		{"subjects", runSubjects, []string{"add", "s", "--inactive", "-s", "human"}, "--species", false},
		{"subjects", runSubjects, []string{"remove", "s"}, "", false},
		{"subjects", runSubjects, []string{"seed"}, "", false},
		{"clone", runClone, []string{"sys", "--from-workgroup", "other", "--protocol", "p", "-n"}, "--protocol", false},
		{"backup", runBackup, []string{"create"}, "", false},
		{"configs", runConfigs, []string{"push", "proj"}, "", true},
		{"configs", runConfigs, []string{"pull", "proj", "--overwrite"}, "", true},
		{"service", runService, []string{"restart", "dserv"}, "", true},
		{"components", runComponents, []string{"install", "dserv"}, "--asset", true},
		{"components", runComponents, []string{"update"}, "", true},
		{"components", runComponents, []string{"repair"}, "", true},
	}
	with := func(a []string, more ...string) []string {
		return append(append([]string{}, a...), more...)
	}
	for _, c := range cmds {
		label := c.name + " " + c.good[0]
		t.Run(label, func(t *testing.T) {
			check := func(args []string, want int) {
				t.Helper()
				requests.Store(0)
				if rc, n := c.run(cfg, args), requests.Load(); rc != want || n != 0 {
					t.Errorf("%s %q: rc=%d requests=%d, want rc=%d and none", c.name, args, rc, n, want)
				}
			}
			check(with(c.good, "--help"), 0)
			check(with(c.good, "-h"), 0)
			check(with(c.good, "--no-such-option"), 2)
			check(with(c.good, "--json"), 2)
			if label != "templates seed" && label != "retired restore" { // takes any number of systems
				check(with(c.good, "one", "too-many"), 2)
			}
			if c.name != "push" && c.name != "clone" {
				check([]string{c.good[0], "--help"}, 0)
			} else {
				check([]string{"--help"}, 0)
			}
			if c.value != "" {
				check(with(c.good, c.value), 2)
			}
			if !c.local {
				requests.Store(0)
				c.run(cfg, c.good)
				if requests.Load() == 0 {
					t.Errorf("%s %q: refused a documented call", c.name, c.good)
				}
			}
		})
	}
}

// The mistakes that did real damage, or would have.
func TestCheckArgs(t *testing.T) {
	s := argSpec{usage: "x", min: 1, max: 2, values: []string{"--to", "-m"}, flags: []string{"--dry-run"}}
	for _, c := range []struct {
		args []string
		rc   int
		ok   bool
	}{
		{[]string{"sys"}, 0, true},
		{[]string{"sys", "--to", "v", "p", "--dry-run"}, 0, true},
		{[]string{"sys", "-m", "-starts with a dash"}, 0, true},
		{[]string{"sys", "--dryrun"}, 2, false},
		{[]string{"sys", "-m", "--dry-run"}, 2, false},
		{[]string{"--dry-run", "sys"}, 2, false},
		{[]string{"sys", "--to"}, 2, false},
		{nil, 2, false},
	} {
		if rc, ok := checkArgs(c.args, s); rc != c.rc || ok != c.ok {
			t.Errorf("%q: %d %v, want %d %v", c.args, rc, ok, c.rc, c.ok)
		}
	}
}
