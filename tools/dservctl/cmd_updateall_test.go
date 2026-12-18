package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeAgent answers /api/update-all from a script: each GET returns the next
// state (the last one repeats). A nil-state step is the agent with no run; a
// status-only step (code != 0) is the agent restarting.
type step struct {
	code  int
	state map[string]interface{}
}

type fakeAgent struct {
	mu        sync.Mutex
	gets      []step
	posts     int
	postPath  string
	postReply map[string]interface{}
	legacy    bool // no /api/update-all at all
	compsHits int
}

func (f *fakeAgent) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/components":
		f.compsHits++
		w.Write([]byte("[]"))
	case r.URL.Path == "/api/update-all" && f.legacy:
		http.NotFound(w, r)
	case r.URL.Path == "/api/update-all" && r.Method == "POST":
		f.posts++
		f.postPath = r.URL.String()
		json.NewEncoder(w).Encode(f.postReply)
	case r.URL.Path == "/api/update-all":
		s := f.gets[0]
		if len(f.gets) > 1 {
			f.gets = f.gets[1:]
		}
		if s.code != 0 {
			w.WriteHeader(s.code)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"updateAll": s.state})
	default:
		http.NotFound(w, r)
	}
}

func runFake(t *testing.T, f *fakeAgent, mode string) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	oldPoll, oldLost := updateAllPoll, updateAllUnreachable
	updateAllPoll, updateAllUnreachable = time.Millisecond, 200*time.Millisecond
	defer func() { updateAllPoll, updateAllUnreachable = oldPoll, oldLost }()
	client := &AgentClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
	return runComponentUpdateAll(&Config{}, client, mode)
}

var items = []interface{}{map[string]interface{}{"id": "dserv", "from": "0.62.13", "to": "0.62.14"}}

func run(started, phase, detail string) map[string]interface{} {
	return map[string]interface{}{"mode": "update", "started": started, "running": true, "phase": phase, "detail": detail, "items": items}
}

func done(started, result string) map[string]interface{} {
	return map[string]interface{}{"mode": "update", "started": started, "running": false, "result": result, "error": "apt-get install failed", "items": items}
}

func TestUpdateAllFollowsThroughAgentRestart(t *testing.T) {
	f := &fakeAgent{
		postReply: map[string]interface{}{"components": items},
		gets: []step{
			{state: nil}, // before: no run ever
			{state: run("T1", "fetch", "1/1 dserv.deb")},
			{state: run("T1", "install", "1 packages")},
			{code: 502}, {code: 502}, // the agent restarting
			{state: done("T1", "ok")},
		},
	}
	if rc := runFake(t, f, "update"); rc != 0 {
		t.Fatalf("rc = %d", rc)
	}
	if f.posts != 1 || f.postPath != "/api/update-all" {
		t.Fatalf("posts = %d to %q", f.posts, f.postPath)
	}
}

func TestUpdateAllIgnoresThePreviousRun(t *testing.T) {
	// The last run failed; a GET that lands before the new run's state is
	// written must not report that old failure as this run's result.
	f := &fakeAgent{
		postReply: map[string]interface{}{"components": items},
		gets: []step{
			{state: done("T0", "failed")},
			{state: done("T0", "failed")},
			{state: run("T1", "fetch", "")},
			{state: done("T1", "ok")},
		},
	}
	if rc := runFake(t, f, "update"); rc != 0 {
		t.Fatalf("rc = %d: took the old run's result", rc)
	}
}

func TestUpdateAllAttachesToARunningBatch(t *testing.T) {
	f := &fakeAgent{gets: []step{
		{state: run("T1", "stop", "")},
		{state: run("T1", "install", "")},
		{state: done("T1", "ok")},
	}}
	if rc := runFake(t, f, "update"); rc != 0 {
		t.Fatalf("rc = %d", rc)
	}
	if f.posts != 0 {
		t.Fatalf("started a second run (%d posts)", f.posts)
	}
}

func TestUpdateAllReportsFailure(t *testing.T) {
	f := &fakeAgent{
		postReply: map[string]interface{}{"components": items},
		gets:      []step{{state: nil}, {state: run("T1", "install", "")}, {state: done("T1", "failed")}},
	}
	if rc := runFake(t, f, "update"); rc != 1 {
		t.Fatalf("rc = %d", rc)
	}
	f = &fakeAgent{
		postReply: map[string]interface{}{"components": items},
		gets:      []step{{state: nil}, {state: done("T1", "interrupted")}},
	}
	if rc := runFake(t, f, "update"); rc != 1 {
		t.Fatalf("interrupted: rc = %d", rc)
	}
}

func TestUpdateAllNothingToDo(t *testing.T) {
	f := &fakeAgent{postReply: map[string]interface{}{"components": []interface{}{}}, gets: []step{{state: nil}}}
	if rc := runFake(t, f, "update"); rc != 0 {
		t.Fatalf("rc = %d", rc)
	}
}

func TestUpdateAllGivesUpOnALostAgent(t *testing.T) {
	f := &fakeAgent{
		postReply: map[string]interface{}{"components": items},
		gets:      []step{{state: nil}, {state: run("T1", "agent", "")}, {code: 502}},
	}
	if rc := runFake(t, f, "update"); rc != 1 {
		t.Fatalf("rc = %d", rc)
	}
}

func TestUpdateAllRepair(t *testing.T) {
	f := &fakeAgent{
		postReply: map[string]interface{}{"mode": "repair", "components": []interface{}{}},
		gets: []step{
			{state: nil},
			{state: map[string]interface{}{"mode": "repair", "started": "T1", "running": false, "result": "ok", "repaired": "half configured: dserv"}},
		},
	}
	if rc := runFake(t, f, "repair"); rc != 0 {
		t.Fatalf("rc = %d", rc)
	}
	if f.postPath != "/api/update-all?mode=repair" {
		t.Fatalf("posted to %q", f.postPath)
	}
}

func TestUpdateAllFallsBackOnOldAgents(t *testing.T) {
	f := &fakeAgent{legacy: true}
	if rc := runFake(t, f, "update"); rc != 0 {
		t.Fatalf("rc = %d", rc)
	}
	if f.compsHits == 0 {
		t.Fatal("did not fall back to the one-at-a-time update")
	}
	if rc := runFake(t, &fakeAgent{legacy: true}, "repair"); rc != 1 {
		t.Fatalf("repair on an old agent: rc = %d", rc)
	}
}
