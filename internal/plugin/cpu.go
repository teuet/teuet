package plugin

import (
	"os"
	"slices"
	"strconv"
	"strings"
)

// CapCPU sets a run's Go build flags and parallelism to its share of the node: GOMAXPROCS and -p are
// max(2, cpus/concurrency), so concurrent runs do not starve each other. The -p flag is
// appended to GOFLAGS, so it is the last flag and wins over any earlier -p.
func CapCPU(env map[string]string, cpus, concurrency int) {
	setCPUCap(env, max(2, cpus/max(1, concurrency)))
}

// CapCheckCPU allows concurrent checks to use a one-CPU share.
func CapCheckCPU(env map[string]string, cpus, concurrency int) {
	setCPUCap(env, max(1, cpus/max(1, concurrency)))
}

func setCPUCap(env map[string]string, n int) {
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
