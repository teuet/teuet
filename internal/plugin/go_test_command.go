package plugin

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// NarrowGoTest selects exact top-level tests, or the whole package when its names are empty.
// Isolation runs one command per test, otherwise each package runs once.
func NarrowGoTest(spec string, tests map[string][]string, isolate bool, flags ...string) string {
	if len(tests) == 0 {
		return ""
	}
	var prefix string
	if i := strings.LastIndex(spec, " && "); i >= 0 {
		prefix, spec = spec[:i+4], spec[i+4:]
	}
	cmd, ok := domain.ParseGoTestForRetry(spec)
	if !ok {
		cmd, ok = domain.ParseGoTestForRetry(spec + " .")
	}
	if !ok {
		return ""
	}
	args := append(slices.Clone(cmd.Env), "go", "test", "-count=1")
	args = append(args, flags...)
	for _, flag := range cmd.Flags {
		if flag != "-json" {
			args = append(args, flag)
		}
	}
	command := strings.Join(args, " ")
	var commands []string
	for _, pkg := range slices.Sorted(maps.Keys(tests)) {
		target, ok := domain.ParseGoTest("go test " + pkg)
		if !ok || target.Wildcard || len(target.Packages) != 1 || target.Packages[0] != pkg {
			return ""
		}
		names := slices.Clone(tests[pkg])
		if len(names) == 0 {
			commands = append(commands, command+" "+domain.ShellQuote(pkg))
			continue
		}
		for i, name := range names {
			top, _, _ := strings.Cut(name, "/")
			names[i] = regexp.QuoteMeta(top)
		}
		slices.Sort(names)
		names = slices.Compact(names)
		if !isolate {
			names = []string{"(" + strings.Join(names, "|") + ")"}
		}
		for _, name := range names {
			selector := "-run=^" + name + "$"
			commands = append(commands, command+" "+domain.ShellQuote(selector)+" "+domain.ShellQuote(pkg))
		}
	}
	if len(commands) == 1 {
		return prefix + commands[0]
	}
	return prefix + "{ status=0; " + strings.Join(commands, " || status=$?; ") + " || status=$?; exit \"$status\"; }"
}
