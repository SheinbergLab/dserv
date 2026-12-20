package main

import (
	"archive/zip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The script sync under a download cut short (curl 56 on the MeLE,
// 2026-12-20): run() logs curl's error, and --scripts-only runs the step
// bare under errexit, so a failed transfer ended the run silently before the
// tree was handed back to its user. Now it retries, tests the zip whole, and
// says what happened.
func TestSyncScriptsDownloadCutShort(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("unzip"); err != nil {
		t.Skip("unzip not available")
	}
	script := renderPlainScript(t, "test-wg")
	extract := func(fn string) string {
		out, err := exec.Command("sed", "-n", "/^"+fn+"() {/,/^}/p", script).Output()
		if err != nil || len(out) == 0 {
			t.Fatalf("could not extract %s", fn)
		}
		return string(out)
	}

	dir := t.TempDir()
	good := filepath.Join(dir, "good.zip")
	f, _ := os.Create(good)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("blinky/blinky.tcl")
	w.Write([]byte("# a system\n"))
	zw.Close()
	f.Close()

	// A curl that answers the probe with 200, then fails its first FAILS
	// downloads with a truncated body and exit 56, then serves the zip.
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "curl"), []byte(`#!/bin/sh
case " $* " in *" -w "*) printf 200; exit 0 ;; esac
out=""; while [ $# -gt 0 ]; do [ "$1" = -o ] && out=$2; shift; done
n=$(cat "$COUNT" 2>/dev/null || echo 0); n=$((n + 1)); echo $n > "$COUNT"
if [ $n -le $FAILS ]; then printf 'PK\003\004trunc' > "$out"; echo "curl: (56) unexpected eof" >&2; exit 56; fi
cp "$GOOD" "$out"
`), 0o755)

	var log string
	runSync := func(fails string) string {
		tree := filepath.Join(t.TempDir(), "systems")
		log = filepath.Join(t.TempDir(), "log")
		prog := `set -euo pipefail
info() { echo "info: $*"; }; ok() { echo "ok: $*"; }; warn() { echo "warn: $*"; }
fail() { echo "fail: $*"; exit 1; }
run() { "$@" >> "$LOG_FILE" 2>&1; }
sleep() { :; }
chown() { echo "chown $*"; }
has_component() { return 0; }
user_home_dir() { echo "` + dir + `"; }
redeclare_setting() { :; }
DRY_RUN=false; SYNC_SCRIPTS=true; PROFILE_SCRIPTS=false; WORKGROUP=test-wg
REGISTRY_URL=https://dserv.net; PROFILE=incage; ESS_USER_ARG=$(id -un)
SYSTEMS_PATH_EXPLICIT=true; SYSTEMS_PATH="` + tree + `"
LOG_FILE="` + log + `"
` + extract("resolve_ess_user") + extract("step_sync_scripts") + `
step_sync_scripts
echo "step returned"
`
		cmd := exec.Command(bash, "-c", prog)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"),
			"COUNT="+filepath.Join(t.TempDir(), "count"), "FAILS="+fails, "GOOD="+good)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("FAILS=%s: the step took the run down: %v\n%s", fails, err, out)
		}
		return string(out)
	}

	// Every try cut short: said on the console, the tree left alone.
	out := runSync("9")
	if !strings.Contains(out, "Could not download") || strings.Contains(out, "Synced") ||
		!strings.Contains(out, "step returned") {
		t.Errorf("a download that never completes should be reported and skipped:\n%s", out)
	}
	// One cut short, then whole: retried, unpacked, handed back.
	out = runSync("1")
	logged, _ := os.ReadFile(log)
	if !strings.Contains(out, "retrying") || !strings.Contains(string(logged), "chown -R") || !strings.Contains(out, "ok: Synced") {
		t.Errorf("a retried download should sync and chown:\n%s\nlog:\n%s", out, logged)
	}
}
