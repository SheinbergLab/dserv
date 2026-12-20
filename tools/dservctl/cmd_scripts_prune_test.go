package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// scriptsDir makes <root>/sys, a synced system directory, and returns both:
//
//	sys.tcl           synced, still in the registry
//	p/p.tcl           synced, still in the registry
//	p/p_gone.tcl      synced, deleted from the registry, unchanged  -> prune
//	p/p_edited.tcl    synced, deleted from the registry, edited     -> keep
//	p/p_handmade.tcl  no base entry (never synced)                  -> untouched
//	p/p_vanished.tcl  base entry only, file gone everywhere         -> dropped
//	q/q_bank.tcl      synced, deleted (its whole protocol), unchanged -> prune
func scriptsDir(t *testing.T) (root, dir string) {
	t.Helper()
	root = t.TempDir()
	dir = filepath.Join(root, "sys")
	write := func(f, s string) {
		p := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("sys.tcl", "sys")
	write("p/p.tcl", "p")
	write("p/p_gone.tcl", "gone")
	write("p/p_edited.tcl", "edited locally")
	write("p/p_handmade.tcl", "mine")
	write("q/q_bank.tcl", "bank")
	m := &BaseManifest{Workgroup: "wg", Entries: map[string]BaseEntry{}}
	m.set("sys.tcl", sum("sys"), "main", "sync")
	m.set("p/p.tcl", sum("p"), "main", "sync")
	m.set("p/p_gone.tcl", sum("gone"), "main", "sync")
	m.set("p/p_edited.tcl", sum("edited"), "main", "sync")
	m.set("p/p_vanished.tcl", sum("vanished"), "main", "sync")
	m.set("q/q_bank.tcl", sum("bank"), "main", "sync")
	if err := writeBaseManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	return root, dir
}

// scriptRegistry serves the manifest and sync endpoints for one system.
// Every listed script matches its local copy, so sync pulls nothing.
type scriptRegistry struct {
	mu      sync.Mutex
	scripts []map[string]interface{} // nil: the system does not exist
	saved   []string
}

func regScript(proto, stype, file, content string) map[string]interface{} {
	return map[string]interface{}{"protocol": proto, "type": stype, "filename": file, "checksum": sum(content)}
}

func liveScripts() []map[string]interface{} {
	return []map[string]interface{}{
		regScript("_", "system", "sys.tcl", "sys"),
		regScript("p", "protocol", "p.tcl", "p"),
	}
}

func (f *scriptRegistry) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ess/manifest/wg/sys", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.scripts == nil {
			w.WriteHeader(404)
			json.NewEncoder(w).Encode(map[string]string{"error": "system not found"})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"scripts": f.scripts})
	})
	mux.HandleFunc("/api/v1/ess/sync/wg/sys", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]interface{}{
			"stale": []interface{}{}, "extra": []interface{}{}, "unchanged": len(f.scripts)})
	})
	mux.HandleFunc("/api/v1/ess/script/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.saved = append(f.saved, strings.TrimPrefix(r.URL.Path, "/api/v1/ess/script/"))
		json.NewEncoder(w).Encode(map[string]interface{}{"checksum": "x"})
	})
	return mux
}

func TestPlanScriptsGone(t *testing.T) {
	_, dir := scriptsDir(t)
	m := readBaseManifest(dir, "wg")
	// A record already moved to deletedUpstream is classified the same way.
	m.markDeletedUpstream("q/q_bank.tcl")
	cands, vanished, err := planScriptsGone(dir, m, map[string]bool{"sys.tcl": true, "p/p.tcl": true})
	if err != nil {
		t.Fatal(err)
	}
	want := []pruneCandidate{
		{"p/p_edited.tcl", "keep_modified"},
		{"p/p_gone.tcl", "prune"},
		{"q/q_bank.tcl", "prune"},
	}
	if !reflect.DeepEqual(cands, want) {
		t.Errorf("candidates = %v, want %v", cands, want)
	}
	if !reflect.DeepEqual(vanished, []string{"p/p_vanished.tcl"}) {
		t.Errorf("vanished = %v", vanished)
	}
}

func TestPlanScriptsGoneIgnoresUnsafeKeys(t *testing.T) {
	root, dir := scriptsDir(t)
	os.WriteFile(filepath.Join(root, "outside.tcl"), []byte("x"), 0644)
	m := readBaseManifest(dir, "wg")
	m.set("../outside.tcl", sum("x"), "main", "sync")
	m.set("/etc/passwd", "y", "main", "sync")
	cands, _, err := planScriptsGone(dir, m, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		if strings.Contains(c.filename, "..") || filepath.IsAbs(c.filename) {
			t.Errorf("unsafe key became a candidate: %v", c)
		}
	}
}

