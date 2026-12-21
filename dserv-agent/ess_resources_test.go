package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type resourceFixture struct {
	reg   *ESSRegistry
	store *ESSResources
	srv   *httptest.Server
	token string
}

func newResourceFixture(t *testing.T) *resourceFixture {
	t.Helper()
	reg := newTestRegistry(t)
	t.Cleanup(func() { reg.Close() })
	store, err := NewESSResources(reg, filepath.Join(t.TempDir(), "resources"))
	if err != nil {
		t.Fatalf("NewESSResources: %v", err)
	}
	store.MinFree = 0
	if _, err := reg.CreateSystem(&ESSSystem{Workgroup: "wg", Name: "planko", Version: "main", UpdatedBy: "t"}); err != nil {
		t.Fatalf("CreateSystem: %v", err)
	}
	tok, _, err := store.CreateToken("wg", "test")
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	mux := http.NewServeMux()
	store.RegisterHandlers(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &resourceFixture{reg: reg, store: store, srv: srv, token: tok}
}

func (f *resourceFixture) do(t *testing.T, method, path, token string, body []byte, hdr map[string]string) (int, map[string]interface{}) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func sumHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestResourcePublishNeedsWorkgroupToken(t *testing.T) {
	f := newResourceFixture(t)
	other, _, _ := f.store.CreateToken("otherwg", "")
	path := "/api/v1/ess/resource/wg/planko/ricochet/bank.dgz"
	for _, tok := range []string{"", "essr_wrong", other} {
		if code, _ := f.do(t, "PUT", path, tok, []byte("x"), nil); code != 401 {
			t.Errorf("token %q: code %d, want 401", tok, code)
		}
	}
	if code, _ := f.do(t, "PUT", path, f.token, []byte("x"), nil); code != 200 {
		t.Fatalf("valid token: code %d", code)
	}

	// a revoked token stops working
	toks, _ := f.store.ListTokens("wg")
	if err := f.store.RevokeToken(toks[0].ID); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.do(t, "PUT", path, f.token, []byte("y"), nil); code != 401 {
		t.Errorf("revoked token: code %d, want 401", code)
	}
}

func TestResourcePublishGetListBlob(t *testing.T) {
	f := newResourceFixture(t)
	data := bytes.Repeat([]byte("trial bank "), 5000)
	sum := sumHex(data)

	code, out := f.do(t, "PUT", "/api/v1/ess/resource/wg/planko/ricochet/matched.dgz?by=adit&comment=first&meta="+
		`%7B%22seed%22%3A1729%7D`, f.token, data, map[string]string{"X-Content-SHA256": sum})
	if code != 200 {
		t.Fatalf("publish: %d %v", code, out)
	}
	res := out["resource"].(map[string]interface{})
	if res["sha256"] != sum || int(res["size"].(float64)) != len(data) || res["kind"] != "data" {
		t.Errorf("published resource = %v", res)
	}
	if m, _ := json.Marshal(res["meta"]); string(m) != `{"seed":1729}` {
		t.Errorf("meta = %s", m)
	}

	// the blob is on disk, read-only, under its hash
	st, err := os.Stat(f.store.BlobPath(sum))
	if err != nil || st.Size() != int64(len(data)) {
		t.Fatalf("blob on disk: %v %v", st, err)
	}

	code, out = f.do(t, "GET", "/api/v1/ess/resources/wg/planko", "", nil, nil)
	if code != 200 || len(out["resources"].([]interface{})) != 1 {
		t.Fatalf("list: %d %v", code, out)
	}
	if int(out["usage"].(float64)) != len(data) {
		t.Errorf("usage = %v, want %d", out["usage"], len(data))
	}

	// the bytes, whole and by range
	resp, err := http.Get(f.srv.URL + "/api/v1/ess/blob/" + sum)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, data) || !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("blob GET: %d bytes, headers %v", len(got), resp.Header)
	}
	req, _ := http.NewRequest("GET", f.srv.URL+"/api/v1/ess/blob/"+sum, nil)
	req.Header.Set("Range", "bytes=6-10")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || string(got) != "bank " {
		t.Errorf("range GET: %d %q", resp.StatusCode, got)
	}

	if code, _ := f.do(t, "GET", "/api/v1/ess/blob/"+strings.Repeat("0", 64), "", nil, nil); code != 404 {
		t.Errorf("missing blob: %d", code)
	}
	if code, _ := f.do(t, "GET", "/api/v1/ess/blob/../../etc/passwd", "", nil, nil); code != 404 {
		t.Errorf("bad blob path: %d", code)
	}
}

