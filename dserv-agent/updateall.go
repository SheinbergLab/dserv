package main

// Update all: the panel's one-click "bring every installed component up to
// date", sequenced here rather than in the browser.
//
// The browser cannot do it. dserv's postinst arms dserv-agent-migrate, which
// fires ~20 s later and ALWAYS restarts the agent -- and every install runs as
// a child of the agent, so a stim2-render or dserv-camera install that is in
// flight at that moment dies with it, mid-apt. Those two depend on dserv, so
// they necessarily come after it. Running the whole batch in one goroutine
// lets us pause that timer right after dserv installs and re-arm it once the
// rest is done: the agent still migrates and restarts, just last.

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
)

// updateAllOrder is the install order: shared runtime first, then what
// depends on it. It matches the panel's sortComponentsForDisplay except that
// dserv-camera, which depends on dserv, is placed explicitly after it.
var updateAllOrder = []string{
	"dlsh", "dlsh-interp", "dserv", "stim2", "dserv-camera", "stim2-render", agentComponentID,
}

const (
	agentMigrateUnit   = "dserv-agent-migrate"
	agentMigrateScript = "/var/lib/dserv/agent-migrate.sh"
)

// UpdateAllItem is one entry of the plan as the panel sees it.
type UpdateAllItem struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	From  string `json:"from"`
	To    string `json:"to"`
	Asset string `json:"asset"`
}

// updateAllPlan picks what Update all installs, in install order. It never
// adds anything that is not already installed.
//
// A follower (the agent, which follows dserv) is left out while its leader
// has an update pending: the leader's install schedules the follower's
// migration. When the leader is current or absent, the follower is updated
// on its own, and goes last, because updating the agent restarts it.
func updateAllPlan(statuses []ComponentStatus) []ComponentStatus {
	byID := make(map[string]ComponentStatus, len(statuses))
	for _, st := range statuses {
		byID[st.Component.ID] = st
	}

	var plan []ComponentStatus
	for _, st := range statuses {
		if !st.Installed || !st.UpdateAvail || len(st.Assets) == 0 || st.Migrating {
			continue
		}
		if leader := st.Component.FollowsComponent; leader != "" {
			if l, ok := byID[leader]; ok && l.Installed && l.UpdateAvail {
				continue
			}
		}
		plan = append(plan, st)
	}

	rank := func(st ComponentStatus) int {
		if st.Component.ID == agentComponentID {
			return len(updateAllOrder) + 1
		}
		for i, id := range updateAllOrder {
			if id == st.Component.ID {
				return i
			}
		}
		return len(updateAllOrder)
	}
	// Stable insertion sort: a handful of items, and unknown IDs keep their
	// roster order among themselves.
	for i := 1; i < len(plan); i++ {
		for j := i; j > 0 && rank(plan[j]) < rank(plan[j-1]); j-- {
			plan[j], plan[j-1] = plan[j-1], plan[j]
		}
	}
	return plan
}

// servicesToStopFor is the agent-side version of the panel's
// getServicesToStop, applied to a whole batch: for each component, the
// services of what depends on it plus its own, de-duplicated in first-seen
// order. stopForInstall later skips any that are absent or not running.
func servicesToStopFor(all []Component, ids []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(svc string) {
		if svc != "" && !seen[svc] {
			seen[svc] = true
			out = append(out, svc)
		}
	}
	for _, id := range ids {
		for _, c := range all {
			for _, dep := range c.Depends {
				if dep == id {
					add(c.Service)
				}
			}
		}
		for _, c := range all {
			if c.ID == id {
				add(c.Service)
			}
		}
	}
	return out
}

// startUpdateAll builds the plan and, if there is anything in it, starts the
// batch. The plan is returned right away so the panel can draw its steps.
func (a *Agent) startUpdateAll() ([]UpdateAllItem, error) {
	if !a.updateAllBusy.CompareAndSwap(false, true) {
		return nil, errors.New("update already running")
	}
	statuses := make([]ComponentStatus, 0, len(a.components))
	for _, comp := range a.components {
		statuses = append(statuses, a.getComponentStatus(comp))
	}
	plan := updateAllPlan(statuses)

	items := make([]UpdateAllItem, 0, len(plan))
	for _, st := range plan {
		items = append(items, UpdateAllItem{
			ID: st.Component.ID, Name: st.Component.Name,
			From: st.CurrentVersion, To: st.LatestVersion, Asset: st.Assets[0],
		})
	}
	if len(plan) == 0 {
		a.updateAllBusy.Store(false)
		return items, nil
	}
	go a.runUpdateAll(plan)
	return items, nil
}

