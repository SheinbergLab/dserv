package main

// dservctl components update / repair, through the agent's /api/update-all.
//
// The agent runs the batch in its own systemd unit (dserv-update-all): it
// repairs dpkg if needed, downloads everything before stopping anything,
// installs every .deb in one apt transaction, restarts what it stopped, and
// restarts the agent last. This side only starts it and follows the state the
// agent reports. "Done" is the agent saying the run finished, not a version
// number changing within a time limit, and following survives the agent's own
// restart near the end.
//
// An agent that predates the endpoint answers 404, and update falls back to
// the one-component-at-a-time loop (runComponentUpdateLegacy).

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Vars for the tests.
var (
	updateAllPoll = 2 * time.Second
	// How long the agent may stay unreachable while following. It restarts
	// itself near the end of a run, which takes seconds; minutes means it is
	// not coming back on its own. The run itself carries on regardless.
	updateAllUnreachable = 3 * time.Minute
)

var errNoUpdateAll = errors.New("agent has no /api/update-all")

// updateAllGet reads the agent's current or last run. The returned state is
// nil when there has never been one.
func updateAllGet(client *AgentClient) (map[string]interface{}, error) {
	res, err := client.Get("/api/update-all")
	if err != nil {
		if strings.HasPrefix(err.Error(), "HTTP 404") {
			return nil, errNoUpdateAll
		}
		return nil, err
	}
	st, _ := res["updateAll"].(map[string]interface{})
	return st, nil
}

// runComponentUpdateAll is `components update` (mode "update") and
// `components repair` (mode "repair").
func runComponentUpdateAll(cfg *Config, client *AgentClient, mode string) int {
	what := "Update all"
	if mode == "repair" {
		what = "Repair"
	}

	cur, err := updateAllGet(client)
	if errors.Is(err, errNoUpdateAll) {
		if mode == "repair" {
			PrintError("this agent is too old for repair (no /api/update-all); update dserv-agent, or run on the box: sudo dpkg --configure -a && sudo apt-get -f install")
			return 1
		}
		fmt.Println("This agent predates Update all; installing one component at a time.")
		fmt.Println()
		return runComponentUpdateLegacy(cfg, client)
	}
	if err != nil {
		PrintError("%v", err)
		return 1
	}

	// A run already going (from the panel, or a dservctl that lost the
	// agent): follow it instead of starting another.
	if cur != nil && cur["running"] == true {
		fmt.Printf("%s is already running on %s; following it.\n", modeName(cur), client.BaseURL)
		printUpdateAllItems(cur)
		return followUpdateAll(cfg, client, nil)
	}

	path := "/api/update-all"
	if mode == "repair" {
		path += "?mode=repair"
	}
	res, err := client.Post(path, nil)
	if err != nil {
		PrintError("%s: %v", strings.ToLower(what), err)
		return 1
	}
	items, _ := res["components"].([]interface{})
	if mode == "update" {
		if len(items) == 0 {
			fmt.Println("All components are up to date.")
			return 0
		}
		fmt.Printf("Updating %d component%s:\n", len(items), plural(len(items)))
		printUpdateAllItems(map[string]interface{}{"items": items})
	} else {
		fmt.Println("Repairing packages (dpkg --configure -a, then apt-get -f install)...")
	}
	return followUpdateAll(cfg, client, cur)
}

// followUpdateAll polls the run until the agent reports it finished. prev is
// the state before this run was started (nil if none), so a GET that races
// the launch is not mistaken for the new run's result.
func followUpdateAll(cfg *Config, client *AgentClient, prev map[string]interface{}) int {
	prevStarted := strVal(prev, "started")
	last := ""
	var lostSince time.Time
	for {
		st, err := updateAllGet(client)
		if err != nil {
			if lostSince.IsZero() {
				lostSince = time.Now()
				if !cfg.JSON {
					fmt.Println("  (agent unreachable -- it restarts near the end of a run; waiting)")
				}
			}
			if time.Since(lostSince) > updateAllUnreachable {
				PrintError("lost the agent for %s: %v", updateAllUnreachable, err)
				fmt.Fprintln(os.Stderr, "The update keeps running on the box. Run this command again to reattach, or on the box: journalctl -u dserv-update-all")
				return 1
			}
			time.Sleep(updateAllPoll)
			continue
		}
		lostSince = time.Time{}
		if st == nil || (prevStarted != "" && strVal(st, "started") == prevStarted) {
			time.Sleep(updateAllPoll)
			continue
		}

		if !cfg.JSON {
			if key := strVal(st, "phase") + "|" + strVal(st, "detail"); key != last && strVal(st, "phase") != "" {
				last = key
				fmt.Printf("  %s\n", phaseLine(st))
			}
		}
		if st["running"] == true {
			time.Sleep(updateAllPoll)
			continue
		}
		return reportUpdateAll(cfg, st)
	}
}

func reportUpdateAll(cfg *Config, st map[string]interface{}) int {
	if cfg.JSON {
		printJSON(st)
	}
	result := strVal(st, "result")
	repair := strVal(st, "mode") == "repair"
	if !cfg.JSON {
		if strVal(st, "repaired") != "" && !repair {
			fmt.Println("  (finished an interrupted install first)")
		}
		switch {
		case result == "ok" && repair && strVal(st, "repaired") != "":
			fmt.Println("Repaired: the interrupted install is finished.")
		case result == "ok" && repair:
			fmt.Println("Nothing needed repair.")
		case result == "ok":
			n := 0
			if items, ok := st["items"].([]interface{}); ok {
				n = len(items)
			}
			fmt.Printf("Updated %d component%s.\n", n, plural(n))
		}
	}
	if result == "ok" {
		return 0
	}
	msg := strVal(st, "error")
	if result == "interrupted" {
		msg = "interrupted before it finished"
		if c := strVal(st, "code"); c != "" {
			msg += " (exit " + c + ")"
		}
	}
	PrintError("%s failed: %s", modeName(st), msg)
	fmt.Fprintln(os.Stderr, "Log: journalctl -u dserv-update-all (on the box)")
	if !repair {
		fmt.Fprintln(os.Stderr, "If dpkg was left half-done: dservctl components repair")
	}
	return 1
}

func modeName(st map[string]interface{}) string {
	if strVal(st, "mode") == "repair" {
		return "Repair"
	}
	return "Update all"
}

func phaseLine(st map[string]interface{}) string {
	labels := map[string]string{
		"preflight": "checking for interrupted installs",
		"repair":    "repairing an interrupted install",
		"fetch":     "downloading",
		"stop":      "stopping services",
		"install":   "installing",
		"post":      "post-install",
		"start":     "restarting services",
		"agent":     "restarting the agent",
	}
	phase := strVal(st, "phase")
	label := labels[phase]
	if label == "" {
		label = phase
	}
	if d := strVal(st, "detail"); d != "" {
		return label + ": " + d
	}
	return label
}

func printUpdateAllItems(st map[string]interface{}) {
	items, _ := st["items"].([]interface{})
	var rows [][]string
	for _, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		rows = append(rows, []string{"  " + strVal(m, "id"), strVal(m, "from"), "->", strVal(m, "to")})
	}
	if len(rows) > 0 {
		PrintTable([]string{"  ID", "FROM", "", "TO"}, rows)
		fmt.Println()
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
