package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func retiredJSON(path string, sums ...string) map[string]interface{} {
	return map[string]interface{}{"path": path, "pattern": strings.ContainsAny(path, "*?"),
		"sums": strings.Join(sums, " ")}
}

func retiredList(items ...map[string]interface{}) []retiredEntry {
	var l []interface{}
	for _, i := range items {
		l = append(l, i)
	}
	return parseRetired(map[string]interface{}{"retired": l})
}

func TestRetiredVerdict(t *testing.T) {
	list := retiredList(retiredJSON("sys/p/p_a.tcl", "s1", "s2"), retiredJSON("sys/p/*_bank.tcl"), retiredJSON("sys/old.tcl"))
	for _, c := range []struct{ path, sum, want string }{
		{"sys/p/p_a.tcl", "s2", "move"},
		{"sys/p/p_a.tcl", "edited", "keep"},
		{"sys/p/p_x_bank.tcl", "any", "move"},
		{"sys/q/p_x_bank.tcl", "any", ""}, // * stays inside its directory
		{"sys/old.tcl", "any", "keep"},    // nothing known of its content
		{"sys/p/p.tcl", "s1", ""},
	} {
		if got := retiredVerdict(list, c.path, c.sum); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.path, c.sum, got, c.want)
		}
	}
	if got := parseRetired(map[string]interface{}{"scripts": []interface{}{}}); got != nil {
		t.Errorf("an older server's manifest gave %v", got)
	}
}

func TestApplyRetired(t *testing.T) {
	_, dir := scriptsDir(t)
	registry := map[string]bool{"sys.tcl": true, "p/p.tcl": true}
	m := readBaseManifest(dir, "wg")
	cands, _, err := planScriptsGone(dir, m, registry)
	if err != nil {
		t.Fatal(err)
	}
	untracked := untrackedNotInRegistry(dir, m, registry)
	got, rest := applyRetired("sys", dir, retiredList(
		retiredJSON("sys/p/p_edited.tcl", sum("edited locally")), // a version the registry had after all
		retiredJSON("sys/p/p_handmade.tcl", sum("other")),        // a retired name, content unknown
		retiredJSON("sys/q/*_bank.tcl"),                          // q has no q.tcl: not a protocol directory
		retiredJSON("sys/*.tcl"),                                 // must not touch what the registry has
	), registry, cands, untracked)
	want := []pruneCandidate{{"p/p_edited.tcl", "prune"}, {"p/p_gone.tcl", "prune"},
		{"p/p_handmade.tcl", "keep_modified"}, {"q/q_bank.tcl", "prune"}}
	if !reflect.DeepEqual(got, want) || len(rest) != 0 {
		t.Errorf("got %v, untracked %v; want %v", got, rest, want)
	}
}

// A registry that enforces its list, as the real one does.
type retiringRegistry struct {
	scriptRegistry
	retired []map[string]interface{}
	calls   []string
}

func (f *retiringRegistry) serve(t *testing.T) *Config {
	base := f.scriptRegistry.handler()
	mux := http.NewServeMux()
	list := func(w http.ResponseWriter) {
		json.NewEncoder(w).Encode(map[string]interface{}{"scripts": f.scripts, "retired": f.retired})
	}
	mux.HandleFunc("/api/v1/ess/manifest/wg/sys", func(w http.ResponseWriter, r *http.Request) { list(w) })
	mux.HandleFunc("/api/v1/ess/retired/wg", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			list(w)
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.calls = append(f.calls, r.Method+" "+r.URL.Query().Get("path")+string(b)+" "+r.Header.Get("Authorization"))
		w.Write([]byte("{}"))
	})
	mux.Handle("/", base)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &Config{Registry: srv.URL, Workgroup: "wg", User: "tester", Host: "127.0.0.1:1", ResourceToken: "tok"}
}

