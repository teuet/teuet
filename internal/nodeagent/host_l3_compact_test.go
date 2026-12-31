package nodeagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

type compactRuntimeHarness struct {
	t          *testing.T
	runtime    string
	path       string
	clock      *movingClock
	stateDir   string
	journal    domain.L3Journal
	claudeIdle bool
	codexTurn  int
	codexTotal int64
	claudeSeq  int
	wakes      []string
	stderr     *bytes.Buffer
	sup        *hostL3Supervisor
}

func newCompactRuntimeHarness(t *testing.T, rt string) *compactRuntimeHarness {
	t.Helper()
	startTime := time.Date(2026, 1, 2, 0, 1, 0, 0, time.UTC)
	h := &compactRuntimeHarness{
		t:          t,
		runtime:    rt,
		path:       filepath.Join(t.TempDir(), "session.jsonl"),
		clock:      &movingClock{at: startTime},
		stateDir:   t.TempDir(),
		journal:    domain.L3Journal{Version: 1, Ready: true, CreatedAt: startTime},
		claudeIdle: true,
		stderr:     &bytes.Buffer{},
	}
	switch rt {
	case "claude":
		// First call writes 20k cached tokens; two subsequent calls read 150k each -> excessRead = 260k >= 20k*12.5 (250k).
		lines := []string{
			`{"type":"assistant","timestamp":"2026-01-02T00:00:01Z","message":{"id":"m1","model":"claude-sonnet-4-6","stop_reason":"end_turn","usage":{"input_tokens":100,"cache_creation_input_tokens":20000,"cache_read_input_tokens":0,"output_tokens":50}}}`,
			`{"type":"assistant","timestamp":"2026-01-02T00:00:02Z","message":{"id":"m2","model":"claude-sonnet-4-6","stop_reason":"end_turn","usage":{"input_tokens":100,"cache_read_input_tokens":150000,"output_tokens":50}}}`,
			`{"type":"assistant","timestamp":"2026-01-02T00:00:03Z","message":{"id":"m3","model":"claude-sonnet-4-6","stop_reason":"end_turn","usage":{"input_tokens":100,"cache_read_input_tokens":150000,"output_tokens":50}}}`,
		}
		h.append(lines...)
	case "codex":
		// First call writes 20k uncached input; two subsequent calls read 150k cached -> excessRead = 260k >= 20k*10 (200k).
		h.codexTurn = 1
		h.codexTotal = 320300
		lines := []string{
			`{"timestamp":"2026-01-02T00:00:00Z","type":"session_meta","payload":{"id":"codex-s1","source":"cli"}}`,
			`{"timestamp":"2026-01-02T00:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
			`{"timestamp":"2026-01-02T00:00:02Z","type":"turn_context","payload":{"model":"gpt-5.4"}}`,
			`{"timestamp":"2026-01-02T00:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":20000,"cached_input_tokens":0,"output_tokens":100,"total_tokens":20100},"last_token_usage":{"input_tokens":20000,"cached_input_tokens":0,"output_tokens":100,"total_tokens":20100},"model_context_window":400000}}}`,
			`{"timestamp":"2026-01-02T00:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":170000,"cached_input_tokens":150000,"output_tokens":200,"total_tokens":170200},"last_token_usage":{"input_tokens":150000,"cached_input_tokens":150000,"output_tokens":100,"total_tokens":150100},"model_context_window":400000}}}`,
			`{"timestamp":"2026-01-02T00:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":320000,"cached_input_tokens":300000,"output_tokens":300,"total_tokens":320300},"last_token_usage":{"input_tokens":150000,"cached_input_tokens":150000,"output_tokens":100,"total_tokens":150100},"model_context_window":400000}}}`,
			`{"timestamp":"2026-01-02T00:00:06Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`,
		}
		h.append(lines...)
	default:
		t.Fatalf("unknown runtime %q", rt)
	}
	h.sup = h.newHost(false)
	return h
}