func TestBaseManifestDeletedUpstreamRoundTrip(t *testing.T) {
	dir := t.TempDir()
	m := &BaseManifest{Workgroup: "wg", Entries: map[string]BaseEntry{}}
	m.set("a.tcl", "aa", "main", "sync")
	if err := writeBaseManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(baseManifestPath(dir))
	if strings.Contains(string(raw), "deletedUpstream") {
		t.Errorf("an empty deletedUpstream was written: %s", raw)
	}
	m.markDeletedUpstream("a.tcl")
	if err := writeBaseManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	got := readBaseManifest(dir, "wg")
	if _, ok := got.Entries["a.tcl"]; ok {
		t.Error("a.tcl still a live entry")
	}
	if got.DeletedUpstream["a.tcl"].Checksum != "aa" {
		t.Errorf("deletedUpstream lost the record: %+v", got.DeletedUpstream)
	}
}

func syncSys(t *testing.T, f *scriptRegistry, dir string) syncResult {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	cfg := &Config{Registry: srv.URL, Workgroup: "wg"}
	return syncSystemInner(cfg, NewRegistryClient(cfg), "sys", dir, "", false, false)
}

// After a registry delete, sync must keep a record of every synced script
// still on disk (moved to deletedUpstream), drop the record of one that is
// gone, touch no files, and report the unchanged copies as prunable.
func TestSyncRecordsScriptsDeletedUpstream(t *testing.T) {
	_, dir := scriptsDir(t)
	f := &scriptRegistry{scripts: liveScripts()}

	for pass := 1; pass <= 2; pass++ { // the second sync must be stable
		r := syncSys(t, f, dir)
		if r.errors != 0 {
			t.Fatalf("pass %d: sync errors: %d", pass, r.errors)
		}
		if r.prunable != 2 {
			t.Errorf("pass %d: sync reported %d prunable script(s), want 2", pass, r.prunable)
		}
		m := readBaseManifest(dir, "wg")
		for _, k := range []string{"p/p_gone.tcl", "p/p_edited.tcl", "q/q_bank.tcl"} {
			if _, live := m.Entries[k]; live {
				t.Errorf("pass %d: %s is still a live entry", pass, k)
			}
			if _, ok := m.DeletedUpstream[k]; !ok {
				t.Errorf("pass %d: %s not recorded as deleted upstream", pass, k)
			}
		}
		if m.DeletedUpstream["p/p_gone.tcl"].Checksum != sum("gone") {
			t.Errorf("pass %d: the recorded checksum changed", pass)
		}
		if _, ok := m.goneChecksum("p/p_vanished.tcl"); ok {
			t.Errorf("pass %d: the record of a vanished file was kept", pass)
		}
		for _, k := range []string{"sys.tcl", "p/p.tcl"} {
			if _, ok := m.Entries[k]; !ok {
				t.Errorf("pass %d: %s dropped from the live entries", pass, k)
			}
		}
		for _, p := range []string{"p/p_gone.tcl", "p/p_edited.tcl", "p/p_handmade.tcl", "q/q_bank.tcl"} {
			if !exists(filepath.Join(dir, p)) {
				t.Errorf("pass %d: sync removed %s", pass, p)
			}
		}
	}
}

// A script the registry has again gets its live entry back, so the next
// 3-way decision has its ancestor instead of deciding "cold".
func TestSyncRestoresReaddedScript(t *testing.T) {
	_, dir := scriptsDir(t)
	f := &scriptRegistry{scripts: liveScripts()}
	syncSys(t, f, dir)

	f.scripts = append(liveScripts(), regScript("p", "gone", "p_gone.tcl", "gone"))
	syncSys(t, f, dir)
	m := readBaseManifest(dir, "wg")
	if m.Entries["p/p_gone.tcl"].Checksum != sum("gone") {
		t.Errorf("re-added script has no live entry: %+v", m.Entries["p/p_gone.tcl"])
	}
	if _, ok := m.DeletedUpstream["p/p_gone.tcl"]; ok {
		t.Error("re-added script is still recorded as deleted upstream")
	}
}

func runScriptsPruneT(t *testing.T, f *scriptRegistry, terminal bool, answer string, args ...string) int {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	oldIn, oldTerm := confirmIn, isTerminal
	confirmIn = strings.NewReader(answer)
	isTerminal = func() bool { return terminal }
	defer func() { confirmIn, isTerminal = oldIn, oldTerm }()
	return runScriptsPrune(&Config{Registry: srv.URL, Workgroup: "wg"}, args)
}

