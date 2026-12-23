// ess_resources.go - Data resources: files a protocol needs that are not
// scripts (generated trial banks, precomputed worlds, later media).
//
// The script registry keeps text people edit, and every rig pulls all of it
// on every sync. Generated data does not fit that: on 2026-12-20 five
// planko/ricochet trial banks (207 MB, base64 inside .tcl files) made
// planko's sync fail on every rig (see ess_limits.go). Resources are the
// channel for that data instead:
//
//   - Bytes live on disk, named by their SHA-256 (<resource-dir>/sha256/ab/abcd...),
//     never in SQLite: the 12-hourly VACUUM INTO backups would copy them
//     every time. A blob is written once and never changed, so backing the
//     directory up is an incremental rsync.
//   - A resource is a name attached to a system (and optionally a protocol)
//     that points at one blob. Publishing the same name again moves the
//     pointer; the old blob stays, and every publish is in the history, so a
//     data file that recorded a hash can always be matched to its bytes.
//   - Reading is as open as reading scripts. Publishing and deleting need a
//     workgroup token (ess_workgroup_tokens), minted on the server with
//     `dserv-agent --ess-registry DB resource-token create WG`; the
//     registry's other write endpoints trust a claimed username, which is
//     not enough for an endpoint that can fill the disk.
//   - Uploads stream to a temp file through the hash. Nothing is held in
//     memory, which matters on a 512 MB VPS.
//   - Each workgroup has a quota (bytes of distinct blobs it has ever
//     published), each file a size cap, and the server keeps a floor of free
//     disk.
//
// Endpoints (all under /api/v1/ess):
//
//	GET    /resources/{wg}[/{system}]                       list current resources (+ usage, quota)
//	GET    /resource/{wg}/{system}/{protocol}/{name}        one resource; ?history=1 adds its history
//	PUT    /resource/{wg}/{system}/{protocol}/{name}        publish (body = the file; token)
//	DELETE /resource/{wg}/{system}/{protocol}/{name}        remove the name (blob and history kept; token)
//	GET    /blob/{sha256}                                   the bytes (immutable, Range-capable)
//
// protocol "_" means system-level. PUT takes ?by=&comment=&kind=&meta=&filename=
// and an optional X-Content-SHA256 header the server checks the upload against.

package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultResourceMaxBytes   int64 = 256 << 20 // one file
	defaultResourceQuotaBytes int64 = 2 << 30   // one workgroup, all blobs it ever published
	defaultResourceMinFree    int64 = 2 << 30   // disk the server keeps free
	resourceMetaMaxBytes            = 16 << 10
)

var (
	resourceNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	resourceIdentRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	sha256HexRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	resourceKinds   = map[string]bool{"data": true, "media": true}
)

// ESSResource is a name that points at one blob.
type ESSResource struct {
	Workgroup string          `json:"workgroup"`
	System    string          `json:"system"`
	Protocol  string          `json:"protocol"` // "" = system-level
	Name      string          `json:"name"`
	SHA256    string          `json:"sha256"`
	Size      int64           `json:"size"`
	Kind      string          `json:"kind"`
	Filename  string          `json:"filename,omitempty"` // the uploaded file's name, a hint only
	Meta      json.RawMessage `json:"meta,omitempty"`     // generator, seed, parameters...
	UpdatedAt int64           `json:"updatedAt"`
	UpdatedBy string          `json:"updatedBy,omitempty"`
}

// ESSResourceEvent is one entry in a resource's history.
type ESSResourceEvent struct {
	Action  string          `json:"action"` // publish | delete
	SHA256  string          `json:"sha256,omitempty"`
	Size    int64           `json:"size,omitempty"`
	Kind    string          `json:"kind,omitempty"`
	Meta    json.RawMessage `json:"meta,omitempty"`
	At      int64           `json:"at"`
	By      string          `json:"by,omitempty"`
	Comment string          `json:"comment,omitempty"`
}

