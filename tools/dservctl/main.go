package main

import (
	"fmt"
	"os"
	"strings"
)

const version = "0.1.0"

// Command represents a CLI subcommand
type Command struct {
	Name        string
	Description string
	Run         func(cfg *Config, args []string) int
}

var commands []Command

func init() {
	commands = []Command{
		{"shell", "Interactive REPL with tab completion", runShell},
		{"stim", "Send command to STIM (separate process, port 4612)", runStim},
		{"load", "Load an ESS system (ess::load_system)", runLoad},
		{"stimdg", "Dump a stimulus dynamic group as JSON (default: stimdg)", runStimdg},
		{"wait", "Block until a datapoint reaches a value (event-driven)", runWait},
		{"get", "Get a datapoint value (dservGet)", runGet},
		{"set", "Set a datapoint value (dservSet)", runSet},
		{"touch", "Touch a datapoint (notify subscribers)", runTouch},
		{"clear", "Clear named datapoints (--all: every one)", runClear},
		{"listen", "Subscribe to datapoint updates", runListen},
		{"status", "Show agent and dserv status", runStatus},
		{"mesh", "List mesh nodes", runMesh},
		{"service", "Control dserv service (start/stop/restart)", runService},
		{"components", "List, install, check, update (all), or repair components", runComponents},
		{"logs", "View service logs", runLogs},
		{"systems", "List or delete ESS systems in workgroup", runSystems},
		{"scripts", "List scripts for a system, or delete a protocol", runScripts},
		{"script", "Get or save a script", runScript},
		{"history", "Show script version history", runHistory},
		{"templates", "List, add, or seed templates", runTemplates},
		{"sandbox", "Manage sandboxes (create/promote/sync/delete)", runSandbox},
		{"backup", "List or create registry database backups", runBackup},
		{"export", "Export workgroup or system as ZIP", runExport},
		{"sync", "Sync scripts from registry (or --all for entire workgroup)", runSync},
		{"clone", "Clone a system or protocol from another workgroup", runClone},
		{"push", "Push locally modified scripts to registry", runPush},
		{"diff", "Compare local scripts against registry", runSyncStatus},
		{"configs", "Manage project configs/queues (list/status/push/pull)", runConfigs},
		{"libs", "Manage shared libraries (list/sync/push/status/delete/prune)", runLibs},
		{"resources", "Manage data resources: trial banks etc. (list/push/pull/rm/history)", runResources},
		{"retired", "Names the registry no longer takes (list/add/restore)", runRetired},
		{"users", "Manage workgroup users (list/get/add/remove)", runUsers},
		{"subjects", "Manage workgroup subjects (list/get/add/remove)", runSubjects},
		{"viewer", "Manage viewer plugins (list/get/push/delete)", runViewer},
		{"docs", "Query the dlsh/dg/ess command-reference DB (show/search/list/export)", runDocs},
		{"version", "Show version", runVersion},
		{"help", "Show help", nil},
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, "dservctl %s - CLI for dserv + dserv-agent\n\n", version)
	fmt.Fprintf(os.Stderr, "Usage:\n")
	fmt.Fprintf(os.Stderr, "  dservctl [flags] [command] [args...]\n")
	fmt.Fprintf(os.Stderr, "  dservctl [flags] <interpreter> [command]     Send to dserv interpreter\n")
	fmt.Fprintf(os.Stderr, "  dservctl [flags] -c \"command\"                Send to dserv main interpreter\n\n")
	fmt.Fprintf(os.Stderr, "Global flags:\n")
	fmt.Fprintf(os.Stderr, "  -H, --host HOST        Target host (default: localhost, env: DSERV_HOST)\n")
	fmt.Fprintf(os.Stderr, "  --agent-port PORT       Agent HTTP port (default: 80, env: DSERV_AGENT_PORT)\n")
	fmt.Fprintf(os.Stderr, "  -t, --token TOKEN       Bearer token (env: DSERV_AGENT_TOKEN)\n")
	fmt.Fprintf(os.Stderr, "  -w, --workgroup WG      Default workgroup (env: DSERV_WORKGROUP)\n")
	fmt.Fprintf(os.Stderr, "  -u, --user USER         Username for registry ops (env: DSERV_USER)\n")
	fmt.Fprintf(os.Stderr, "  -r, --registry URL      ESS registry URL (env: DSERV_REGISTRY, or auto-discovered)\n")
	fmt.Fprintf(os.Stderr, "  --json                  Output JSON\n")
	fmt.Fprintf(os.Stderr, "  --verbose               Verbose output\n\n")
	fmt.Fprintf(os.Stderr, "Configuration:\n")
	fmt.Fprintf(os.Stderr, "  Settings are loaded in order (later overrides earlier):\n")
	fmt.Fprintf(os.Stderr, "    1. ~/.dservctl config file\n")
	fmt.Fprintf(os.Stderr, "    2. Environment variables (DSERV_HOST, DSERV_WORKGROUP, etc.)\n")
	fmt.Fprintf(os.Stderr, "    3. Command-line flags\n\n")
	fmt.Fprintf(os.Stderr, "  Config file format (~/.dservctl):\n")
	fmt.Fprintf(os.Stderr, "    registry: https://dserv.net\n")
	fmt.Fprintf(os.Stderr, "    workgroup: brown-sheinberg\n")
	fmt.Fprintf(os.Stderr, "    user: david\n")
	fmt.Fprintf(os.Stderr, "    host: localhost\n")
	fmt.Fprintf(os.Stderr, "    token: my-secret-token\n\n")
	fmt.Fprintf(os.Stderr, "Commands:\n")
	maxLen := 0
	for _, c := range commands {
		if len(c.Name) > maxLen {
			maxLen = len(c.Name)
		}
	}
	for _, c := range commands {
		fmt.Fprintf(os.Stderr, "  %-*s  %s\n", maxLen, c.Name, c.Description)
	}
	fmt.Fprintf(os.Stderr, "\nInterpreter commands (discovered dynamically from dserv):\n")
	fmt.Fprintf(os.Stderr, "  dservctl ess \"command\"   Send to ESS subprocess\n")
	fmt.Fprintf(os.Stderr, "  dservctl db \"command\"    Send to db subprocess\n")
	fmt.Fprintf(os.Stderr, "  dservctl stim \"command\"  Send to STIM (direct, port 4612)\n\n")
	fmt.Fprintf(os.Stderr, "Examples:\n")
	fmt.Fprintf(os.Stderr, "  dservctl -c \"expr 2+2\"                       Direct to dserv interpreter\n")
	fmt.Fprintf(os.Stderr, "  dservctl load match_to_sample colormatch easy Load a system/protocol/variant\n")
	fmt.Fprintf(os.Stderr, "  dservctl stimdg                               Dump stimdg as JSON\n")
	fmt.Fprintf(os.Stderr, "  dservctl wait ess/run_state complete --timeout 120  Block until a datapoint hits a value\n")
	fmt.Fprintf(os.Stderr, "  dservctl ess \"ess::status\"                    Send to ESS subprocess\n")
	fmt.Fprintf(os.Stderr, "  echo \"expr 5*5\" | dservctl ess               Pipe to ESS\n")
	fmt.Fprintf(os.Stderr, "  dservctl shell                                Interactive REPL\n")
	fmt.Fprintf(os.Stderr, "  dservctl shell -s ess                         REPL targeting ESS\n")
	fmt.Fprintf(os.Stderr, "  dservctl get ess/status                       Get a datapoint value\n")
	fmt.Fprintf(os.Stderr, "  dservctl set ess/state running                Set a datapoint value\n")
	fmt.Fprintf(os.Stderr, "  dservctl touch ess/em_pos                    Touch (notify subscribers)\n")
	fmt.Fprintf(os.Stderr, "  dservctl listen \"ess/*\"                       Stream datapoint updates\n")
	fmt.Fprintf(os.Stderr, "  dservctl script get sys proto type > f.tcl    Download script\n")
	fmt.Fprintf(os.Stderr, "  dservctl script save sys proto type -f f.tcl  Upload script\n")
	fmt.Fprintf(os.Stderr, "  dservctl sync prf --dir ./prf                 Pull scripts to local dir\n")
	fmt.Fprintf(os.Stderr, "  dservctl sync --all --dir ./systems            Pull all systems + libs\n")
	fmt.Fprintf(os.Stderr, "  dservctl push prf --dir ./prf -m \"fix bug\"    Push local changes to registry\n")
	fmt.Fprintf(os.Stderr, "  dservctl push prf --dir ./prf --add           Push changes + add new protocols\n")
	fmt.Fprintf(os.Stderr, "  dservctl push newsys --dir ./newsys --add     Create new system from local files\n")
	fmt.Fprintf(os.Stderr, "  dservctl push prf --dir ./prf --dry-run       Preview what would be pushed\n")
	fmt.Fprintf(os.Stderr, "  dservctl clone seq --from-workgroup other -w mine        Clone a whole system into another workgroup\n")
	fmt.Fprintf(os.Stderr, "  dservctl clone seq --from-workgroup other --protocol p1 --with-libs -w mine  Clone one protocol + parent system + its libs\n")
	fmt.Fprintf(os.Stderr, "  dservctl diff prf --dir ./prf                 Show modified/synced status\n")
	fmt.Fprintf(os.Stderr, "  dservctl libs list                            List shared libraries\n")
	fmt.Fprintf(os.Stderr, "  dservctl libs sync --dir ./lib                Pull libs from registry\n")
	fmt.Fprintf(os.Stderr, "  dservctl libs push --dir ./lib -m \"update\"    Push changed libs\n")
	fmt.Fprintf(os.Stderr, "  dservctl libs delete -n --match 'old_*'       Preview deleting libs from the registry\n")
	fmt.Fprintf(os.Stderr, "  dservctl libs prune -n --dir ./lib            Preview removing local copies of deleted libs\n")
	fmt.Fprintf(os.Stderr, "  dservctl scripts prune planko -n --dir ./planko  Preview removing local copies of deleted scripts\n")
	fmt.Fprintf(os.Stderr, "  dservctl scripts prune planko -n --dir ./planko --known planko-worldbanks-2026-12-20  ...incl. record-less known copies\n")
	fmt.Fprintf(os.Stderr, "  dservctl retired list                         List names the registry no longer takes\n")
	fmt.Fprintf(os.Stderr, "  dservctl retired restore sys/proto            Let deleted scripts be pushed again\n")
	fmt.Fprintf(os.Stderr, "  dservctl users list                           List users in current workgroup\n")
	fmt.Fprintf(os.Stderr, "  dservctl users add alice --name \"Alice X\" --role admin   Add a user\n")
	fmt.Fprintf(os.Stderr, "  dservctl sandbox create sys mybranch          Create sandbox\n")
	fmt.Fprintf(os.Stderr, "  dservctl templates seed /path/to/systems      Seed templates from filesystem\n")
	fmt.Fprintf(os.Stderr, "  dservctl scripts delete-protocol prf proto     Delete a protocol from a system\n")
	fmt.Fprintf(os.Stderr, "  dservctl systems delete sys                   Delete a system and its scripts\n")
	fmt.Fprintf(os.Stderr, "  dservctl backup                               List available backups\n")
	fmt.Fprintf(os.Stderr, "  dservctl backup create                        Create a new backup now\n")
	fmt.Fprintf(os.Stderr, "  dservctl backup get                           Download latest backup\n")
	fmt.Fprintf(os.Stderr, "  dservctl backup get <filename> -o backup.db   Download specific backup\n")
	fmt.Fprintf(os.Stderr, "  dservctl docs show dl_urand                   Show a command's full doc entry\n")
	fmt.Fprintf(os.Stderr, "  dservctl docs search \"random shape\"           FTS over the docs DB\n")
	fmt.Fprintf(os.Stderr, "  dservctl docs list --namespace dl             List all dl_* commands\n")
	fmt.Fprintf(os.Stderr, "  dservctl docs export                          Dump docs.db → db/docs.sql\n")
}