func (h *compactRuntimeHarness) newHost(freshStart bool) *hostL3Supervisor {
	var sup *hostL3Supervisor
	ratio := 12.5
	if h.runtime == "codex" {
		ratio = 10
	}
	probe := func(context.Context) (*float64, bool, string) {
		var r sessionReading
		if h.runtime == "claude" {
			r = readClaudeTranscript(h.path)
			r.file = sessionFile{h.path, "claude", readClaudeTranscript}
			r.usage.Session = "claude-s1"
			r.idle = h.claudeIdle
		} else {
			r = readCodexRollout(h.path)
			r.file = sessionFile{h.path, "codex", readCodexRollout}
		}
		sup.observeUsage(r)
		pct, reason := r.contextLeft(sup.spec.ContextWindow)
		return pct, r.idle, reason
	}
	journalFn := func(context.Context) (domain.L3Journal, error) { return h.journal, nil }
	if freshStart {
		sup = newHostL3Supervisor(
			Config{NodeID: "node-a", StateDir: h.stateDir, Stderr: h.stderr},
			HostL3Spec{Member: "alice", Runtime: h.runtime, ContextPolicy: HostL3ContextCompact, ContextWindow: 400_000},
			&fakeKernelClient{}, h.clock,
			func(context.Context) (string, error) { return `{"cursor":1}`, nil },
			journalFn, probe,
		)
		sup.launchOverride = func(context.Context, string) error { return nil }
		sup.aliveOverride = func() bool { return true }
	} else {
		sup = newTestHostL3SupervisorWithClock(h.t, h.clock, probe, journalFn, HostL3ContextCompact)
		sup.cfg.StateDir = h.stateDir
		sup.cfg.Stderr = h.stderr
		sup.spec.Runtime = h.runtime
		sup.spec.ContextWindow = 400_000
	}
	sup.loadCacheRatio = func(context.Context, string) (*float64, *float64) { return &ratio, nil }
	sup.wakeOverride = func(_ context.Context, msg string) error {
		h.wakes = append(h.wakes, msg)
		return nil
	}
	return sup
}

func (h *compactRuntimeHarness) append(lines ...string) {
	h.t.Helper()
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(f, line); err != nil {
			_ = f.Close()
			h.t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *compactRuntimeHarness) setBusy() {
	if h.runtime == "claude" {
		h.claudeIdle = false
		return
	}
	h.codexTurn++
	h.append(fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":"t%d"}}`,
		h.clock.at.UTC().Format(time.RFC3339Nano), h.codexTurn))
}

func (h *compactRuntimeHarness) setIdle() {
	if h.runtime == "claude" {
		h.claudeIdle = true
		return
	}
	h.append(fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete","turn_id":"t%d"}}`,
		h.clock.at.UTC().Format(time.RFC3339Nano), h.codexTurn))
}

func (h *compactRuntimeHarness) compact(id string) {
	if h.runtime == "claude" {
		h.append(fmt.Sprintf(`{"type":"system","subtype":"compact_boundary","uuid":%q,"compactMetadata":{"postTokens":15000}}`, id))
		h.claudeIdle = true
		return
	}
	h.codexTurn++
	ts := h.clock.at.UTC().Format(time.RFC3339Nano)
	h.codexTotal += 210
	h.append(
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":"t%d"}}`, ts, h.codexTurn),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":300000,"output_tokens":310,"total_tokens":%d},"last_token_usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":10,"total_tokens":210},"model_context_window":400000}}}`, ts, h.codexTotal-310, h.codexTotal),
		fmt.Sprintf(`{"timestamp":%q,"type":"compacted","payload":{"message":"","replacement_history":[]}}`, ts),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete","turn_id":"t%d"}}`, ts, h.codexTurn),
	)
}

