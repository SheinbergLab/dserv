package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// scriptInfo holds registry coordinates and checksum for a script.
type scriptInfo struct {
	protocol string
	stype    string
	filename string
	checksum string
}

// runPush pushes locally modified scripts to the registry.
// Fetches the server manifest to determine what's changed, then
// uploads only modified files. No local manifest file needed.
//
// With --add, also uploads local-only scripts (new protocols) that
// don't yet exist in the registry. If the system itself doesn't
// exist, --add will scaffold it first.
//
// Usage:
//
//	dservctl push <system> [--dir DIR] [--version V] [--comment MSG] [--dry-run] [--add [--restore-deleted]]
//
// --add skips files the base manifest records as deleted from the registry
// since this tree synced them (see planScriptsGone); --restore-deleted
// includes them, for re-adding a deleted script on purpose.
func runPush(cfg *Config, args []string) int {
	if len(args) > 0 && (args[0] == "--all" || args[0] == "-a") {
		PrintError("push operates on a single system (e.g., dservctl push prf --dir ./prf)")
		return 2
	}
	if rc, ok := checkArgs(args, argSpec{
		usage: "push <system> [--dir DIR] [--version V] [--comment MSG] [--dry-run] [--add [--restore-deleted]]",
		min:   1, max: 1,
		values: []string{"--dir", "-d", "--version", "--comment", "-m"},
		flags:  []string{"--dry-run", "-n", "--add", "--restore-deleted"},
	}); !ok {
		return rc
	}

	if !requireWorkgroup(cfg) {
		return 2
	}
	if !requireUser(cfg) {
		return 2
	}

	system := strings.TrimRight(args[0], "/")
	dir := "."
	version := ""
	comment := ""
	dryRun := false
	addNew := false
	restoreDeleted := false

	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--dir", "-d":
			if i+1 < len(args) {
				dir = args[i+1]
				i++
			}
		case "--version":
			if i+1 < len(args) {
				version = args[i+1]
				i++
			}
		case "--comment", "-m":
			if i+1 < len(args) {
				comment = args[i+1]
				i++
			}
		case "--dry-run", "-n":
			dryRun = true
		case "--add":
			addNew = true
		case "--restore-deleted":
			restoreDeleted = true
		}
	}

	// Before the first request: this directory must not belong to another
	// workgroup. Without the check, a foreign base manifest degrades to a
	// cold start and every PUT below goes out with an empty
	// expectedChecksum -- a blind overwrite of someone else's registry.
	if refuseForeignTree("push", dir,
		filterForeign(foreignWorkgroup(dir, cfg.Workgroup)), cfg.Workgroup) {
		return 1
	}

	// Step 1: Fetch server manifest
	client := NewRegistryClient(cfg)
	manifest, err := client.GetManifest(cfg.Workgroup, system, version)
	if err != nil {
		// A "system not found" error is the normal first-push case;
		// when --add is set, treat it as "manifest == nil" and let
		// the scaffolding path below create the system. Other errors
		// (network, auth, etc.) still abort.
		if addNew && strings.Contains(strings.ToLower(err.Error()), "not found") {
			manifest = nil
		} else {
			PrintError("fetching manifest: %v", err)
			return 1
		}
	}

	systemExists := manifest != nil

	if !systemExists && !addNew {
		PrintError("system %q not found in registry (use --add to create it)", system)
		return 1
	}

	// Step 2: Build server checksum map from existing scripts
	serverScripts := make(map[string]scriptInfo) // localRelPath -> info
	if systemExists {
		scripts := extractList(manifest, "scripts")
		for _, s := range scripts {
			protocol := strVal(s, "protocol")
			stype := strVal(s, "type")
			filename := strVal(s, "filename")
			if filename == "" {
				filename = stype
			}
			relPath := localRelPath(protocol, filename)
			serverScripts[relPath] = scriptInfo{
				protocol: protocol,
				stype:    stype,
				filename: filename,
				checksum: strVal(s, "checksum"),
			}
		}
	}

	// Load the base manifest (merge ancestor) for this dir.
	base := readBaseManifest(dir, cfg.Workgroup)
	baseDirty := false
	// Scripts the registry deleted since this tree synced them. Live base
	// entries the registry no longer lists count only when the system
	// exists (a whole-system delete is not inferred from an absent
	// manifest) and only against main (the base is not per-version, so a
	// main-only script would look deleted from any other version).
	goneUpstream := map[string]bool{}
	if !restoreDeleted {
		goneUpstream = deletedUpstreamKeys(base, serverScripts,
			systemExists && versionOrMain(version) == "main")
	}

	// Names the registry will not take (cmd_retired.go). With no manifest to
	// carry the list (the system is gone) it is fetched; a server without
	// the endpoint has no list.
	var retired []retiredEntry
	var toRestore []string
	if manifest != nil {
		retired = parseRetired(manifest)
	} else if result, err := client.ListRetired(cfg.Workgroup, system); err == nil {
		retired = parseRetired(result)
	}

	// Step 3: Compare local files against server checksums
	type pendingPush struct {
		info    scriptInfo
		relPath string
		content []byte
		isNew   bool
	}
	var changed []pendingPush
	var newScripts []pendingPush
	var missing []string
	unchanged := 0

	// Check existing server scripts for modifications
	for relPath, info := range serverScripts {
		localPath := filepath.Join(dir, relPath)
		data, err := os.ReadFile(localPath)
		if err != nil {
			missing = append(missing, relPath)
			continue
		}

		localHash := fmt.Sprintf("%x", sha256.Sum256(data))
		if localHash == info.checksum {
			unchanged++
			// Local matches the registry — record/refresh the base.
			if base.get(relPath) != info.checksum {
				base.set(relPath, info.checksum, version, syncedByOrDefault(cfg.User))
				baseDirty = true
			}
			continue
		}

		changed = append(changed, pendingPush{
			info:    info,
			relPath: relPath,
			content: data,
		})
	}

	// Step 4: If --add, scan for local-only files (new protocols/scripts)
	if addNew {
		localOnly, skippedDirs, misnamed := findLocalOnlyScripts(system, dir, serverScripts)
		localOnly, held := holdDeletedUpstream(localOnly, goneUpstream)
		localOnly, restore, deleted, blocked := holdRetired(system, localOnly, retired, restoreDeleted)
		toRestore = restore
		reportHeldDeleted(system, dir, append(held, deleted...))
		reportRetiredBlocked(blocked)
		for _, lo := range localOnly {
			newScripts = append(newScripts, pendingPush{
				info:    lo.info,
				relPath: lo.relPath,
				content: lo.content,
				isNew:   true,
			})
		}
		reportSkippedDirs(skippedDirs)
		reportMisnamed(system, misnamed)
	}

	if len(changed) == 0 && len(newScripts) == 0 {
		fmt.Printf("All %d scripts unchanged.\n", unchanged)
		if len(missing) > 0 && cfg.Verbose {
			fmt.Printf("(%d files not found locally)\n", len(missing))
		}
		// Persist any base entries seeded from unchanged files.
		if baseDirty {
			if err := writeBaseManifest(dir, base); err != nil {
				PrintError("writing base manifest: %v", err)
			}
			// Seeding the base can move files out of "dirty" without
			// anything having been pushed, so the badge is stale here too.
			refreshDirtyBadge(cfg)
		}
		// Still report local-only if --add wasn't used
		if !addNew {
			localOnly, skippedDirs, misnamed := findLocalOnlyScripts(system, dir, serverScripts)
			localOnly, held := holdDeletedUpstream(localOnly, goneUpstream)
			localOnly, _, deleted, blocked := holdRetired(system, localOnly, retired, false)
			reportHeldDeleted(system, dir, append(held, deleted...))
			reportRetiredBlocked(blocked)
			if len(localOnly) > 0 {
				fmt.Printf("%d local-only script(s) not pushed (use --add to include)\n", len(localOnly))
			}
			reportSkippedDirs(skippedDirs)
			reportMisnamed(system, misnamed)
		}
		return 0
	}

	// --- Dry-run output ---
	if cfg.JSON && dryRun {
		var changedItems []map[string]string
		for _, c := range changed {
			changedItems = append(changedItems, map[string]string{
				"protocol":  c.info.protocol,
				"type":      c.info.stype,
				"localPath": c.relPath,
			})
		}
		var newItems []map[string]string
		for _, n := range newScripts {
			newItems = append(newItems, map[string]string{
				"protocol":  n.info.protocol,
				"type":      n.info.stype,
				"localPath": n.relPath,
			})
		}
		printJSON(map[string]interface{}{
			"systemExists": systemExists,
			"changed":      changedItems,
			"new":          newItems,
			"unchanged":    unchanged,
			"missing":      missing,
		})
		return 0
	}

	if dryRun {
		if !systemExists {
			fmt.Printf("Would create system %q in workgroup %q\n", system, cfg.Workgroup)
		}
		if len(changed) > 0 {
			fmt.Printf("Would push %d changed script(s):\n", len(changed))
			for _, c := range changed {
				fmt.Printf("  ↑ %s/%s ← %s\n", c.info.protocol, c.info.stype, c.relPath)
			}
		}
		if len(newScripts) > 0 {
			fmt.Printf("Would add %d new script(s):\n", len(newScripts))
			for _, n := range newScripts {
				note := ""
				if isNamedSystemScript(n.info) && manifest != nil && !takesSystemScripts(manifest) {
					note = "  (will be refused: the registry's dserv-agent is too old for it)"
				}
				fmt.Printf("  + %s/%s ← %s%s\n", n.info.protocol, n.info.stype, n.relPath, note)
			}
		}
		if len(missing) > 0 {
			fmt.Printf("Not found locally (%d):\n", len(missing))
			for _, m := range missing {
				fmt.Printf("  ? %s\n", m)
			}
		}
		fmt.Printf("Unchanged: %d\n", unchanged)
		return 0
	}

	// --restore-deleted: the registry takes these names again
	for _, p := range toRestore {
		if err := client.restoreRetired(cfg.Workgroup, p); err != nil {
			PrintError("restoring %s: %v", p, err)
			return 1
		}
	}

	// Step 5: Scaffold system if it doesn't exist
	if !systemExists {
		// Find the first REAL protocol to scaffold under. findLocalOnlyScripts
		// lists system-level files (protocol "_") first (dir scan is
		// name-sorted), so newScripts[0] is usually a "_" entry -- using it
		// would register a phantom "_" protocol. Skip the sentinels.
		firstProto := "_"
		for _, n := range newScripts {
			if p := n.info.protocol; p != "_" && p != "" && p != "_system" {
				firstProto = p
				break
			}
		}
		fmt.Printf("Creating system %q in workgroup %q...\n", system, cfg.Workgroup)
		_, err := client.ScaffoldSystem(cfg.Workgroup, system, firstProto, cfg.User)
		if err != nil {
			PrintError("creating system: %v", err)
			return 1
		}
	}

	// Step 6: Push changed files
	pushed := 0
	added := 0
	errors := 0

	for _, c := range changed {
		// Optimistic lock against the BASE (the ancestor we last synced/
		// pushed), not the just-fetched server checksum. If someone else
		// pushed since our base, server-current != base and the registry
		// rejects this as a conflict. Falls back to the fetched checksum
		// when we have no base yet (preserves prior behavior).
		expected := base.get(c.relPath)
		if expected == "" {
			expected = c.info.checksum
		}
		req := map[string]interface{}{
			"content":          string(c.content),
			"expectedChecksum": expected,
			"updatedBy":        cfg.User,
			"comment":          comment,
		}

		result, err := client.SaveScript(cfg.Workgroup, system, c.info.protocol, c.info.stype, version, req)
		if err != nil {
			if strings.Contains(err.Error(), "conflict") {
				PrintError("%s/%s: conflict (modified on server since your base — run sync to reconcile)", c.info.protocol, c.info.stype)
			} else {
				PrintError("%s/%s: %v", c.info.protocol, c.info.stype, err)
			}
			errors++
			continue
		}

		// Advance the base to what the server now has.
		newcs := strVal(result, "checksum")
		if newcs == "" {
			newcs = hashBytes(c.content)
		}
		base.set(c.relPath, newcs, version, syncedByOrDefault(cfg.User))
		baseDirty = true

		pushed++
		if cfg.Verbose {
			cs := newcs
			if len(cs) > 8 {
				cs = cs[:8]
			}
			fmt.Printf("  ↑ %s/%s (%s)\n", c.info.protocol, c.info.stype, cs)
		}
	}

	// Step 7: Push new scripts
	if manifest == nil {
		// The system was created above; ask again for what the server takes.
		manifest, _ = client.GetManifest(cfg.Workgroup, system, version)
	}
	for _, n := range newScripts {
		if isNamedSystemScript(n.info) && !takesSystemScripts(manifest) {
			PrintError("%s: not pushed. This registry's dserv-agent is too old to keep a system-level build script "+
				"(it would replace %s.tcl); put it in a protocol folder, or update the registry", n.relPath, system)
			errors++
			continue
		}
		req := map[string]interface{}{
			"content":          string(n.content),
			"expectedChecksum": "", // new script, no prior checksum
			"updatedBy":        cfg.User,
			"comment":          comment,
		}

		result, err := client.SaveScript(cfg.Workgroup, system, n.info.protocol, n.info.stype, version, req)
		if err != nil {
			PrintError("%s/%s: %v", n.info.protocol, n.info.stype, err)
			errors++
			continue
		}

		newcs := strVal(result, "checksum")
		if newcs == "" {
			newcs = hashBytes(n.content)
		}
		base.set(n.relPath, newcs, version, syncedByOrDefault(cfg.User))
		baseDirty = true

		added++
		if cfg.Verbose {
			cs := newcs
			if len(cs) > 8 {
				cs = cs[:8]
			}
			fmt.Printf("  + %s/%s (%s)\n", n.info.protocol, n.info.stype, cs)
		}
	}

	// Persist base advances from this push.
	if baseDirty {
		if err := writeBaseManifest(dir, base); err != nil {
			PrintError("writing base manifest: %v", err)
		}
		// The base moved, so the GUI's unpushed-changes badge is now stale.
		refreshDirtyBadge(cfg)
	}

	fmt.Printf("Pushed %d, added %d", pushed, added)
	if unchanged > 0 {
		fmt.Printf(", unchanged %d", unchanged)
	}
	if errors > 0 {
		fmt.Printf(", %d error(s)", errors)
	}
	if len(missing) > 0 {
		fmt.Printf(", %d not local", len(missing))
	}
	fmt.Println()

	if errors > 0 {
		return 1
	}
	return 0
}

