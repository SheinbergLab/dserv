package main

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Retired names: what the registry was told to forget and no longer takes
// (dserv-agent's ess_retired.go). Deleting a script or lib retires its name;
// patterns are retired by hand. Rigs move their own copies away when they
// sync. dservctl's sync only reports, as for any deleted script, and
// `scripts prune` moves.

// retiredEntry is one line of the list. Path is "<system>/<file>",
// "<system>/<protocol>/<file>" or "lib/<file>".
type retiredEntry struct {
	path    string
	pattern bool
	sums    map[string]bool // versions the registry had
}

func parseRetired(result map[string]interface{}) []retiredEntry {
	var out []retiredEntry
	items, _ := result["retired"].([]interface{}) // absent from older servers
	for _, m := range toMapSlice(items) {
		e := retiredEntry{path: strVal(m, "path"), sums: map[string]bool{}}
		e.pattern, _ = m["pattern"].(bool)
		for _, s := range strings.Fields(strVal(m, "sums")) {
			e.sums[s] = true
		}
		out = append(out, e)
	}
	return out
}

// retiredVerdict says what the list makes of a file the registry does not
// have. Same rule as ess_sync's _retired_verdict:
//
//	move   a pattern names it, or it is a copy of a version the registry had
//	keep   its name is retired but the content is not one we know
//	""     not on the list
func retiredVerdict(list []retiredEntry, p, sum string) string {
	verdict := ""
	for _, e := range list {
		if e.pattern {
			if ok, _ := path.Match(e.path, p); ok {
				return "move"
			}
		} else if e.path == p {
			if e.sums[sum] {
				return "move"
			}
			verdict = "keep"
		}
	}
	return verdict
}

// applyRetired folds the list into what planScriptsGone and
// untrackedNotInRegistry found for a system directory: files to move become
// "prune" candidates whether or not a sync recorded them, and files with a
// retired name but unknown content are reported as edited, not untracked.
func applyRetired(system, dir string, list []retiredEntry, registry map[string]bool,
	cands []pruneCandidate, untracked []string) ([]pruneCandidate, []string) {
	if len(list) == 0 {
		return cands, untracked
	}
	action := map[string]string{}
	for _, c := range cands {
		action[c.filename] = c.action
	}
	check := func(key string) {
		if registry[key] {
			return
		}
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(key)))
		if err != nil {
			return
		}
		switch retiredVerdict(list, system+"/"+key, hashBytes(data)) {
		case "move":
			action[key] = "prune"
		case "keep":
			if action[key] == "" {
				action[key] = "keep_modified"
			}
		}
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !e.IsDir() {
			if !shouldIgnoreFile(e.Name()) {
				check(e.Name())
			}
			continue
		}
		if isHiddenFile(e.Name()) {
			continue
		}
		subs, _ := os.ReadDir(filepath.Join(dir, e.Name()))
		for _, s := range subs {
			if !s.IsDir() && !shouldIgnoreFile(s.Name()) {
				check(e.Name() + "/" + s.Name())
			}
		}
	}
	cands = nil
	for key, a := range action {
		cands = append(cands, pruneCandidate{key, a})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].filename < cands[j].filename })
	var rest []string
	for _, key := range untracked {
		if action[key] == "" {
			rest = append(rest, key)
		}
	}
	return cands, rest
}

// holdRetired takes files with a retired name out of a push. With restore,
// deleted names go through (and are returned, to be restored first); names a
// pattern covers never do.
func holdRetired(system string, localOnly []localOnlyScript, list []retiredEntry, restore bool) (keep []localOnlyScript, toRestore, deleted, blocked []string) {
	for _, lo := range localOnly {
		p := system + "/" + filepath.ToSlash(lo.relPath)
		exact, pattern := false, false
		for _, e := range list {
			if e.pattern {
				if ok, _ := path.Match(e.path, p); ok {
					pattern = true
				}
			} else if e.path == p {
				exact = true
			}
		}
		switch {
		case pattern:
			blocked = append(blocked, lo.relPath)
			continue
		case exact && !restore:
			deleted = append(deleted, lo.relPath)
			continue
		case exact:
			toRestore = append(toRestore, p)
		}
		keep = append(keep, lo)
	}
	return keep, toRestore, deleted, blocked
}

func reportRetiredBlocked(blocked []string) {
	if len(blocked) > 0 {
		fmt.Printf("%d script(s) not pushed, the registry does not take files named like this: %s\n"+
			"  generated data goes in the resource store: dservctl resources push\n",
			len(blocked), strings.Join(blocked, ", "))
	}
}

// --- API ---

func retiredURL(workgroup string) string {
	return fmt.Sprintf("%s/retired/%s", registryBase, url.PathEscape(workgroup))
}

// ListRetired returns the list for one group (a system, or "lib"), or all.
func (c *AgentClient) ListRetired(workgroup, group string) (map[string]interface{}, error) {
	u := retiredURL(workgroup)
	if group != "" {
		u += "?group=" + url.QueryEscape(group)
	}
	return c.Get(u)
}

func (c *AgentClient) restoreRetired(workgroup, p string) error {
	_, err := c.Do("DELETE", retiredURL(workgroup)+"?path="+url.QueryEscape(p), nil)
	return err
}

// --- command ---

const retiredUsage = `retired [list] [<system>|lib]
       dservctl retired add <path|'pattern'> -m WHY [--yes]
       dservctl retired add <system> --known LIST -m WHY [--yes]
       dservctl retired restore <path|directory|'pattern'>...

  Names the registry no longer takes. Deleting a script or lib puts its name
  here; "add" is for names that were deleted earlier, and for patterns:

    dservctl retired add 'planko/ricochet/*_worldbank.tcl' -m "use resources"

  Every rig moves its matching files to .trash when it next syncs: unedited
  copies of a deleted file, and everything a pattern matches. LIST is a file
  of "sha256  path" lines or a built-in list, as for scripts prune.
  "add", and "restore" of a pattern, need the workgroup's resource token.`

