package plugin

import (
	"os"
	"slices"
	"strconv"
	"strings"
)

// CapCPU sets GOMAXPROCS and Go's -p flag with a floor of two threads.
// Appending -p to GOFLAGS lets it override any earlier -p.
func CapCPU(env map[string]string, threads int) {
	n := max(2, threads)
	env["GOMAXPROCS"] = strconv.Itoa(n)
	goflags := env["GOFLAGS"]
	if goflags == "" {
		goflags = os.Getenv("GOFLAGS")
	}
	// -trimpath keeps the build cache keyed by package, not by worktree path: runs in
	// short-lived worktrees otherwise never reuse a cache entry and grow it without bound.
	env["GOFLAGS"] = strings.TrimSpace(goflags + " -trimpath -p=" + strconv.Itoa(n))
}

// envValue returns the value of key in a KEY=value environment slice, or "".
func envValue(env []string, key string) string {
	for _, kv := range slices.Backward(env) {
		if k, v, ok := strings.Cut(kv, "="); ok && envKey(k) == envKey(key) {
			return v
		}
	}
	return ""
}