// localRelPath returns the relative path for a script.
// Same convention as localFilePath in cmd_sync.go but without the dir prefix.
func localRelPath(protocol, filename string) string {
	if protocol == "" || protocol == "_" || protocol == "_system" {
		return filename
	}
	return filepath.Join(protocol, filename)
}

// localOnlyScript represents a local file not present in the server manifest.
type localOnlyScript struct {
	info    scriptInfo
	relPath string
	content []byte
}

// findLocalOnlyScripts walks the local directory and returns scripts
// that are not present in the server manifest, plus the names of any
// subdirectories that were skipped for not being protocols, and the files
// skipped for their names.
//
// The registry stores a script by (protocol, type) and rebuilds its filename,
// so a file whose name does not come back the same is stored as some OTHER
// script: planko/notes.md was planko.tcl, bounce/bounce_loaders.txt was
// bounce_loaders.tcl. Same rule as _push_scan's "canonical" on a rig.
func findLocalOnlyScripts(system, dir string, serverScripts map[string]scriptInfo) (results []localOnlyScript, skippedDirs, misnamed []string) {

	entries, err := os.ReadDir(dir)
	if err != nil {
		return results, skippedDirs, misnamed
	}

	for _, entry := range entries {
		if entry.IsDir() {
			if isHiddenFile(entry.Name()) {
				continue
			}
			// Protocol subdirectory -- by ESS's definition of one.
			// A helper directory (scripts/, notes/) is local, and
			// pushing it invents a protocol named after the folder.
			proto := entry.Name()
			if !isProtocolDir(dir, proto) {
				skippedDirs = append(skippedDirs, proto)
				continue
			}
			subEntries, err := os.ReadDir(filepath.Join(dir, proto))
			if err != nil {
				continue
			}
			for _, sub := range subEntries {
				if sub.IsDir() || shouldIgnoreFile(sub.Name()) {
					continue
				}
				relPath := filepath.Join(proto, sub.Name())
				if _, exists := serverScripts[relPath]; exists {
					continue
				}
				stype := deriveScriptType(proto, sub.Name())
				if scriptFilename(system, proto, stype) != sub.Name() {
					misnamed = append(misnamed, relPath)
					continue
				}
				data, err := os.ReadFile(filepath.Join(dir, relPath))
				if err != nil {
					continue
				}
				results = append(results, localOnlyScript{
					info: scriptInfo{
						protocol: proto,
						stype:    stype,
						filename: sub.Name(),
					},
					relPath: relPath,
					content: data,
				})
			}
		} else {
			// System-level file
			name := entry.Name()
			if shouldIgnoreFile(name) {
				continue
			}
			relPath := name
			if _, exists := serverScripts[relPath]; exists {
				continue
			}
			stype := deriveSystemScriptType(system, name)
			if scriptFilename(system, "_", stype) != name {
				misnamed = append(misnamed, relPath)
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, relPath))
			if err != nil {
				continue
			}
			results = append(results, localOnlyScript{
				info: scriptInfo{
					protocol: "_",
					stype:    stype,
					filename: name,
				},
				relPath: relPath,
				content: data,
			})
		}
	}

	return results, skippedDirs, misnamed
}

