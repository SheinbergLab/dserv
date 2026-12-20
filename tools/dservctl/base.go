package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// refreshDirtyBadge asks a running dserv to re-scan for unpushed changes.
//
// The Sync Tasks badge in the web GUI reads scripts/dirty, which the
// `scripts` subprocess computes by comparing the tree against the SAME
// .sync_base.json this tool writes. The subprocess refreshes it after its
// own sync/push, and otherwise only on its self-re-arming 5-minute timer
// (ess_scripts-1.0.tm, _dirty_periodic). dservctl talks to the registry's
// HTTP API directly, so without this poke a push from the CLI leaves the
// badge claiming unpushed changes for up to five minutes after they were
// pushed — the numbers are right, the clock is just old, and the operator
// has no way to tell those apart.
//
// Best-effort and silent by design: there may be no dserv on this host, it
// may not run the scripts subprocess, or it may serve a different tree. A
// spurious rescan costs nothing and cannot be wrong — it recomputes from
// disk and publishes whatever is actually true.
//
// BOUNDED, because "best-effort" is only honest if the failure path is
// cheap, and the general transport's budget is not this call's budget:
// DialTimeout allows 5 s and ReadTimeout 30 s, and `send` is synchronous,
// so a dserv that is merely BUSY — or a tree scan crawling over NFS —
// would stall a push that has already succeeded. Nothing here needs the
// answer, so the wait is capped and a timeout is simply not waited for:
// the subprocess still finishes its scan and publishes, and in the worst
// case the badge catches up on its own 5-minute rescan, which is exactly
// the behaviour this poke is an optimization over.
//
// Measured for scale: the scan is 10-60 ms on a 5900-file tree, so this
// budget is for the pathological case, not the normal one.
var dirtyRefreshBudget = 2 * time.Second

func refreshDirtyBadge(cfg *Config) {
	done := make(chan error, 1) // buffered: the goroutine must never block
	go func() {
		_, err := Send(cfg.Host, "scripts", "scripts::dirty")
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil && cfg.Verbose {
			fmt.Printf("(could not refresh the sync badge: %v)\n", err)
		}
	case <-time.After(dirtyRefreshBudget):
		// The goroutine is left to finish on the transport's own timeouts.
		// A leaked goroutine in a process about to exit costs nothing, and
		// the alternative -- cancelling mid-write -- is what would risk
		// leaving dserv reading half a command.
		if cfg.Verbose {
			fmt.Printf("(sync badge refresh timed out; it will catch up on\n" +
				" the scripts subprocess's own rescan)\n")
		}
	}
}

// Base-manifest (.sync_base.json) support — the client-side half of the
// merge-ancestor tracking implemented in Tcl's ess_sync (_base_* procs).
//
// The "base" is the registry checksum the last time we pulled a file (or
// the checksum we last pushed). Comparing base vs local vs registry lets
// sync/push tell a stale local copy (safe to overwrite) from genuine
// unpushed edits (preserve) from a true conflict (both changed).
//
// One manifest lives in each directory it describes, keyed by path
// relative to that directory (e.g. "<proto>/<file>" or "<file>") — the
// same scheme dservctl already uses for relpaths and the same on-disk
// format ess_sync reads/writes, so on a combined dev==target rig the two
// tools share a single base per system.
//
// dserv runs as root and chowns its writes back to the tree owner so this
// file stays user-owned; dservctl runs as the user and creates it
// user-owned 0644. Root can always overwrite user-owned files, so no
// chown is needed here — but if a manifest were ever left root-owned,
// writeBaseManifest's rename would fail and the caller surfaces it.

const baseManifestSchema = 1
const baseManifestFile = ".sync_base.json"

// BaseEntry is one tracked file's merge-ancestor record.
type BaseEntry struct {
	Checksum string `json:"checksum"`
	Version  string `json:"version"`
	SyncedAt int64  `json:"syncedAt"`
	SyncedBy string `json:"syncedBy"`
}

// BaseManifest is the per-directory .sync_base.json shared with ess_sync.
//
// DeletedUpstream (system directories only) holds the entries of scripts
// the registry has deleted while a synced copy is still on disk. The entry
// is moved there, not dropped, because it is the only record that the
// file is an unchanged synced copy: `scripts prune` removes a file only
// when its checksum still equals the recorded one, and `push --add` will
// not re-add it. Omitted when empty, so manifests without deletions are
// byte-for-byte what they were before the section existed. ess_sync's
// _base_manifest_to_json writes the same section.
type BaseManifest struct {
	SchemaVersion   int                  `json:"schemaVersion"`
	Workgroup       string               `json:"workgroup"`
	DefaultVersion  string               `json:"defaultVersion"`
	Entries         map[string]BaseEntry `json:"entries"`
	DeletedUpstream map[string]BaseEntry `json:"deletedUpstream,omitempty"`
}

