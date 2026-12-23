package main

import (
	"fmt"
	"os"
	"strings"
)

// runGet retrieves a datapoint value via dservGet.
func runGet(cfg *Config, args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "Usage: dservctl get <datapoint>\n")
		return 2
	}

	cmd := "dservGet " + args[0]
	resp, err := SendToDserv(cfg.Host, cmd)
	if err != nil {
		PrintError("%v", err)
		return 1
	}

	output, isError := ProcessResponse(resp)
	if isError {
		PrintError("%s", output)
		return 1
	}
	fmt.Println(output)
	return 0
}

// runSet sets a datapoint value via dservSet.
func runSet(cfg *Config, args []string) int {
	if len(args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: dservctl set <datapoint> <value>\n")
		return 2
	}

	value := strings.Join(args[1:], " ")
	cmd := fmt.Sprintf("dservSet %s {%s}", args[0], value)
	resp, err := SendToDserv(cfg.Host, cmd)
	if err != nil {
		PrintError("%v", err)
		return 1
	}

	output, isError := ProcessResponse(resp)
	if isError {
		PrintError("%s", output)
		return 1
	}
	if cfg.Verbose && output != "" {
		fmt.Println(output)
	}
	return 0
}

// runTouch triggers subscriber notification for a datapoint via dservTouch.
func runTouch(cfg *Config, args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "Usage: dservctl touch <datapoint>\n")
		return 2
	}

	cmd := "dservTouch " + args[0]
	resp, err := SendToDserv(cfg.Host, cmd)
	if err != nil {
		PrintError("%v", err)
		return 1
	}

	output, isError := ProcessResponse(resp)
	if isError {
		PrintError("%s", output)
		return 1
	}
	if cfg.Verbose && output != "" {
		fmt.Println(output)
	}
	return 0
}

// clearCommand builds the dservClear call for `dservctl clear`.
//
// dservClear with no names empties the whole datapoint table, so that form
// is only sent for an explicit --all. An empty name counts as no name:
// `dservctl clear "$NAME"` with NAME unset must not wipe the server.
func clearCommand(args []string) (cmd string, rc int, ok bool) {
	if rc, ok := checkArgs(args, argSpec{
		usage: "clear <datapoint>... | clear --all\n  --all deletes EVERY datapoint on the server.",
		max:   -1, anywhere: true,
		flags: []string{"--all"},
	}); !ok {
		return "", rc, false
	}
	all := false
	var names []string
	for _, a := range args {
		if a == "--all" {
			all = true
			continue
		}
		f := strings.Fields(a)
		if len(f) == 0 {
			PrintError("empty datapoint name; nothing cleared")
			return "", 2, false
		}
		names = append(names, f...)
	}
	switch {
	case all && len(names) > 0:
		PrintError("give datapoint names or --all, not both; nothing cleared")
		return "", 2, false
	case all:
		return "dservClear", 0, true
	case len(names) == 0:
		PrintError("name the datapoints to clear, or use --all to delete every datapoint on the server")
		return "", 2, false
	}
	return "dservClear " + strings.Join(names, " "), 0, true
}

// runClear clears datapoint(s) via dservClear.
func runClear(cfg *Config, args []string) int {
	cmd, rc, ok := clearCommand(args)
	if !ok {
		return rc
	}

	resp, err := SendToDserv(cfg.Host, cmd)
	if err != nil {
		PrintError("%v", err)
		return 1
	}

	output, isError := ProcessResponse(resp)
	if isError {
		PrintError("%s", output)
		return 1
	}
	if cfg.Verbose && output != "" {
		fmt.Println(output)
	}
	return 0
}
