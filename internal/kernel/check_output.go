package kernel

import (
	"cmp"

	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/plugin"
)

type checkOutput struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error"`
	Spec     string `json:"check_spec"`
	Result   string `json:"result"`
	Scoped   *struct {
		Reason            string
		WaveringTests     []string `json:"wavering_tests"`
		SkippedBrokenBase []string `json:"skipped_broken_base"`
	} `json:"scoped"`
}

// readEvidence returns the output that decided a failed check, why the check was judged a failure,
// if that is not its exit code, and the commit it ran on.
func readEvidence(evidence []byte) (out checkOutput, judged, commit string) {
	var e struct {
		checkOutput
		Commit   string
		Mutation *struct {
			Delivered *checkOutput
			Reason    string
		}
		FailOnBase *struct {
			Delivery *checkOutput
			Base     *checkOutput
			Reason   string
		} `json:"fail_on_base"`
	}
	if json.Unmarshal(evidence, &e) != nil {
		return checkOutput{Stdout: string(evidence)}, "", ""
	}
	out = e.checkOutput
	if e.Mutation != nil {
		judged = e.Mutation.Reason
		if e.Mutation.Delivered != nil {
			out = *e.Mutation.Delivered
		}
	}
	if e.FailOnBase != nil {
		judged = e.FailOnBase.Reason
		if e.FailOnBase.Delivery != nil {
			out = *e.FailOnBase.Delivery
		} else if e.FailOnBase.Base != nil {
			out = *e.FailOnBase.Base
		}
	}
	out.Spec = e.Spec
	return out, judged, e.Commit
}

// failureText says in one line why a check failed: the failed Go tests with the first lines of
// the first one's error, else why the check was judged a failure, else the first lines it printed.
func failureText(evidence []byte) string {
	out, judged, _ := readEvidence(evidence)
	if reason := out.scopedReason(); reason != "" {
		text, _ := capBytes(strings.Join(strings.Fields(briefLines(reason)), " "), failedOutputMax)
		return text
	}
	if out.Result == "pass" {
		return ""
	}
	tests, _ := failedTests(out.Stdout + "\n" + out.Stderr)
	return reasonText(cmp.Or(testFailures(tests), judged, out.Error,
		firstLines(strings.Split(out.Stderr+"\n"+out.Stdout, "\n")), fmt.Sprintf("exit code %d", out.ExitCode)))
}

func (out checkOutput) scopedReason() string {
	if out.Scoped != nil && (out.Result != "pass" || len(out.Scoped.SkippedBrokenBase) > 0) {
		return out.Scoped.Reason
	}
	return ""
}

func (out checkOutput) onlyRedBase() bool {
	reason := out.scopedReason()
	return out.Scoped != nil && len(out.Scoped.SkippedBrokenBase) > 0 &&
		strings.HasPrefix(reason, "red on the base already, skipped: ") &&
		strings.Contains(reason, " (no verdict: ") && !strings.Contains(reason, "\n")
}

const (
	namedTests = 5
	// failedOutputMax bounds what a brief shows of one failed check, in bytes. Each failed test
	// gets an equal share, but not less than failedTestMin.
	failedOutputMax = 2 << 10
	failedTestMin   = 256
)

// ScopedGoTestFailure formats a local run with the same output bound as the worker brief.
func ScopedGoTestFailure(res plugin.RunCommandResult) string {
	if tests, _ := failedTests(briefLines(res.Stdout + "\n" + res.Stderr)); slices.ContainsFunc(tests, hasFailLine) {
		return failedTestsHead(tests, failedOutputMax)
	}
	out := checkOutput{Stdout: res.Stdout, Stderr: res.Stderr, Spec: "go test"}
	return cmp.Or(outputEnd(out), fmt.Sprintf("exit code %d, no output", res.ExitCode))
}

// failedOutput is the part of the evidence that names the failure, for a brief: the commit, and the
// failed tests with their messages or, when there are none, the end of the output.
func failedOutput(evidence []byte) string {
	out, judged, commit := readEvidence(evidence)
	var parts []string
	if commit != "" {
		parts = append(parts, "Commit: "+commit)
	}
	if out.Scoped != nil && out.Scoped.Reason != "" {
		text, _ := capBytes(briefLines(out.Scoped.Reason), failedOutputMax)
		parts = append(parts, text)
	}
	for _, reason := range []string{judged, out.Error} {
		if reason != "" {
			text, _ := capBytes(briefLines(reason), failedTestMin)
			parts = append(parts, text)
		}
	}
	tests, packages := failedTests(out.Stdout + "\n" + out.Stderr)
	switch {
	case slices.ContainsFunc(tests, hasFailLine):
		parts = append(parts, outputEnd(out))
	case len(tests) > 0 && out.mayBeGoTest():
		share, left := max(failedOutputMax/len(tests), failedTestMin), failedOutputMax
		for i, test := range tests {
			text, isCut := capBytes(briefLines(test.String()), share)
			if isCut {
				text += " [cut]"
			}
			if left -= len(text); left < 0 && i > 0 {
				parts = append(parts, fmt.Sprintf("%d more failed tests", len(tests)-i))
				break
			}
			parts = append(parts, text)
		}
		if len(packages) > 0 {
			text, _ := capBytes("Failed without naming a test: "+strings.Join(packages, ", "), failedTestMin)
			parts = append(parts, text)
		}
	case judged == "" || out.ExitCode != 0: // else the command passed, and its output says nothing
		parts = append(parts, cmp.Or(outputEnd(out), fmt.Sprintf("exit code %d, no output", out.ExitCode)))
	}
	return strings.Join(parts, "\n")
}

