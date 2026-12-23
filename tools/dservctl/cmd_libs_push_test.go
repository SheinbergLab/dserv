package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// `libs push` with anything it does not understand must stop before it
// talks to the registry. It used to ignore such arguments and push.
func TestLibsPushRefusesUnknownArgs(t *testing.T) {
	var mu sync.Mutex
	requests, writes := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		if r.Method != http.MethodGet {
			writes++
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"libs":[],"success":true}`)
	}))
	defer srv.Close()

	// The default directory, ./lib, exists and holds a lib to push.
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "demo-1.0.tm"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)

	cfg := &Config{Registry: srv.URL, Workgroup: "wg", User: "tester"}
	cases := []struct {
		name                       string
		args                       []string
		rc, wantRequests, wantPush int
	}{
		{"--help", []string{"--help"}, 0, 0, 0},
		{"-h", []string{"-h"}, 0, 0, 0},
		{"unknown option", []string{"--dryrun"}, 2, 0, 0},
		{"unknown option after a good one", []string{"-m", "msg", "--force"}, 2, 0, 0},
		{"stray name", []string{"demo"}, 2, 0, 0},
		{"--dir without a value", []string{"--dir"}, 2, 0, 0},
		{"-m without a value", []string{"-m"}, 2, 0, 0},
		{"dry run", []string{"-n"}, 0, 1, 0},
		{"plain push still works", []string{"-m", "msg"}, 0, 2, 1},
		{"--dir still works", []string{"--dir", "lib"}, 0, 2, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mu.Lock()
			requests, writes = 0, 0
			mu.Unlock()
			rc := runLibsPush(cfg, c.args)
			mu.Lock()
			defer mu.Unlock()
			if rc != c.rc || requests != c.wantRequests || writes != c.wantPush {
				t.Fatalf("rc=%d requests=%d writes=%d, want %d/%d/%d",
					rc, requests, writes, c.rc, c.wantRequests, c.wantPush)
			}
		})
	}
}
