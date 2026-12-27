package kernel

import (
	"cmp"
	"regexp"

	"encoding/json"
	"fmt"
	"github.com/teuet/teuet/internal/domain"
	"slices"
	"strings"
)

type checkOutput struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error"`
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
	return out, judged, e.Commit
}

// failureText says in one line why a check failed: the failed Go tests with the first lines of
// the first one's error, else why the check was judged a failure, else the first lines it printed.
func failureText(evidence []byte) string {
	out, judged, _ := readEvidence(evidence)
	tests, _ := failedTests(out.Stdout + "\n" + out.Stderr)
	return cmp.Or(testFailures(tests), judged, out.Error,
		firstLines(strings.Split(out.Stderr+"\n"+out.Stdout, "\n")), fmt.Sprintf("exit code %d", out.ExitCode))
}

const (
	namedTests = 5
	// failedOutputMax bounds what a brief shows of one failed check, in bytes. Each failed test
	// gets an equal share, but not less than failedTestMin.
	failedOutputMax = 2 << 10
	failedTestMin   = 256
)

// failedOutput is the part of the evidence that names the failure, for a brief: the commit, and the
// failed tests with their messages or, when there are none, the end of the output.
func failedOutput(evidence []byte) string {
	out, judged, commit := readEvidence(evidence)
	var parts []string
	if commit != "" {
		parts = append(parts, "Commit: "+commit)
	}
	for _, reason := range []string{judged, out.Error} {
		if reason != "" {
			text, _ := capBytes(briefLines(reason), failedTestMin)
			parts = append(parts, text)
		}
	}
	tests, packages := failedTests(out.Stdout + "\n" + out.Stderr)
	switch {
	case len(tests) > 0:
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

// outputEnd returns the last lines of what a command printed, without those about passed tests.
func outputEnd(out checkOutput) string {
	lines := slices.DeleteFunc(strings.Split(out.Stdout+"\n"+out.Stderr, "\n"), passedLine)
	text := briefLines(strings.Join(lines, "\n"))
	if len(text) <= failedOutputMax {
		return text
	}
	return "[earlier output cut] " + strings.ToValidUTF8(text[len(text)-failedOutputMax:], "")
}

// passedLine reports a line of `go test` that says nothing about a failure.
func passedLine(line string) bool {
	line = strings.TrimSpace(line)
	return line == "" || line == "PASS" || slices.ContainsFunc([]string{"ok  \t", "?   \t", "=== ", "--- PASS", "--- SKIP"},
		func(prefix string) bool { return strings.HasPrefix(line, prefix) })
}

// failedTest is a failed top-level test, or a panic outside of one, with what `go test` printed about it.
type failedTest struct {
	name, pkg string
	lines     []string
}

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
		name, failed := strings.CutPrefix(line, "--- FAIL: ")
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
			tests = append(tests, failedTest{name: name, lines: above})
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
	for _, test := range tests[:min(len(tests), namedTests)] {
		names = append(names, test.name)
	}
	text := strings.Join(names, ", ")
	if len(tests) > namedTests {
		text += fmt.Sprintf(" (+%d)", len(tests)-namedTests)
	}
	if detail := firstLines(tests[0].lines); detail != "" {
		text += ": " + detail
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

var checkOutputRef = regexp.MustCompile(`cas:sha256:([a-f0-9]{64})`)

func (c command) verifyCheckArtifact(artifact domain.Artifact) error {
	if err := validateArtifact(artifact); err != nil {
		return err
	}
	if c.s.cfg.CAS == nil {
		return nil
	}
	return c.s.cfg.CAS.Verify(c.ctx, artifact)
}

// checkOutputTails reads the acceptance receipts cited in the rejection.
func (c command) checkOutputTails(dossierID, runID domain.ID, reason string) string {
	if c.s.cfg.CAS == nil {
		return ""
	}
	links, err := c.tx.ArtifactLinks(c.ctx, dossierID)
	if err != nil {
		return ""
	}
	var tails []string
	for _, match := range checkOutputRef.FindAllStringSubmatch(reason, -1) {
		hash := domain.Hash(match[1])
		if !slices.ContainsFunc(links, func(link domain.ArtifactLink) bool {
			return link.ArtifactSHA256 == hash && link.RunID != nil && *link.RunID == runID
		}) {
			continue
		}
		artifact, err := c.tx.Artifact(c.ctx, hash)
		if err != nil || artifact.Type != domain.ArtifactAcceptanceReceipt {
			continue
		}
		body, err := storedBody(c.ctx, c.s.cfg.CAS, artifact)
		if err != nil {
			tails = append(tails, match[0]+": output unavailable")
			continue
		}
		out, _, _ := readEvidence(body)
		if tail := outputEnd(out); tail != "" {
			tails = append(tails, match[0]+"\n"+tail)
		}
	}
	if len(tails) == 0 {
		return ""
	}
	return "\n\n" + strings.Join(tails, "\n\n")
}
