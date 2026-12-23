package main

// dservctl resources -- data resources in the registry: generated trial
// banks, precomputed worlds and other files a protocol needs that are not
// scripts. The registry keeps each one by SHA-256; a resource is a name on a
// system (or one of its protocols) pointing at those bytes. Rigs fetch them
// on sync (ess_resources-1.0.tm) and loaders find them with ess::resource.
//
// Reading is open. Publishing and removing need the workgroup's resource
// token (--resource-token, DSERV_RESOURCE_TOKEN, or "resource-token:" in
// ~/.dservctl), which the registry server's admin mints with
// `dserv-agent --ess-registry DB resource-token create WORKGROUP`.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func resourcesUsage() int {
	fmt.Fprintf(os.Stderr, `Usage: dservctl resources <command> [args]

Commands:
  list [SYSTEM]                     Resources in the workgroup (or one system), with usage
  push FILE SYSTEM[/PROTOCOL]       Publish FILE (name: its basename, or --name)
       [--name N] [--kind data|media] [-m COMMENT] [--meta JSON | --meta-file F]
  pull SYSTEM[/PROTOCOL]/NAME [-o OUT]   Download and verify a resource
  rm SYSTEM[/PROTOCOL]/NAME [-m COMMENT] Remove the name (bytes and history are kept)
  history SYSTEM[/PROTOCOL]/NAME    Publishes and removals, newest first

A resource on a system with no protocol is shared by all its protocols.
Publishing needs --resource-token (env DSERV_RESOURCE_TOKEN).
`)
	return 2
}

func runResources(cfg *Config, args []string) int {
	if len(args) == 0 {
		return resourcesUsage()
	}
	// --resource-token may appear anywhere after the subcommand
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--resource-token" && i+1 < len(args) {
			cfg.ResourceToken = args[i+1]
			i++
			continue
		}
		rest = append(rest, args[i])
	}
	args = rest
	if !requireWorkgroup(cfg) {
		return 1
	}
	switch args[0] {
	case "list", "ls":
		return runResourcesList(cfg, args[1:])
	case "push":
		return runResourcesPush(cfg, args[1:])
	case "pull", "get":
		return runResourcesPull(cfg, args[1:])
	case "rm", "delete":
		return runResourcesRm(cfg, args[1:])
	case "history":
		return runResourcesHistory(cfg, args[1:])
	default:
		return resourcesUsage()
	}
}

// parseResourceAddr splits SYSTEM/NAME or SYSTEM/PROTOCOL/NAME.
func parseResourceAddr(s string) (system, protocol, name string, ok bool) {
	parts := strings.Split(strings.Trim(s, "/"), "/")
	switch len(parts) {
	case 2:
		return parts[0], "", parts[1], true
	case 3:
		return parts[0], parts[1], parts[2], true
	}
	return "", "", "", false
}

func resourcePath(cfg *Config, system, protocol, name string) string {
	if protocol == "" {
		protocol = "_"
	}
	return fmt.Sprintf("%s/resource/%s/%s/%s/%s", registryBase, url.PathEscape(cfg.Workgroup),
		url.PathEscape(system), url.PathEscape(protocol), url.PathEscape(name))
}

func resourceLabel(system, protocol, name string) string {
	if protocol == "" {
		return system + "/" + name
	}
	return system + "/" + protocol + "/" + name
}

func runResourcesList(cfg *Config, args []string) int {
	path := fmt.Sprintf("%s/resources/%s", registryBase, url.PathEscape(cfg.Workgroup))
	if len(args) > 0 {
		path += "/" + url.PathEscape(args[0])
	}
	result, err := NewRegistryClient(cfg).Get(path)
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	if cfg.JSON {
		printJSON(result)
		return 0
	}
	list := extractList(result, "resources")
	if len(list) == 0 {
		fmt.Println("No resources.")
	} else {
		var rows [][]string
		for _, r := range list {
			rows = append(rows, []string{
				resourceLabel(strVal(r, "system"), strVal(r, "protocol"), strVal(r, "name")),
				formatSize(int64(numVal(r, "size"))),
				strVal(r, "sha256")[:12],
				time.Unix(int64(numVal(r, "updatedAt")), 0).Format("2006-01-02 15:04"),
				strVal(r, "updatedBy"),
			})
		}
		PrintTable([]string{"RESOURCE", "SIZE", "SHA256", "UPDATED", "BY"}, rows)
	}
	fmt.Printf("\nWorkgroup %s uses %s of %s (largest file %s)\n", cfg.Workgroup,
		formatSize(int64(numVal(result, "usage"))), formatSize(int64(numVal(result, "quota"))),
		formatSize(int64(numVal(result, "maxBytes"))))
	return 0
}