func baseManifestPath(dir string) string {
	return filepath.Join(dir, baseManifestFile)
}

// readBaseManifest loads the manifest in dir. A missing file, parse error,
// or workgroup mismatch yields an empty (cold-start) manifest — matching
// the Tcl reader so both tools degrade identically rather than trusting
// stale or foreign-workgroup data.
func readBaseManifest(dir, workgroup string) *BaseManifest {
	empty := &BaseManifest{
		SchemaVersion:  baseManifestSchema,
		Workgroup:      workgroup,
		DefaultVersion: "main",
		Entries:        map[string]BaseEntry{},
	}

	data, err := os.ReadFile(baseManifestPath(dir))
	if err != nil {
		return empty
	}
	var m BaseManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return empty
	}
	if m.Workgroup != "" && m.Workgroup != workgroup {
		return empty
	}
	if m.Entries == nil {
		m.Entries = map[string]BaseEntry{}
	}
	if m.SchemaVersion == 0 {
		m.SchemaVersion = baseManifestSchema
	}
	if m.DefaultVersion == "" {
		m.DefaultVersion = "main"
	}
	return &m
}

// ---- The (workgroup, tree) pair ----
//
// A tree belongs to the workgroup whose sync wrote it, and every
// .sync_base.json says so. readBaseManifest above degrades a mismatch to a
// cold start, which is right for one stale file and wrong for a whole
// foreign tree: with no base, push sends an EMPTY expectedChecksum, and
// every PUT becomes a blind overwrite of someone else's registry with no
// conflict detection at all. Pull has the mirror problem — it writes one
// workgroup's systems into another workgroup's checkout.
//
// So the destructive verbs check the pair first and refuse. Mirrors
// ess_sync-1.0.tm's _refuse_foreign_tree, which does the same for the rig.

// foreignWorkgroup returns the workgroup dir's base manifest names when it
// is not the one being operated as, or "" when the pair is fine (no
// manifest, unreadable, unstamped, or matching). Deliberately does not go
// through readBaseManifest, which is the function that hides this field.
func foreignWorkgroup(dir, workgroup string) string {
	if workgroup == "" {
		return ""
	}
	data, err := os.ReadFile(baseManifestPath(dir))
	if err != nil {
		return ""
	}
	var m BaseManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return ""
	}
	if m.Workgroup == "" || m.Workgroup == workgroup {
		return ""
	}
	return m.Workgroup
}

// treeWorkgroups reports every distinct foreign workgroup named under a
// tree root — <root>/lib and <root>/<system> — for verbs that walk the
// whole tree. A per-directory check alone would miss the other half of the
// damage: a system the foreign tree does NOT contain has no manifest to
// disagree with, so it would be written in one clean "pull" at a time.
func treeWorkgroups(root, workgroup string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || isHiddenFile(e.Name()) {
			continue
		}
		if wg := foreignWorkgroup(filepath.Join(root, e.Name()), workgroup); wg != "" && !seen[wg] {
			seen[wg] = true
			out = append(out, wg)
		}
	}
	sort.Strings(out)
	return out
}

// filterForeign lifts a single foreignWorkgroup result into the list shape
// refuseForeignTree takes, dropping the "pair is fine" empty string.
func filterForeign(wg string) []string {
	if wg == "" {
		return nil
	}
	return []string{wg}
}

// refuseForeignTree prints the refusal and reports whether the caller should
// abort. `where` is what to name in the message.
func refuseForeignTree(op, where string, foreign []string, workgroup string) bool {
	if len(foreign) == 0 {
		return false
	}
	PrintError("%s refused: %s belongs to workgroup %s, not %s.\n"+
		"  Syncing or pushing across the pair would overwrite one workgroup's scripts\n"+
		"  with the other's, and push would do it with no conflict detection at all.\n"+
		"  Use -w %s, or point --dir at this workgroup's own tree.",
		op, where, strings.Join(foreign, ", "), workgroup, foreign[0])
	return true
}