// ESSResources is the resource store: the registry's database plus a blob
// directory.
type ESSResources struct {
	reg      *ESSRegistry
	dir      string
	MaxBytes int64
	Quota    int64
	MinFree  int64
	commitMu sync.Mutex // serializes quota check + pointer update
}

// NewESSResources opens the store, creating its tables and directories.
func NewESSResources(reg *ESSRegistry, dir string) (*ESSResources, error) {
	s := &ESSResources{reg: reg, dir: dir,
		MaxBytes: defaultResourceMaxBytes, Quota: defaultResourceQuotaBytes, MinFree: defaultResourceMinFree}
	for _, d := range []string{s.blobRoot(), s.tmpDir()} {
		if err := os.MkdirAll(d, 0755); err != nil {
			return nil, fmt.Errorf("resource dir: %w", err)
		}
	}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	s.cleanTmp()
	return s, nil
}

func (s *ESSResources) blobRoot() string { return filepath.Join(s.dir, "sha256") }
func (s *ESSResources) tmpDir() string   { return filepath.Join(s.dir, "tmp") }

// BlobPath is where a blob's bytes live.
func (s *ESSResources) BlobPath(sum string) string {
	return filepath.Join(s.blobRoot(), sum[:2], sum)
}

func (s *ESSResources) migrate() error {
	_, err := s.reg.db.Exec(`
	CREATE TABLE IF NOT EXISTS ess_blobs (
		sha256 TEXT PRIMARY KEY,
		size INTEGER NOT NULL,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS ess_resources (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		workgroup TEXT NOT NULL,
		system TEXT NOT NULL,
		protocol TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL,
		sha256 TEXT NOT NULL,
		size INTEGER NOT NULL,
		kind TEXT NOT NULL DEFAULT 'data',
		filename TEXT NOT NULL DEFAULT '',
		meta TEXT NOT NULL DEFAULT '',
		updated_at INTEGER NOT NULL,
		updated_by TEXT NOT NULL DEFAULT '',
		UNIQUE(workgroup, system, protocol, name)
	);
	CREATE TABLE IF NOT EXISTS ess_resource_history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		workgroup TEXT NOT NULL,
		system TEXT NOT NULL,
		protocol TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL,
		action TEXT NOT NULL,
		sha256 TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		kind TEXT NOT NULL DEFAULT '',
		meta TEXT NOT NULL DEFAULT '',
		at INTEGER NOT NULL,
		by TEXT NOT NULL DEFAULT '',
		comment TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS ess_workgroup_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		workgroup TEXT NOT NULL,
		label TEXT NOT NULL DEFAULT '',
		token_hash TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL,
		last_used INTEGER NOT NULL DEFAULT 0,
		revoked_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_ess_resources_sys ON ess_resources(workgroup, system);
	CREATE INDEX IF NOT EXISTS idx_ess_resource_history_key ON ess_resource_history(workgroup, system, protocol, name);
	CREATE INDEX IF NOT EXISTS idx_ess_resource_history_wg ON ess_resource_history(workgroup, sha256);
	`)
	if err != nil {
		return fmt.Errorf("resource tables: %w", err)
	}
	return nil
}

// cleanTmp removes uploads a crash or restart cut off.
func (s *ESSResources) cleanTmp() {
	entries, _ := os.ReadDir(s.tmpDir())
	for _, e := range entries {
		os.Remove(filepath.Join(s.tmpDir(), e.Name()))
	}
}

// ============ Workgroup tokens ============