func numVal(m map[string]interface{}, key string) float64 {
	if v, ok := m[key].(float64); ok {
		return v
	}
	return 0
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func runResourcesPush(cfg *Config, args []string) int {
	if rc, ok := checkArgs(args, argSpec{
		usage: "resources push <file> <system>[/<protocol>] [--name N] [--kind K] [-m MSG] [--meta JSON | --meta-file FILE]",
		min:   2, max: 2, anywhere: true,
		values: []string{"--name", "--kind", "--meta", "--meta-file", "--comment", "-m"},
	}); !ok {
		return rc
	}

	var file, target, name, kind, comment, meta string
	for i := 0; i < len(args); i++ {
		next := func() string {
			if i+1 >= len(args) {
				PrintError("%s requires a value", args[i])
				os.Exit(2)
			}
			i++
			return args[i]
		}
		switch args[i] {
		case "--name":
			name = next()
		case "--kind":
			kind = next()
		case "-m", "--comment":
			comment = next()
		case "--meta":
			meta = next()
		case "--meta-file":
			b, err := os.ReadFile(next())
			if err != nil {
				PrintError("%v", err)
				return 1
			}
			meta = string(b)
		default:
			if file == "" {
				file = args[i]
			} else if target == "" {
				target = args[i]
			} else {
				return resourcesUsage()
			}
		}
	}
	if file == "" || target == "" {
		return resourcesUsage()
	}
	parts := strings.Split(strings.Trim(target, "/"), "/")
	if len(parts) > 2 {
		PrintError("target is SYSTEM or SYSTEM/PROTOCOL; give the name with --name")
		return 2
	}
	system, protocol := parts[0], ""
	if len(parts) == 2 {
		protocol = parts[1]
	}
	if name == "" {
		name = filepath.Base(file)
	}
	if meta != "" && !json.Valid([]byte(meta)) {
		PrintError("--meta is not valid JSON")
		return 2
	}
	if cfg.ResourceToken == "" {
		PrintError("publishing needs the workgroup's resource token: --resource-token, DSERV_RESOURCE_TOKEN, " +
			"or resource-token: in ~/.dservctl")
		return 1
	}

	sum, size, err := fileSHA256(file)
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	q := url.Values{}
	q.Set("filename", filepath.Base(file))
	if cfg.User != "" {
		q.Set("by", cfg.User)
	}
	if comment != "" {
		q.Set("comment", comment)
	}
	if kind != "" {
		q.Set("kind", kind)
	}
	if meta != "" {
		q.Set("meta", meta)
	}

	f, err := os.Open(file)
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	defer f.Close()
	req, err := http.NewRequest("PUT", cfg.RegistryBaseURL()+resourcePath(cfg, system, protocol, name)+"?"+q.Encode(), f)
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Content-SHA256", sum)
	req.Header.Set("Authorization", "Bearer "+cfg.ResourceToken)

	fmt.Fprintf(os.Stderr, "Uploading %s (%s, sha256 %s) to %s...\n", file, formatSize(size), sum[:12],
		resourceLabel(system, protocol, name))
	resp, err := (&http.Client{}).Do(req) // no timeout: large files on slow links
	if err != nil {
		PrintError("upload failed: %v", err)
		return 1
	}
	defer resp.Body.Close()
	var result map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&result)
	if resp.StatusCode != 200 {
		msg := strVal(result, "error")
		if msg == "" {
			msg = resp.Status
		}
		PrintError("%s", msg)
		return 1
	}
	if cfg.JSON {
		printJSON(result)
		return 0
	}
	fmt.Printf("Published %s (%s, sha256 %s)\n", resourceLabel(system, protocol, name), formatSize(size), sum)
	return 0
}

