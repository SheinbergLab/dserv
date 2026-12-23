// ess_retired.go - names the registry no longer takes
//
// Deleting a script or lib used to forget it completely, so any machine with
// a copy could push it straight back: a trial bank deleted on 2026-12-20 was
// back two days later. Now a deleted name stays deleted:
//
//   - deleting retires the path ("planko/ricochet/ricochet_x.tcl",
//     "lib/chain-1.0.tm") and keeps the checksums of the versions it had;
//   - a pattern ("planko/ricochet/*_worldbank.tcl") can be retired by hand,
//     which also catches names nobody has pushed yet;
//   - a save to a retired path is refused, whatever the client's version;
//   - the list goes out with the manifest, sync and lib-list responses, and
//     each rig moves its own copies to .trash (ess_sync's _retired_*).
//
// What the registry has always wins: a live path cannot be retired, is never
// refused, and is never sent to rigs as retired. Only main counts; sandboxes
// come and go freely, but cannot promote a retired path into main.
//
// Restoring a deleted name is as open as saving a script. Adding an entry by
// hand, and removing a pattern, need the workgroup token (ess_resources.go),
// because rigs move files on a pattern's word alone.

package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

const retiredSchema = `
	CREATE TABLE IF NOT EXISTS ess_retired (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		workgroup TEXT NOT NULL,
		path TEXT NOT NULL,
		sums TEXT NOT NULL DEFAULT '',
		reason TEXT NOT NULL DEFAULT '',
		retired_by TEXT NOT NULL DEFAULT '',
		retired_at INTEGER NOT NULL,
		UNIQUE(workgroup, path)
	);`

// ESSRetired is one retired path or pattern. Path is "<system>/<file>",
// "<system>/<protocol>/<file>" or "lib/<file>".
type ESSRetired struct {
	Path    string `json:"path"`
	Pattern bool   `json:"pattern"`
	// Checksums of the versions the registry had, space-separated (a string
	// so that the Tcl clients can read it with json_get). An unedited copy
	// matches one of them.
	Sums      string `json:"sums"`
	Reason    string `json:"reason,omitempty"`
	RetiredBy string `json:"retiredBy,omitempty"`
	RetiredAt int64  `json:"retiredAt"`
}

// RetiredError is a save refused because the path is retired. Handlers
// answer it with 410.
type RetiredError struct {
	Path  string
	Entry *ESSRetired
}

func (e *RetiredError) Error() string {
	who := ""
	if e.Entry.RetiredBy != "" {
		who = " by " + e.Entry.RetiredBy
	}
	if e.Entry.Reason != "" {
		who += " (" + e.Entry.Reason + ")"
	}
	on := time.Unix(e.Entry.RetiredAt, 0).Format("2006-01-02")
	if e.Entry.Pattern {
		return fmt.Sprintf("%s is not accepted: names like %s were retired on %s%s. "+
			"Generated data goes in the resource store (dservctl resources push)",
			e.Path, e.Entry.Path, on, who)
	}
	return fmt.Sprintf("%s was deleted from the registry on %s%s, so it is not taken back. "+
		"To bring it back on purpose: dservctl retired restore %s", e.Path, on, who, e.Path)
}

// writeRetired answers err with 410 when it is a retired-path refusal.
func writeRetired(w http.ResponseWriter, err error) bool {
	var re *RetiredError
	if errors.As(err, &re) {
		writeJSON(w, http.StatusGone, map[string]string{"error": re.Error()})
		return true
	}
	return false
}

func scriptPath(system, protocol, filename string) string {
	if protocol == "" {
		return system + "/" + filename
	}
	return system + "/" + protocol + "/" + filename
}

func isRetiredPattern(p string) bool { return strings.ContainsAny(p, "*?") }

