package nodeagent

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestParsePSProcessTableAndTree(t *testing.T) {
	// Recorded macOS `LC_ALL=C ps -axww -o pid=,ppid=,stat=,lstart=,command=` shape,
	// including single-digit day padding, zombies, and unrelated branches.
	sample := strings.Join([]string{
		"    1     0 Ss   Mon Jun  1 08:00:00 2026 /sbin/launchd",
		"  200     1 S    Mon Jun  1 08:01:02 2026 /opt/homebrew/bin/tmux new-session -d -s teuet-l3-alice",
		"  310   200 Ss+  Thu Dec 31  9:05:01 2026 /bin/bash -lc exec claude",
		"  315   310 S+   Thu Dec 31  9:05:02 2026 /Users/alice/.local/bin/claude --model sonnet",
		"  320   315 S+   Thu Dec 31  9:05:10 2026 /Users/alice/My Apps/teuet --home /tmp/h l3 wait --cursor-file /tmp/c",
		"  321   315 Z+   Thu Dec 31  9:05:11 2026 (teuet) l3 wait",
		"  900     1 S    Thu Dec 31  9:00:00 2026 /Users/bob/.local/bin/claude --model opus",
		"  901   900 S    Thu Dec 31  9:00:05 2026 /Users/bob/.local/bin/teuet l3 wait",
	}, "\n")

	table := parsePSProcessTable(sample)
	pids := psProcessTree(table, 310)
	wantPIDs := []int{310, 315, 320, 321}
	if !slices.Equal(pids, wantPIDs) {
		t.Fatalf("psProcessTree(310) = %v, want %v", pids, wantPIDs)
	}
	if got := psProcessTree(table, 9999); got != nil {
		t.Fatalf("unknown root PID returned %v, want nil", got)
	}

	procs := hostedProcessesFromPS(table, pids, nil)
	if start, ok := procs.startToken(315); !ok || start != "Thu Dec 31 9:05:02 2026" {
		t.Fatalf("startToken(315) = %q, %t; want normalized lstart", start, ok)
	}
	if start, ok := procs.startToken(321); ok || start != "" {
		t.Fatalf("zombie startToken(321) = %q, %t; want unavailable", start, ok)
	}
	if !procs.hasL3Wait() {
		t.Fatal("expected hasL3Wait() true for descendant 320")
	}

	// Zombie 321 alone must not count as running `teuet l3 wait`.
	zombieOnly := hostedProcessesFromPS(table, []int{310, 315, 321}, nil)
	if zombieOnly.hasL3Wait() {
		t.Fatal("zombie process must not count as running teuet l3 wait")
	}
}

func TestParseLsofOpenFiles(t *testing.T) {
	// Recorded macOS `lsof -nP -p 310,315 -F fn` output, plus an unrelated PID and non-FD entries.
	const (
		ownRollout = "/Users/alice/.codex/sessions/2026/12/31/rollout-2026-12-31T09-05-02-example.jsonl"
		ownLock    = "/Users/alice/My Work/.gemini/antigravity-cli/presence/00000000-0000-4000-8000-000000000001.lock"
		cwdRollout = "/Users/alice/.codex/sessions/rollout-cwd.jsonl"
		txtRollout = "/Users/alice/.codex/sessions/rollout-txt.jsonl"
		otherFile  = "/Users/bob/.codex/sessions/rollout-other.jsonl"
	)
	sample := strings.Join([]string{
		"p310",
		"fcwd",
		"n" + cwdRollout,
		"ftxt",
		"n" + txtRollout,
		"f0",
		"n/dev/ttys001",
		"p315",
		"f3",
		"n" + ownRollout,
		"f7",
		"n127.0.0.1:8080->127.0.0.1:54321",
		"f14",
		"n" + ownLock,
		"p900",
		"f3",
		"n" + otherFile,
	}, "\n")

	got := parseLsofOpenFiles(sample, map[int]bool{310: true, 315: true})
	want := []string{"/dev/ttys001", ownRollout, ownLock}
	if !slices.Equal(got, want) {
		t.Fatalf("parseLsofOpenFiles = %q, want %q", got, want)
	}
}