// briefLines makes output safe to show in a brief and keeps its lines.
func briefLines(text string) string {
	return strings.TrimSpace(redact(terminalCodes.ReplaceAllString(text, "")))
}

// outputEnd returns the failed Go tests or leading Go panic/build/race lines first, followed
// by the end of what a command printed (without passed-test lines), within failedOutputMax.
// A non-Go check returns only the end of its output.
func outputEnd(out checkOutput) string {
	raw := redact(terminalCodes.ReplaceAllString(out.Stdout+"\n"+out.Stderr, ""))
	lines := slices.DeleteFunc(strings.Split(raw, "\n"), passedLine)
	text := strings.TrimSpace(strings.Join(lines, "\n"))
	if text == "" {
		return ""
	}
	var head string
	if tests, _ := failedTests(raw); slices.ContainsFunc(tests, hasFailLine) {
		head = failedTestsHead(tests, failedOutputMax-outputTailReserve)
	} else if out.mayBeGoTest() {
		head = goDiagnosticHead(lines, failedOutputMax/2)
	}
	return joinHeadAndTail(head, text)
}

const (
	outputCutMarker   = "[earlier output cut] "
	outputTailReserve = 512
)

var goTestSpec = regexp.MustCompile(`(?:^|[\s;&|])go[ \t]+test(?:\s|$)`)

func (out checkOutput) mayBeGoTest() bool {
	// A wrapper around go test can still identify itself by Go's package result.
	return out.Spec == "" || goTestSpec.MatchString(out.Spec) ||
		strings.Contains("\n"+out.Stdout+"\n"+out.Stderr, "\nFAIL\t")
}

func failedTestsHead(tests []failedTest, limit int) string {
	var full strings.Builder
	for i, test := range tests {
		if i > 0 {
			full.WriteByte('\n')
		}
		full.WriteString(cmp.Or(test.failLine, test.name))
		for _, line := range test.lines {
			full.WriteByte('\n')
			full.WriteString(line)
		}
	}
	if full.Len() <= limit {
		return full.String()
	}

	var b strings.Builder
	for i, test := range tests {
		header := cmp.Or(test.failLine, test.name)
		if i == 0 {
			clipped, _ := capBytes(header, limit)
			b.WriteString(clipped)
			continue
		}
		omit := fmt.Sprintf("\n%d more failed tests", len(tests)-i)
		if b.Len()+1+len(header)+len(omit) > limit {
			b.WriteString(omit)
			return b.String()
		}
		b.WriteByte('\n')
		b.WriteString(header)
	}

	var withErrors []failedTest
	for _, test := range tests {
		if len(test.lines) > 0 {
			withErrors = append(withErrors, test)
		}
	}
	shown := 0
	for i, test := range withErrors {
		rem := limit - b.Len()
		after := len(withErrors) - i - 1
		omitLen := 0
		if after > 0 {
			omitLen = len(fmt.Sprintf("\n%d more failed test errors omitted", after))
		}
		avail := rem - 1 - omitLen
		if avail < len(test.name)+4 {
			break
		}
		block := test.name + ":\n" + strings.Join(test.lines, "\n")
		share := max(avail/(after+1), failedTestMin)
		clipped, cut := capBytes(block, min(share, avail))
		if cut && len(clipped)+len(" [cut]") <= avail {
			clipped += " [cut]"
		}
		b.WriteByte('\n')
		b.WriteString(clipped)
		shown++
	}
	if omitted := len(withErrors) - shown; omitted > 0 {
		if shown == 0 {
			fmt.Fprintf(&b, "\n%d failed test errors omitted", omitted)
		} else {
			fmt.Fprintf(&b, "\n%d more failed test errors omitted", omitted)
		}
	}
	return b.String()
}

func goDiagnosticHead(lines []string, limit int) string {
	hasBuildFail := slices.ContainsFunc(lines, func(l string) bool {
		return strings.HasPrefix(l, "FAIL\t") && (strings.Contains(l, "[build failed]") || strings.Contains(l, "[setup failed]"))
	})
	idx := -1
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "panic: "),
			strings.HasPrefix(line, "fatal error: "),
			strings.HasPrefix(line, "WARNING: DATA RACE"):
			idx = i
		case strings.HasPrefix(line, "# ") && (hasBuildFail || i+1 < len(lines) && plugin.GoSourceErrorLine.MatchString(lines[i+1])):
			idx = i
		case hasBuildFail && plugin.GoSourceErrorLine.MatchString(line):
			idx = i
		}
		if idx >= 0 {
			break
		}
	}
	if idx < 0 {
		return ""
	}
	head, _ := capBytes(strings.Join(lines[idx:], "\n"), limit)
	return strings.TrimRight(head, "\n")
}

