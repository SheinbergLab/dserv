package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScriptFilename(t *testing.T) {
	for _, c := range []struct{ protocol, stype, want string }{
		{"", "system", "planko.tcl"},
		{"", "extract", "planko_extract.tcl"},
		{"", "analyze", "planko_analyze.tcl"},
		{"", "viewer", "planko_viewer.js"},
		{"", "hits.bank", "planko_hits.bank.tcl"}, // was planko.tcl
		{"bounce", "protocol", "bounce.tcl"},
		{"bounce", "loaders", "bounce_loaders.tcl"},
		{"bounce", "viewer", "bounce_viewer.js"},
		{"bounce", "standard.bank", "bounce_standard.bank.tcl"},
	} {
		if got := scriptFilename("planko", c.protocol, c.stype); got != c.want {
			t.Errorf("scriptFilename(planko, %q, %q) = %q, want %q", c.protocol, c.stype, got, c.want)
		}
	}
}

// Through the HTTP handler, as clients save.
func TestSaveSystemLevelScripts(t *testing.T) {
	reg := newTestRegistry(t)
	sysID, err := reg.CreateSystem(&ESSSystem{Workgroup: "wg", Name: "planko", Version: "main", UpdatedBy: "t"})
	if err != nil {
		t.Fatalf("CreateSystem: %v", err)
	}
	put := func(stype, content, expected string) (int, string) {
		body, _ := json.Marshal(SaveScriptRequest{Content: content, ExpectedChecksum: expected, UpdatedBy: "t"})
		w := httptest.NewRecorder()
		reg.handleScript(w, httptest.NewRequest(http.MethodPut,
			"/api/v1/ess/script/wg/planko/_/"+stype, strings.NewReader(string(body))))
		return w.Code, w.Body.String()
	}
	system := func() string {
		s, err := reg.GetScript(sysID, "", "system")
		if err != nil || s == nil {
			t.Fatalf("GetScript: %v %v", s, err)
		}
		return s.Content
	}

	// A new system: the scaffold's script, then the real one over it, both
	// saved without an expected checksum.
	for _, c := range []string{"scaffold", "real"} {
		if code, b := put("system", c, ""); code != 200 {
			t.Fatalf("save %q: %d %s", c, code, b)
		}
	}
	// From then on a save has to say what it replaces.
	if code, b := put("system", "a build script", ""); code != 409 || !strings.Contains(b, "conflict") {
		t.Errorf("blind overwrite of the system script: %d %s, want 409 conflict", code, b)
	}
	if got := system(); got != "real" {
		t.Errorf("system script is now %q", got)
	}
	if code, b := put("system", "real", ""); code != 200 {
		t.Errorf("saving the same content again: %d %s", code, b)
	}
	if code, b := put("system", "edited", computeChecksum("real")); code != 200 {
		t.Errorf("a normal edit: %d %s", code, b)
	}

	if code, b := put("hits.bank", "a build script", ""); code != 200 {
		t.Fatalf("build script: %d %s", code, b)
	}
	m, err := reg.GetManifest("wg", "planko", "main")
	if err != nil || !m.SystemScripts {
		t.Fatalf("manifest: %+v %v, want systemScripts", m, err)
	}
	names := map[string]string{}
	for _, s := range m.Scripts {
		names[s.Type] = s.Filename
	}
	if names["system"] != "planko.tcl" || names["hits.bank"] != "planko_hits.bank.tcl" {
		t.Errorf("filenames = %v", names)
	}
	if got := system(); got != "edited" {
		t.Errorf("system script is now %q", got)
	}
}