func TestHostedSessionFromRecordedMacOSOutput(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	t.Run("claude", func(t *testing.T) {
		root := filepath.Join(home, ".claude")
		// Recorded procStart has double space before single-digit day, matching BSD lstart.
		writeClaudeRegistration(t, root, "/Users/alice/repo", "alice-mac", 315, "Thu Dec  1 09:05:02 2026")
		writeContextFixture(t, filepath.Join(root, "projects", "-Users-alice-repo", "alice-mac.jsonl"),
			[]byte(`{"message":{"usage":{"input_tokens":200000}}}`+"\n"), 0o600)

		table := parsePSProcessTable("310 200 Ss+ Thu Dec  1 09:05:01 2026 /bin/bash\n315 310 S+ Thu Dec  1 09:05:02 2026 claude\n")
		procs := hostedProcessesFromPS(table, psProcessTree(table, 310), func() []string {
			t.Fatal("lsof must not run when Claude session registration already matched")
			return nil
		})
		r := readHostedSession(procs)
		if r.usage.Session != "alice-mac" || r.tokens != 200000 || r.reason != "" {
			t.Fatalf("claude reading = %+v, want alice-mac with 200000 tokens", r)
		}

		// Stale procStart must be rejected.
		writeClaudeRegistration(t, root, "/Users/alice/repo", "alice-mac", 315, "Thu Dec  1 09:05:03 2026")
		r = readHostedSession(hostedProcessesFromPS(table, psProcessTree(table, 310), nil))
		if r.reason != "session_registration_unavailable" || r.usage.Session != "" {
			t.Fatalf("stale claude reading = %+v, want session_registration_unavailable", r)
		}
	})

	t.Run("codex", func(t *testing.T) {
		rollout := filepath.Join(t.TempDir(), "rollout-mac.jsonl")
		data := strings.Join([]string{
			`{"type":"session_meta","payload":{"id":"codex-mac","source":"cli"}}`,
			`{"type":"turn_context","payload":{"model":"gpt-6-luna"}}`,
			`{"type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"output_tokens":50,"total_tokens":1050},"last_token_usage":{"input_tokens":1000,"output_tokens":50,"total_tokens":1050},"model_context_window":10000}}}`,
			`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`,
		}, "\n") + "\n"
		if err := os.WriteFile(rollout, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		lsofOut := "p410\nf5\nn" + rollout + "\n"
		table := parsePSProcessTable("400 200 Ss+ Thu Dec 31 09:05:01 2026 /bin/bash\n410 400 S+ Thu Dec 31 09:05:02 2026 codex\n")
		pids := psProcessTree(table, 400)
		procs := hostedProcessesFromPS(table, pids, func() []string {
			return parseLsofOpenFiles(lsofOut, map[int]bool{400: true, 410: true})
		})
		r := readHostedSession(procs)
		if !r.idle || r.status != sessionIdle || r.usage.Session != "codex-mac" || r.tokens != 1050 || r.window != 10000 {
			t.Fatalf("codex reading = %+v", r)
		}
	})

	t.Run("agy", func(t *testing.T) {
		const id = "00000000-0000-4000-8000-000000000002"
		root := filepath.Join(t.TempDir(), "antigravity-cli")
		logs := filepath.Join(root, "brain", id, ".system_generated", "logs")
		if err := os.MkdirAll(logs, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "presence"), 0o700); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(root, "presence", id+".lock")
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(logs, "transcript_full.jsonl"),
			[]byte(`{"step_index":0,"created_at":"2026-12-31T09:00:00Z","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon","input_tokens":500,"cache_read_tokens":100,"output_tokens":50}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT, status TEXT, not_fully_idle INTEGER, has_waiting_steps INTEGER, step_count INTEGER);
			INSERT INTO conversation_summaries VALUES (?, 'CASCADE_RUN_STATUS_IDLE', 0, 0, 1)`, id); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		lsofOut := "p510\nf9\nn" + lock + "\n"
		table := parsePSProcessTable("500 200 Ss+ Thu Dec 31 09:05:01 2026 /bin/bash\n510 500 S+ Thu Dec 31 09:05:02 2026 agy --no-server\n")
		pids := psProcessTree(table, 500)
		procs := hostedProcessesFromPS(table, pids, func() []string {
			return parseLsofOpenFiles(lsofOut, map[int]bool{500: true, 510: true})
		})
		r := readHostedSession(procs)
		if r.usage.Session != id || r.tokens != 650 || (runtime.GOOS != "windows" && (!r.idle || r.status != sessionIdle)) {
			t.Fatalf("agy reading = %+v", r)
		}
	})
}

func TestHostedProcsRunAtMostOncePerTick(t *testing.T) {
	rollout := openHostedRollout(t, "once-per-tick")
	appendHostedRows(t, rollout, strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"codex-once","source":"cli"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"output_tokens":50,"total_tokens":1050},"last_token_usage":{"input_tokens":1000,"output_tokens":50,"total_tokens":1050},"model_context_window":10000}}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`,
	}, "\n"))

	h := newTestHostL3Supervisor(t, nil)
	h.spec.Runtime = "codex"
	h.probe = h.contextProbe()
	h.sessionStatus = func(ctx context.Context) string {
		return readHostedSession(h.hostedProcs(ctx)).status
	}
	h.news = &l3News{
		Cursor: 1,
		Since:  baseTime,
		Lines:  []string{"item updated"},
	}
	h.wakeOverride = func(context.Context, string) error { return nil }

	var psCalls, lsofCalls int
	h.inspectProcsOverride = func(context.Context) *hostedProcesses {
		psCalls++
		table := parsePSProcessTable("400 200 Ss+ Thu Dec 31 09:05:01 2026 /bin/bash\n410 400 S+ Thu Dec 31 09:05:02 2026 codex\n")
		pids := psProcessTree(table, 400)
		return hostedProcessesFromPS(table, pids, func() []string {
			lsofCalls++
			return []string{rollout.Name()}
		})
	}

	if _, _, _, err := h.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if psCalls != 1 || lsofCalls != 1 {
		t.Fatalf("first tick ran ps=%d lsof=%d, want 1 and 1", psCalls, lsofCalls)
	}

	// Next tick refreshes once more.
	if _, _, _, err := h.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if psCalls != 2 || lsofCalls != 2 {
		t.Fatalf("second tick ran ps=%d lsof=%d, want 2 and 2", psCalls, lsofCalls)
	}
}