func joinHeadAndTail(head, text string) string {
	if head == "" {
		if len(text) <= failedOutputMax {
			return text
		}
		return outputCutMarker + strings.ToValidUTF8(text[len(text)-failedOutputMax:], "")
	}
	if len(text) <= failedOutputMax && strings.HasPrefix(text, head) {
		return text
	}
	rem := failedOutputMax - len(head) - 1
	if rem <= 0 {
		return head
	}
	if len(text) <= rem {
		return head + "\n" + text
	}
	tailLen := rem - len(outputCutMarker)
	if tailLen <= 0 {
		return head
	}
	return head + "\n" + outputCutMarker + strings.ToValidUTF8(text[len(text)-tailLen:], "")
}

// passedLine reports a line of `go test` that says nothing about a failure.
func passedLine(line string) bool {
	line = strings.TrimSpace(line)
	return line == "" || line == "PASS" || slices.ContainsFunc([]string{"ok  \t", "?   \t", "=== ", "--- PASS", "--- SKIP"},
		func(prefix string) bool { return strings.HasPrefix(line, prefix) })
}

// failedTest is a failed top-level test, or a panic outside of one, with what `go test` printed about it.
type failedTest struct {
	name, pkg, failLine string
	lines               []string
}

func hasFailLine(test failedTest) bool { return test.failLine != "" }

func (f failedTest) String() string {
	head := f.name
	if f.pkg != "" {
		head += " (" + f.pkg + ")"
	}
	return strings.Join(append([]string{head}, f.lines...), "\n")
}

// failedTests reads the output of `go test`, and also returns the failed packages that name no test.
// The messages of a test are indented below its result, and above it with -v; the trace of a panic
// follows up to the result of the package. Failed examples print their mismatch without indentation.
func failedTests(output string) (tests []failedTest, packages []string) {
	var above []string // indented lines since the last result
	first := 0         // the first test of the present package
	open, panicked := false, false
	for line := range strings.SplitSeq(output, "\n") {
		name, failed := strings.CutPrefix(strings.TrimLeft(line, " \t"), "--- FAIL: ")
		result, packageFailed := strings.CutPrefix(line, "FAIL\t")
		switch {
		case packageFailed || strings.HasPrefix(line, "ok  \t"):
			if packageFailed && first == len(tests) {
				packages = append(packages, strings.Join(strings.Fields(result), " "))
			}
			pkg, _, _ := strings.Cut(strings.TrimPrefix(result, "ok  \t"), "\t")
			for i := range tests[first:] {
				tests[first+i].pkg, _, _ = strings.Cut(pkg, " ")
			}
			first, above, open, panicked = len(tests), nil, false, false
		case failed:
			name, _, _ = strings.Cut(name, " ")
			tests = append(tests, failedTest{name: name, failLine: line, lines: above})
			above, open, panicked = nil, true, false
		case strings.HasPrefix(line, "panic: ") && !panicked:
			if !open {
				tests = append(tests, failedTest{name: line})
			} else {
				tests[len(tests)-1].lines = append(tests[len(tests)-1].lines, line)
			}
			open, panicked = true, true
		case strings.HasPrefix(line, "--- "):
			above, open = nil, false
		case open && strings.HasPrefix(tests[len(tests)-1].name, "Example"):
			if line == "FAIL" || strings.HasPrefix(line, "=== ") {
				open = false
			} else {
				tests[len(tests)-1].lines = append(tests[len(tests)-1].lines, line)
			}
		case passedLine(line):
		case panicked || open && strings.HasPrefix(line, "    "):
			tests[len(tests)-1].lines = append(tests[len(tests)-1].lines, line)
		case strings.HasPrefix(line, "    "):
			above = append(above, line)
		default:
			open = false
		}
	}
	return tests, packages
}

// testFailures names the failed tests with the first lines about the first one.
func testFailures(tests []failedTest) string {
	if len(tests) == 0 {
		return ""
	}
	var names []string
	for _, test := range tests {
		names = append(names, test.name)
	}
	text := summarizeTestNames(names)
	if detail := firstLines(tests[0].lines); detail != "" {
		text += ": " + detail
	}
	return text
}

func summarizeTestNames(names []string) string {
	text := strings.Join(names[:min(len(names), namedTests)], ", ")
	if len(names) > namedTests {
		text += fmt.Sprintf(" (+%d)", len(names)-namedTests)
	}
	return text
}

// firstLines joins the first three lines that say more than how a test run is structured.
func firstLines(lines []string) string {
	var kept []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if len(kept) == 3 || passedLine(line) || strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "FAIL") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, " ")
}