// reportSkippedDirs says what was NOT considered, so a helper directory is
// visibly out of scope rather than mysteriously absent from the push.
func reportSkippedDirs(dirs []string) {
	if len(dirs) == 0 {
		return
	}
	noun := "directories"
	if len(dirs) == 1 {
		noun = "directory"
	}
	fmt.Printf("Skipped %d non-protocol %s (no <name>/<name>.tcl): %s\n",
		len(dirs), noun, strings.Join(dirs, ", "))
}

// reportMisnamed lists files left out because the registry would store them
// under another script's name.
func reportMisnamed(system string, files []string) {
	if len(files) == 0 {
		return
	}
	const show = 8
	list := files
	more := ""
	if len(list) > show {
		more = fmt.Sprintf(" and %d more", len(list)-show)
		list = list[:show]
	}
	fmt.Printf("Skipped %d file(s) not named as scripts (%s_<name>.tcl, or <protocol>_<name>.tcl in a protocol): %s%s\n",
		len(files), system, strings.Join(list, ", "), more)
}

// deriveScriptType determines the registry script type from a protocol
// script filename. Convention:
//
//	<proto>.tcl           → "protocol"
//	<proto>_loaders.tcl   → "loaders"
//	<proto>_stim.tcl      → "stim"
//	<proto>_variants.tcl  → "variants"
//	<proto>_extract.tcl   → "extract"
//	<proto>_<suffix>.tcl  → "<suffix>"
// Both derivations mirror ess_scripts-1.0.tm's _derive_proto_type, which is
// the reference implementation — the registry stores scripts by (protocol,
// type) and rebuilds the filename from convention, so a type derived
// differently here does not fail, it lands on the WRONG script.
func deriveScriptType(protocol, filename string) string {
	base := stripExtension(filename)
	if base == protocol {
		return "protocol"
	}
	// Before the prefix strip, matching the Tcl: a viewer is a viewer
	// whatever it is named, and the strip would only reproduce that by
	// luck of the file being called <proto>_viewer.js.
	if strings.HasSuffix(base, "_viewer") {
		return "viewer"
	}
	prefix := protocol + "_"
	if strings.HasPrefix(base, prefix) {
		return base[len(prefix):]
	}
	// Fallback: use the bare name
	return base
}

