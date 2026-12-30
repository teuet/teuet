package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMacOSGateScript runs scripts/macos-gate.sh, which decides whether a release is published,
// against answers in the form GitHub gives for native jobs and their annotations.
func TestMacOSGateScript(t *testing.T) {
	skipOnWindows(t, "the macOS release gate uses a Unix shell")
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	const (
		ran      = `"runner_id":1000003190,"steps":[{"name":"Set up job","conclusion":"success"}]`
		noRunner = `"runner_id":0,"runner_name":"","steps":[]`
		noNotes  = `[]`
	)
	job := func(conclusion, rest string) string {
		return `{"id":42,"name":"host program on macOS","conclusion":` + conclusion + `,` + rest + `}`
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
			jobs := `{"jobs":[` + c.job + `,{"id":43,"name":"other","conclusion":null}]}`
			runGate(t, jobs, c.notes, c.publish, c.want, "host program on macOS")
			// The same job has a caller prefix when the release supplies the run.
			fallback := strings.Replace(jobs, "host program on macOS", "macos / host program on macOS", 1)
			runGate(t, fallback, c.notes, c.publish, c.want, "macos / ")
		})
	}
	t.Run("wait for the native job", func(t *testing.T) {
		jobs := `{"jobs":[` + job(`null`, ran+`,"status":"in_progress"`) + `]}`
		runGate(t, jobs, noNotes, true, "passed", "host program on macOS")
	})

	t.Run("Windows parts", func(t *testing.T) {
		part := func(id, name, conclusion, rest string) string {
			return `{"id":` + id + `,"name":"windows / ` + name + `","conclusion":"` + conclusion + `",` + rest + `}`
		}
		packages := part("41", "native packages", "success", ran)
		aggregate := part("43", "node build and tests", "failure", ran)
		for _, c := range []struct {
			name, jobs, notes string
			publish           bool
		}{
			{"all passed", packages + "," + part("42", "native 1", "success", ran), noNotes, true},
			{"one unavailable", packages + "," + part("42", "native 1", "cancelled", noRunner), notAcquired, true},
			{"one failed", packages + "," + part("42", "native 1", "failure", ran), noNotes, false},
			{"part missing", packages, noNotes, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				runGate(t, `{"jobs":[`+c.jobs+","+aggregate+`]}`, c.notes, c.publish, "",
					"windows / native ", "Windows", "2")
			})
		}
	})
}

func TestNativePushRun(t *testing.T) {
	skipOnWindows(t, "the release gate uses a Unix shell")
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, c := range []struct {
		name, runs, want string
	}{
		{"push", `{"workflow_runs":[{"id":9,"head_sha":"` + sha + `","event":"push","status":"in_progress"}]}`, "9"},
		{"prefer main", `{"workflow_runs":[{"id":8,"head_sha":"` + sha + `","event":"push","head_branch":"other"},{"id":9,"head_sha":"` + sha + `","event":"push","head_branch":"main"}]}`, "9"},
		{"no run for commit", `{"workflow_runs":[{"id":8,"head_sha":"other","event":"push"},{"id":7,"head_sha":"` + sha + `","event":"pull_request"}]}`, ""},
		{"no runs", `{"workflow_runs":[]}`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			gh := `#!/bin/sh
case "$2" in
"repos/alice/app/actions/workflows/ci.yml/runs?event=push&head_sha=` + sha + `") echo '` + c.runs + `' ;;
*) exit 1 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := gateCommand(dir, "find", "alice/app", "ci.yml", sha)
			out, err := cmd.CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != c.want {
				t.Fatalf("want run %q, got %q (%v)", c.want, out, err)
			}
		})
	}
}

func gateCommand(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("sh", append([]string{filepath.Join("..", "..", "scripts", "macos-gate.sh")}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return cmd
}

func runGate(t *testing.T, jobs, notes string, publish bool, want string, args ...string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"jobs":  jobs,
		"notes": notes,
		"sleep": `#!/bin/sh
dir=${0%/*}
sed -i 's/"conclusion":null/"conclusion":"success"/;s/"status":"in_progress"/"status":"completed"/' "$dir/jobs"
`,
		"gh": `#!/bin/sh
case "$2" in
repos/alice/app/actions/runs/9/jobs?per_page=100) cat "${0%/*}/jobs" ;;
repos/alice/app/actions/runs/9)
  if grep -q '"status":"in_progress"' "${0%/*}/jobs"; then
    echo in_progress
  else
    echo completed
  fi ;;
repos/alice/app/check-runs/42/annotations) cat "${0%/*}/notes" ;;
*) echo "unexpected call: $*" >&2; exit 1 ;;
esac
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := gateCommand(dir, append([]string{"alice/app", "9"}, args...)...)
	out, err := cmd.CombinedOutput()
	if (err == nil) != publish || !strings.Contains(string(out), want) {
		t.Fatalf("publish = %v, want %v with %q; output:\n%s", err == nil, publish, want, out)
	}
}