func TestScriptsPruneFlow(t *testing.T) {
	reg := func() *scriptRegistry { return &scriptRegistry{scripts: liveScripts()} }

	t.Run("dry run moves nothing", func(t *testing.T) {
		_, dir := scriptsDir(t)
		before, _ := os.ReadFile(baseManifestPath(dir))
		if rc := runScriptsPruneT(t, reg(), true, "", "sys", "--dir", dir, "--dry-run"); rc != 0 {
			t.Fatalf("rc=%d", rc)
		}
		if !exists(filepath.Join(dir, "p", "p_gone.tcl")) {
			t.Error("dry run moved a file")
		}
		if after, _ := os.ReadFile(baseManifestPath(dir)); string(after) != string(before) {
			t.Error("dry run rewrote the manifest")
		}
	})
	t.Run("no terminal and no --yes refuses", func(t *testing.T) {
		_, dir := scriptsDir(t)
		if rc := runScriptsPruneT(t, reg(), false, "", "sys", "--dir", dir); rc == 0 || !exists(filepath.Join(dir, "p", "p_gone.tcl")) {
			t.Fatalf("rc=%d", rc)
		}
	})
	t.Run("answering no prunes nothing", func(t *testing.T) {
		_, dir := scriptsDir(t)
		if rc := runScriptsPruneT(t, reg(), true, "n\n", "sys", "--dir", dir); rc == 0 || !exists(filepath.Join(dir, "p", "p_gone.tcl")) {
			t.Fatalf("rc=%d", rc)
		}
	})
	t.Run("empty script list refuses", func(t *testing.T) {
		_, dir := scriptsDir(t)
		f := &scriptRegistry{scripts: []map[string]interface{}{}}
		if rc := runScriptsPruneT(t, f, false, "", "sys", "--dir", dir, "--yes"); rc == 0 || !exists(filepath.Join(dir, "p", "p_gone.tcl")) {
			t.Fatalf("pruned against an empty script list (rc=%d)", rc)
		}
	})
	t.Run("missing system refuses", func(t *testing.T) {
		_, dir := scriptsDir(t)
		if rc := runScriptsPruneT(t, &scriptRegistry{}, false, "", "sys", "--dir", dir, "--yes"); rc == 0 || !exists(filepath.Join(dir, "p", "p_gone.tcl")) {
			t.Fatalf("pruned against a missing system (rc=%d)", rc)
		}
	})
	t.Run("no system argument is a usage error", func(t *testing.T) {
		if rc := runScriptsPruneT(t, reg(), false, "", "--dry-run"); rc != 2 {
			t.Fatalf("rc=%d", rc)
		}
	})

	check := func(t *testing.T, root, dir string) {
		t.Helper()
		for _, p := range []string{"p/p_gone.tcl", "q/q_bank.tcl"} {
			if exists(filepath.Join(dir, p)) {
				t.Errorf("%s still in the system dir", p)
			}
			moved, _ := filepath.Glob(filepath.Join(root, ".scripts_pruned", "*", "sys", filepath.FromSlash(p)))
			if len(moved) != 1 {
				t.Errorf("%s not found under .scripts_pruned: %v", p, moved)
			}
		}
		if exists(filepath.Join(dir, "q")) {
			t.Error("the emptied protocol dir q/ was left behind")
		}
		for _, p := range []string{"sys.tcl", "p/p.tcl", "p/p_edited.tcl", "p/p_handmade.tcl"} {
			if !exists(filepath.Join(dir, p)) {
				t.Errorf("%s was removed", p)
			}
		}
		m := readBaseManifest(dir, "wg")
		for _, k := range []string{"p/p_gone.tcl", "q/q_bank.tcl", "p/p_vanished.tcl"} {
			if _, ok := m.goneChecksum(k); ok {
				t.Errorf("%s still recorded in the manifest", k)
			}
		}
		if _, ok := m.DeletedUpstream["p/p_edited.tcl"]; !ok {
			t.Error("the kept edited copy is no longer recorded as deleted upstream")
		}
		for _, k := range []string{"sys.tcl", "p/p.tcl"} {
			if _, ok := m.Entries[k]; !ok {
				t.Errorf("%s dropped from the manifest", k)
			}
		}
	}

	t.Run("--yes with no sync since the delete", func(t *testing.T) {
		root, dir := scriptsDir(t)
		if rc := runScriptsPruneT(t, reg(), false, "", "sys", "--dir", dir, "--yes"); rc != 0 {
			t.Fatalf("rc=%d", rc)
		}
		check(t, root, dir)
	})
	t.Run("--yes after a sync recorded the delete", func(t *testing.T) {
		root, dir := scriptsDir(t)
		syncSys(t, reg(), dir)
		if rc := runScriptsPruneT(t, reg(), false, "", "sys", "--dir", dir, "--yes"); rc != 0 {
			t.Fatalf("rc=%d", rc)
		}
		check(t, root, dir)
	})
	t.Run("a script re-added upstream is not pruned", func(t *testing.T) {
		_, dir := scriptsDir(t)
		syncSys(t, reg(), dir)
		f := &scriptRegistry{scripts: append(liveScripts(), regScript("p", "gone", "p_gone.tcl", "gone"))}
		if rc := runScriptsPruneT(t, f, false, "", "sys", "--dir", dir, "--yes"); rc != 0 {
			t.Fatalf("rc=%d", rc)
		}
		if !exists(filepath.Join(dir, "p", "p_gone.tcl")) {
			t.Error("pruned a script the registry has again")
		}
		if _, ok := readBaseManifest(dir, "wg").Entries["p/p_gone.tcl"]; !ok {
			t.Error("the re-added script did not get its live entry back")
		}
	})
}