var (
	retiredPartRe  = regexp.MustCompile(`^[A-Za-z0-9_*?][A-Za-z0-9_.*?-]*$`)
	retiredFirstRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	sha256Re       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// checkRetiredPath validates a path or pattern given by hand. The system (or
// "lib") must be spelled out, and * and ? never match a "/".
func checkRetiredPath(p string) error {
	parts := strings.Split(p, "/")
	if len(parts) < 2 || len(parts) > 3 || (parts[0] == "lib" && len(parts) != 2) {
		return fmt.Errorf("want <system>/<file>, <system>/<protocol>/<file> or lib/<file>, got %q", p)
	}
	if !retiredFirstRe.MatchString(parts[0]) {
		return fmt.Errorf("%q: the system must be spelled out", p)
	}
	for _, part := range parts[1:] {
		if !retiredPartRe.MatchString(part) {
			return fmt.Errorf("%q: only letters, digits, '.', '_', '-', and the wildcards * and ?", p)
		}
	}
	return nil
}

type dbExecQuerier interface {
	Exec(string, ...interface{}) (sql.Result, error)
	Query(string, ...interface{}) (*sql.Rows, error)
}

// retirePath records a path as retired; an entry already there keeps its
// checksums and gains the new ones.
func retirePath(db dbExecQuerier, workgroup, p, by, reason string, sums []string) error {
	set := map[string]bool{}
	for _, s := range sums {
		if s != "" {
			set[s] = true
		}
	}
	rows, err := db.Query(`SELECT sums FROM ess_retired WHERE workgroup = ? AND path = ?`, workgroup, p)
	if err != nil {
		return err
	}
	for rows.Next() {
		var old string
		if err := rows.Scan(&old); err != nil {
			rows.Close()
			return err
		}
		for _, s := range strings.Fields(old) {
			set[s] = true
		}
	}
	rows.Close()
	all := make([]string, 0, len(set))
	for s := range set {
		all = append(all, s)
	}
	sort.Strings(all)
	_, err = db.Exec(`INSERT INTO ess_retired (workgroup, path, sums, reason, retired_by, retired_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(workgroup, path) DO UPDATE SET sums = excluded.sums, reason = excluded.reason,
			retired_by = excluded.retired_by, retired_at = excluded.retired_at`,
		workgroup, p, strings.Join(all, " "), reason, by, time.Now().Unix())
	return err
}

// retireScripts retires the scripts of a main system before they are
// deleted: all of them, or one protocol's, or (scriptID > 0) just one.
func retireScripts(tx *sql.Tx, sys *ESSSystem, protocol *string, scriptID int64, by, reason string) error {
	if sys.Version != "main" {
		return nil
	}
	q := `SELECT id, protocol, filename, checksum FROM ess_scripts WHERE system_id = ?`
	args := []interface{}{sys.ID}
	if protocol != nil {
		q += ` AND protocol = ?`
		args = append(args, *protocol)
	}
	if scriptID > 0 {
		q += ` AND id = ?`
		args = append(args, scriptID)
	}
	rows, err := tx.Query(q, args...)
	if err != nil {
		return err
	}
	type script struct {
		id   int64
		path string
		sums []string
	}
	var scripts []script
	for rows.Next() {
		var s script
		var proto, filename, sum string
		if err := rows.Scan(&s.id, &proto, &filename, &sum); err != nil {
			rows.Close()
			return err
		}
		s.path, s.sums = scriptPath(sys.Name, proto, filename), []string{sum}
		scripts = append(scripts, s)
	}
	rows.Close()
	for _, s := range scripts {
		hist, err := tx.Query(`SELECT DISTINCT checksum FROM ess_script_history WHERE script_id = ?`, s.id)
		if err != nil {
			return err
		}
		for hist.Next() {
			var sum string
			if err := hist.Scan(&sum); err != nil {
				hist.Close()
				return err
			}
			s.sums = append(s.sums, sum)
		}
		hist.Close()
		if err := retirePath(tx, sys.Workgroup, s.path, by, reason, s.sums); err != nil {
			return err
		}
	}
	return nil
}

// livePaths is every path main has, scripts and libs.
func (r *ESSRegistry) livePaths(workgroup string) (map[string]bool, error) {
	live := map[string]bool{}
	rows, err := r.db.Query(`SELECT y.name, s.protocol, s.filename FROM ess_scripts s
		JOIN ess_systems y ON y.id = s.system_id WHERE y.workgroup = ? AND y.version = 'main'`, workgroup)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var system, protocol, filename string
		if err := rows.Scan(&system, &protocol, &filename); err != nil {
			return nil, err
		}
		live[scriptPath(system, protocol, filename)] = true
	}
	libs, err := r.db.Query(`SELECT filename FROM ess_libs WHERE workgroup = ?`, workgroup)
	if err != nil {
		return nil, err
	}
	defer libs.Close()
	for libs.Next() {
		var f string
		if err := libs.Scan(&f); err != nil {
			return nil, err
		}
		live["lib/"+f] = true
	}
	return live, libs.Err()
}

// ListRetired is the retired list, for one group (a system, or "lib") or
// (group "") all. Names main has again are left out.
func (r *ESSRegistry) ListRetired(workgroup, group string) ([]ESSRetired, error) {
	out := []ESSRetired{}
	rows, err := r.db.Query(`SELECT path, sums, reason, retired_by, retired_at FROM ess_retired
		WHERE workgroup = ? ORDER BY path`, workgroup)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e ESSRetired
		if err := rows.Scan(&e.Path, &e.Sums, &e.Reason, &e.RetiredBy, &e.RetiredAt); err != nil {
			return nil, err
		}
		if group != "" && !strings.HasPrefix(e.Path, group+"/") {
			continue
		}
		e.Pattern = isRetiredPattern(e.Path)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	live, err := r.livePaths(workgroup)
	if err != nil {
		return nil, err
	}
	kept := out[:0]
	for _, e := range out {
		if !live[e.Path] {
			kept = append(kept, e)
		}
	}
	return kept, nil
}

