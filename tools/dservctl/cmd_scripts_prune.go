package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Scripts the registry has deleted while a synced copy is still on disk.
//
// Sync only ever writes; it never deletes a local script. Before this, it
// also quietly dropped the base entry of a script the registry no longer
// had, so the copy became an untracked file indistinguishable from one
// made by hand: no warning, nothing to prune it with, and `push --add`
// would offer to send it straight back. The libs side solved the same
// problem with planLibsPrune / `libs prune`; this is that rule for a
// system directory, whose keys are "<file>" or "<proto>/<file>".
//
// Sync (here and in ess_sync's sync_system) now moves such an entry into
// the manifest's deletedUpstream section instead of dropping it, so the
// record outlives the sync that noticed the deletion.

// safeRelKey rejects manifest keys that could name a file outside the
// directory. The keys are written by sync, but the manifest is a plain
// file on disk and prune moves what it names.
func safeRelKey(key string) bool {
	if key == "" || filepath.IsAbs(key) {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(key), "/") {
		if part == ".." || part == "" {
			return false
		}
	}
	return true
}

// planScriptsGone classifies every base record (live entry or deleted-
// upstream) for a script the registry no longer lists:
//
//	prune          file present, checksum equals the record (unchanged since sync)
//	keep_modified  file present, edited since sync (kept)
//	vanished       file gone locally too; the record can be dropped
//
// A file with no record was never synced and is not considered. Same rule
// as planLibsPrune and ess_sync's _scripts_registry_gone.
func planScriptsGone(dir string, m *BaseManifest, registry map[string]bool) (cands []pruneCandidate, vanished []string, err error) {
	keys := map[string]bool{}
	for k := range m.Entries {
		keys[k] = true
	}
	for k := range m.DeletedUpstream {
		keys[k] = true
	}
	for key := range keys {
		if registry[key] || !safeRelKey(key) {
			continue
		}
		recorded, _ := m.goneChecksum(key)
		data, rerr := os.ReadFile(filepath.Join(dir, filepath.FromSlash(key)))
		if os.IsNotExist(rerr) {
			vanished = append(vanished, key)
			continue
		}
		if rerr != nil {
			return nil, nil, rerr
		}
		if hashBytes(data) == recorded {
			cands = append(cands, pruneCandidate{key, "prune"})
		} else {
			cands = append(cands, pruneCandidate{key, "keep_modified"})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].filename < cands[j].filename })
	sort.Strings(vanished)
	return cands, vanished, nil
}

// recordScriptsGone applies a planScriptsGone result to the manifest:
// records whose file is still here move to deletedUpstream, records whose
// file is gone are dropped. Reports whether the manifest changed.
func recordScriptsGone(m *BaseManifest, cands []pruneCandidate, vanished []string) bool {
	dirty := false
	for _, c := range cands {
		if m.markDeletedUpstream(c.filename) {
			dirty = true
		}
	}
	for _, k := range vanished {
		m.unset(k)
		dirty = true
	}
	return dirty
}

// splitGone separates prunable from edited candidates.
func splitGone(cands []pruneCandidate) (prune, edited []string) {
	for _, c := range cands {
		if c.action == "prune" {
			prune = append(prune, c.filename)
		} else {
			edited = append(edited, c.filename)
		}
	}
	return prune, edited
}

// reportScriptsGone prints the sync-time warning, worded like the libs one.
func reportScriptsGone(system, dir string, cands []pruneCandidate) int {
	prune, edited := splitGone(cands)
	if len(prune) > 0 {
		fmt.Printf("  %d script(s) deleted from the registry are still in %s: %s\n    remove with: dservctl scripts prune %s --dir %s\n",
			len(prune), dir, strings.Join(prune, ", "), system, dir)
	}
	if len(edited) > 0 {
		fmt.Printf("  %d script(s) deleted from the registry but edited locally (kept): %s\n",
			len(edited), strings.Join(edited, ", "))
	}
	return len(prune)
}

// deletedUpstreamKeys is every relkey the base says the registry deleted:
// the deletedUpstream records, plus (when serverScripts is authoritative)
// live entries the registry no longer lists, for a tree no sync has
// visited since the deletion.
func deletedUpstreamKeys(m *BaseManifest, serverScripts map[string]scriptInfo, serverAuthoritative bool) map[string]bool {
	out := map[string]bool{}
	for k := range m.DeletedUpstream {
		if _, back := serverScripts[k]; !back {
			out[k] = true
		}
	}
	if serverAuthoritative && len(serverScripts) > 0 {
		for k := range m.Entries {
			if _, ok := serverScripts[k]; !ok {
				out[k] = true
			}
		}
	}
	return out
}

