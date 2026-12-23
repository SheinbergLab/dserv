package main

import (
	"fmt"
	"os"
	"strings"
)

// argSpec declares every argument a command that writes takes. checkArgs
// refuses the rest before the command contacts anything: these commands
// used to skip what they did not know, so `libs push --help` pushed, and a
// mistyped --dry-run or --to went ahead with the default.
//
// The command still parses its own arguments. An option added there but
// not here is refused, never ignored.
type argSpec struct {
	usage    string   // what follows "Usage: dservctl "
	min, max int      // positional arguments; max < 0 means no limit
	anywhere bool     // positionals may follow options (else the first min come first)
	values   []string // options that take a value
	flags    []string // options that do not
}

// checkArgs reports whether the command should go on. If not, rc is its
// exit code: 0 for --help, 2 for a refusal.
func checkArgs(args []string, s argSpec) (rc int, ok bool) {
	has := func(list []string, a string) bool {
		for _, x := range list {
			if x == a {
				return true
			}
		}
		return false
	}
	refuse := func(format string, a ...interface{}) (int, bool) {
		PrintError(format, a...)
		fmt.Fprintf(os.Stderr, "Usage: dservctl %s\n", s.usage)
		return 2, false
	}

	npos := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case has(s.values, a) || has(s.flags, a):
			if !s.anywhere && npos < s.min {
				return refuse("%s must come after the required arguments", a)
			}
			if has(s.flags, a) {
				continue
			}
			// "--comment --dry-run" is a missing value, not a comment.
			if i+1 >= len(args) || has(s.values, args[i+1]) || has(s.flags, args[i+1]) {
				return refuse("%s needs a value", a)
			}
			i++
		case a == "--help" || a == "-h":
			fmt.Printf("Usage: dservctl %s\n", s.usage)
			return 0, false
		case a == "--json" || a == "-r":
			return refuse("%s is a global option: put it before the command", a)
		case strings.HasPrefix(a, "-"):
			return refuse("unknown option %q", a)
		default:
			npos++
			if s.max >= 0 && npos > s.max {
				return refuse("unexpected argument %q", a)
			}
		}
	}
	if npos < s.min {
		return refuse("missing argument")
	}
	return 0, true
}