func (h *compactRuntimeHarness) writeLateBoundary(id string) {
	if h.runtime == "claude" {
		h.append(fmt.Sprintf(`{"type":"system","subtype":"compact_boundary","uuid":%q,"compactMetadata":{"postTokens":15000}}`, id))
		return
	}
	ts := h.clock.at.UTC().Format(time.RFC3339Nano)
	h.append(fmt.Sprintf(`{"timestamp":%q,"type":"compacted","payload":{"message":"","replacement_history":[]}}`, ts))
}

func (h *compactRuntimeHarness) doNewWork() {
	ts := h.clock.at.UTC().Format(time.RFC3339Nano)
	if h.runtime == "claude" {
		h.claudeSeq++
		h.append(
			fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"role":"user","content":"do another check"}}`, ts),
			fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":"work-%d","model":"claude-sonnet-4-6","stop_reason":"end_turn","usage":{"input_tokens":100,"cache_read_input_tokens":160000,"output_tokens":80}}}`, ts, h.claudeSeq),
		)
		return
	}
	h.codexTurn++
	h.codexTotal += 160100
	h.append(
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":"t%d"}}`, ts, h.codexTurn),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":450000,"output_tokens":400,"total_tokens":%d},"last_token_usage":{"input_tokens":160000,"cached_input_tokens":150000,"output_tokens":100,"total_tokens":160100},"model_context_window":400000}}}`, ts, h.codexTotal-400, h.codexTotal),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete","turn_id":"t%d"}}`, ts, h.codexTurn),
	)
}

func (h *compactRuntimeHarness) tick() {
	h.t.Helper()
	if _, _, rotated, err := h.sup.tick(h.t.Context()); err != nil || rotated {
		h.t.Fatalf("tick: rotated=%t err=%v", rotated, err)
	}
}

func (h *compactRuntimeHarness) compactCount() int {
	n := 0
	for _, w := range h.wakes {
		if w == compactCommand {
			n++
		}
	}
	return n
}

func (h *compactRuntimeHarness) recoveryCount() int {
	n := 0
	for _, w := range h.wakes {
		if strings.Contains(w, "Reread the project guidance") {
			n++
		}
	}
	return n
}

func TestHostedDefaultCompaction(t *testing.T) {
	for _, rt := range []string{"claude", "codex"} {
		t.Run(rt, func(t *testing.T) {
			h := newCompactRuntimeHarness(t, rt)
			h.sup.spec = HostL3Spec{Member: "alice", Runtime: rt}
			h.tick()
			report := h.sup.report(false, false, false)
			if h.compactCount() != 1 {
				t.Errorf("wakes = %q, want /compact", h.wakes)
			}
			if rt == "claude" && (report.ContextLeftPct != nil || report.ContextUnavailableReason != "context_window_undeclared") {
				t.Errorf("want unknown window, got %+v", report)
			}
			if rt == "codex" && report.ContextLeftPct == nil {
				t.Errorf("missing rollout window: %s", report.ContextUnavailableReason)
			}
		})
	}
}

