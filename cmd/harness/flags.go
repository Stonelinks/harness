package main

import (
	"slices"
	"strings"
)

// parseArgs reads the flags a subcommand allows, bools taking no value and
// values taking one, and returns them with the positionals. An unknown flag, a
// flag given twice, or a missing, empty or dash-led value is a usage error.
// A token with whitespace is a positional, so a query can start with "--".
// The caller splits off any "--" first.
func parseArgs(args []string, bools, values []string) (map[string]string, []string, error) {
	flags := map[string]string{}
	var pos []string
	for len(args) > 0 {
		a := args[0]
		args = args[1:]
		if !strings.HasPrefix(a, "-") || a == "-" || strings.ContainsAny(a, " \t\n") {
			pos = append(pos, a)
			continue
		}
		if _, dup := flags[a]; dup {
			return nil, nil, usageErr("%s given twice", a)
		}
		switch {
		case slices.Contains(bools, a):
			flags[a] = ""
		case slices.Contains(values, a):
			if len(args) == 0 || args[0] == "" || strings.HasPrefix(args[0], "-") {
				return nil, nil, usageErr("%s needs a value", a)
			}
			flags[a], args = args[0], args[1:]
		default:
			return nil, nil, usageErr("unknown flag %s", a)
		}
	}
	return flags, pos, nil
}

// listValue splits a comma-separated flag value; nil when the flag is absent.
func listValue(flags map[string]string, name string) ([]string, error) {
	v, ok := flags[name]
	if !ok {
		return nil, nil
	}
	list := strings.Split(v, ",")
	if slices.Contains(list, "") {
		return nil, usageErr("%s has an empty item: %q", name, v)
	}
	return list, nil
}