// runScriptsPrune removes local scripts that were synced from the registry
// and have since been deleted there.
//
//	dservctl scripts prune <system> [--dir DIR] [--known LIST] [--dry-run] [--yes]
//
// DIR is the system's directory, as for `dservctl sync <system> --dir`
// (default "."). Only files unchanged since the sync are touched; they are
// MOVED to <parent of DIR>/.scripts_pruned/<timestamp>/<system>/, not
// deleted. Edited copies are left alone.
//
// The registry's retired list (cmd_retired.go) adds copies of versions it
// had, recorded or not, and everything a retired pattern matches.
//
// Any other file with no sync record is only reported, unless --known names it:
// LIST is a file of "sha256  relpath" lines, or the name of a list built
// into dservctl (known/*.sha256). A record-less file is then moved when
// its content matches a listed copy, and reported and kept when it
// matches none.
func runScriptsPrune(cfg *Config, args []string) int {
	usage := "usage: dservctl scripts prune <system> [--dir DIR] [--known LIST] [--dry-run] [--yes]"
	system, dir := "", "."
	dryRun, yes := false, false
	var known knownList
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--known", "-k":
			if i+1 >= len(args) {
				PrintError("--known needs a list (a file, or one of: %s)", strings.Join(builtinKnownNames(), ", "))
				return 2
			}
			k, err := loadKnown(args[i+1])
			if err != nil {
				PrintError("--known %v", err)
				return 2
			}
			if known == nil {
				known = knownList{}
			}
			for rel, sums := range k {
				if known[rel] == nil {
					known[rel] = map[string]bool{}
				}
				for h := range sums {
					known[rel][h] = true
				}
			}
			i++
		case "--dir", "-d":
			if i+1 >= len(args) {
				PrintError("--dir needs a directory")
				return 2
			}
			dir = args[i+1]
			i++
		case "--dry-run", "-n":
			dryRun = true
		case "--yes", "-y":
			yes = true
		default:
			if strings.HasPrefix(args[i], "-") || system != "" {
				PrintError("unknown argument %q (%s)", args[i], usage)
				return 2
			}
			system = args[i]
		}
	}
	if system == "" {
		PrintError("%s", usage)
		return 2
	}
	if !requireWorkgroup(cfg) {
		return 2
	}
	if refuseForeignTree("scripts prune", dir,
		filterForeign(foreignWorkgroup(dir, cfg.Workgroup)), cfg.Workgroup) {
		return 1
	}

	client := NewRegistryClient(cfg)
	manifest, err := client.GetManifest(cfg.Workgroup, system, "")
	if err != nil {
		PrintError("fetching manifest for %s: %v", system, err)
		return 1
	}
	// Same reasoning as libs prune's empty-list refusal: a missing system
	// or an empty script list is far more likely a wrong name, workgroup
	// or response than a registry that deleted everything, and pruning
	// against it would remove every synced script.
	if manifest == nil {
		PrintError("system %q not found in workgroup %q; refusing to prune against it", system, cfg.Workgroup)
		return 1
	}
	scripts := extractList(manifest, "scripts")
	if len(scripts) == 0 {
		PrintError("the registry lists no scripts for %s; refusing to prune against an empty list", system)
		return 1
	}
	registry := map[string]bool{}
	for _, s := range scripts {
		registry[localRelPath(strVal(s, "protocol"), fileOrType(s))] = true
	}

	m := readBaseManifest(dir, cfg.Workgroup)
	if len(m.Entries) == 0 && len(m.DeletedUpstream) == 0 {
		fmt.Printf("No sync record (%s) in %s; only files a --known list vouches for can be pruned.\n", baseManifestFile, dir)
	}
	// A script the registry has again is no longer deleted upstream.
	mDirty := false
	for k := range m.DeletedUpstream {
		if registry[k] && m.restoreUpstream(k) {
			mDirty = true
		}
	}
	cands, vanished, err := planScriptsGone(dir, m, registry)
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	// Record-less files: pruned only when the registry's retired list or a
	// known list vouches for them, otherwise reported.
	cands, untracked := applyRetired(system, dir, parseRetired(manifest), registry,
		cands, untrackedNotInRegistry(dir, m, registry))
	prune, keep := splitGone(cands)
	knownCands, err := planKnown(dir, untracked, known)
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	knownPrune, knownKeep := splitGone(knownCands)
	prune = append(prune, knownPrune...)
	sort.Strings(prune)
	listed := map[string]bool{}
	for _, c := range knownCands {
		listed[c.filename] = true
	}
	var unknown []string
	for _, f := range untracked {
		if !listed[f] {
			unknown = append(unknown, f)
		}
	}

	if len(keep) > 0 {
		fmt.Printf("Kept, deleted from the registry but edited locally (%d):\n", len(keep))
		for _, f := range keep {
			fmt.Printf("  ! %s\n", f)
		}
	}
	if len(knownKeep) > 0 {
		fmt.Printf("Kept, no sync record and matches no copy in the --known list (%d):\n", len(knownKeep))
		for _, f := range knownKeep {
			fmt.Printf("  ! %s\n", f)
		}
	}
	if len(unknown) > 0 {
		fmt.Printf("Left alone, no sync record and not in the registry (%d):\n", len(unknown))
		for _, f := range unknown {
			fmt.Printf("  ? %s\n", f)
		}
		if known == nil {
			fmt.Printf("  (copies of deleted scripts can be pruned by content with --known LIST; built-in: %s)\n",
				strings.Join(builtinKnownNames(), ", "))
		}
	}
	if len(prune) == 0 {
		fmt.Println("Nothing to prune.")
		if recordScriptsGone(m, cands, vanished) {
			mDirty = true
		}
		if !dryRun && mDirty {
			if err := writeBaseManifest(dir, m); err != nil {
				PrintError("updating %s: %v", baseManifestPath(dir), err)
				return 1
			}
		}
		return 0
	}

	absDir, _ := filepath.Abs(dir)
	dest := filepath.Join(filepath.Dir(absDir), ".scripts_pruned",
		time.Now().Format("20060102-150405"), system)
	verb := "Pruning"
	if dryRun {
		verb = "Would prune"
	}
	fmt.Printf("%s %d script(s) the registry no longer has (moved to %s):\n", verb, len(prune), dest)
	for _, f := range prune {
		fmt.Printf("  - %s\n", f)
	}
	if dryRun {
		return 0
	}
	if !yes {
		if !isTerminal() {
			PrintError("refusing to prune without confirmation; pass --yes (or --dry-run to preview)")
			return 1
		}
		fmt.Printf("Move these %d file(s) out of %s? [y/N] ", len(prune), dir)
		line, _ := bufio.NewReader(confirmIn).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			fmt.Println("Nothing pruned.")
			return 1
		}
	}

	// Edited copies stay, recorded as deleted upstream so push --add keeps
	// leaving them alone; vanished records go.
	if recordScriptsGone(m, cands, vanished) {
		mDirty = true
	}

	moved, errors := 0, 0
	for _, f := range prune {
		src := filepath.Join(dir, filepath.FromSlash(f))
		dst := filepath.Join(dest, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			PrintError("creating %s: %v", filepath.Dir(dst), err)
			errors++
			continue
		}
		if err := os.Rename(src, dst); err != nil {
			PrintError("%s: %v", f, err)
			errors++
			continue
		}
		if _, recorded := m.goneChecksum(f); recorded {
			m.unset(f)
			mDirty = true
		}
		moved++
		// A protocol directory the prune emptied goes too (Remove refuses
		// a non-empty one, and never reaches the system dir itself).
		if sub := filepath.Dir(src); filepath.Clean(sub) != filepath.Clean(dir) {
			os.Remove(sub)
		}
	}
	// Never create a manifest where there was none (a known-only prune).
	if mDirty {
		if err := writeBaseManifest(dir, m); err != nil {
			PrintError("updating %s: %v", baseManifestPath(dir), err)
			errors++
		}
	}

	fmt.Printf("Pruned %d", moved)
	if errors > 0 {
		fmt.Printf(", %d error(s)", errors)
	}
	fmt.Println()
	if errors > 0 {
		return 1
	}
	return 0
}

// holdDeletedUpstream removes from a push --add candidate list every file
// the base records as deleted from the registry since this tree synced it,
// so a rig cannot quietly send a deleted script back. --restore-deleted
// is the deliberate way to re-add one.
func holdDeletedUpstream(localOnly []localOnlyScript, gone map[string]bool) (keep []localOnlyScript, held []string) {
	for _, lo := range localOnly {
		if gone[lo.relPath] {
			held = append(held, lo.relPath)
			continue
		}
		keep = append(keep, lo)
	}
	sort.Strings(held)
	return keep, held
}

func reportHeldDeleted(system, dir string, held []string) {
	if len(held) == 0 {
		return
	}
	fmt.Printf("%d script(s) deleted from the registry since this tree synced them, not re-added: %s\n"+
		"  remove the local copies with: dservctl scripts prune %s --dir %s\n"+
		"  or re-add them on purpose with: dservctl push %s --dir %s --add --restore-deleted\n",
		len(held), strings.Join(held, ", "), system, dir, system, dir)
}
