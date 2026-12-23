package main

import (
	"testing"
	"time"
)

func (f *retiredFixture) textDates() int {
	f.t.Helper()
	var n int
	if err := f.reg.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM ess_systems WHERE 'text' IN (typeof(forked_at), typeof(created_at), typeof(updated_at))) +
		(SELECT COUNT(*) FROM ess_scripts WHERE typeof(updated_at) = 'text') +
		(SELECT COUNT(*) FROM ess_script_history WHERE typeof(saved_at) = 'text')`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// Everything a rig or the web page reads still works after each step.
func TestSandboxRoundTrip(t *testing.T) {
	f := newRetiredFixture(t)
	f.save(200, "script/wg/planko/p/protocol", "v1")
	body := func(from, to string) map[string]string {
		return map[string]string{"fromVersion": from, "toVersion": to, "username": "t"}
	}
	for _, step := range []struct {
		action, from, to string
	}{
		{"create", "main", "dev"}, {"promote", "dev", "main"}, {"sync", "main", "dev"}, {"promote", "dev", "v2"},
	} {
		f.want(200, "POST", "sandbox/wg/planko/"+step.action, "", body(step.from, step.to))
		if n := f.textDates(); n != 0 {
			t.Errorf("%s: %d rows with text dates", step.action, n)
		}
		for _, path := range []string{"manifest/wg", "manifest/wg/planko", "manifest/wg/planko?version=dev",
			"systems?workgroup=wg", "script/wg/planko/p/protocol"} {
			if code, out := f.call("GET", path, "", nil); code != 200 {
				t.Errorf("after %s: GET %s: %d %v", step.action, path, code, out)
			}
		}
	}

	versions, _ := f.want(200, "GET", "sandbox/wg/planko/versions", "", nil)["versions"].([]interface{})
	if len(versions) != 3 {
		t.Fatalf("versions %v, want main, dev and v2", versions)
	}
	first := versions[0].(map[string]interface{})
	at, err := time.Parse(time.RFC3339, first["updatedAt"].(string))
	if first["version"] != "main" || err != nil || time.Since(at) > time.Minute || time.Since(at) < -time.Minute {
		t.Errorf("first version %v", first)
	}
}

// Rows an older agent wrote are repaired when the registry opens.
func TestRepairTextDates(t *testing.T) {
	f := newRetiredFixture(t)
	f.save(200, "script/wg/planko/p/protocol", "v1")
	at := time.Date(2026, 12, 23, 12, 36, 26, 565213000, time.FixedZone("EST", -5*3600))
	for _, q := range []string{
		`UPDATE ess_systems SET forked_at = ?1, created_at = ?1, updated_at = ?1`,
		`UPDATE ess_scripts SET updated_at = ?1`,
		`INSERT INTO ess_script_history (script_id, content, checksum, saved_at, saved_by) VALUES (1, 'c', 's', ?1, 't')`,
	} {
		if _, err := f.reg.db.Exec(q, at); err != nil {
			t.Fatal(err)
		}
	}
	if f.textDates() != 3 {
		t.Fatal("the fixture does not reproduce the old rows")
	}
	for i := 0; i < 2; i++ {
		if err := f.reg.migrate(); err != nil {
			t.Fatal(err)
		}
		if n := f.textDates(); n != 0 {
			t.Fatalf("%d rows left", n)
		}
	}
	sys, err := f.reg.GetSystem("wg", "planko", "main")
	if err != nil || sys.UpdatedAt.Unix() != at.Unix() || sys.CreatedAt.Unix() != at.Unix() {
		t.Errorf("system %+v %v, want %d", sys, err, at.Unix())
	}
	var saved int64
	if err := f.reg.db.QueryRow(`SELECT saved_at FROM ess_script_history WHERE saved_by = 't' ORDER BY id DESC`).Scan(&saved); err != nil || saved != at.Unix() {
		t.Errorf("history saved_at %d %v", saved, err)
	}
}
