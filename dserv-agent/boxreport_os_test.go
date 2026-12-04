package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Pending OS updates on the fleet page: the agent condenses its check into
// the box report, the registry keeps it, and the fleet table shows it.

func TestSummarizeOS(t *testing.T) {
	if summarizeOS(nil, SystemInfo{}) != nil {
		t.Fatal("no apt: no OS section")
	}
	age := 421
	pkgs, _, held := parseAptSim(aptSimSample)
	checked := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	st := &OSUpdateState{
		Check:  &OSCheck{Checked: checked, Packages: pkgs, Held: held, Warnings: []string{"W: x"}},
		Reboot: "kernel 6.12.25+rpt-rpi-2712 is installed; 6.6.51+rpt-rpi-2712 is running",
	}
	s := summarizeOS(st, SystemInfo{Kernel: "6.6.51+rpt-rpi-2712", KernelAgeDays: &age})
	if s.Pending != 4 || !s.Checked.Equal(checked) || !s.Stale || s.Reboot == "" || s.Kernel == "" || *s.KernelAgeDays != 421 {
		t.Errorf("summary = %+v", s)
	}
	if strings.Join(s.Notes, ",") != "system,graphics,kernel" {
		t.Errorf("notes = %v (in the check's order, each once)", s.Notes)
	}
	// Never checked: no count, no date.
	s = summarizeOS(&OSUpdateState{Running: "check"}, SystemInfo{})
	if s.Pending != 0 || !s.Checked.IsZero() || s.Running != "check" {
		t.Errorf("unchecked summary = %+v", s)
	}
}

func TestOSCellHTML(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	cell := func(o *OSSummary) string { return osCellHTML(&BoxReport{OS: o}, now) }
	for _, c := range []struct {
		name string
		o    *OSSummary
		want []string
		not  []string
	}{
		{"no apt", nil, []string{"—"}, []string{"pending"}},
		{"never checked", &OSSummary{}, []string{"not checked"}, []string{"pending", "up to date"}},
		{"pending", &OSSummary{Pending: 12, Notes: []string{"kernel", "graphics"}, Checked: now.Add(-3 * time.Hour)},
			[]string{"<strong>12</strong> pending", "(kernel, graphics)", "3h ago", "#71767b"}, []string{"up to date", "reboot"}},
		{"up to date", &OSSummary{Checked: now.Add(-40 * time.Minute)}, []string{"up to date", "40m ago"}, []string{"pending"}},
		{"old check", &OSSummary{Pending: 1, Checked: now.Add(-10 * 24 * time.Hour)}, []string{"10d ago", "#fbbf24\" title=\"checked"}, nil},
		{"stale lists", &OSSummary{Checked: now.Add(-time.Hour), Stale: true}, []string{"†"}, nil},
		{"upgrading", &OSSummary{Running: "upgrade", Pending: 5, Checked: now}, []string{"upgrading…"}, []string{"pending", "ago"}},
		{"checking, never checked", &OSSummary{Running: "check"}, []string{"checking…"}, []string{"not checked"}},
		{"failed", &OSSummary{Failed: true, Pending: 5, Checked: now}, []string{"upgrade failed", "<strong>5</strong> pending"}, nil},
		{"reboot", &OSSummary{Checked: now, Reboot: `kernel "x" <b>`}, []string{"reboot needed", "&#34;x&#34; &lt;b&gt;"}, []string{"<b>"}},
		{"kernel title", &OSSummary{Checked: now, Kernel: "6.6.51", KernelAgeDays: func() *int { n := 421; return &n }()},
			[]string{`title="kernel 6.6.51, built 421 days ago"`}, nil},
	} {
		got := cell(c.o)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: lacks %q:\n%s", c.name, w, got)
			}
		}
		for _, n := range c.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: has %q:\n%s", c.name, n, got)
			}
		}
	}
}

func TestFleetTableOSColumn(t *testing.T) {
	reports := []*BoxReport{
		{Hostname: "rig1", ReceivedAt: time.Now(), OS: &OSSummary{Pending: 3, Checked: time.Now().Add(-time.Hour)}},
		{Hostname: "macbook", ReceivedAt: time.Now()},
	}
	table, n := fleetTableHTML(nil, reports)
	if n != 2 || !strings.Contains(table, "<th>OS</th>") || !strings.Contains(table, "<strong>3</strong> pending") {
		t.Errorf("fleet table:\n%s", table)
	}
	// Every row has as many cells as the header.
	head := strings.Count(table, "<th>")
	for _, row := range strings.Split(table, "<tr>")[2:] {
		if c := strings.Count(row, "<td"); c != head {
			t.Errorf("row has %d cells, header %d:\n%s", c, head, row)
		}
	}
}

// The registry keeps the OS section as sent, and a full report stays far
// under its 64 KB limit.
func TestBoxReportCarriesOS(t *testing.T) {
	age := 30
	pkgs, _, _ := parseAptSim(aptSimSample)
	r := BoxReport{Hostname: "ostest-rig", Workgroup: "ostest-wg",
		OS: summarizeOS(&OSUpdateState{Check: &OSCheck{Checked: time.Now(), Packages: pkgs}}, SystemInfo{Kernel: "6.6", KernelAgeDays: &age})}
	body, _ := json.Marshal(r)
	if len(body) > 4096 {
		t.Errorf("report is %d bytes", len(body))
	}
	a := &Agent{}
	rec := httptest.NewRecorder()
	a.handleBoxReport(rec, httptest.NewRequest("POST", "/api/v1/boxes/report", bytes.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("report: %d %s", rec.Code, rec.Body)
	}
	got := getBoxReports("ostest-wg")
	if len(got) != 1 || got[0].OS == nil || got[0].OS.Pending != 4 || len(got[0].OS.Notes) != 3 {
		t.Errorf("stored = %+v", got)
	}
}
