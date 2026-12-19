package plugin

import (
	"strings"
	"testing"
)

// TestRunEnvCapsCPUByConcurrency checks that each run's Go parallelism is its share of the
// node's cores, never below two.
func TestRunEnvCapsCPUByConcurrency(t *testing.T) {
	for _, tc := range []struct {
		name              string
		cpus, concurrency int
		wantProcs         string
	}{
		{name: "share of 32 cores across 10 slots", cpus: 32, concurrency: 10, wantProcs: "3"},
		{name: "floor of two on a small node", cpus: 4, concurrency: 10, wantProcs: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{}
			CapCPU(env, tc.cpus, tc.concurrency)
			if env["GOMAXPROCS"] != tc.wantProcs {
				t.Fatalf("GOMAXPROCS = %q, want %q", env["GOMAXPROCS"], tc.wantProcs)
			}
			if !strings.HasSuffix(env["GOFLAGS"], " -p="+tc.wantProcs) && env["GOFLAGS"] != "-p="+tc.wantProcs {
				t.Fatalf("GOFLAGS = %q, want -p=%s", env["GOFLAGS"], tc.wantProcs)
			}
		})
	}
}