// writeBaseManifest writes atomically (temp + rename). The temp name is
// PID-tagged so concurrent/leftover temps don't collide.
func writeBaseManifest(dir string, m *BaseManifest) error {
	if m.SchemaVersion == 0 {
		m.SchemaVersion = baseManifestSchema
	}
	if m.DefaultVersion == "" {
		m.DefaultVersion = "main"
	}
	if m.Entries == nil {
		m.Entries = map[string]BaseEntry{}
	}

	// Encode without HTML escaping so output matches the Tcl writer
	// byte-for-byte for path keys; trailing newline trimmed to match
	// ess_sync's puts -nonewline.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return err
	}
	data := bytes.TrimRight(buf.Bytes(), "\n")

	path := baseManifestPath(dir)
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (m *BaseManifest) get(key string) string {
	if e, ok := m.Entries[key]; ok {
		return e.Checksum
	}
	return ""
}

func (m *BaseManifest) set(key, checksum, version, by string) {
	if version == "" {
		version = m.DefaultVersion
	}
	m.Entries[key] = BaseEntry{
		Checksum: checksum,
		Version:  version,
		SyncedAt: time.Now().Unix(),
		SyncedBy: by,
	}
}

// unset forgets key entirely: both the live entry and any deleted-upstream
// record.
func (m *BaseManifest) unset(key string) {
	delete(m.Entries, key)
	delete(m.DeletedUpstream, key)
}

// markDeletedUpstream moves key's entry into DeletedUpstream. Reports
// whether anything changed.
func (m *BaseManifest) markDeletedUpstream(key string) bool {
	e, ok := m.Entries[key]
	if !ok {
		return false
	}
	if m.DeletedUpstream == nil {
		m.DeletedUpstream = map[string]BaseEntry{}
	}
	m.DeletedUpstream[key] = e
	delete(m.Entries, key)
	return true
}

// restoreUpstream moves a deleted-upstream record back into Entries, for a
// script the registry has again. Its checksum is still the last synced
// content, so it is the right merge ancestor for the 3-way decision that
// follows. Reports whether anything changed.
func (m *BaseManifest) restoreUpstream(key string) bool {
	e, ok := m.DeletedUpstream[key]
	if !ok {
		return false
	}
	if _, live := m.Entries[key]; !live {
		m.Entries[key] = e
	}
	delete(m.DeletedUpstream, key)
	return true
}

// goneChecksum is the recorded checksum for a key the registry may no
// longer have: the live entry, else the deleted-upstream record.
func (m *BaseManifest) goneChecksum(key string) (string, bool) {
	if e, ok := m.Entries[key]; ok {
		return e.Checksum, true
	}
	if e, ok := m.DeletedUpstream[key]; ok {
		return e.Checksum, true
	}
	return "", false
}

// baseDecide is the 3-way decision shared with ess_sync's _base_decide.
// "" means absent. Returns: unchanged | pull | keep_local | conflict | cold
func baseDecide(base, local, registry string) string {
	if local == registry {
		return "unchanged"
	}
	if base == "" {
		return "cold"
	}
	if base == local {
		return "pull"
	}
	if base == registry {
		return "keep_local"
	}
	return "conflict"
}

// hashBytes returns the lowercase hex SHA-256 of data (matches the
// registry's checksum and ess_sync's sha256).
func hashBytes(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// scriptFilename reconstructs a script's filename from (system, protocol,
// type) using the same convention as ess_sync's _script_filename. Used to
// derive the manifest key when only protocol+type are known (e.g. delete).
func scriptFilename(system, protocol, stype string) string {
	if protocol == "" || protocol == "_" || protocol == "_system" {
		switch stype {
		case "system":
			return system + ".tcl"
		case "extract":
			return system + "_extract.tcl"
		case "viewer":
			return system + "_viewer.js"
		default:
			return system + "_" + stype + ".tcl"
		}
	}
	switch stype {
	case "protocol":
		return protocol + ".tcl"
	case "viewer":
		return protocol + "_viewer.js"
	default:
		return protocol + "_" + stype + ".tcl"
	}
}

// versionOrMain defaults an empty version to "main".
func versionOrMain(v string) string {
	if v == "" {
		return "main"
	}
	return v
}

// syncedByOrDefault returns the user for syncedBy, or a tool marker.
func syncedByOrDefault(user string) string {
	if user != "" {
		return user
	}
	return "dservctl"
}