func liveServerScripts() map[string]scriptInfo {
	return map[string]scriptInfo{
		"sys.tcl": {protocol: "_", stype: "system", filename: "sys.tcl", checksum: sum("sys")},
		"p/p.tcl": {protocol: "p", stype: "protocol", filename: "p.tcl", checksum: sum("p")},
	}
}

// push --add must not offer deleted-upstream copies, whether a sync has
// recorded the delete or not; a hand-made file still goes.
func TestPushAddHoldsDeletedUpstream(t *testing.T) {
	for _, synced := range []bool{false, true} {
		_, dir := scriptsDir(t)
		if synced {
			syncSys(t, &scriptRegistry{scripts: liveScripts()}, dir)
		}
		base := readBaseManifest(dir, "wg")
		server := liveServerScripts()
		localOnly, _ := findLocalOnlyScripts(dir, server)
		keep, held := holdDeletedUpstream(localOnly, deletedUpstreamKeys(base, server, true))
		var kept []string
		for _, lo := range keep {
			kept = append(kept, lo.relPath)
		}
		if !reflect.DeepEqual(kept, []string{"p/p_handmade.tcl"}) {
			t.Errorf("synced=%v: push --add would add %v, want only the hand-made file", synced, kept)
		}
		if !reflect.DeepEqual(held, []string{"p/p_edited.tcl", "p/p_gone.tcl"}) {
			t.Errorf("synced=%v: held = %v", synced, held)
		}
	}

	// A system the registry does not have: live entries prove nothing (a
	// whole-system delete is not inferred), deletedUpstream records still do.
	_, dir := scriptsDir(t)
	base := readBaseManifest(dir, "wg")
	if got := deletedUpstreamKeys(base, map[string]scriptInfo{}, false); len(got) != 0 {
		t.Errorf("inferred deletions with no system on the registry: %v", got)
	}
	base.markDeletedUpstream("p/p_gone.tcl")
	if got := deletedUpstreamKeys(base, map[string]scriptInfo{}, false); !got["p/p_gone.tcl"] || len(got) != 1 {
		t.Errorf("deletedUpstream record ignored: %v", got)
	}
}

func TestPushAddEndToEnd(t *testing.T) {
	run := func(t *testing.T, args ...string) []string {
		_, dir := scriptsDir(t)
		f := &scriptRegistry{scripts: liveScripts()}
		syncSys(t, f, dir)
		srv := httptest.NewServer(f.handler())
		defer srv.Close()
		oldBudget := dirtyRefreshBudget
		dirtyRefreshBudget = 0
		defer func() { dirtyRefreshBudget = oldBudget }()
		cfg := &Config{Registry: srv.URL, Workgroup: "wg", User: "tester", Host: "127.0.0.1:1"}
		if rc := runPush(cfg, append([]string{"sys", "--dir", dir, "--add"}, args...)); rc != 0 {
			t.Fatalf("push rc=%d", rc)
		}
		return f.saved
	}
	t.Run("--add skips deleted-upstream copies", func(t *testing.T) {
		saved := run(t)
		if len(saved) != 1 || !strings.HasPrefix(saved[0], "wg/sys/p/") {
			t.Errorf("pushed %v, want only the hand-made p script", saved)
		}
	})
	t.Run("--restore-deleted re-adds them", func(t *testing.T) {
		if saved := run(t, "--restore-deleted"); len(saved) != 3 {
			t.Errorf("pushed %v, want the hand-made file plus both deleted copies", saved)
		}
	})
}
