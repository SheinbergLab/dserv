package main

import (
	"reflect"
	"testing"
)

// uaStatus builds a ComponentStatus for plan tests: installed with an update and an
// asset unless the caller says otherwise.
func uaStatus(id string, mods ...func(*ComponentStatus)) ComponentStatus {
	s := ComponentStatus{
		Component:   Component{ID: id, Name: id},
		Installed:   true,
		UpdateAvail: true,
		Assets:      []string{id + "_1.0_arm64.deb"},
	}
	if id == agentComponentID {
		s.Component.FollowsComponent = "dserv"
	}
	for _, m := range mods {
		m(&s)
	}
	return s
}

func uaNotInstalled(s *ComponentStatus) { s.Installed, s.UpdateAvail = false, false }
func uaCurrent(s *ComponentStatus)      { s.UpdateAvail = false }
func uaNoAssets(s *ComponentStatus)     { s.Assets = nil }
func uaMigrating(s *ComponentStatus)    { s.Migrating = true }

func updateAllIDs(plan []ComponentStatus) []string {
	out := []string{}
	for _, s := range plan {
		out = append(out, s.Component.ID)
	}
	return out
}

func TestUpdateAllPlanOrder(t *testing.T) {
	// Roster order as components.json has it, which is not install order.
	statuses := []ComponentStatus{
		uaStatus("stim2-render"), uaStatus("dlsh"), uaStatus("dserv-camera"), uaStatus("dserv"),
		uaStatus("stim2"), uaStatus("dlsh-interp"), uaStatus("custom-thing"),
	}
	got := updateAllIDs(updateAllPlan(statuses))
	want := []string{"dlsh", "dlsh-interp", "dserv", "stim2", "dserv-camera", "stim2-render", "custom-thing"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

func TestUpdateAllPlanSkipsUninstalled(t *testing.T) {
	statuses := []ComponentStatus{
		uaStatus("dlsh"), uaStatus("dserv"), uaStatus("stim2"),
		uaStatus("dserv-camera", uaNotInstalled), uaStatus("stim2-render", uaNotInstalled),
	}
	got := updateAllIDs(updateAllPlan(statuses))
	want := []string{"dlsh", "dserv", "stim2"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("plan = %v, want %v", got, want)
	}
}

func TestUpdateAllPlanSkipsCurrentNoAssetsMigrating(t *testing.T) {
	statuses := []ComponentStatus{
		uaStatus("dlsh", uaCurrent), uaStatus("dserv", uaNoAssets), uaStatus("stim2"),
		uaStatus(agentComponentID, uaMigrating),
	}
	got := updateAllIDs(updateAllPlan(statuses))
	want := []string{"stim2"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("plan = %v, want %v", got, want)
	}
}

func TestUpdateAllPlanAgent(t *testing.T) {
	cases := []struct {
		name     string
		statuses []ComponentStatus
		want     []string
	}{
		{
			// dserv's install schedules the agent migration.
			name:     "dserv has an update",
			statuses: []ComponentStatus{uaStatus(agentComponentID), uaStatus("dserv"), uaStatus("dlsh")},
			want:     []string{"dlsh", "dserv"},
		},
		{
			// A display box: no dserv, so the agent updates itself, last.
			name:     "dserv not installed",
			statuses: []ComponentStatus{uaStatus(agentComponentID), uaStatus("dserv", uaNotInstalled), uaStatus("stim2"), uaStatus("custom-thing")},
			want:     []string{"stim2", "custom-thing", agentComponentID},
		},
		{
			// The migration failed earlier: dserv is current, the agent lags.
			name:     "dserv current",
			statuses: []ComponentStatus{uaStatus(agentComponentID), uaStatus("dserv", uaCurrent), uaStatus("dlsh")},
			want:     []string{"dlsh", agentComponentID},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := updateAllIDs(updateAllPlan(c.statuses))
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("plan = %v, want %v", got, c.want)
			}
		})
	}
}

func TestServicesToStopFor(t *testing.T) {
	all := []Component{
		{ID: "dlsh"},
		{ID: "dlsh-interp", Depends: []string{"dlsh"}},
		{ID: "dserv", Service: "dserv", Depends: []string{"dlsh"}},
		{ID: "stim2", Service: "stim2", Depends: []string{"dlsh"}},
		{ID: "dserv-camera", Depends: []string{"dserv"}},
		{ID: "stim2-render", Service: "stim2-render", Depends: []string{"dserv", "stim2", "dlsh-interp"}},
	}
	got := servicesToStopFor(all, []string{"dlsh", "dserv", "stim2-render"})
	want := []string{"dserv", "stim2", "stim2-render"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("services = %v, want %v", got, want)
	}
	if got := servicesToStopFor(all, []string{"dserv-camera"}); len(got) != 0 {
		t.Errorf("dserv-camera alone stops %v, want nothing", got)
	}
}
