package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMacOSGateScript runs scripts/macos-gate.sh, which decides whether a release is published,
// against answers in the form GitHub gives for the macOS job and its annotations.
func TestMacOSGateScript(t *testing.T) {
	skipOnWindows(t, "the macOS release gate uses a Unix shell")
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	const (
		ran      = `"runner_id":1000003190,"steps":[{"name":"Set up job","conclusion":"success"},{"name":"test","conclusion":"failure"}]`
		noRunner = `"runner_id":0,"runner_name":"","steps":[]`
		noNotes  = `[]`
	)
	job := func(conclusion, rest string) string {
		return `{"id":42,"name":"macos / host program on macOS","conclusion":` + conclusion + `,` + rest + `}`
	}
	note := func(message string) string {
		return `[{"annotation_level":"notice","message":"Jobs may queue longer."},{"annotation_level":"failure","message":"` + message + `"}]`
	}
	notAcquired := note("The job was not acquired by Runner of type hosted even after multiple attempts")
	cases := []struct {
		name, job, notes string
		publish          bool
		want             string
	}{
		{"passed", job(`"success"`, ran), noNotes, true, "passed"},
		{"failed in a step", job(`"failure"`, ran), noNotes, false, "::error"},
		{"no machine", job(`"cancelled"`, noRunner), notAcquired, true, "::warning title=macOS was not checked"},
		{"cancelled by a person in the queue", job(`"cancelled"`, noRunner), note("The run was canceled by @alice."), false, "::error"},
		{"cancelled by a person while it ran", job(`"cancelled"`, ran), note("The run was canceled by @alice."), false, "::error"},
		{"failed before any step", job(`"failure"`, noRunner), noNotes, false, "::error"},
		{"not finished", job(`null`, noRunner), noNotes, false, "::error"},
		{"no macOS job", `{"id":7,"name":"release","conclusion":null}`, noNotes, false, "::error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range map[string]string{
				"jobs":  `{"jobs":[` + c.job + `,{"id":43,"name":"release","conclusion":null}]}`,
				"notes": c.notes,
				"gh": `#!/bin/sh
case "$2" in
repos/alice/app/actions/runs/9/jobs) cat "${0%/*}/jobs" ;;
repos/alice/app/check-runs/42/annotations) cat "${0%/*}/notes" ;;
*) echo "unexpected call: $*" >&2; exit 1 ;;
esac
`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", filepath.Join("..", "..", "scripts", "macos-gate.sh"), "alice/app", "9")
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.publish || !strings.Contains(string(out), c.want) {
				t.Fatalf("publish = %v, want %v with %q; output:\n%s", err == nil, c.publish, c.want, out)
			}
		})
	}
}
