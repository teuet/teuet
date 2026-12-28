package plugin

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// scopedGoTimeout gives a two-CPU run up to forty minutes and leaves time for
// reporting after Go prints its timeout. The run deadline still bounds the process.
func scopedGoTimeout(ctx context.Context, env []string, now time.Time) time.Duration {
	cpus, _ := strconv.Atoi(envValue(env, "GOMAXPROCS"))
	limit := 10 * time.Minute * 8 / time.Duration(max(1, min(8, cpus)))
	if deadline, ok := ctx.Deadline(); ok {
		left := deadline.Sub(now)
		limit = min(limit, left-min(time.Minute, left/5))
	}
	return max(time.Nanosecond, limit)
}

// RunScopedGoTest runs a generated command without changing the probe text or cache key.
func RunScopedGoTest(ctx context.Context, dir string, env []string, spec string, onOutput func()) (RunCommandResult, error) {
	limit := scopedGoTimeout(ctx, env, time.Now())
	command := "exec go test -timeout=" + limit.String() + " -json=false"
	for _, arg := range strings.Fields(strings.TrimPrefix(spec, "go test ")) {
		command += " " + domain.ShellQuote(arg)
	}
	return runScopedGoCommand(ctx, dir, env, command, onOutput, limit)
}

func runScopedGoCommand(ctx context.Context, dir string, env []string, command string, onOutput func(), limit time.Duration) (RunCommandResult, error) {
	result, err := runShellCommand(ctx, dir, env, verifierOutputLimit, onOutput, command)
	if result.TimeLimit == 0 && ScopedGoTimeout(result) != nil {
		result.TimeLimit = limit
	}
	return result, err
}

var (
	timeoutPanic = regexp.MustCompile(`^panic: test timed out after [0-9][0-9.hmµns]+$`)
	runningTest  = regexp.MustCompile(`^\t\t(\S+) \([0-9][0-9.hmµns]+\)$`)
)

// ScopedGoTimeout reports a timeout only if every failing package ended at
// Go's test deadline and no test failed. Go prints each package as a block.
func ScopedGoTimeout(res RunCommandResult) *domain.ScopedTimeout {
	if res.ExitCode != 1 || incompleteGoOutput(res.Stdout, res.Stderr) {
		return nil
	}
	var tests, pending []string
	timedOut, listing, found := false, false, false
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		switch {
		case failedTestLine.MatchString(strings.TrimSpace(line)):
			return nil
		case timeoutPanic.MatchString(line):
			timedOut = true
		case timedOut && line == "\trunning tests:":
			listing = true
		default:
			if listing {
				if match := runningTest.FindStringSubmatch(line); match != nil {
					pending = append(pending, match[1])
					continue
				}
				listing = false
			}
			if match := packageResult.FindStringSubmatch(line); match != nil {
				if strings.HasPrefix(line, "FAIL") {
					if !timedOut || strings.Contains(line, " [") {
						return nil
					}
					found = true
					for _, name := range pending {
						tests = append(tests, match[1]+": "+name)
					}
				}
				timedOut, pending = false, nil
			}
		}
	}
	if !found || timedOut {
		return nil
	}
	tests = slices.DeleteFunc(tests, func(test string) bool {
		_, redacted := domain.RedactText(test)
		return redacted != 0
	})
	slices.Sort(tests)
	return &domain.ScopedTimeout{Tests: slices.Compact(tests)}
}
