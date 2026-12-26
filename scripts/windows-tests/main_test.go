package main

import (
	"fmt"
	"os"
	"path/filepath"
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
		})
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
