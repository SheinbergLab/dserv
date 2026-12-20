package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// withScriptLimit sets the size limit for one test.
func withScriptLimit(t *testing.T, n int) {
	t.Helper()
	old := maxScriptBytes
	maxScriptBytes = n
	t.Cleanup(func() { maxScriptBytes = old })
}

func TestSaveScriptSizeLimit(t *testing.T) {
	withScriptLimit(t, 1000)
	reg := newTestRegistry(t)
	sysID, err := reg.CreateSystem(&ESSSystem{Workgroup: "wg", Name: "planko", Version: "main", UpdatedBy: "t"})
	if err != nil {
		t.Fatalf("CreateSystem: %v", err)
	}

	ok := &ESSScript{SystemID: sysID, Protocol: "ricochet", Type: "loaders",
		Filename: "ricochet_loaders.tcl", Content: strings.Repeat("x", 1000), UpdatedBy: "t"}
	if err := reg.SaveScript(ok, "", ""); err != nil {
		t.Fatalf("a script at the limit was refused: %v", err)
	}

	big := &ESSScript{SystemID: sysID, Protocol: "ricochet", Type: "loaders",
		Filename: "ricochet_loaders.tcl", Content: strings.Repeat("y", 1001), UpdatedBy: "t"}
	err = reg.SaveScript(big, "", "")
	var tooLarge *ScriptTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("a script over the limit: got %v, want ScriptTooLargeError", err)
	}
	if tooLarge.Size != 1001 || tooLarge.Limit != 1000 || tooLarge.What != "ricochet_loaders.tcl" {
		t.Errorf("error fields = %+v", tooLarge)
	}

	// the refused save left the stored script alone
	got, err := reg.GetScript(sysID, "ricochet", "loaders")
	if err != nil || got == nil {
		t.Fatalf("GetScript: %v %v", got, err)
	}
	if got.Content != ok.Content {
		t.Errorf("stored content changed by a refused save (len %d)", len(got.Content))
	}
}

func TestSaveLibSizeLimit(t *testing.T) {
	withScriptLimit(t, 1000)
	reg := newTestRegistry(t)

	if _, err := reg.SaveLib(&ESSLib{Workgroup: "wg", Name: "chain", Version: "1.0",
		Filename: "chain-1.0.tm", Content: strings.Repeat("x", 1000)}); err != nil {
		t.Fatalf("a lib at the limit was refused: %v", err)
	}
	_, err := reg.SaveLib(&ESSLib{Workgroup: "wg", Name: "bank", Version: "1.0",
		Filename: "bank-1.0.tm", Content: strings.Repeat("x", 1001)})
	var tooLarge *ScriptTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("a lib over the limit: got %v, want ScriptTooLargeError", err)
	}
	if lib, _ := reg.GetLib("wg", "bank", "1.0"); lib != nil {
		t.Errorf("a refused lib was stored")
	}
}

func TestWriteTooLarge(t *testing.T) {
	withScriptLimit(t, 1000)

	// a size refusal from the registry: 413 with the explanation
	rec := httptest.NewRecorder()
	if !writeTooLarge(rec, &ScriptTooLargeError{What: "a.tcl", Size: 2 << 20, Limit: 1000}) {
		t.Fatal("ScriptTooLargeError not handled")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("code = %d, want 413", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "does not belong in the registry") {
		t.Errorf("body = %s", rec.Body.String())
	}

	// a body past the cap, cut off while decoding: 413 too
	body := `{"content":"` + strings.Repeat("z", 1000*6+64*1024+10) + `"}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/ess/script/wg/s/p/t", strings.NewReader(body))
	rec = httptest.NewRecorder()
	limitSaveBody(rec, req)
	var v map[string]string
	err := json.NewDecoder(req.Body).Decode(&v)
	if err == nil {
		t.Fatal("an oversized body decoded")
	}
	if !writeTooLarge(rec, err) || rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: handled=%v code=%d", err, rec.Code)
	}

	// anything else is left to the caller
	if writeTooLarge(httptest.NewRecorder(), errors.New("conflict: script was modified")) {
		t.Error("an unrelated error was answered as 413")
	}
}