func runRetired(cfg *Config, args []string) int {
	sub := "list"
	if len(args) > 0 {
		switch args[0] {
		case "list", "add", "restore":
			sub, args = args[0], args[1:]
		}
	}
	switch sub {
	case "add":
		return runRetiredAdd(cfg, args)
	case "restore":
		return runRetiredRestore(cfg, args)
	}
	return runRetiredList(cfg, args)
}

func runRetiredList(cfg *Config, args []string) int {
	if rc, ok := checkArgs(args, argSpec{usage: retiredUsage, max: 1}); !ok {
		return rc
	}
	if !requireWorkgroup(cfg) {
		return 2
	}
	group := ""
	if len(args) == 1 {
		group = args[0]
	}
	result, err := NewRegistryClient(cfg).ListRetired(cfg.Workgroup, group)
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	if cfg.JSON {
		printJSON(result)
		return 0
	}
	items, _ := result["retired"].([]interface{})
	if len(items) == 0 {
		fmt.Println("No retired names.")
		return 0
	}
	var rows [][]string
	for _, m := range toMapSlice(items) {
		rows = append(rows, []string{strVal(m, "path"),
			time.Unix(int64(numVal(m, "retiredAt")), 0).Format("2006-01-02"),
			strVal(m, "retiredBy"), strVal(m, "reason")})
	}
	PrintTable([]string{"NAME", "SINCE", "BY", "WHY"}, rows)
	return 0
}

func runRetiredAdd(cfg *Config, args []string) int {
	if rc, ok := checkArgs(args, argSpec{
		usage: retiredUsage,
		min:   1, max: 1, anywhere: true,
		values: []string{"--known", "-k", "--comment", "-m"},
		flags:  []string{"--yes", "-y"},
	}); !ok {
		return rc
	}
	target, why, knownSpec, yes := "", "", "", false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--known", "-k":
			i++
			knownSpec = args[i]
		case "--comment", "-m":
			i++
			why = args[i]
		case "--yes", "-y":
			yes = true
		default:
			target = strings.Trim(args[i], "/")
		}
	}
	if why == "" {
		PrintError("say why with -m: whoever is refused sees it")
		return 2
	}
	if !requireWorkgroup(cfg) {
		return 2
	}
	add := map[string][]string{} // path -> checksums
	if knownSpec != "" {
		if strings.ContainsAny(target, "/*?") {
			PrintError("--known goes with a system name, got %q", target)
			return 2
		}
		known, err := loadKnown(knownSpec)
		if err != nil {
			PrintError("--known %v", err)
			return 2
		}
		for rel, sums := range known {
			p := target + "/" + rel
			add[p] = nil
			for s := range sums {
				add[p] = append(add[p], s)
			}
		}
	} else {
		add[target] = nil
	}
	if cfg.ResourceToken == "" {
		PrintError("retiring names by hand needs the workgroup's resource token (--resource-token or DSERV_RESOURCE_TOKEN)")
		return 1
	}
	var paths []string
	for p := range add {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	fmt.Printf("The registry will refuse these names in workgroup %q, and every rig will move its copies to .trash at its next sync:\n", cfg.Workgroup)
	for _, p := range paths {
		note := ""
		if strings.ContainsAny(p, "*?") {
			note = "   (everything it matches, edited or not)"
		}
		fmt.Printf("  %s%s\n", p, note)
	}
	if !yes {
		if !isTerminal() {
			PrintError("refusing to retire names without confirmation; pass --yes")
			return 1
		}
		fmt.Printf("Retire %d name(s)? [y/N] ", len(paths))
		line, _ := bufio.NewReader(confirmIn).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			fmt.Println("Nothing retired.")
			return 1
		}
	}
	client := NewRegistryClient(cfg)
	client.Token = cfg.ResourceToken
	failed := 0
	for _, p := range paths {
		if _, err := client.Post(retiredURL(cfg.Workgroup), map[string]interface{}{
			"path": p, "reason": why, "by": cfg.User, "sums": add[p]}); err != nil {
			PrintError("%s: %v", p, err)
			failed++
		}
	}
	fmt.Printf("Retired %d name(s)\n", len(paths)-failed)
	if failed > 0 {
		return 1
	}
	return 0
}

func runRetiredRestore(cfg *Config, args []string) int {
	if rc, ok := checkArgs(args, argSpec{usage: retiredUsage, min: 1, max: -1}); !ok {
		return rc
	}
	if !requireWorkgroup(cfg) {
		return 2
	}
	client := NewRegistryClient(cfg)
	result, err := client.ListRetired(cfg.Workgroup, "")
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	list := parseRetired(result)
	rc := 0
	for _, a := range args {
		a = strings.Trim(a, "/")
		var hits []retiredEntry
		for _, e := range list {
			// A directory stands for the deleted names in it, not for
			// patterns: those are lifted one by one.
			if e.path == a || (!e.pattern && strings.HasPrefix(e.path, a+"/")) {
				hits = append(hits, e)
			}
		}
		if len(hits) == 0 {
			PrintError("%s is not on the retired list", a)
			rc = 1
		}
		for _, e := range hits {
			client.Token = cfg.Token
			if e.pattern {
				client.Token = cfg.ResourceToken
			}
			if err := client.restoreRetired(cfg.Workgroup, e.path); err != nil {
				PrintError("%s: %v", e.path, err)
				rc = 1
				continue
			}
			fmt.Printf("%s can be pushed again\n", e.path)
		}
	}
	return rc
}
