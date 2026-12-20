package main

import (
	"bufio"
	"embed"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Untracked files and known-content pruning.
//
// A sync from before deletedUpstream existed dropped the base entry of a
// script the registry deleted, so its copy is left with NO record at all:
// planScriptsGone cannot see it, and nothing can tell it from local work.
// Sync and `scripts prune` therefore list such files (report only), and
// `scripts prune --known LIST` prunes the ones whose content is a known
// registry copy, from a list of "sha256  relpath" lines (shasum -a 256
// output, relpaths relative to the system directory).
//
// Lists for known cleanups ship inside dservctl (known/*.sha256), so a rig
// with no source tree can run them by name.

//go:embed known/*.sha256
var builtinKnown embed.FS

// knownList is relpath -> the set of SHA-256s known for it.
type knownList map[string]map[string]bool

func parseKnown(r io.Reader) (knownList, error) {
	k := knownList{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return nil, fmt.Errorf("line %d: want \"sha256  relpath\", got %q", n, line)
		}
		sumHex, rel := strings.ToLower(f[0]), strings.TrimPrefix(f[1], "*") // shasum -b marks binary with *
		if len(sumHex) != 64 || strings.Trim(sumHex, "0123456789abcdef") != "" {
			return nil, fmt.Errorf("line %d: %q is not a SHA-256", n, f[0])
		}
		if !safeRelKey(rel) {
			return nil, fmt.Errorf("line %d: %q is not a path inside the system directory", n, rel)
		}
		rel = filepath.ToSlash(filepath.Clean(rel))
		if k[rel] == nil {
			k[rel] = map[string]bool{}
		}
		k[rel][sumHex] = true
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(k) == 0 {
		return nil, fmt.Errorf("no entries")
	}
	return k, nil
}

func builtinKnownNames() []string {
	ents, _ := builtinKnown.ReadDir("known")
	var out []string
	for _, e := range ents {
		out = append(out, strings.TrimSuffix(e.Name(), ".sha256"))
	}
	sort.Strings(out)
	return out
}

// loadKnown reads a known list from a file, or failing that, a built-in
// list by name (with or without .sha256).
func loadKnown(spec string) (knownList, error) {
	if f, err := os.Open(spec); err == nil {
		defer f.Close()
		k, perr := parseKnown(f)
		if perr != nil {
			return nil, fmt.Errorf("%s: %v", spec, perr)
		}
		return k, nil
	}
	name := strings.TrimSuffix(path.Base(filepath.ToSlash(spec)), ".sha256")
	f, err := builtinKnown.Open("known/" + name + ".sha256")
	if err != nil {
		return nil, fmt.Errorf("%s: no such file, and not a built-in list (built-in: %s)",
			spec, strings.Join(builtinKnownNames(), ", "))
	}
	defer f.Close()
	k, perr := parseKnown(f)
	if perr != nil {
		return nil, fmt.Errorf("built-in %s: %v", name, perr)
	}
	return k, nil
}

// untrackedNotInRegistry lists files inside the system's protocol
// directories (ESS's rule: <p>/<p>.tcl exists) that have no base record,
// live or deleted-upstream, and that the registry does not list. With no
// record there is no telling a stale copy from local work, so callers
// only report these -- except prune, for files whose content a known list
// vouches for.
func untrackedNotInRegistry(dir string, m *BaseManifest, registry map[string]bool) []string {
	var out []string
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range ents {
		if !e.IsDir() || !isProtocolDir(dir, e.Name()) {
			continue
		}
		subs, err := os.ReadDir(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		for _, s := range subs {
			if s.IsDir() || shouldIgnoreFile(s.Name()) {
				continue
			}
			key := e.Name() + "/" + s.Name()
			if registry[key] {
				continue
			}
			if _, recorded := m.goneChecksum(key); recorded {
				continue
			}
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// planKnown sorts untracked files a known list names: "prune" when the
// content matches a listed copy, "keep_modified" when it matches none.
// Files the list does not name are left out (they stay merely untracked).
func planKnown(dir string, untracked []string, known knownList) (cands []pruneCandidate, err error) {
	for _, key := range untracked {
		sums, listed := known[key]
		if !listed {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(dir, filepath.FromSlash(key)))
		if rerr != nil {
			return nil, rerr
		}
		if sums[hashBytes(data)] {
			cands = append(cands, pruneCandidate{key, "prune"})
		} else {
			cands = append(cands, pruneCandidate{key, "keep_modified"})
		}
	}
	return cands, nil
}

// reportUntracked prints the sync-time note about record-less files.
func reportUntracked(system, dir string, untracked []string) {
	if len(untracked) == 0 {
		return
	}
	fmt.Printf("  %d file(s) in %s have no sync record and are not in the registry (left alone): %s\n"+
		"    if they are copies of deleted scripts: dservctl scripts prune %s --dir %s --known LIST\n",
		len(untracked), dir, strings.Join(untracked, ", "), system, dir)
}