func TestResourceRepublishKeepsHistoryAndBlobs(t *testing.T) {
	f := newResourceFixture(t)
	path := "/api/v1/ess/resource/wg/planko/_/worlds.dgz"
	v1, v2 := []byte("version one"), []byte("version two!")
	f.do(t, "PUT", path, f.token, v1, nil)
	f.do(t, "PUT", path, f.token, v2, nil)
	f.do(t, "PUT", path, f.token, v1, nil) // back to v1: no new bytes

	r, _ := f.store.Get("wg", "planko", "", "worlds.dgz")
	if r == nil || r.SHA256 != sumHex(v1) {
		t.Fatalf("current = %+v, want v1", r)
	}
	hist, _ := f.store.History("wg", "planko", "", "worlds.dgz")
	if len(hist) != 3 || hist[1].SHA256 != sumHex(v2) {
		t.Errorf("history = %+v", hist)
	}
	if used, _ := f.store.Usage("wg"); used != int64(len(v1)+len(v2)) {
		t.Errorf("usage = %d, want %d (each blob once)", used, len(v1)+len(v2))
	}

	// delete drops the name, keeps blobs and history
	if code, _ := f.do(t, "DELETE", path+"?by=t", "", nil, nil); code != 401 {
		t.Errorf("delete without token: %d", code)
	}
	if code, _ := f.do(t, "DELETE", path+"?by=t", f.token, nil, nil); code != 200 {
		t.Errorf("delete: %d", code)
	}
	if r, _ := f.store.Get("wg", "planko", "", "worlds.dgz"); r != nil {
		t.Errorf("deleted resource still current: %+v", r)
	}
	for _, b := range [][]byte{v1, v2} {
		if _, err := os.Stat(f.store.BlobPath(sumHex(b))); err != nil {
			t.Errorf("blob removed by delete: %v", err)
		}
	}
	code, out := f.do(t, "GET", path+"?history=1", "", nil, nil)
	if code != 200 || len(out["history"].([]interface{})) != 4 {
		t.Errorf("history after delete: %d %v", code, out)
	}
}

func TestResourceLimits(t *testing.T) {
	f := newResourceFixture(t)
	f.store.MaxBytes = 100
	f.store.Quota = 150
	path := "/api/v1/ess/resource/wg/planko/ricochet/"

	if code, out := f.do(t, "PUT", path+"big", f.token, make([]byte, 101), nil); code != 413 {
		t.Errorf("over the file cap: %d %v", code, out)
	}
	if code, _ := f.do(t, "PUT", path+"a", f.token, bytes.Repeat([]byte("a"), 100), nil); code != 200 {
		t.Errorf("at the file cap: %d", code)
	}
	if code, out := f.do(t, "PUT", path+"b", f.token, bytes.Repeat([]byte("b"), 60), nil); code != 413 ||
		!strings.Contains(out["error"].(string), "quota") {
		t.Errorf("over the quota: %d %v", code, out)
	}
	// the same bytes again under another name cost nothing
	aa := bytes.Repeat([]byte("a"), 100)
	if code, _ := f.do(t, "PUT", path+"a-copy", f.token, aa, map[string]string{"X-Content-SHA256": sumHex(aa)}); code != 200 {
		t.Errorf("deduplicated publish refused: %d", code)
	}
	// the refused uploads left nothing behind
	if entries, _ := os.ReadDir(f.store.tmpDir()); len(entries) != 0 {
		t.Errorf("temp files left: %d", len(entries))
	}
}

func TestResourceChecksAndNames(t *testing.T) {
	f := newResourceFixture(t)
	code, out := f.do(t, "PUT", "/api/v1/ess/resource/wg/planko/ricochet/x", f.token, []byte("abc"),
		map[string]string{"X-Content-SHA256": strings.Repeat("0", 64)})
	if code != 400 || !strings.Contains(out["error"].(string), "corrupted") {
		t.Errorf("hash mismatch: %d %v", code, out)
	}
	if r, _ := f.store.Get("wg", "planko", "ricochet", "x"); r != nil {
		t.Errorf("a corrupted upload was published")
	}
	if code, _ := f.do(t, "PUT", "/api/v1/ess/resource/wg/nosuch/ricochet/x", f.token, []byte("abc"), nil); code != 404 {
		t.Errorf("unknown system: %d", code)
	}
	for _, bad := range []string{".hidden", "a%2Fb", "-x"} {
		if code, _ := f.do(t, "PUT", "/api/v1/ess/resource/wg/planko/ricochet/"+bad, f.token, []byte("abc"), nil); code != 400 {
			t.Errorf("name %q: %d, want 400", bad, code)
		}
	}
	if code, _ := f.do(t, "PUT", "/api/v1/ess/resource/wg/planko/ricochet/x?kind=video", f.token, []byte("abc"), nil); code != 400 {
		t.Errorf("bad kind accepted")
	}
	if code, _ := f.do(t, "PUT", "/api/v1/ess/resource/wg/planko/ricochet/x?meta=notjson", f.token, []byte("abc"), nil); code != 400 {
		t.Errorf("bad meta accepted")
	}
}
