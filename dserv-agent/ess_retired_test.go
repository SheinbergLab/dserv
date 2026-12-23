package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type retiredFixture struct {
	*resourceFixture
	t *testing.T
}

// The registry's own routes on top of the resource fixture's token.
func newRetiredFixture(t *testing.T) *retiredFixture {
	f := newResourceFixture(t)
	f.srv.Close()
	mux := http.NewServeMux()
	f.reg.RegisterHandlers(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return &retiredFixture{f, t}
}

func (f *retiredFixture) call(method, path, token string, body interface{}) (int, map[string]interface{}) {
	f.t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	return f.do(f.t, method, "/api/v1/ess/"+path, token, b, nil)
}

func (f *retiredFixture) want(code int, method, path, token string, body interface{}) map[string]interface{} {
	f.t.Helper()
	got, out := f.call(method, path, token, body)
	if got != code {
		f.t.Fatalf("%s %s: %d %v, want %d", method, path, got, out, code)
	}
	return out
}

func (f *retiredFixture) save(code int, path, content string) map[string]interface{} {
	f.t.Helper()
	return f.want(code, "PUT", path, "", map[string]string{"content": content, "updatedBy": "t"})
}

func retiredPaths(out map[string]interface{}) string {
	var p []string
	list, _ := out["retired"].([]interface{})
	for _, e := range list {
		p = append(p, e.(map[string]interface{})["path"].(string))
	}
	return strings.Join(p, " ")
}

func TestDeletedScriptStaysDeleted(t *testing.T) {
	f := newRetiredFixture(t)
	const s = "script/wg/planko/chain/loaders"
	f.save(200, s, "v1")
	f.save(200, s, "v2")
	f.want(200, "DELETE", s+"?by=david&comment=done+with+it", "", nil)

	out := f.save(410, s, "v2")
	msg := out["error"].(string)
	for _, w := range []string{"planko/chain/chain_loaders.tcl", "david", "done with it", "dservctl retired restore"} {
		if !strings.Contains(msg, w) {
			t.Errorf("refusal %q does not mention %q", msg, w)
		}
	}
	// Its siblings are unaffected.
	f.save(200, "script/wg/planko/chain/variants", "x")

	// Every response a rig syncs from lists it, with both versions' sums.
	for _, c := range []struct {
		method, path string
		body         interface{}
	}{
		{"GET", "retired/wg", nil}, {"GET", "retired/wg?group=planko", nil},
		{"GET", "manifest/wg", nil}, {"GET", "manifest/wg/planko", nil},
		{"POST", "sync/wg/planko", map[string]interface{}{"checksums": map[string]string{}}},
	} {
		out := f.want(200, c.method, c.path, "", c.body)
		if got := retiredPaths(out); got != "planko/chain/chain_loaders.tcl" {
			t.Errorf("%s %s: retired %q", c.method, c.path, got)
			continue
		}
		sums := out["retired"].([]interface{})[0].(map[string]interface{})["sums"].(string)
		if !strings.Contains(sums, sumHex([]byte("v1"))) || !strings.Contains(sums, sumHex([]byte("v2"))) {
			t.Errorf("%s: sums %q lack a version", c.path, sums)
		}
	}
	if got := retiredPaths(f.want(200, "GET", "retired/wg?group=plank", "", nil)); got != "" {
		t.Errorf("another group's list has %q", got)
	}

	// Restoring needs no token, and then it can be saved again.
	f.want(200, "DELETE", "retired/wg?path=planko/chain/chain_loaders.tcl", "", nil)
	f.want(404, "DELETE", "retired/wg?path=planko/chain/chain_loaders.tcl", "", nil)
	f.save(200, s, "v3")
}

func TestDeletedLibStaysDeleted(t *testing.T) {
	f := newRetiredFixture(t)
	f.save(200, "lib/wg/chain/1.0", "lib")
	f.want(200, "DELETE", "lib/wg/chain/1.0", "", nil)
	f.save(410, "lib/wg/chain/1.0", "lib")
	f.save(200, "lib/wg/chain/1.1", "lib")
	if got := retiredPaths(f.want(200, "GET", "libs?workgroup=wg", "", nil)); got != "lib/chain-1.0.tm" {
		t.Errorf("libs list: retired %q", got)
	}
	f.want(404, "DELETE", "lib/wg/chain/9.9", "", nil)
}

func TestDeletingProtocolOrSystemRetiresItsNames(t *testing.T) {
	f := newRetiredFixture(t)
	f.save(200, "script/wg/planko/_/system", "s")
	f.save(200, "script/wg/planko/chain/protocol", "p")
	f.save(200, "script/wg/planko/chain/stim", "p")
	f.want(200, "DELETE", "scaffold/protocol", "", map[string]string{"workgroup": "wg", "system": "planko", "protocol": "chain"})
	if got := retiredPaths(f.want(200, "GET", "retired/wg", "", nil)); got != "planko/chain/chain.tcl planko/chain/chain_stim.tcl" {
		t.Errorf("after the protocol: %q", got)
	}
	f.want(410, "POST", "scaffold/protocol", "", map[string]string{"workgroup": "wg", "system": "planko", "protocol": "chain"})
	f.want(200, "DELETE", "scaffold/system", "", map[string]string{"workgroup": "wg", "system": "planko"})
	if got := retiredPaths(f.want(200, "GET", "retired/wg", "", nil)); !strings.HasSuffix(got, "planko/planko.tcl") {
		t.Errorf("after the system: %q", got)
	}
	f.want(410, "POST", "scaffold/system", "", map[string]string{"workgroup": "wg", "system": "planko", "protocol": "x"})
	if sys, _ := f.reg.GetSystem("wg", "planko", "main"); sys != nil {
		t.Error("a refused scaffold left the system behind")
	}
}

func TestRetiredPattern(t *testing.T) {
	f := newRetiredFixture(t)
	const pat = "planko/ricochet/*_worldbank.tcl"
	body := map[string]interface{}{"path": pat, "reason": "use resources", "by": "david"}
	f.want(401, "POST", "retired/wg", "", body)
	f.want(401, "POST", "retired/other", f.token, body)

	// Not while the registry has something it would catch.
	f.save(200, "script/wg/planko/ricochet/a_worldbank", "bank")
	if m := f.want(400, "POST", "retired/wg", f.token, body)["error"].(string); !strings.Contains(m, "ricochet_a_worldbank.tcl") {
		t.Errorf("refusal %q does not name the file", m)
	}
	f.want(200, "DELETE", "script/wg/planko/ricochet/a_worldbank", "", nil)
	f.want(200, "POST", "retired/wg", f.token, body)

	// A name never seen before is refused; others are not.
	if m := f.save(410, "script/wg/planko/ricochet/new_worldbank", "bank")["error"].(string); !strings.Contains(m, "resources push") {
		t.Errorf("refusal %q does not say where banks go", m)
	}
	f.save(200, "script/wg/planko/ricochet/loaders", "x")
	f.save(200, "script/wg/planko/other/a_worldbank", "x")

	// Lifting the pattern leaves the deleted name retired.
	esc := url.QueryEscape(pat)
	f.want(401, "DELETE", "retired/wg?path="+esc, "", nil)
	f.want(200, "DELETE", "retired/wg?path="+esc, f.token, nil)
	f.save(200, "script/wg/planko/ricochet/new_worldbank", "bank")
	f.save(410, "script/wg/planko/ricochet/a_worldbank", "bank")
}

func TestRetiredPathByHand(t *testing.T) {
	f := newRetiredFixture(t)
	for _, p := range []string{"*.tcl", "*/x.tcl", "pl*/x.tcl", "planko", "planko/", "a/b/c/d.tcl",
		"planko/../x.tcl", "planko/[a].tcl", "lib/a/b.tm", "planko/x y.tcl", ""} {
		if err := checkRetiredPath(p); err == nil {
			t.Errorf("%q was accepted", p)
		}
	}
	f.want(400, "POST", "retired/wg", f.token, map[string]interface{}{"path": "planko/x.tcl", "sums": []string{"nope"}})
	sum := sumHex([]byte("chain"))
	f.want(200, "POST", "retired/wg", f.token, map[string]interface{}{"path": "planko/chain/chain.tcl", "sums": []string{sum}})
	// Again without sums: the known ones are kept.
	f.want(200, "POST", "retired/wg", f.token, map[string]interface{}{"path": "planko/chain/chain.tcl"})
	list, err := f.reg.ListRetired("wg", "")
	if err != nil || len(list) != 1 || list[0].Sums != sum || list[0].Pattern {
		t.Errorf("list %+v %v", list, err)
	}
}

func TestSandboxesAndRetiredNames(t *testing.T) {
	f := newRetiredFixture(t)
	f.save(200, "script/wg/planko/chain/protocol", "p")
	f.save(200, "script/wg/planko/keep/protocol", "k")
	f.want(200, "POST", "sandbox/wg/planko/create", "", map[string]string{"fromVersion": "main", "toVersion": "dev", "username": "t"})

	// Deleting a sandbox retires nothing.
	f.want(200, "POST", "sandbox/wg/planko/create", "", map[string]string{"fromVersion": "main", "toVersion": "tmp", "username": "t"})
	f.want(200, "DELETE", "sandbox/wg/planko/tmp", "", nil)
	if got := retiredPaths(f.want(200, "GET", "retired/wg", "", nil)); got != "" {
		t.Errorf("deleting a sandbox retired %q", got)
	}

	// The sandbox handlers store dates as text, which nothing can read back
	// (a bug of their own); put integers there so the rest can be tested.
	fixDates := func() {
		for _, q := range []string{
			`UPDATE ess_systems SET created_at = 0, updated_at = 0, forked_at = NULL`,
			`UPDATE ess_scripts SET updated_at = 0`} {
			if _, err := f.reg.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
	fixDates()

	// A sandbox from before the delete cannot carry the script back.
	f.want(200, "DELETE", "script/wg/planko/chain/protocol", "", nil)
	code, _ := f.call("POST", "sandbox/wg/planko/promote", "", map[string]string{"fromVersion": "dev", "toVersion": "main", "username": "t"})
	if code != 410 {
		t.Errorf("promotion: %d, want 410", code)
	}
	main, _ := f.reg.GetSystem("wg", "planko", "main")
	if s, _ := f.reg.GetScript(main.ID, "keep", "protocol"); s == nil {
		t.Error("the refused promotion emptied main")
	}
	f.want(200, "DELETE", "retired/wg?path=planko/chain/chain.tcl", "", nil)
	f.want(200, "POST", "sandbox/wg/planko/promote", "", map[string]string{"fromVersion": "dev", "toVersion": "main", "username": "t"})
}
