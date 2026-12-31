//go:build darwin

package nodeagent

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestHostedSessionProcessInspectionDarwin exercises real macOS ps and lsof against
// a real child process holding a rollout file open, verifying process-tree ownership,
// open-file detection, start-time verification and `teuet l3 wait` detection.
func TestHostedSessionProcessInspectionDarwin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TZ", "UTC-8")

	rolloutDir := t.TempDir()
	rollout := filepath.Join(rolloutDir, "rollout-darwin-child.jsonl")
	content := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"darwin-child","source":"cli"}}`,
		`{"type":"turn_context","payload":{"model":"gpt-6-luna"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":400,"output_tokens":100,"total_tokens":500},"last_token_usage":{"input_tokens":400,"output_tokens":100,"total_tokens":500},"model_context_window":10000}}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(rollout, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// Start a real child process that opens rollout on FD 3 and waits for stdin EOF.
	child := exec.Command("/bin/sh", "-c", `exec 3<"$1"; read _`, "_", rollout)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		_ = stdin.Close()
		t.Fatal(err)
	}
	closed := false
	stopChild := func() {
		if !closed {
			closed = true
			_ = stdin.Close()
			_ = child.Wait()
		}
	}
	t.Cleanup(stopChild)

	// Wait until the child has opened the rollout file on FD 3.
	var r sessionReading
	waitFor(t, "macOS process tree sees child's open rollout", func() bool {
		procs := inspectProcessTree(t.Context(), os.Getpid())
		if procs == nil || !slices.Contains(procs.pids, child.Process.Pid) {
			return false
		}
		r = readHostedSession(procs)
		return r.usage.Session == "darwin-child"
	})
	if !r.idle || r.status != sessionIdle || r.tokens != 500 || r.window != 10000 {
		t.Fatalf("darwin child rollout reading = %+v", r)
	}

	// Claude records the child's start time in UTC even when the host uses local time.
	ps := exec.CommandContext(t.Context(), "/bin/ps", "-p", strconv.Itoa(child.Process.Pid), "-o", "lstart=")
	ps.Env = append(ps.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := ps.Output()
	if err != nil {
		t.Fatal(err)
	}
	start := strings.TrimSpace(string(out))
	t.Run("UTC start time", func(t *testing.T) {
		if got, ok := processStartToken(t.Context(), child.Process.Pid); !ok || got != normalizeStartToken(start) {
			t.Errorf("processStartToken(%d) = %q, %t; want UTC %q", child.Process.Pid, got, ok, start)
		}
	})
	claudeRoot := filepath.Join(home, ".claude")
	writeClaudeRegistration(t, claudeRoot, rolloutDir, "darwin-claude", child.Process.Pid, start)
	writeContextFixture(t, filepath.Join(claudeRoot, "projects", "darwin", "darwin-claude.jsonl"),
		[]byte(`{"message":{"usage":{"input_tokens":1234}}}`+"\n"), 0o600)

	procs := inspectProcessTree(t.Context(), os.Getpid())
	cr := readHostedSession(procs)
	if cr.usage.Session != "darwin-claude" || cr.tokens != 1234 {
		t.Fatalf("darwin claude reading = %+v, want darwin-claude with 1234 tokens", cr)
	}
	writeClaudeRegistration(t, claudeRoot, rolloutDir, "darwin-claude", child.Process.Pid, start+"-stale")
	cr = readHostedSession(inspectProcessTree(t.Context(), os.Getpid()))
	if cr.usage.Session != "darwin-child" {
		t.Fatalf("stale claude registration should be ignored and fall through to codex, got %+v", cr)
	}

	// Once the child exits, its closed rollout is no longer attributed to this process tree.
	stopChild()
	after := readHostedSession(inspectProcessTree(t.Context(), os.Getpid()))
	if after.usage.Session != "" || after.reason != "session_registration_unavailable" {
		t.Fatalf("after child exit: %+v, want session_registration_unavailable", after)
	}
}
