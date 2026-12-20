package main

import (
	"os"
	"path/filepath"
	"testing"
)

func touch(t *testing.T, parts ...string) {
	t.Helper()
	p := filepath.Join(parts...)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestSyncDirProblemOneSystem(t *testing.T) {
	root := t.TempDir()

	// a home directory: dotfiles and unrelated folders
	home := filepath.Join(root, "lab")
	touch(t, home, ".bashrc")
	touch(t, home, "notes", "todo.txt")
	if syncDirProblem(home, "planko") == "" {
		t.Error("home directory accepted for sync planko")
	}

	ok := map[string]string{
		"missing":       filepath.Join(root, "nowhere", "planko"),
		"empty":         filepath.Join(root, "empty"),
		"named":         filepath.Join(root, "named", "planko"),
		"system script": filepath.Join(root, "renamed"),
		"manifest":      filepath.Join(root, "withbase"),
	}
	os.MkdirAll(ok["empty"], 0755)
	touch(t, ok["named"], "README.md")
	touch(t, ok["system script"], "planko.tcl")
	touch(t, ok["manifest"], baseManifestFile)
	for what, dir := range ok {
		if why := syncDirProblem(dir, "planko"); why != "" {
			t.Errorf("%s: refused: %s", what, why)
		}
	}

	// another system's directory is not this one
	other := filepath.Join(root, "search")
	touch(t, other, "search.tcl")
	if syncDirProblem(other, "planko") == "" {
		t.Error("search's directory accepted for sync planko")
	}
}

func TestSyncDirProblemAll(t *testing.T) {
	root := t.TempDir()

	home := filepath.Join(root, "lab")
	touch(t, home, ".bashrc")
	touch(t, home, "Downloads", "x.pdf")
	if syncDirProblem(home, "") == "" {
		t.Error("home directory accepted for sync --all")
	}

	withLib := filepath.Join(root, "a")
	touch(t, withLib, "lib", "planko-3.0.tm")
	withSystem := filepath.Join(root, "b")
	touch(t, withSystem, "search", "search.tcl")
	withBase := filepath.Join(root, "c")
	touch(t, withBase, "planko", baseManifestFile)
	for _, dir := range []string{withLib, withSystem, withBase, filepath.Join(root, "new")} {
		if why := syncDirProblem(dir, ""); why != "" {
			t.Errorf("%s refused: %s", dir, why)
		}
	}
}

func TestRequireWorkgroupDiscovers(t *testing.T) {
	saved := discoverWorkgroup
	defer func() { discoverWorkgroup = saved }()

	asked := ""
	discoverWorkgroup = func(host string) string { asked = host; return "brown-sheinberg" }
	cfg := &Config{Host: "hb-6"}
	if !requireWorkgroup(cfg) || cfg.Workgroup != "brown-sheinberg" || asked != "hb-6" {
		t.Errorf("discovery: ok=%v workgroup=%q asked=%q", cfg.Workgroup != "", cfg.Workgroup, asked)
	}

	// a configured workgroup wins, and dserv is not asked
	asked = ""
	cfg = &Config{Host: "hb-6", Workgroup: "other"}
	if !requireWorkgroup(cfg) || cfg.Workgroup != "other" || asked != "" {
		t.Errorf("configured: workgroup=%q asked=%q", cfg.Workgroup, asked)
	}

	discoverWorkgroup = func(string) string { return "" }
	cfg = &Config{Host: "hb-6"}
	if requireWorkgroup(cfg) {
		t.Error("no workgroup anywhere, but required passed")
	}
}
