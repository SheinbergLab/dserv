package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
)

// The registry stores scripts and shared libs, and every rig in a workgroup
// pulls all of them: a system's whole content in one sync request, the
// workgroup's in one export. Nothing stopped a push of generated data. On
// 2026-12-20 five trial-bank files (planko/ricochet *_worldbank.tcl, up to
// 88 MB each, 207 MB together) took the registry database from 34 to 265 MB,
// the export to 164 MB, and made planko's sync fail on every rig. So a
// script or lib over the limit is refused at the save.
//
// 2 MB is many times the largest real script (the biggest lib was 0.4 MB).
// ESS_MAX_SCRIPT_BYTES (in /etc/dserv-agent/env) overrides it.
const defaultMaxScriptBytes = 2 << 20

var maxScriptBytes = defaultMaxScriptBytes

func init() {
	if v := os.Getenv("ESS_MAX_SCRIPT_BYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxScriptBytes = n
		}
	}
}

// ScriptTooLargeError is a save refused for size. Handlers answer it with 413
// and its message, which dservctl and the ESS sync page show as given.
type ScriptTooLargeError struct {
	What  string
	Size  int
	Limit int
}

func (e *ScriptTooLargeError) Error() string {
	return fmt.Sprintf("%s is %s, over the registry's %s limit for a script or lib. "+
		"Generated data (trial banks, precomputed worlds) does not belong in the registry: "+
		"generate it where it is used, or keep it beside the system on the rig without pushing it",
		e.What, megabytes(e.Size), megabytes(e.Limit))
}

func megabytes(n int) string {
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// checkContentSize refuses content over the limit. what names it in the error.
func checkContentSize(what, content string) error {
	if len(content) > maxScriptBytes {
		return &ScriptTooLargeError{What: what, Size: len(content), Limit: maxScriptBytes}
	}
	return nil
}

// limitSaveBody caps a save request's body before it is decoded, so an
// oversized push is not read whole into memory first. JSON escaping can
// grow content (a \u00XX escape is six bytes for one), hence the headroom;
// the exact check is checkContentSize on the decoded content.
func limitSaveBody(w http.ResponseWriter, req *http.Request) {
	req.Body = http.MaxBytesReader(w, req.Body, int64(maxScriptBytes)*6+64*1024)
}

// writeTooLarge answers err with 413 when it is a size refusal, from either
// the body cap or checkContentSize, and reports whether it did.
func writeTooLarge(w http.ResponseWriter, err error) bool {
	var tooLarge *ScriptTooLargeError
	if errors.As(err, &tooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": tooLarge.Error()})
		return true
	}
	var maxBytes *http.MaxBytesError
	if errors.As(err, &maxBytes) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf(
			"request body over %s: the registry stores scripts and libs up to %s",
			megabytes(int(maxBytes.Limit)), megabytes(maxScriptBytes))})
		return true
	}
	return false
}