func hashToken(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

// ESSWorkgroupToken describes a token; the token itself is shown once, at
// creation, and only its hash is stored.
type ESSWorkgroupToken struct {
	ID        int64  `json:"id"`
	Workgroup string `json:"workgroup"`
	Label     string `json:"label"`
	CreatedAt int64  `json:"createdAt"`
	LastUsed  int64  `json:"lastUsed"`
	RevokedAt int64  `json:"revokedAt"`
}

// CreateToken mints a publish token for a workgroup and returns it.
func (s *ESSResources) CreateToken(workgroup, label string) (string, int64, error) {
	if !resourceIdentRe.MatchString(workgroup) {
		return "", 0, fmt.Errorf("invalid workgroup %q", workgroup)
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", 0, err
	}
	tok := "essr_" + hex.EncodeToString(b)
	res, err := s.reg.db.Exec(`INSERT INTO ess_workgroup_tokens (workgroup, label, token_hash, created_at)
		VALUES (?, ?, ?, ?)`, workgroup, label, hashToken(tok), time.Now().Unix())
	if err != nil {
		return "", 0, err
	}
	id, _ := res.LastInsertId()
	return tok, id, nil
}

// ListTokens lists tokens, for one workgroup or (workgroup "") all.
func (s *ESSResources) ListTokens(workgroup string) ([]ESSWorkgroupToken, error) {
	q := `SELECT id, workgroup, label, created_at, last_used, revoked_at FROM ess_workgroup_tokens`
	var args []interface{}
	if workgroup != "" {
		q += ` WHERE workgroup = ?`
		args = append(args, workgroup)
	}
	rows, err := s.reg.db.Query(q+` ORDER BY workgroup, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ESSWorkgroupToken
	for rows.Next() {
		var t ESSWorkgroupToken
		if err := rows.Scan(&t.ID, &t.Workgroup, &t.Label, &t.CreatedAt, &t.LastUsed, &t.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeToken revokes a token by id.
func (s *ESSResources) RevokeToken(id int64) error {
	res, err := s.reg.db.Exec(`UPDATE ess_workgroup_tokens SET revoked_at = ? WHERE id = ? AND revoked_at = 0`,
		time.Now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no live token with id %d", id)
	}
	return nil
}

// checkWorkgroupToken reports whether the request carries a live token for workgroup.
func (r *ESSRegistry) checkWorkgroupToken(req *http.Request, workgroup string) bool {
	tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	if tok == "" || tok == req.Header.Get("Authorization") {
		return false
	}
	var id int64
	err := r.db.QueryRow(`SELECT id FROM ess_workgroup_tokens
		WHERE token_hash = ? AND workgroup = ? AND revoked_at = 0`, hashToken(tok), workgroup).Scan(&id)
	if err != nil {
		return false
	}
	r.db.Exec(`UPDATE ess_workgroup_tokens SET last_used = ? WHERE id = ?`, time.Now().Unix(), id)
	return true
}

// ============ Queries ============

// Usage is the bytes of distinct blobs a workgroup has ever published.
func (s *ESSResources) Usage(workgroup string) (int64, error) {
	var n sql.NullInt64
	err := s.reg.db.QueryRow(`SELECT SUM(b.size) FROM ess_blobs b WHERE b.sha256 IN
		(SELECT DISTINCT sha256 FROM ess_resource_history WHERE workgroup = ? AND action = 'publish')`,
		workgroup).Scan(&n)
	return n.Int64, err
}

func (s *ESSResources) workgroupHas(workgroup, sum string) bool {
	var one int
	err := s.reg.db.QueryRow(`SELECT 1 FROM ess_resource_history
		WHERE workgroup = ? AND sha256 = ? AND action = 'publish' LIMIT 1`, workgroup, sum).Scan(&one)
	return err == nil
}

const resourceCols = `workgroup, system, protocol, name, sha256, size, kind, filename, meta, updated_at, updated_by`

func scanResource(sc interface{ Scan(...interface{}) error }) (*ESSResource, error) {
	var r ESSResource
	var meta string
	if err := sc.Scan(&r.Workgroup, &r.System, &r.Protocol, &r.Name, &r.SHA256, &r.Size,
		&r.Kind, &r.Filename, &meta, &r.UpdatedAt, &r.UpdatedBy); err != nil {
		return nil, err
	}
	if meta != "" {
		r.Meta = json.RawMessage(meta)
	}
	return &r, nil
}

// List returns a workgroup's current resources, for one system or all.
func (s *ESSResources) List(workgroup, system string) ([]*ESSResource, error) {
	q := `SELECT ` + resourceCols + ` FROM ess_resources WHERE workgroup = ?`
	args := []interface{}{workgroup}
	if system != "" {
		q += ` AND system = ?`
		args = append(args, system)
	}
	rows, err := s.reg.db.Query(q+` ORDER BY system, protocol, name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ESSResource{}
	for rows.Next() {
		r, err := scanResource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Get returns one current resource, or nil.
func (s *ESSResources) Get(workgroup, system, protocol, name string) (*ESSResource, error) {
	r, err := scanResource(s.reg.db.QueryRow(`SELECT `+resourceCols+` FROM ess_resources
		WHERE workgroup = ? AND system = ? AND protocol = ? AND name = ?`, workgroup, system, protocol, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// History returns a resource's publishes and deletes, newest first.
func (s *ESSResources) History(workgroup, system, protocol, name string) ([]ESSResourceEvent, error) {
	rows, err := s.reg.db.Query(`SELECT action, sha256, size, kind, meta, at, by, comment
		FROM ess_resource_history WHERE workgroup = ? AND system = ? AND protocol = ? AND name = ?
		ORDER BY id DESC`, workgroup, system, protocol, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ESSResourceEvent{}
	for rows.Next() {
		var e ESSResourceEvent
		var meta string
		if err := rows.Scan(&e.Action, &e.SHA256, &e.Size, &e.Kind, &meta, &e.At, &e.By, &e.Comment); err != nil {
			return nil, err
		}
		if meta != "" {
			e.Meta = json.RawMessage(meta)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ============ Publish ============

// ResourceRefusedError is a publish refused for size, quota or disk; the
// handler answers it with 413 or 507 and its message.
type ResourceRefusedError struct {
	Status int
	Msg    string
}

func (e *ResourceRefusedError) Error() string { return e.Msg }

// PublishRequest is everything about a publish but the bytes.
type PublishRequest struct {
	Workgroup, System, Protocol, Name string
	Kind, Filename, By, Comment       string
	Meta                              json.RawMessage
	ExpectedSHA256                    string // optional: the client's hash of what it sent
	ContentLength                     int64  // -1 when unknown
}

// Publish streams body into the store and points the resource at it.
func (s *ESSResources) Publish(p PublishRequest, body io.Reader) (*ESSResource, error) {
	if p.ContentLength > s.MaxBytes {
		return nil, &ResourceRefusedError{http.StatusRequestEntityTooLarge, fmt.Sprintf(
			"%s is %s, over the %s limit for one resource", p.Name, megabytes64(p.ContentLength), megabytes64(s.MaxBytes))}
	}
	// Early quota refusal, before a large body is read for nothing. Skipped
	// when the client declares a hash the workgroup already has (that costs
	// nothing); the exact check after hashing still runs.
	if p.ContentLength > 0 && !(p.ExpectedSHA256 != "" && s.workgroupHas(p.Workgroup, p.ExpectedSHA256)) {
		if used, err := s.Usage(p.Workgroup); err == nil && used+p.ContentLength > s.Quota {
			return nil, quotaError(p.Workgroup, used, p.ContentLength, s.Quota)
		}
	}
	if free := diskFree(s.dir); free >= 0 && free-maxInt64(p.ContentLength, 0) < s.MinFree {
		return nil, &ResourceRefusedError{http.StatusInsufficientStorage, fmt.Sprintf(
			"the server is low on disk (%s free); ask its admin", megabytes64(free))}
	}

	// Stream to a temp file through the hash, never past MaxBytes.
	tmp, err := os.CreateTemp(s.tmpDir(), "upload-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once renamed into place
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(body, s.MaxBytes+1))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		var mb *http.MaxBytesError
		if errors.As(err, &mb) {
			return nil, &ResourceRefusedError{http.StatusRequestEntityTooLarge, "upload over the size limit"}
		}
		return nil, fmt.Errorf("receiving upload: %w", err)
	}
	if n > s.MaxBytes {
		return nil, &ResourceRefusedError{http.StatusRequestEntityTooLarge, fmt.Sprintf(
			"%s is over the %s limit for one resource", p.Name, megabytes64(s.MaxBytes))}
	}
	if p.ContentLength >= 0 && n != p.ContentLength {
		return nil, fmt.Errorf("upload cut short: got %d of %d bytes", n, p.ContentLength)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if p.ExpectedSHA256 != "" && !strings.EqualFold(p.ExpectedSHA256, sum) {
		return nil, &ResourceRefusedError{http.StatusBadRequest, fmt.Sprintf(
			"upload corrupted: client hash %s, received %s", p.ExpectedSHA256, sum)}
	}

	s.commitMu.Lock()
	defer s.commitMu.Unlock()

	// Exact quota check: a blob the workgroup already published costs nothing.
	if !s.workgroupHas(p.Workgroup, sum) {
		used, err := s.Usage(p.Workgroup)
		if err != nil {
			return nil, err
		}
		if used+n > s.Quota {
			return nil, quotaError(p.Workgroup, used, n, s.Quota)
		}
	}

	dst := s.BlobPath(sum)
	if _, err := os.Stat(dst); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return nil, err
		}
		if err := os.Chmod(tmpName, 0444); err != nil {
			return nil, err
		}
		if err := os.Rename(tmpName, dst); err != nil {
			return nil, err
		}
	}

	now := time.Now().Unix()
	meta := string(p.Meta)
	tx, err := s.reg.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO ess_blobs (sha256, size, created_at) VALUES (?, ?, ?)`,
		sum, n, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO ess_resources (`+resourceCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(workgroup, system, protocol, name) DO UPDATE SET
		sha256 = excluded.sha256, size = excluded.size, kind = excluded.kind, filename = excluded.filename,
		meta = excluded.meta, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
		p.Workgroup, p.System, p.Protocol, p.Name, sum, n, p.Kind, p.Filename, meta, now, p.By); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO ess_resource_history
		(workgroup, system, protocol, name, action, sha256, size, kind, meta, at, by, comment)
		VALUES (?, ?, ?, ?, 'publish', ?, ?, ?, ?, ?, ?, ?)`,
		p.Workgroup, p.System, p.Protocol, p.Name, sum, n, p.Kind, meta, now, p.By, p.Comment); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Get(p.Workgroup, p.System, p.Protocol, p.Name)
}

// Delete removes a resource's name. Its blob and history stay: data files
// that recorded the hash still resolve.
func (s *ESSResources) Delete(workgroup, system, protocol, name, by, comment string) (bool, error) {
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	tx, err := s.reg.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM ess_resources WHERE workgroup = ? AND system = ? AND protocol = ? AND name = ?`,
		workgroup, system, protocol, name)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	if _, err := tx.Exec(`INSERT INTO ess_resource_history (workgroup, system, protocol, name, action, at, by, comment)
		VALUES (?, ?, ?, ?, 'delete', ?, ?, ?)`, workgroup, system, protocol, name, time.Now().Unix(), by, comment); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func quotaError(wg string, used, add, quota int64) error {
	return &ResourceRefusedError{http.StatusRequestEntityTooLarge, fmt.Sprintf(
		"workgroup %s would use %s of its %s resource quota (%s used); ask the server's admin to raise it",
		wg, megabytes64(used+add), megabytes64(quota), megabytes64(used))}
}

func megabytes64(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/(1<<20)) }

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// ============ HTTP ============

// RegisterHandlers wires the store's endpoints. auth is the agent's general
// gate (open unless --token is set), as for the rest of the registry; PUT and
// DELETE also need a workgroup token.
func (s *ESSResources) RegisterHandlers(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("/api/v1/ess/resources/", auth(s.handleList))
	mux.HandleFunc("/api/v1/ess/resource/", auth(s.handleResource))
	mux.HandleFunc("/api/v1/ess/blob/", auth(s.handleBlob))
}

// GET /api/v1/ess/resources/{wg}[/{system}]
func (s *ESSResources) handleList(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(req.URL.Path, "/api/v1/ess/resources/"), "/"), "/")
	if len(parts) < 1 || len(parts) > 2 || !resourceIdentRe.MatchString(parts[0]) {
		writeJSON(w, 400, map[string]string{"error": "need {workgroup}[/{system}]"})
		return
	}
	system := ""
	if len(parts) == 2 {
		system = parts[1]
	}
	list, err := s.List(parts[0], system)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	used, _ := s.Usage(parts[0])
	writeJSON(w, 200, map[string]interface{}{
		"workgroup": parts[0], "system": system, "resources": list,
		"usage": used, "quota": s.Quota, "maxBytes": s.MaxBytes,
	})
}

// GET/PUT/DELETE /api/v1/ess/resource/{wg}/{system}/{protocol}/{name}
func (s *ESSResources) handleResource(w http.ResponseWriter, req *http.Request) {
	parts := strings.Split(strings.TrimPrefix(req.URL.Path, "/api/v1/ess/resource/"), "/")
	if len(parts) != 4 {
		writeJSON(w, 400, map[string]string{"error": "need {workgroup}/{system}/{protocol}/{name} (protocol _ for system-level)"})
		return
	}
	wg, system, protocol, name := parts[0], parts[1], parts[2], parts[3]
	if protocol == "_" {
		protocol = ""
	}
	if !resourceIdentRe.MatchString(wg) || !resourceIdentRe.MatchString(system) ||
		(protocol != "" && !resourceIdentRe.MatchString(protocol)) || !resourceNameRe.MatchString(name) {
		writeJSON(w, 400, map[string]string{"error": "invalid workgroup, system, protocol or name " +
			"(letters, digits, '.', '_', '-'; starting with a letter or digit)"})
		return
	}

	switch req.Method {
	case http.MethodGet:
		r, err := s.Get(wg, system, protocol, name)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		out := map[string]interface{}{"resource": r}
		if req.URL.Query().Get("history") != "" {
			hist, err := s.History(wg, system, protocol, name)
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			out["history"] = hist
		} else if r == nil {
			writeJSON(w, 404, map[string]string{"error": "resource not found"})
			return
		}
		writeJSON(w, 200, out)

	case http.MethodPut:
		if !s.reg.checkWorkgroupToken(req, wg) {
			writeJSON(w, 401, map[string]string{"error": "publishing a resource needs a token for workgroup " + wg +
				" (Authorization: Bearer ...); the server's admin mints one with `dserv-agent resource-token create " + wg + "`"})
			return
		}
		sys, err := s.reg.GetSystem(wg, system, "")
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		if sys == nil {
			writeJSON(w, 404, map[string]string{"error": fmt.Sprintf("no system %s in workgroup %s", system, wg)})
			return
		}
		q := req.URL.Query()
		kind := q.Get("kind")
		if kind == "" {
			kind = "data"
		}
		if !resourceKinds[kind] {
			writeJSON(w, 400, map[string]string{"error": "kind must be data or media"})
			return
		}
		var meta json.RawMessage
		if m := q.Get("meta"); m != "" {
			if len(m) > resourceMetaMaxBytes || !json.Valid([]byte(m)) {
				writeJSON(w, 400, map[string]string{"error": "meta must be JSON, at most 16 KB"})
				return
			}
			meta = json.RawMessage(m)
		}
		filename := filepath.Base(q.Get("filename"))
		if filename == "." || filename == "/" {
			filename = ""
		}
		req.Body = http.MaxBytesReader(w, req.Body, s.MaxBytes+1)
		r, err := s.Publish(PublishRequest{
			Workgroup: wg, System: system, Protocol: protocol, Name: name,
			Kind: kind, Filename: filename, By: q.Get("by"), Comment: q.Get("comment"), Meta: meta,
			ExpectedSHA256: strings.ToLower(req.Header.Get("X-Content-SHA256")),
			ContentLength:  req.ContentLength,
		}, req.Body)
		if err != nil {
			var refused *ResourceRefusedError
			if errors.As(err, &refused) {
				writeJSON(w, refused.Status, map[string]string{"error": refused.Msg})
				return
			}
			log.Printf("resource publish %s/%s/%s/%s: %v", wg, system, protocol, name, err)
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"success": true, "resource": r})

	case http.MethodDelete:
		if !s.reg.checkWorkgroupToken(req, wg) {
			writeJSON(w, 401, map[string]string{"error": "deleting a resource needs a token for workgroup " + wg})
			return
		}
		q := req.URL.Query()
		ok, err := s.Delete(wg, system, protocol, name, q.Get("by"), q.Get("comment"))
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "resource not found"})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"success": true})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// GET /api/v1/ess/blob/{sha256}[?filename=x]
func (s *ESSResources) handleBlob(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sum := strings.ToLower(strings.TrimPrefix(req.URL.Path, "/api/v1/ess/blob/"))
	if !sha256HexRe.MatchString(sum) {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	f, err := os.Open(s.BlobPath(sum))
	if err != nil {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", `"`+sum+`"`)
	w.Header().Set("X-Content-SHA256", sum)
	if fn := filepath.Base(req.URL.Query().Get("filename")); fn != "." && fn != "/" && fn != "" {
		w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(fn))
	}
	http.ServeContent(w, req, "", st.ModTime(), f)
}

// ============ Server-side token admin ============

// runResourceTokenCmd handles `dserv-agent --ess-registry DB resource-token ...`,
// run on the server itself: tokens are never minted over HTTP.
func runResourceTokenCmd(dbPath, resourceDir string, args []string) int {
	usage := func() int {
		fmt.Fprintln(os.Stderr, `Usage: dserv-agent --ess-registry DB [--resource-dir DIR] resource-token <command>
  create WORKGROUP [LABEL]   mint a publish token (shown once)
  list [WORKGROUP]           list tokens (ids, labels, last use)
  revoke ID                  revoke a token`)
		return 2
	}
	if dbPath == "" {
		fmt.Fprintln(os.Stderr, "resource-token needs --ess-registry")
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	reg, err := NewESSRegistry(dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer reg.Close()
	store, err := NewESSResources(reg, resourceDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	switch args[0] {
	case "create":
		if len(args) < 2 {
			return usage()
		}
		label := strings.Join(args[2:], " ")
		tok, id, err := store.CreateToken(args[1], label)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("token %d for workgroup %s:\n%s\n(shown once; give it to the workgroup's publishers as DSERV_RESOURCE_TOKEN)\n",
			id, args[1], tok)
	case "list":
		wg := ""
		if len(args) > 1 {
			wg = args[1]
		}
		toks, err := store.ListTokens(wg)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		for _, t := range toks {
			state := "live"
			if t.RevokedAt != 0 {
				state = "revoked " + time.Unix(t.RevokedAt, 0).Format("2006-01-02")
			}
			last := "never used"
			if t.LastUsed != 0 {
				last = "last used " + time.Unix(t.LastUsed, 0).Format("2006-01-02 15:04")
			}
			fmt.Printf("%4d  %-24s %-20s %s, %s\n", t.ID, t.Workgroup, t.Label, state, last)
		}
	case "revoke":
		if len(args) < 2 {
			return usage()
		}
		id, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return usage()
		}
		if err := store.RevokeToken(id); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("token %d revoked\n", id)
	default:
		return usage()
	}
	return 0
}

// resourceLimitsFromEnv applies ESS_RESOURCE_* overrides.
func (s *ESSResources) resourceLimitsFromEnv() {
	for env, dst := range map[string]*int64{
		"ESS_RESOURCE_MAX_BYTES":   &s.MaxBytes,
		"ESS_RESOURCE_QUOTA_BYTES": &s.Quota,
		"ESS_RESOURCE_MIN_FREE":    &s.MinFree,
	} {
		if v := os.Getenv(env); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				*dst = n
			}
		}
	}
}
