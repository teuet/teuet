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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const exceptionFile = ".github/windows-test-exceptions.txt"
const nodeagent = "github.com/teuet/teuet/internal/nodeagent"
const cli = "github.com/teuet/teuet/internal/cli"

var workerPackages = []string{"./cmd/teuet", "./internal/plugin/...", "./internal/nodeagent/...",
	"./internal/merge/...", "./internal/cas/...", "./internal/cli/...", "./plugins/runtime/..."}

type report struct {
	ran, passed, skipped, listed int
	topLevel                     int
	failures, notes, unfinished  []string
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
	for _, note := range r.notes {
		fmt.Fprintf(w, "- %s\n", note)
	}
}

func main() {
	if args := os.Args[1:]; len(args) != 0 && strings.HasPrefix(args[0], "-") {
		os.Exit(scopedWindows(args))
	}
	r := checkWindows(os.Args[1:])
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

func checkWindows(args []string) report {
	var r report
	exceptions, err := loadExceptions()
	if err != nil {
		r.fail("%v", err)
		return r
	}
	r.listed = len(exceptions)

	if len(args) != 1 {
		r.fail("Usage: windows-tests cli|part/total")
		return r
	}

	if args[0] == "cli" {
		r.runPackage(cli, exceptions)
		return r
	}

	index, total, _ := strings.Cut(args[0], "/")
	part, partErr := strconv.Atoi(index)
	parts, partsErr := strconv.Atoi(total)
	if partErr != nil || partsErr != nil || part < 1 || part > parts {
		r.fail("Expected part/total, got %q", args[0])
		return r
	}
	pattern, err := discoverPart(part, parts)
	if err != nil {
		r.fail("%v", err)
		return r
	}
	r.runPackage(nodeagent, exceptions, "-run", pattern)

	list := exec.Command("go", append([]string{"list"}, workerPackages...)...)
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
	for _, pkg := range workerPart(packages, part, parts) {
		r.runPackage(pkg, exceptions)
	}
	return r
}

// Each numbered job runs part of nodeagent and a share of the other worker packages.
func workerPart(packages []string, part, parts int) []string {
	packages = slices.DeleteFunc(packages, func(pkg string) bool {
		return pkg == cli || pkg == nodeagent
	})
	slices.Sort(packages)
	return selectPart(packages, part, parts)
}

func discoverPart(part, parts int) (string, error) {
	list := exec.Command("go", "test", "-list", ".", nodeagent)
	list.Stderr = os.Stderr
	out, err := list.Output()
	if err != nil {
		return "", fmt.Errorf("%s: could not list tests: %w\n%s", nodeagent, err, out)
	}
	pattern := partPattern(string(out), part, parts)
	if pattern == "" {
		return "", fmt.Errorf("%s: no tests found for part %d/%d", nodeagent, part, parts)
	}
	return pattern, nil
}

var testName = regexp.MustCompile(`^(Test|Fuzz|Example)[\pL\p{Nd}_]*$`)

// Every parts-th name in the sorted list belongs to the same part.
// Go's -run selects all subtests of each selected top-level name.
func partPattern(list string, part, parts int) string {
	var names []string
	for line := range strings.SplitSeq(list, "\n") {
		if name := strings.TrimSuffix(line, "\r"); testName.MatchString(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	return runPattern(selectPart(names, part, parts))
}

func selectPart(names []string, part, parts int) []string {
	var selected []string
	for i := part - 1; i < len(names); i += parts {
		selected = append(selected, names[i])
	}
	return selected
}

func runPattern(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return "^(" + strings.Join(names, "|") + ")$"
}

func (r *report) runPackage(pkg string, exceptions map[string]int, flags ...string) {
	fmt.Printf("::group::%s\n", pkg)
	var events bytes.Buffer
	test := exec.Command("go", append([]string{"test", "-count=1", "-timeout=20m", "-json", pkg}, flags...)...)
	test.Stdout, test.Stderr = io.MultiWriter(os.Stdout, &events), os.Stderr
	err := test.Run()
	fmt.Println("::endgroup::")
	if test.ProcessState == nil {
		r.fail("%s: could not run go test: %v", pkg, err)
		return
	}
	r.checkPackage(pkg, &events, test.ProcessState.ExitCode(), exceptions)
}

func loadExceptions() (map[string]int, error) {
	data, err := os.ReadFile(exceptionFile)
	if err != nil {
		return nil, fmt.Errorf("read exceptions: %w", err)
	}
	return readExceptions(string(data))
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
	r.readPackage(pkg, input, exitCode, exceptions, false, 0)
}

func (r *report) readPackage(pkg string, input io.Reader, exitCode int, exceptions map[string]int, scoped bool, limit time.Duration) []string {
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
		if event.Action == "output" {
			if duration, ok := strings.CutPrefix(event.Output, "panic: test timed out after "); ok {
				if parsed, err := time.ParseDuration(strings.TrimSpace(duration)); err == nil {
					limit = parsed
				}
			}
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
		case "run", "pause", "pass", "skip", "fail":
			tests[event.Test] = event.Action
		case "cont":
			tests[event.Test] = "run"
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
	var running, failedNames []string
	for _, name := range slices.Sorted(maps.Keys(tests)) {
		r.ran++
		if scoped && !strings.Contains(name, "/") {
			r.topLevel++
		}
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
			r.notes = append(r.notes, key+" skipped")
		case "fail":
			if !ancestors[name] || diagnostic[name] {
				if line == 0 {
					if !scoped {
						r.fail("%s failed", key)
					}
					failedNames = append(failedNames, name)
				} else {
					r.notes = append(r.notes, key+" failed (listed exception)")
				}
			}
		case "run":
			running = append(running, name)
			unfinished = true
		case "pause":
			if scoped {
				running = append(running, name)
			}
			unfinished = true
		}
	}

	switch {
	case buildFailed:
		r.fail("%s: build failed", pkg)
	case limit > 0 && (scoped || exitCode != 0):
		detail := "time limit: " + limit.String()
		if len(running) != 0 {
			detail += ", running " + strings.Join(running, ", ")
		}
		if scoped {
			r.notes = append(r.notes, fmt.Sprintf("%s: not finished (%s)", pkg, detail))
			if len(running) == 0 {
				r.unfinished = append(r.unfinished, pkg)
			}
			for _, name := range running {
				r.unfinished = append(r.unfinished, pkg+" "+name)
			}
		} else {
			r.fail("%s ended early (%s). Subsequent tests may not have run.", pkg, detail)
		}
	case unfinished || outcome == "" ||
		(outcome == "pass" && completed != "PASS") ||
		(outcome == "fail" && completed != "FAIL"):
		if scoped {
			r.unfinished = append(r.unfinished, pkg)
		}
		r.fail("%s ended early (go test exit %d). Subsequent tests may not have run.", pkg, exitCode)
	case (outcome == "fail" && (!failed || exitCode != 1)) || (outcome != "fail" && exitCode != 0):
		r.fail("%s: unexpected go test exit %d with package result %s", pkg, exitCode, outcome)
	}
	return failedNames
}
