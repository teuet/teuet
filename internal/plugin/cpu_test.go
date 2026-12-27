package plugin

import (
	"strings"
	"testing"
)

func TestCapCPU(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threads   int
		wantProcs string
	}{
		{name: "requested limit", threads: 3, wantProcs: "3"},
		{name: "floor of two", threads: 0, wantProcs: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{}
			CapCPU(env, tc.threads)
			if env["GOMAXPROCS"] != tc.wantProcs {
				t.Fatalf("GOMAXPROCS = %q, want %q", env["GOMAXPROCS"], tc.wantProcs)
			}
			if !strings.HasSuffix(env["GOFLAGS"], " -p="+tc.wantProcs) && env["GOFLAGS"] != "-p="+tc.wantProcs {
				t.Fatalf("GOFLAGS = %q, want -p=%s", env["GOFLAGS"], tc.wantProcs)
			}
		})
	}
}