func runResourcesPull(cfg *Config, args []string) int {
	var addr, out string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-o", "--output":
			if i+1 < len(args) {
				out = args[i+1]
				i++
			}
		default:
			addr = args[i]
		}
	}
	system, protocol, name, ok := parseResourceAddr(addr)
	if !ok {
		return resourcesUsage()
	}
	result, err := NewRegistryClient(cfg).Get(resourcePath(cfg, system, protocol, name))
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	res, _ := result["resource"].(map[string]interface{})
	if res == nil {
		PrintError("no resource %s", resourceLabel(system, protocol, name))
		return 1
	}
	sum := strVal(res, "sha256")
	if out == "" {
		out = name
	}
	resp, err := http.Get(cfg.RegistryBaseURL() + registryBase + "/blob/" + sum)
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		PrintError("download: %s", resp.Status)
		return 1
	}
	tmp := out + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		PrintError("download: %v", err)
		return 1
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		os.Remove(tmp)
		PrintError("download corrupted: sha256 %s, want %s", got, sum)
		return 1
	}
	if err := os.Rename(tmp, out); err != nil {
		PrintError("%v", err)
		return 1
	}
	fmt.Printf("%s -> %s (%s, sha256 verified)\n", resourceLabel(system, protocol, name), out, formatSize(n))
	return 0
}

func runResourcesRm(cfg *Config, args []string) int {
	if rc, ok := checkArgs(args, argSpec{
		usage: "resources rm <system>[/<protocol>]/<name> [-m MSG]",
		min:   1, max: 1, anywhere: true,
		values: []string{"--comment", "-m"},
	}); !ok {
		return rc
	}

	var addr, comment string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-m", "--comment":
			if i+1 < len(args) {
				comment = args[i+1]
				i++
			}
		default:
			addr = args[i]
		}
	}
	system, protocol, name, ok := parseResourceAddr(addr)
	if !ok {
		return resourcesUsage()
	}
	if cfg.ResourceToken == "" {
		PrintError("removing needs the workgroup's resource token (--resource-token or DSERV_RESOURCE_TOKEN)")
		return 1
	}
	q := url.Values{}
	q.Set("by", cfg.User)
	q.Set("comment", comment)
	client := NewRegistryClient(cfg)
	client.Token = cfg.ResourceToken
	if _, err := client.Do("DELETE", resourcePath(cfg, system, protocol, name)+"?"+q.Encode(), nil); err != nil {
		PrintError("%v", err)
		return 1
	}
	fmt.Printf("Removed %s (its bytes and history stay on the registry)\n", resourceLabel(system, protocol, name))
	return 0
}

func runResourcesHistory(cfg *Config, args []string) int {
	if len(args) != 1 {
		return resourcesUsage()
	}
	system, protocol, name, ok := parseResourceAddr(args[0])
	if !ok {
		return resourcesUsage()
	}
	result, err := NewRegistryClient(cfg).Get(resourcePath(cfg, system, protocol, name) + "?history=1")
	if err != nil {
		PrintError("%v", err)
		return 1
	}
	if cfg.JSON {
		printJSON(result)
		return 0
	}
	var rows [][]string
	for _, e := range extractList(result, "history") {
		sum := strVal(e, "sha256")
		if len(sum) > 12 {
			sum = sum[:12]
		}
		size := ""
		if strVal(e, "action") == "publish" {
			size = formatSize(int64(numVal(e, "size")))
		}
		rows = append(rows, []string{
			time.Unix(int64(numVal(e, "at")), 0).Format("2006-01-02 15:04"),
			strVal(e, "action"), sum, size, strVal(e, "by"), strVal(e, "comment"),
		})
	}
	if len(rows) == 0 {
		fmt.Println("No history.")
		return 0
	}
	PrintTable([]string{"WHEN", "ACTION", "SHA256", "SIZE", "BY", "COMMENT"}, rows)
	return 0
}
