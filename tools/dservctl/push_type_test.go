package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

// The registry names a script by (protocol, type) and REBUILDS the filename
// from that pair, so a mis-derived type does not error — it writes over a
// different script. deriveSystemScriptType had no _viewer case and fell
// through to "system", which made `push --add` on a system-level viewer
// (planko_viewer.js) a PUT to (protocol "", type "system") — i.e. over
// planko.tcl, with JavaScript.
//
// Reference implementation is ess_scripts-1.0.tm's _derive_proto_type; these
// cases are that proc's branches.
func TestDeriveScriptTypes(t *testing.T) {
	sys := []struct{ file, want string }{
		{"planko.tcl", "system"},
		{"planko_extract.tcl", "extract"},
		{"planko_analyze.tcl", "analyze"},
		{"planko_viewer.js", "viewer"},
		{"planko_hits.bank.tcl", "hits.bank"},
		// never "system": that PUT replaces planko.tcl
		{"notes.md", ""},
		{"backup_planko.tcl", ""},
	}
	for _, c := range sys {
		if got := deriveSystemScriptType("planko", c.file); got != c.want {
			t.Errorf("deriveSystemScriptType(%q) = %q, want %q", c.file, got, c.want)
		}
	}

	proto := []struct{ protocol, file, want string }{
		{"bounce", "bounce.tcl", "protocol"},
		{"bounce", "bounce_loaders.tcl", "loaders"},
		{"bounce", "bounce_stim.tcl", "stim"},
		{"bounce", "bounce_variants.tcl", "variants"},
		{"bounce", "bounce_viewer.js", "viewer"},
		// A viewer is a viewer whatever it is named — the Tcl checks the
		// _viewer suffix before stripping the protocol prefix, and the
		// prefix strip alone would return "planko_viewer" here.
		{"bounce", "planko_viewer.js", "viewer"},
	}
	for _, c := range proto {
		if got := deriveScriptType(c.protocol, c.file); got != c.want {
			t.Errorf("deriveScriptType(%q, %q) = %q, want %q", c.protocol, c.file, got, c.want)
		}
	}
}

// Whatever lies in the tree, push --add saves nothing over the system script
// or over another protocol script, and sends a system-level build script only
// to a registry that can name it.
func TestPushAddByName(t *testing.T) {
	for _, newAgent := range []bool{true, false} {
		dir := filepath.Join(t.TempDir(), "sys")
		for f, s := range map[string]string{
			"sys.tcl":           "sys",
			"sys_hits.bank.tcl": "a build script",
			"other.bank.tcl":    "not named for the system",
			"notes.md":          "notes",
			"sys.md":            "would be type system",
			"data.dgz":          "data",
			"p/p.tcl":           "p",
			"p/p_std.bank.tcl":  "a build script",
			"p/README.md":       "readme",
			"p/p_loaders.txt":   "would be p_loaders.tcl",
		} {
			file := filepath.Join(dir, filepath.FromSlash(f))
			if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(s), 0644); err != nil {
				t.Fatal(err)
			}
		}
		f := &scriptRegistry{scripts: liveScripts(), systemScripts: newAgent}
		srv := httptest.NewServer(f.handler())
		cfg := &Config{Registry: srv.URL, Workgroup: "wg", User: "t"}
		rc := runPush(cfg, []string{"sys", "--dir", dir, "--add"})
		srv.Close()

		want, wantRC := []string{"wg/sys/_/hits.bank", "wg/sys/p/std.bank"}, 0
		if !newAgent {
			want, wantRC = []string{"wg/sys/p/std.bank"}, 1
		}
		sort.Strings(f.saved)
		if !reflect.DeepEqual(f.saved, want) || rc != wantRC {
			t.Errorf("newAgent=%v: saved %v (rc %d), want %v (rc %d)", newAgent, f.saved, rc, want, wantRC)
		}
	}
}
