// Command windows-tests runs the Windows worker package gate.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
)

const exceptionFile = ".github/windows-test-exceptions.txt"

type report struct {
	ran, passed, skipped, listed int
	failures                     []string
}

func (r *report) fail(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r report) write(w io.Writer) {
	fmt.Fprintln(w, "### Windows worker tests")
	fmt.Fprintf(w, "\nTests and subtests ran: %d · Passed: %d · Skipped: %d · Listed exceptions: %d\n\n",
		r.ran, r.passed, r.skipped, r.listed)
	for _, failure := range r.failures {
		fmt.Fprintf(w, "- %s\n", failure)
	}
}

func main() {
	r := checkWindows()
	r.write(os.Stdout)
	if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
		var summary bytes.Buffer
		r.write(&summary)
		if err := os.WriteFile(path, summary.Bytes(), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if len(r.failures) > 0 {
		os.Exit(1)
	}
}

func checkWindows() report {
	var r report
	data, err := os.ReadFile(exceptionFile)
	if err != nil {
		r.fail("Read exceptions: %v", err)
		return r
	}
	exceptions, err := readExceptions(string(data))
	if err != nil {
		r.fail("%v", err)
		return r
	}
	r.listed = len(exceptions)

	build := exec.Command("go", "build", "./cmd/teuet", "./plugins/runtime/...")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		r.fail("Worker and adapter build failed: %v", err)
	}

	list := exec.Command("go", "list", "./internal/plugin/...", "./internal/nodeagent/...",
		"./internal/merge/...", "./internal/cas/...", "./internal/cli/...", "./plugins/runtime/...")
	list.Stderr = os.Stderr
	out, err := list.Output()
	if err != nil {
		r.fail("Could not list worker packages: %v", err)
		return r
	}
	packages := strings.Fields(string(out))
	if len(packages) == 0 {
		r.fail("Go listed no worker packages")
	}
	for _, pkg := range packages {
		fmt.Printf("::group::%s\n", pkg)
		var events bytes.Buffer
		// The native nodeagent Git and ledger drills can outlast the default test timeout.
		test := exec.Command("go", "test", "-count=1", "-timeout=20m", "-json", pkg)
		test.Stdout, test.Stderr = io.MultiWriter(os.Stdout, &events), os.Stderr
		err := test.Run()
		fmt.Println("::endgroup::")
		if err != nil && test.ProcessState == nil {
			r.fail("%s: could not run go test: %v", pkg, err)
			continue
		}
		r.checkPackage(pkg, &events, test.ProcessState.ExitCode(), exceptions)
	}
	return r
}

func readExceptions(data string) (map[string]int, error) {
	exceptions := make(map[string]int)
	for i, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || strings.ContainsAny(fields[0]+fields[1], "*?[]") {
			return nil, fmt.Errorf("%s:%d: expected exact package and test names followed by a reason", exceptionFile, i+1)
		}
		key := fields[0] + " " + fields[1]
		if exceptions[key] != 0 {
			return nil, fmt.Errorf("%s:%d: duplicate exception for %s", exceptionFile, i+1, key)
		}
		exceptions[key] = i + 1
	}
	return exceptions, nil
}

func (r *report) checkPackage(pkg string, input io.Reader, exitCode int, exceptions map[string]int) {
	tests := make(map[string]string)
	diagnostic := make(map[string]bool)
	var outcome, completed string
	var buildFailed bool
	dec := json.NewDecoder(input)
	for {
		var event struct {
			Action, Package, Test, Output, OutputType, FailedBuild string
		}
		err := dec.Decode(&event)
		if err == io.EOF {
			break
		}
		if err != nil {
			r.fail("%s: invalid go test JSON: %v", pkg, err)
			break
		}
		if event.Action == "build-fail" || event.FailedBuild != "" {
			buildFailed = true
		}
		if event.Package != pkg {
			continue
		}
		if event.Test == "" {
			switch event.Action {
			case "output":
				// The testing binary emits a frame when its test run completes.
				if event.OutputType == "frame" && (event.Output == "PASS\n" || event.Output == "FAIL\n") {
					completed = strings.TrimSpace(event.Output)
				} else if !strings.HasPrefix(event.Output, "ok  \t") && !strings.HasPrefix(event.Output, "FAIL\t") {
					completed = ""
				}
			case "pass", "skip", "fail":
				outcome = event.Action
			}
			continue
		}
		switch event.Action {
		case "run", "pass", "skip", "fail":
			tests[event.Test] = event.Action
		case "output":
			if event.OutputType == "error" {
				diagnostic[event.Test] = true
			}
		}
	}

	// A failed child also makes its ancestors fail. Keep any parent whose
	// own error output shows a separate failure.
	failed, ancestors := false, make(map[string]bool)
	for name, action := range tests {
		if action == "fail" {
			failed = true
			for parent := name; strings.Contains(parent, "/"); {
				parent = parent[:strings.LastIndexByte(parent, '/')]
				ancestors[parent] = true
			}
		}
	}
	unfinished := false
	for _, name := range slices.Sorted(maps.Keys(tests)) {
		r.ran++
		key := pkg + " " + name
		line := exceptions[key]
		switch tests[name] {
		case "pass":
			r.passed++
			if line != 0 {
				r.fail("%s passed. Remove %s:%d.", key, exceptionFile, line)
			}
		case "skip":
			r.skipped++
		case "fail":
			if line == 0 && (!ancestors[name] || diagnostic[name]) {
				r.fail("%s failed", key)
			}
		case "run":
			unfinished = true
		}
	}

	switch {
	case buildFailed:
		r.fail("%s: build failed", pkg)
	case unfinished || outcome == "" ||
		(outcome == "pass" && completed != "PASS") ||
		(outcome == "fail" && completed != "FAIL"):
		r.fail("%s ended early (go test exit %d). Subsequent tests may not have run.", pkg, exitCode)
	case (outcome == "fail" && (!failed || exitCode != 1)) || (outcome != "fail" && exitCode != 0):
		r.fail("%s: unexpected go test exit %d with package result %s", pkg, exitCode, outcome)
	}
}