func TestRetiredPruneAndPush(t *testing.T) {
	oldBudget := dirtyRefreshBudget
	dirtyRefreshBudget = 0
	defer func() { dirtyRefreshBudget = oldBudget }()

	setup := func(t *testing.T) (*retiringRegistry, *Config, string) {
		_, dir := scriptsDir(t)
		os.WriteFile(filepath.Join(dir, "p", "p_new_bank.tcl"), []byte("bank"), 0644)
		f := &retiringRegistry{retired: []map[string]interface{}{
			retiredJSON("sys/p/*_bank.tcl"), retiredJSON("sys/p/p_handmade.tcl", sum("mine"))}}
		f.scripts = liveScripts()
		return f, f.serve(t), dir
	}

	t.Run("sync reports, prune moves", func(t *testing.T) {
		_, cfg, dir := setup(t)
		out := captureStdout(t, func() { runSync(cfg, []string{"sys", "--dir", dir}) })
		if !strings.Contains(out, "p/p_new_bank.tcl") || !exists(filepath.Join(dir, "p", "p_new_bank.tcl")) {
			t.Errorf("sync should report the bank and leave it:\n%s", out)
		}
		if rc := runScriptsPrune(cfg, []string{"sys", "--dir", dir, "--yes"}); rc != 0 {
			t.Fatalf("prune rc=%d", rc)
		}
		for f, want := range map[string]bool{"p_new_bank.tcl": false, "p_handmade.tcl": false, "p_edited.tcl": true, "p.tcl": true} {
			if exists(filepath.Join(dir, "p", f)) != want {
				t.Errorf("%s: present=%v, want %v", f, !want, want)
			}
		}
	})
	t.Run("push --add holds them back", func(t *testing.T) {
		f, cfg, dir := setup(t)
		if rc := runPush(cfg, []string{"sys", "--dir", dir, "--add"}); rc != 0 || len(f.saved) != 0 {
			t.Errorf("rc=%d pushed %v", rc, f.saved)
		}
	})
	t.Run("--restore-deleted restores deleted names, not patterns", func(t *testing.T) {
		f, cfg, dir := setup(t)
		runPush(cfg, []string{"sys", "--dir", dir, "--add", "--restore-deleted"})
		if len(f.calls) != 1 || !strings.HasPrefix(f.calls[0], "DELETE sys/p/p_handmade.tcl") {
			t.Errorf("calls %v", f.calls)
		}
		for _, s := range f.saved {
			if strings.Contains(s, "bank") && strings.Contains(s, "/p/") {
				t.Errorf("pushed a bank: %v", f.saved)
			}
		}
		if len(f.saved) != 3 {
			t.Errorf("saved %v, want handmade, gone and edited", f.saved)
		}
	})
}

func TestRetiredCommand(t *testing.T) {
	f := &retiringRegistry{retired: []map[string]interface{}{
		retiredJSON("sys/p/p_a.tcl"), retiredJSON("sys/p/p_b.tcl"), retiredJSON("sys/p/*_bank.tcl"), retiredJSON("sys/pp/pp.tcl")}}
	cfg := f.serve(t)
	if rc := runRetired(cfg, []string{"add", "sys/p/*_x.tcl", "--yes"}); rc != 2 || len(f.calls) != 0 {
		t.Errorf("add without a reason: rc=%d calls=%v", rc, f.calls)
	}
	if rc := runRetired(cfg, []string{"add", "sys/p/*_x.tcl", "-m", "why", "--yes"}); rc != 0 ||
		len(f.calls) != 1 || !strings.Contains(f.calls[0], "*_x.tcl") || !strings.HasSuffix(f.calls[0], "Bearer tok") {
		t.Errorf("add: rc=%d calls=%v", rc, f.calls)
	}
	f.calls = nil
	if rc := runRetired(cfg, []string{"add", "planko", "--known", "planko-worldbanks-2026-12-20", "-m", "why", "--yes"}); rc != 0 ||
		len(f.calls) == 0 || !strings.Contains(f.calls[0], `"path":"planko/ricochet/`) || strings.Contains(f.calls[0], `"sums":null`) {
		t.Errorf("add --known: rc=%d calls=%v", rc, f.calls)
	}
	f.calls = nil
	if rc := runRetired(cfg, []string{"restore", "sys/p"}); rc != 0 || len(f.calls) != 2 {
		t.Errorf("restore of a directory: rc=%d calls=%v, want p_a and p_b", rc, f.calls)
	}
	if rc := runRetired(cfg, []string{"restore", "sys/nope.tcl"}); rc != 1 {
		t.Errorf("restore of an unknown name: rc=%d", rc)
	}
}
