package main

import "testing"

// A bare dservClear wipes the server, so only an explicit --all may send it.
func TestClearCommand(t *testing.T) {
	for _, c := range []struct {
		args []string
		cmd  string
		rc   int
	}{
		{nil, "", 2},
		{[]string{""}, "", 2},
		{[]string{"  "}, "", 2},
		{[]string{"a", ""}, "", 2},
		{[]string{"--al"}, "", 2},
		{[]string{"-a"}, "", 2},
		{[]string{"a", "--all"}, "", 2},
		{[]string{"--all", "a"}, "", 2},
		{[]string{"--help"}, "", 0},
		{[]string{"a"}, "dservClear a", 0},
		{[]string{"a", "b/c"}, "dservClear a b/c", 0},
		{[]string{"a b"}, "dservClear a b", 0},
		{[]string{"--all"}, "dservClear", 0},
	} {
		cmd, rc, ok := clearCommand(c.args)
		if cmd != c.cmd || rc != c.rc || ok != (c.cmd != "") {
			t.Errorf("clear %q: %q rc=%d ok=%v, want %q rc=%d", c.args, cmd, rc, ok, c.cmd, c.rc)
		}
	}
}
