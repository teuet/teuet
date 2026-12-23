package plugin

import (
	"bytes"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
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
		{name: "share of 32 cores across 10 runs", cpus: 32, concurrency: 10, wantProcs: "3"},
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

// TestDetachedChildDeprioritized verifies that child processes run at a lower scheduling
// priority (higher nice value) than the node agent so CPU-bound work cannot starve heartbeats.
func TestDetachedChildDeprioritized(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux priority check")
	}
	prio, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if err != nil {
		t.Fatalf("Getpriority: %v", err)
	}
	parentNice := 20 - prio

	// Hold the child on stdin until startProcess (which calls deprioritizeProcess) returns.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := detachedCommand(t.TempDir(), nil, "sh", "-c", "cat >/dev/null; nice")
	var out bytes.Buffer
	cmd.Stdin = r
	cmd.Stdout = &out
	proc, err := startProcess(cmd)
	_ = r.Close()
	if err != nil {
		_ = w.Close()
		t.Fatalf("startProcess: %v", err)
	}
	_ = w.Close()
	if code, err := proc.wait(t.Context()); err != nil || code != 0 {
		t.Fatalf("wait = (%d, %v)", code, err)
	}
	childNice, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatalf("parse child nice %q: %v", out.String(), err)
	}
	want := min(19, parentNice+10)
	if childNice < want {
		t.Fatalf("child nice = %d, want >= %d (parent nice = %d)", childNice, want, parentNice)
	}
}