// checkRetired refuses a path main does not have and the list does.
// The caller has established that main does not have it.
func (r *ESSRegistry) checkRetired(workgroup, p string) error {
	list, err := r.ListRetired(workgroup, strings.SplitN(p, "/", 2)[0])
	if err != nil {
		return err
	}
	for i := range list {
		match := list[i].Path == p
		if list[i].Pattern {
			match, _ = path.Match(list[i].Path, p)
		}
		if match {
			return &RetiredError{Path: p, Entry: &list[i]}
		}
	}
	return nil
}

// checkRetiredPromotion refuses to copy a version into main when it holds a
// retired path (a sandbox made before the script was deleted).
func (r *ESSRegistry) checkRetiredPromotion(workgroup, system string, sourceID int64) error {
	live, err := r.livePaths(workgroup)
	if err != nil {
		return err
	}
	rows, err := r.db.Query(`SELECT protocol, filename FROM ess_scripts WHERE system_id = ?`, sourceID)
	if err != nil {
		return err
	}
	var added []string
	for rows.Next() {
		var protocol, filename string
		if err := rows.Scan(&protocol, &filename); err != nil {
			rows.Close()
			return err
		}
		if p := scriptPath(system, protocol, filename); !live[p] {
			added = append(added, p)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range added {
		if err := r.checkRetired(workgroup, p); err != nil {
			return err
		}
	}
	return nil
}

// AddRetired retires a path or pattern by hand. One that covers something
// main has is refused: delete that first, or narrow the pattern.
func (r *ESSRegistry) AddRetired(workgroup, p, by, reason string, sums []string) error {
	if err := checkRetiredPath(p); err != nil {
		return err
	}
	for _, s := range sums {
		if !sha256Re.MatchString(s) {
			return fmt.Errorf("%q is not a SHA-256", s)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	live, err := r.livePaths(workgroup)
	if err != nil {
		return err
	}
	var hits []string
	for l := range live {
		if ok, _ := path.Match(p, l); ok {
			hits = append(hits, l)
		}
	}
	if len(hits) > 0 {
		sort.Strings(hits)
		return fmt.Errorf("%s covers %d file(s) the registry has, such as %s: delete them first, or narrow the pattern",
			p, len(hits), hits[0])
	}
	return retirePath(r.db, workgroup, p, by, reason, sums)
}

// RemoveRetired takes a path or pattern off the list.
func (r *ESSRegistry) RemoveRetired(workgroup, p string) (bool, error) {
	res, err := r.db.Exec(`DELETE FROM ess_retired WHERE workgroup = ? AND path = ?`, workgroup, p)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// GET    /api/v1/ess/retired/{workgroup}[?group=<system>|lib]
// POST   /api/v1/ess/retired/{workgroup}   {"path","reason","by","sums":[...]}  (token)
// DELETE /api/v1/ess/retired/{workgroup}?path=...                  (token for a pattern)
func (r *ESSRegistry) handleRetired(w http.ResponseWriter, req *http.Request) {
	wg := strings.Trim(strings.TrimPrefix(req.URL.Path, "/api/v1/ess/retired/"), "/")
	if wg == "" || strings.Contains(wg, "/") {
		writeJSON(w, 400, map[string]string{"error": "need /api/v1/ess/retired/{workgroup}"})
		return
	}
	needToken := func(what string) bool {
		if r.checkWorkgroupToken(req, wg) {
			return false
		}
		writeJSON(w, 401, map[string]string{"error": what + " needs a token for workgroup " + wg +
			" (Authorization: Bearer ...), the one used to publish resources"})
		return true
	}

	switch req.Method {
	case http.MethodGet:
		list, err := r.ListRetired(wg, req.URL.Query().Get("group"))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"workgroup": wg, "retired": list})

	case http.MethodPost:
		if needToken("retiring a name by hand") {
			return
		}
		var body struct {
			Path   string   `json:"path"`
			Reason string   `json:"reason"`
			By     string   `json:"by"`
			Sums   []string `json:"sums"`
		}
		req.Body = http.MaxBytesReader(w, req.Body, 1<<20)
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "Invalid JSON"})
			return
		}
		if err := r.AddRetired(wg, body.Path, body.By, body.Reason, body.Sums); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"success": true, "path": body.Path,
			"pattern": isRetiredPattern(body.Path)})

	case http.MethodDelete:
		p := req.URL.Query().Get("path")
		if p == "" {
			writeJSON(w, 400, map[string]string{"error": "path required"})
			return
		}
		if isRetiredPattern(p) && needToken("removing a retired pattern") {
			return
		}
		ok, err := r.RemoveRetired(wg, p)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		if !ok {
			writeJSON(w, 404, map[string]string{"error": p + " is not on the retired list"})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"success": true, "path": p})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}
