package domain

import (
	"slices"
	"strings"
	"unicode"
)

// BaseBrokenRootCauseKey returns the root-cause key for a repeated failing Go test on one
// repository.
func BaseBrokenRootCauseKey(repo ID, test string) string {
	return "base_broken:" + string(repo) + ":" + test
}

// ParseBaseBrokenSubject extracts the failed Go test name from a repository's base_broken
// alert, ignoring the repo-level scoped-verify alert (including its per-owner key).
func ParseBaseBrokenSubject(alert Alert, repo ID) (string, bool) {
	if alert.Kind != AlertBaseBroken {
		return "", false
	}
	rest, ok := strings.CutPrefix(alert.RootCauseKey, "base_broken:"+string(repo)+":")
	if !ok || rest == "" || rest == string(alert.Addressee) {
		return "", false
	}
	name, _, _ := strings.Cut(rest, " (")
	if !isGoTestName(name) {
		return "", false
	}
	return rest, true
}

// ParseProbeFailure reads a probe's recorded failure text (ProbeFailureField) and returns the
// named Go tests it reports, whether any other failure (unnamed package, panic, or truncated
// tests) was present, and whether the failure was caused by a time limit or killed process.
func ParseProbeFailure(text string) (tests []string, otherFailure, timeoutOrKill bool) {
	if strings.TrimSpace(text) == "" {
		return nil, false, false
	}
	lines := strings.Split(text, "\n")
	if slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "--- FAIL: ") }) {
		return parseRawGoTestFailure(lines)
	}
	inExample, inPanic := false, false
	for _, line := range lines {
		switch {
		case line == "", strings.HasPrefix(line, "Commit: "):
			inExample, inPanic = false, false
		case strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t"):
		case strings.HasPrefix(line, "Failed without naming a test: "),
			strings.HasPrefix(line, "FAIL\t"),
			strings.HasSuffix(line, " more failed tests"):
			inExample, inPanic = false, false
			otherFailure = true
		case strings.HasPrefix(line, "panic: "):
			inExample, inPanic = false, true
			otherFailure = true
			if isTimeoutOrKillLine(line) {
				timeoutOrKill = true
			}
		default:
			if key, name, ok := parseGoTestHeader(line, !inExample && !inPanic); ok {
				if !slices.Contains(tests, key) {
					tests = append(tests, key)
				}
				inExample = strings.HasPrefix(name, "Example")
				inPanic = false
				continue
			}
			if !inExample && isTimeoutOrKillLine(line) {
				timeoutOrKill = true
			}
		}
	}
	if timeoutOrKill {
		return nil, false, true
	}
	return tests, otherFailure, false
}

func parseRawGoTestFailure(lines []string) (tests []string, otherFailure, timeoutOrKill bool) {
	type entry struct{ name, pkg string }
	var raw []entry
	first := 0
	inExample := false
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "--- FAIL: "):
			name, _, _ := strings.Cut(strings.TrimPrefix(line, "--- FAIL: "), " ")
			if isGoTestName(name) {
				raw = append(raw, entry{name: name})
				inExample = strings.HasPrefix(name, "Example")
			} else {
				otherFailure = true
				inExample = false
			}
		case strings.HasPrefix(line, "FAIL\t") || strings.HasPrefix(line, "ok  \t"):
			inExample = false
			pkgFail := strings.HasPrefix(line, "FAIL\t")
			rest := strings.TrimPrefix(strings.TrimPrefix(line, "FAIL\t"), "ok  \t")
			pkg := ""
			if fields := strings.Fields(rest); len(fields) > 0 {
				pkg = fields[0]
			}
			if pkgFail && first == len(raw) {
				otherFailure = true
			} else if pkg != "" {
				for i := first; i < len(raw); i++ {
					if raw[i].pkg == "" {
						raw[i].pkg = pkg
					}
				}
			}
			first = len(raw)
		case line == "FAIL", strings.HasPrefix(line, "=== "), strings.HasPrefix(line, "--- "):
			inExample = false
		case !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") && !inExample:
			if isTimeoutOrKillLine(line) {
				timeoutOrKill = true
			}
		}
	}
	if timeoutOrKill {
		return nil, false, true
	}
	for _, e := range raw {
		key := e.name
		if e.pkg != "" {
			key += " (" + e.pkg + ")"
		}
		if !slices.Contains(tests, key) {
			tests = append(tests, key)
		}
	}
	return tests, otherFailure, false
}

func parseGoTestHeader(line string, allowBare bool) (key, name string, ok bool) {
	if n, rest, hasPkg := strings.Cut(line, " ("); hasPkg && strings.HasSuffix(rest, ")") {
		pkg := strings.TrimSuffix(rest, ")")
		if isGoTestName(n) && pkg != "" && !strings.ContainsAny(pkg, " \t") {
			return n + " (" + pkg + ")", n, true
		}
		return "", "", false
	}
	if allowBare && isGoTestName(line) {
		return line, line, true
	}
	return "", "", false
}

// isGoTestName reports whether name is a Go test, example, fuzz, or benchmark name
// (optionally with /subtest segments) as emitted by go test.
func isGoTestName(name string) bool {
	if name == "" || strings.ContainsAny(name, " \t") {
		return false
	}
	top, _, _ := strings.Cut(name, "/")
	matchedPrefix := false
	for _, prefix := range []string{"Test", "Example", "Fuzz", "Benchmark"} {
		if rest, ok := strings.CutPrefix(top, prefix); ok {
			if rest == "" {
				matchedPrefix = true
				break
			}
			r := []rune(rest)[0]
			if !unicode.IsLower(r) {
				matchedPrefix = true
				break
			}
		}
	}
	if !matchedPrefix {
		return false
	}
	for _, r := range top {
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isTimeoutOrKillLine(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	return strings.Contains(lower, "test timed out") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "time limit") ||
		strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "likely hung go tests") ||
		strings.Contains(lower, "exit code 124") ||
		strings.Contains(lower, "signal: killed") ||
		strings.Contains(lower, "sigkill") ||
		strings.Contains(lower, "exit code 137") ||
		strings.Contains(lower, "exit status 137") ||
		lower == "killed"
}