func (a *Agent) runUpdateAll(plan []ComponentStatus) {
	defer a.updateAllBusy.Store(false)

	total := len(plan)
	var updated []string
	// Once dserv is installed the migration restarts the agent whatever
	// happens next, and the panel has to know to reattach.
	dservUpdated, migrationPaused := false, false
	progress := func(stage string, index int, component string) {
		a.broadcast(WSResponse{Type: "update_all_progress", Data: map[string]interface{}{
			"stage": stage, "index": index, "total": total, "component": component,
		}})
	}
	fail := func(component, msg string) {
		log.Printf("update all: %s: %s", component, msg)
		a.broadcast(WSResponse{Type: "update_all_error", Error: msg, Data: map[string]interface{}{
			"component": component, "updated": updated, "agentRestarting": dservUpdated,
		}})
	}

	// The agent is always last in the plan, and is installed by handing off
	// to systemd after everything else (see selfUpdate).
	installs := plan
	var self *ComponentStatus
	if last := plan[len(plan)-1]; a.isSelfComponent(last.Component) {
		self = &last
		installs = plan[:len(plan)-1]
	}

	// Download everything before stopping anything, so a bad link or a dead
	// network leaves every service running.
	type fetched struct {
		comp    Component
		release *ReleaseInfo
		asset   string
		path    string
	}
	var ready []fetched
	defer func() {
		for _, f := range ready {
			os.Remove(f.path)
		}
	}()
	for i, st := range installs {
		progress("downloading", i, st.Component.ID)
		release := a.getLatestRelease(st.Component.Repo)
		if release == nil {
			fail(st.Component.ID, "Failed to get release info for "+st.Component.ID)
			return
		}
		path, err := a.downloadAsset(release, st.Assets[0])
		if err != nil {
			fail(st.Component.ID, err.Error())
			return
		}
		ready = append(ready, fetched{st.Component, release, st.Assets[0], path})
	}

	ids := make([]string, 0, len(installs))
	for _, f := range ready {
		ids = append(ids, f.comp.ID)
	}
	progress("stopping", -1, "")
	stopped, err := stopForInstall(servicesToStopFor(a.components, ids))
	if err != nil {
		restartStopped(stopped)
		fail("", err.Error())
		return
	}

	failedComp, failMsg := "", ""
	for i, f := range ready {
		// A maintainer script may have started a unit we stopped (dserv's
		// postinst restarts dserv); stop it again before the next unpack.
		if i > 0 {
			if _, err := stopForInstall(stopped); err != nil {
				failedComp, failMsg = f.comp.ID, err.Error()
				break
			}
		}
		progress("installing", i, f.comp.ID)
		if err := a.installDownloaded(f.comp, f.release, f.asset, f.path); err != nil {
			failedComp, failMsg = f.comp.ID, err.Error()
			break
		}
		updated = append(updated, f.comp.ID)
		if f.comp.ID == "dserv" {
			dservUpdated = true
			if i < len(ready)-1 {
				if migrationPaused, err = pauseAgentMigration(); err != nil {
					failedComp, failMsg = f.comp.ID, err.Error()
					break
				}
			}
		}
	}

	var notRestarted []string
	if len(stopped) > 0 {
		progress("starting", -1, "")
		notRestarted = restartStopped(stopped)
	}

	// The migration both updates the agent and restarts it to read the
	// component list the new dserv shipped, so it is re-armed even after a
	// later failure. When dserv was the last install it was never paused and
	// its own timer is still counting down.
	var migrateErr error
	if migrationPaused {
		progress("migration", -1, "")
		migrateErr = rearmAgentMigration()
		if migrateErr != nil {
			log.Printf("update all: %v", migrateErr)
			dservUpdated = false // nothing is going to restart the agent now
		}
	}

	if failedComp != "" {
		fail(failedComp, failMsg)
		return
	}
	if len(notRestarted) > 0 {
		fail("", "updated "+strings.Join(updated, ", ")+", but did not restart: "+
			strings.Join(notRestarted, ", ")+" (journalctl -u "+notRestarted[0]+")")
		return
	}
	if migrateErr != nil {
		fail(agentComponentID, migrateErr.Error())
		return
	}

	if self != nil {
		progress("self-update", total-1, self.Component.ID)
		release := a.getLatestRelease(self.Component.Repo)
		if release == nil {
			fail(self.Component.ID, "Failed to get release info for "+self.Component.ID)
			return
		}
		url := assetURL(release, self.Assets[0])
		if url == "" {
			fail(self.Component.ID, "Asset not found: "+self.Assets[0])
			return
		}
		if err := a.selfUpdate(self.Component, url, release.TagName); err != nil {
			fail(self.Component.ID, err.Error())
			return
		}
		updated = append(updated, self.Component.ID)
	}

	a.broadcast(WSResponse{Type: "update_all_complete", Success: true, Data: map[string]interface{}{
		"updated":         updated,
		"agentRestarting": dservUpdated || self != nil,
	}})
}

// pauseAgentMigration stops the timer dserv's postinst just armed, so the
// agent restart it leads to cannot land in the middle of a later install.
// If the migration is already running, the restart is imminent and nothing
// after this point is safe to start. Reports whether a timer was stopped,
// which is what obliges the caller to re-arm it.
func pauseAgentMigration() (bool, error) {
	if unitActive(agentMigrateUnit + ".service") {
		return false, errors.New("the agent migration started before the rest could install; " +
			"run Update all again once the agent has restarted")
	}
	if !unitActive(agentMigrateUnit + ".timer") {
		log.Printf("update all: no %s.timer armed; nothing to pause", agentMigrateUnit)
		return false, nil
	}
	if err := systemctlDo("stop", agentMigrateUnit+".timer"); err != nil {
		return false, fmt.Errorf("could not pause the agent migration, so the rest was not installed: %v", err)
	}
	log.Printf("update all: paused %s.timer", agentMigrateUnit)
	return true, nil
}

// rearmAgentMigration schedules the migration the same way dserv's postinst
// does, but with a short delay because nothing else is left to install.
func rearmAgentMigration() error {
	if _, err := os.Stat(agentMigrateScript); err != nil {
		return fmt.Errorf("agent migration not re-armed: %v", err)
	}
	// --collect normally unloads both units; clear any leftover so the name is free.
	exec.Command("sudo", "systemctl", "reset-failed",
		agentMigrateUnit+".timer", agentMigrateUnit+".service").Run()
	out, err := exec.Command("sudo", "systemd-run", "--collect", "--on-active=5",
		"--unit="+agentMigrateUnit, agentMigrateScript).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("agent migration not re-armed (update dserv-agent by hand): %s", msg)
	}
	log.Printf("update all: re-armed %s (fires in 5s)", agentMigrateUnit)
	return nil
}