// deriveSystemScriptType determines the script type for a system-level
// file (no protocol). Convention:
//
//	<system>.tcl          → "system"
//	<system>_extract.tcl  → "extract"
//	<system>_analyze.tcl  → "analyze"
//	<system>_viewer.js    → "viewer"
//
//	<system>_<suffix>.tcl → "<suffix>" (a build script, say)
//
// "" means the name follows none of these. It must never fall back to
// "system": the registry derives the filename from the type, so that PUT
// overwrites the system script. planko_viewer.js once landed on planko.tcl
// that way, and so would have planko_hits.bank.tcl.
func deriveSystemScriptType(system, filename string) string {
	base := stripExtension(filename)
	if base == system {
		return "system"
	}
	if strings.HasSuffix(base, "_viewer") {
		return "viewer"
	}
	if strings.HasPrefix(base, system+"_") {
		return base[len(system)+1:]
	}
	return ""
}

// isNamedSystemScript reports a system-level script of a type that only a
// registry with systemScripts in its manifest can store. An older one files
// it under the system script's own name, and rigs that sync it lose theirs.
func isNamedSystemScript(info scriptInfo) bool {
	if info.protocol != "" && info.protocol != "_" && info.protocol != "_system" {
		return false
	}
	switch info.stype {
	case "system", "extract", "analyze", "viewer":
		return false
	}
	return true
}

// takesSystemScripts reports whether the registry that sent this manifest can
// store the scripts isNamedSystemScript describes.
func takesSystemScripts(manifest map[string]interface{}) bool {
	v, _ := manifest["systemScripts"].(bool)
	return v
}