func TestHostedCompactionWaitsForBoundary(t *testing.T) {
	for _, rt := range []string{"claude", "codex"} {
		t.Run(rt, func(t *testing.T) {
			t.Run("carried_out_at_once", func(t *testing.T) {
				h := newCompactRuntimeHarness(t, rt)
				h.tick()
				if h.compactCount() != 1 {
					t.Fatalf("after first tick: compacts=%d wakes=%q, want 1", h.compactCount(), h.wakes)
				}
				h.clock.at = h.clock.at.Add(10 * time.Second)
				h.compact("b1")
				h.tick()
				if h.compactCount() != 1 || h.recoveryCount() != 1 {
					t.Fatalf("after compaction: compacts=%d recoveries=%d wakes=%q", h.compactCount(), h.recoveryCount(), h.wakes)
				}
				// Ready mark is used up: even after fallback delay, no second /compact.
				h.clock.at = h.clock.at.Add(2 * kernel.HostL3CompactFallbackDelay)
				h.tick()
				if h.compactCount() != 1 {
					t.Fatalf("after delay: compacts=%d wakes=%q, want 1", h.compactCount(), h.wakes)
				}
			})

			t.Run("first_one_lost_compacts_after_second", func(t *testing.T) {
				h := newCompactRuntimeHarness(t, rt)
				h.tick()
				if h.compactCount() != 1 {
					t.Fatalf("first try: compacts=%d, want 1", h.compactCount())
				}
				// Before the wait elapses, no duplicate request is sent.
				h.clock.at = h.clock.at.Add(time.Minute)
				h.tick()
				if h.compactCount() != 1 {
					t.Fatalf("mid-wait: compacts=%d, want 1", h.compactCount())
				}
				// Still idle with no boundary after the wait -> sends once more.
				h.clock.at = h.clock.at.Add(kernel.HostL3CompactFallbackDelay)
				h.tick()
				if h.compactCount() != 2 {
					t.Fatalf("second try: compacts=%d wakes=%q, want 2", h.compactCount(), h.wakes)
				}
				// Second try compacts -> exactly one compaction and no third request.
				h.clock.at = h.clock.at.Add(10 * time.Second)
				h.compact("b1")
				h.tick()
				if h.compactCount() != 2 || h.recoveryCount() != 1 {
					t.Fatalf("after second compaction: compacts=%d recoveries=%d wakes=%q", h.compactCount(), h.recoveryCount(), h.wakes)
				}
				h.clock.at = h.clock.at.Add(2 * kernel.HostL3CompactFallbackDelay)
				h.tick()
				if h.compactCount() != 2 {
					t.Fatalf("after completion: compacts=%d, want 2", h.compactCount())
				}
			})

			t.Run("second_one_lost_gives_up_in_log_and_status", func(t *testing.T) {
				h := newCompactRuntimeHarness(t, rt)
				h.tick() // try 1
				h.clock.at = h.clock.at.Add(kernel.HostL3CompactFallbackDelay)
				h.tick() // try 2
				if h.compactCount() != 2 {
					t.Fatalf("after two tries: compacts=%d, want 2", h.compactCount())
				}
				h.clock.at = h.clock.at.Add(kernel.HostL3CompactFallbackDelay)
				h.tick() // gives up for journal v1
				if h.compactCount() != 2 {
					t.Fatalf("after give-up: compacts=%d, want 2", h.compactCount())
				}
				if got := h.sup.report(false, false, false).Problem; !strings.Contains(got, "v1") {
					t.Fatalf("status problem = %q, want mention of journal v1", got)
				}
				if got := h.stderr.String(); !strings.Contains(got, "v1") {
					t.Fatalf("stderr log = %q, want mention of journal v1", got)
				}
				// Further ticks with the same journal do not retry.
				h.clock.at = h.clock.at.Add(2 * kernel.HostL3CompactFallbackDelay)
				h.tick()
				if h.compactCount() != 2 {
					t.Fatalf("after extra wait: compacts=%d, want 2", h.compactCount())
				}
				// Once a compaction boundary is seen later, the status problem clears.
				h.compact("b1")
				h.tick()
				if got := h.sup.report(false, false, false).Problem; got != "" {
					t.Fatalf("problem after later compaction = %q, want empty", got)
				}
			})

			t.Run("new_work_in_between_no_second_request", func(t *testing.T) {
				h := newCompactRuntimeHarness(t, rt)
				h.tick() // try 1
				if h.compactCount() != 1 {
					t.Fatalf("first try: compacts=%d, want 1", h.compactCount())
				}
				// Session is busy mid-turn: never send in the middle of a turn.
				h.clock.at = h.clock.at.Add(30 * time.Second)
				h.setBusy()
				h.tick()
				if h.compactCount() != 1 {
					t.Fatalf("mid-turn: compacts=%d, want 1", h.compactCount())
				}
				// New work happens and finishes without compacting.
				h.clock.at = h.clock.at.Add(30 * time.Second)
				h.doNewWork()
				h.setIdle()
				h.tick()
				h.clock.at = h.clock.at.Add(2 * kernel.HostL3CompactFallbackDelay)
				h.tick()
				if h.compactCount() != 1 {
					t.Fatalf("after new work: compacts=%d wakes=%q, want 1", h.compactCount(), h.wakes)
				}
				if got := h.sup.report(false, false, false).Problem; got != "" {
					t.Fatalf("problem after new work = %q, want empty", got)
				}
			})

			t.Run("boundary_seen_late_after_idle_no_second_compaction", func(t *testing.T) {
				h := newCompactRuntimeHarness(t, rt)
				h.tick() // try 1
				// Session runs a long compaction turn (longer than fallback delay), then reports idle
				// before the compaction boundary appears in its record.
				h.clock.at = h.clock.at.Add(10 * time.Second)
				h.setBusy()
				h.tick()
				h.clock.at = h.clock.at.Add(kernel.HostL3CompactFallbackDelay + 30*time.Second)
				h.setIdle()
				h.tick()
				if h.compactCount() != 1 {
					t.Fatalf("on first idle tick before late boundary: compacts=%d, want 1", h.compactCount())
				}
				// Boundary arrives late, shortly after idle was reported.
				h.clock.at = h.clock.at.Add(15 * time.Second)
				h.writeLateBoundary("b-late")
				h.tick()
				if h.compactCount() != 1 || h.recoveryCount() != 1 {
					t.Fatalf("after late boundary: compacts=%d recoveries=%d wakes=%q", h.compactCount(), h.recoveryCount(), h.wakes)
				}
				h.clock.at = h.clock.at.Add(2 * kernel.HostL3CompactFallbackDelay)
				h.tick()
				if h.compactCount() != 1 {
					t.Fatalf("after delay following late boundary: compacts=%d, want 1", h.compactCount())
				}
			})

			t.Run("host_restart_between_sending_and_boundary", func(t *testing.T) {
				// Subcase A: boundary arrives after restart -> 0 further requests.
				h := newCompactRuntimeHarness(t, rt)
				h.tick() // try 1
				if h.compactCount() != 1 {
					t.Fatalf("before restart: compacts=%d, want 1", h.compactCount())
				}
				h.sup = h.newHost(true)
				h.tick() // startup tick adopts session
				h.clock.at = h.clock.at.Add(10 * time.Second)
				h.compact("b-after-restart")
				h.tick()
				h.clock.at = h.clock.at.Add(2 * kernel.HostL3CompactFallbackDelay)
				h.tick()
				if h.compactCount() != 1 || h.recoveryCount() != 1 {
					t.Fatalf("boundary after restart: compacts=%d recoveries=%d wakes=%q", h.compactCount(), h.recoveryCount(), h.wakes)
				}

				// Subcase B: first try lost, host restarts -> at most one further request;
				// a second restart after the second try leads to zero further requests.
				h2 := newCompactRuntimeHarness(t, rt)
				h2.tick() // try 1
				h2.sup = h2.newHost(true)
				h2.tick() // startup tick
				h2.clock.at = h2.clock.at.Add(kernel.HostL3CompactFallbackDelay)
				h2.tick() // try 2 (one further request)
				if h2.compactCount() != 2 {
					t.Fatalf("after restart retry: compacts=%d wakes=%q, want 2", h2.compactCount(), h2.wakes)
				}
				h2.sup = h2.newHost(true)
				h2.tick() // startup tick
				h2.clock.at = h2.clock.at.Add(kernel.HostL3CompactFallbackDelay)
				h2.tick() // gives up, no 3rd request
				if h2.compactCount() != 2 {
					t.Fatalf("after second restart: compacts=%d wakes=%q, want 2", h2.compactCount(), h2.wakes)
				}
				if got := h2.sup.report(false, false, false).Problem; !strings.Contains(got, "v1") {
					t.Fatalf("problem after second restart give-up = %q, want v1", got)
				}
				if !slices.Equal(h2.wakes, []string{compactCommand, compactCommand}) {
					t.Fatalf("wakes = %q, want two /compact requests", h2.wakes)
				}
			})
		})
	}
}

