package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// `sync` writes into --dir, which defaults to the current directory. Run
// from a home directory on a rig (`dservctl sync planko` in /home/lab) it
// would scatter a system's scripts across that directory. So sync first
// checks that the directory is plausibly what it is about to fill, and
// says where to go instead.

// syncDirProblem returns "" when dir may be synced into: it does not exist
// yet or is empty, or it is recognisably the target. For one system that
// means it is named after the system, holds <system>.tcl, or carries a
// sync base manifest. For --all (system == "") it means a tree of systems:
// a lib/ directory or any <name>/<name>.tcl or <name>/.sync_base.json.
func syncDirProblem(dir, system string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		return fmt.Sprintf("cannot read %s: %v", abs, err)
	}
	if len(entries) == 0 {
		return ""
	}

	exists := func(p ...string) bool {
		_, err := os.Stat(filepath.Join(append([]string{abs}, p...)...))
		return err == nil
	}

	if system != "" {
		if filepath.Base(abs) == system || exists(system+".tcl") ||
			exists(baseManifestFile) {
			return ""
		}
		return fmt.Sprintf("%s does not look like the %s system directory"+
			" (not named %s, no %s.tcl, no %s)",
			abs, system, system, system, baseManifestFile)
	}

	if exists("lib") {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() && (isProtocolDir(abs, e.Name()) ||
			exists(e.Name(), baseManifestFile)) {
			return ""
		}
	}
	return fmt.Sprintf("%s does not look like a systems tree"+
		" (no lib/, no <system>/<system>.tcl)", abs)
}

// refuseSyncDir prints why dir is refused and what to do instead.
func refuseSyncDir(dir, system string) bool {
	why := syncDirProblem(dir, system)
	if why == "" {
		return false
	}
	target := "<systems>/" + system
	what := system
	if system == "" {
		target = "<systems>"
		what = "--all"
	}
	PrintError("sync refused: %s.\n"+
		"  Point --dir at %s, or cd there first.\n"+
		"  On a rig, let dserv pull into its own tree instead:\n"+
		"    dservctl -c 'send scripts {scripts::pull %s}'",
		why, target, pullHint(what))
	return true
}

func pullHint(system string) string {
	if system == "--all" {
		return "<system>"
	}
	return system
}