func main() {
	cfg := LoadConfig()

	// If invoked as "essctrl" (via symlink), use essctrl-compatible mode
	if isEssctrlMode() {
		os.Exit(runEssctrl(cfg))
	}

	// Parse global flags from os.Args
	args := os.Args[1:]
	args = cfg.ParseFlags(args)
	// Also accept collision-free global flags placed after the subcommand
	// (e.g. "dservctl push prf --dir ./prf -w mygroup").
	args = cfg.ParseInlineGlobalFlags(args)

	if len(args) == 0 {
		// No command: if stdin is piped, read commands; if -c was set, already handled; otherwise shell
		if cfg.Command != "" {
			// -c flag: send to dserv main interpreter
			os.Exit(runDirectCommand(cfg, cfg.Command))
		}
		if isStdinPiped() {
			os.Exit(runStdinCommands(cfg, ""))
		}
		// Interactive: launch shell
		os.Exit(runShell(cfg, nil))
	}

	cmdName := args[0]
	cmdArgs := args[1:]

	// Check for help
	if cmdName == "help" || cmdName == "--help" || cmdName == "-h" {
		printUsage()
		os.Exit(0)
	}

	// Check if it's a known command
	for _, c := range commands {
		if c.Name == cmdName {
			if c.Run == nil {
				printUsage()
				os.Exit(0)
			}
			os.Exit(c.Run(cfg, cmdArgs))
		}
	}

	// Not a known command — treat as interpreter name
	// If there's a following argument, send it as a command
	// If stdin is piped, read commands from stdin
	// Otherwise, launch interactive shell for that interpreter
	interp := cmdName
	if len(cmdArgs) > 0 {
		// Remaining args are joined as the command
		cmd := strings.Join(cmdArgs, " ")
		os.Exit(runInterpCommand(cfg, interp, cmd))
	}
	if isStdinPiped() {
		os.Exit(runStdinCommands(cfg, interp))
	}
	// Interactive shell targeting this interpreter
	os.Exit(runShell(cfg, []string{"-s", interp}))
}

func isStdinPiped() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) == 0
}

// runVersion prints version info
func runVersion(cfg *Config, args []string) int {
	fmt.Printf("dservctl %s\n", version)
	return 0
}