func TestHostedCompactionEndsWithoutUsageAndUnblocksNews(t *testing.T) {
	t.Run("restart_without_usage_data_retries_once_then_tells_news", func(t *testing.T) {
		h := newCompactRuntimeHarness(t, "claude")
		h.tick() // try 1 persisted to StateDir
		if h.compactCount() != 1 {
			t.Fatalf("first try: compacts=%d, want 1", h.compactCount())
		}

		// Restart host with no usage data / no cache ratio, idle session, and pending news.
		n := &newsHost{t: t, clock: h.clock, status: sessionIdle}
		n.start(h.stateDir)
		n.cfg.Stderr = &bytes.Buffer{}
		n.startedAt = time.Time{}
		n.launchOverride = func(context.Context, string) error { return nil }
		n.aliveOverride = func() bool { return true }
		n.probe = func(context.Context) (*float64, bool, string) { return nil, true, "context_unavailable" }
		n.hostL3Supervisor.journal = func(context.Context) (domain.L3Journal, error) { return h.journal, nil }
		n.cacheRatio, n.loadCacheRatio = nil, nil
		n.payback = sessionPayback{}
		n.pendingCompact, n.pendingCompactLoaded = nil, false

		n.tick() // startup tick adopts session and loads pending compaction
		n.say("say-1", "Resume work")
		n.tick() // gathers news, still within first waiting period

		// First waiting period elapses: sends at most one further /compact despite missing usage/ratio.
		h.clock.at = h.clock.at.Add(kernel.HostL3CompactFallbackDelay)
		n.tick()
		if !slices.Equal(n.wakes, []string{compactCommand}) {
			t.Fatalf("after first wait on restarted host: wakes=%q, want [/compact]", n.wakes)
		}
		n.wakes = nil

		// Second waiting period elapses without boundary: gives up, clears pendingCompact, and tells news.
		h.clock.at = h.clock.at.Add(kernel.HostL3CompactFallbackDelay + time.Second)
		n.tick()
		if n.pendingCompact != nil {
			t.Fatalf("pendingCompact still set after two waiting periods: %+v", n.pendingCompact)
		}
		n.woken([]string{"say-1: Resume work"})
	})

	t.Run("persistent_journal_error_ends_pending_and_tells_news", func(t *testing.T) {
		n := newNewsHost(t)
		n.cfg.Stderr = &bytes.Buffer{}
		pct := 60.0
		n.probe = func(context.Context) (*float64, bool, string) { return &pct, true, "" }
		journalErr := error(nil)
		n.hostL3Supervisor.journal = func(context.Context) (domain.L3Journal, error) {
			if journalErr != nil {
				return domain.L3Journal{}, journalErr
			}
			return domain.L3Journal{Version: 1, Ready: true}, nil
		}
		n.cacheRatio = new(12.5)
		n.payback = sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 3}

		n.tick() // try 1
		if !slices.Equal(n.wakes, []string{compactCommand}) {
			t.Fatalf("first try: wakes=%q, want [/compact]", n.wakes)
		}
		n.wakes = nil
		n.say("say-2", "Check journal")
		n.tick() // gathers news

		// Journal reads keep failing while idle: waiting period elapses -> gives up and unblocks news.
		journalErr = errors.New("l0 unavailable")
		n.clock.at = n.clock.at.Add(kernel.HostL3CompactFallbackDelay)
		if _, _, _, err := n.hostL3Supervisor.tick(t.Context()); err == nil {
			t.Fatal("expected journal error")
		}
		if n.pendingCompact != nil {
			t.Fatalf("pendingCompact still set after journal failure wait: %+v", n.pendingCompact)
		}
		n.clock.at = n.clock.at.Add(time.Second)
		if _, _, _, err := n.hostL3Supervisor.tick(t.Context()); err == nil {
			t.Fatal("expected journal error")
		}
		n.woken([]string{"say-2: Check journal"})
	})
}
