package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestWindowsPackageGate(t *testing.T) {
	const pkg = "example.invalid/worker"
	const child = "TestParent/child"
	const early = pkg + " ended early (go test exit 1). Subsequent tests may not have run."
	// These streams are from go test -count=1 -json with timing fields and
	// unrelated output removed.
	for _, tc := range []struct {
		name, capture, listed string
		exit                  int
		ran, passed, skipped  int
		wantFailure           string
	}{
		{"clean", "pass", "", 0, 5, 4, 1, ""},
		{"no test files", "empty", "", 0, 0, 0, 0, ""},
		{"unlisted failure", "fail", "", 1, 5, 2, 1, pkg + " " + child + " failed"},
		{"exact subtest exception", "fail", child, 1, 5, 2, 1, ""},
		{"parent exception does not cover child", "fail", "TestParent", 1, 5, 2, 1, pkg + " " + child + " failed"},
		{"parent also failed", "parent", child, 1, 5, 2, 1, pkg + " TestParent failed"},
		{"remove passing exception", "pass", child, 0, 5, 4, 1, pkg + " " + child + " passed. Remove " + exceptionFile + ":2."},
		{"panic even with failing tests listed", "panic", child + " TestStops", 1, 4, 0, 1, early},
		{"exit after listed failure", "exit", child, 1, 4, 0, 1, early},
		{"time limit", "timeout", "", 1, 4, 0, 1, pkg + " TestFailed failed\n" +
			pkg + " ended early (time limit: 20m0s, running TestParent, TestParent/child). Subsequent tests may not have run."},
		{"test build failed", "build", "", 1, 0, 0, 0, pkg + ": build failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := os.Open(filepath.Join("testdata", tc.capture+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer data.Close()

			var list strings.Builder
			fmt.Fprintln(&list, "# Windows exceptions")
			for _, name := range strings.Fields(tc.listed) {
				fmt.Fprintln(&list, pkg, name, "test fixture assumes Unix paths")
			}
			exceptions, err := readExceptions(list.String())
			if err != nil {
				t.Fatal(err)
			}
			r := report{listed: len(exceptions)}
			r.checkPackage(pkg, data, tc.exit, exceptions)

			if got := strings.Join(r.failures, "\n"); got != tc.wantFailure {
				t.Errorf("failures = %q, want %q", got, tc.wantFailure)
			}
			var summary strings.Builder
			r.write(&summary)
			wantCounts := fmt.Sprintf("Tests and subtests ran: %d · Passed: %d · Skipped: %d · Listed exceptions: %d",
				tc.ran, tc.passed, tc.skipped, len(strings.Fields(tc.listed)))
			if !strings.Contains(summary.String(), wantCounts) {
				t.Errorf("summary = %q, want %q", summary.String(), wantCounts)
			}
			if tc.skipped > 0 && !strings.Contains(summary.String(), pkg+" TestSkipped skipped") {
				t.Errorf("summary omitted skipped test: %s", summary.String())
			}
		})
	}
}

func TestWindowsPartPattern(t *testing.T) {
	const list = "TestThird\r\nExample_worker\r\nFuzzParser\r\nTestFirst\r\nTestThird\r\nBenchmarkOnly\r\nok  \texample.invalid/worker\t0.010s"
	for _, input := range []string{list, "TestNew\r\n" + list} {
		for _, name := range []string{"TestFirst", "TestThird", "Example_worker", "FuzzParser", "TestNew", "BenchmarkOnly", "TestFirstExtra"} {
			matches := 0
			for part := 1; part <= 4; part++ {
				pattern := partPattern(input, part, 4)
				if pattern == "" {
					t.Fatalf("part %d is empty", part)
				}
				if regexp.MustCompile(pattern).MatchString(name) {
					matches++
				}
			}
			want := 0
			if strings.Contains("\n"+input, "\n"+name+"\r\n") && name != "BenchmarkOnly" {
				want = 1
			}
			if matches != want {
				t.Errorf("%s belongs to %d parts, want %d", name, matches, want)
			}
		}
	}
}

func TestWindowsWorkerPart(t *testing.T) {
	packages := []string{"example.invalid/d", cli, "example.invalid/c", nodeagent, "example.invalid/b", "example.invalid/a"}
	for i, want := range [][]string{{"example.invalid/a", "example.invalid/d"}, {"example.invalid/b"}, {"example.invalid/c"}} {
		if got := workerPart(slices.Clone(packages), i+1, 3); !slices.Equal(got, want) {
			t.Errorf("part %d got %v, want %v", i+1, got, want)
		}
	}
}

func TestWindowsExceptionSyntax(t *testing.T) {
	for _, line := range []string{
		"example.invalid/worker",
		"example.invalid/worker TestExact",
		"example.invalid/worker * whole package",
		"example.invalid/worker TestParent/* all subtests",
		"example.invalid/worker TestExact reason\nexample.invalid/worker TestExact duplicate",
	} {
		if _, err := readExceptions(line); err == nil {
			t.Errorf("accepted invalid exception %q", line)
		}
	}
}
