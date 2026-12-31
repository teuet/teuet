package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// newTestHostL3Supervisor builds a supervisor whose process launch/liveness are faked (so a
// test never spawns tmux or a real child process) and that is already in its "first session
// running, alive" state, matching a hosted L3 idling in `teuet l3 wait` mid-run.
func newTestHostL3Supervisor(t *testing.T, probe hostL3ContextProbe) *hostL3Supervisor {
	t.Helper()
	return newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime}, probe, nil, "rotate")
}

// TestHostedL3ContextCompactionGates covers SPEC §7.8 through the host's own tick loop:
// (a) it pays, no ready save -> no compaction (and one sentence added to each outgoing news);
// (b) ready save, does not pay -> no compaction;
// (c) both ready and pays -> exactly one compaction (and same for rotate policy);
// (d) ready save, then more work -> old ready save no longer counts;
// (e) messages arriving during compaction are queued and delivered once and in order afterwards;
// (f) nearly full (12% left) -> finish request goes out, then compaction after a new ready save
//
//	(and fallback rotation when context stays <= 12% after 2 min);
//
// (g) usage or ratio missing -> no compaction and reason reported, except (f).
func TestHostedL3ContextCompactionGates(t *testing.T) {
	paying := sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 3}
	notPaying := sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 100_000, calls: 2}
	ratio := 12.5

	t.Run("a_pays_without_ready_no_compaction_and_hint_on_news", func(t *testing.T) {
		h := newNewsHost(t)
		pct := 60.0
		h.probe = func(context.Context) (*float64, bool, string) { return &pct, h.status == sessionIdle, "" }
		h.cacheRatio = &ratio
		h.payback = paying
		h.journal = ""

		// Idle tick with no ready save: no compaction and no standalone preparation wake.
		h.tick()
		if len(h.wakes) != 0 {
			t.Fatalf("wakes without ready save = %q, want none", h.wakes)
		}

		// When news goes out anyway, one sentence is added to it.
		h.say("say-1", "Check the release")
		h.tick()
		h.tick()
		if len(h.wakes) != 1 || !strings.Contains(h.wakes[0], "Check the release") || !strings.Contains(h.wakes[0], contextPayHintMessage) {
			t.Fatalf("news wake = %q, want news with one-sentence pay hint", h.wakes)
		}
		// A second outgoing news message carries the hint again in the same cycle.
		h.wakes = nil
		h.say("say-2", "Second note")
		h.tick()
		h.tick()
		if len(h.wakes) != 1 || !strings.Contains(h.wakes[0], contextPayHintMessage) {
			t.Fatalf("second news wake = %q, want repeated hint", h.wakes)
		}
	})

	t.Run("hint_repeats_after_work_invalidates_ready_save", func(t *testing.T) {
		h := newNewsHost(t)
		journal := domain.L3Journal{}
		h.hostL3Supervisor.journal = func(context.Context) (domain.L3Journal, error) { return journal, nil }
		h.cacheRatio = &ratio
		h.payback = paying

		h.say("say-1", "Check the release")
		h.ticks(time.Minute)
		h.woken([]string{"Check the release", contextPayHintMessage})

		h.status = "busy"
		journal = domain.L3Journal{Version: 1, Ready: true}
		h.ticks(30 * time.Second)
		h.payback.calls++
		h.status = sessionIdle
		h.ticks(30 * time.Second)
		h.woken()

		h.say("say-2", "Check the rollout")
		h.ticks(time.Minute)
		h.woken([]string{"Check the rollout", contextPayHintMessage})

		journal = domain.L3Journal{Version: 2, Ready: true}
		h.ticks(time.Minute)
		if !slices.Equal(h.wakes, []string{"/compact"}) {
			t.Fatalf("wakes after fresh ready save = %q, want [/compact]", h.wakes)
		}
	})

	t.Run("b_ready_without_payback_no_compaction", func(t *testing.T) {
		clock := &movingClock{at: baseTime}
		pct := 60.0
		journal := domain.L3Journal{Version: 1, Ready: true}
		sup := newTestHostL3SupervisorWithClock(t, clock,
			func(context.Context) (*float64, bool, string) { return &pct, true, "" },
			func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
		sup.cacheRatio = &ratio
		sup.payback = notPaying
		var wakes []string
		sup.wakeOverride = func(_ context.Context, m string) error { wakes = append(wakes, m); return nil }

		if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated || len(wakes) != 0 {
			t.Fatalf("tick: rotated=%t wakes=%q err=%v, want no action", rotated, wakes, err)
		}
	})

	t.Run("c_both_ready_and_pays_compacts_or_rotates_once", func(t *testing.T) {
		for _, policy := range []string{HostL3ContextCompact, HostL3ContextRotate} {
			t.Run(policy, func(t *testing.T) {
				clock := &movingClock{at: baseTime}
				pct := 60.0
				journal := domain.L3Journal{Version: 1, Ready: true}
				sup := newTestHostL3SupervisorWithClock(t, clock,
					func(context.Context) (*float64, bool, string) { return &pct, true, "" },
					func(context.Context) (domain.L3Journal, error) { return journal, nil }, policy)
				sup.cacheRatio = &ratio
				sup.payback = paying
				var wakes []string
				sup.wakeOverride = func(_ context.Context, m string) error { wakes = append(wakes, m); return nil }

				_, _, rotated, err := sup.tick(t.Context())
				if err != nil {
					t.Fatalf("first tick: %v", err)
				}
				if policy == HostL3ContextRotate {
					if !rotated || len(wakes) != 0 {
						t.Fatalf("rotate policy: rotated=%t wakes=%q, want rotated=true wakes=nil", rotated, wakes)
					}
					// Next tick in rotated session with same old journal v1 must not rotate again.
					sup.payback = paying
					if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated {
						t.Fatalf("second tick after rotate: rotated=%t err=%v, want false", rotated, err)
					}
					return
				}
				if rotated || !slices.Equal(wakes, []string{"/compact"}) {
					t.Fatalf("compact policy: rotated=%t wakes=%q, want [/compact]", rotated, wakes)
				}
				// Second idle tick before compaction finishes must not send /compact again.
				if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated || len(wakes) != 1 {
					t.Fatalf("second tick: rotated=%t wakes=%q err=%v, want still one /compact", rotated, wakes, err)
				}
			})
		}
	})

	t.Run("d_ready_then_more_work_invalidates_ready_save", func(t *testing.T) {
		clock := &movingClock{at: baseTime}
		pct, idle := 60.0, true
		journal := domain.L3Journal{Version: 1, Ready: true}
		sup := newTestHostL3SupervisorWithClock(t, clock,
			func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
			func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
		sup.cacheRatio = &ratio
		sup.payback = notPaying
		var wakes []string
		sup.wakeOverride = func(_ context.Context, m string) error { wakes = append(wakes, m); return nil }

		// Idle tick while ready v1 is observed, does not pay yet.
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("idle tick before work: wakes=%q err=%v", wakes, err)
		}
		// Session works again (busy), reaches payback, returns to idle without saving a new journal.
		idle = false
		sup.payback = paying
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("busy tick: wakes=%q err=%v", wakes, err)
		}
		idle = true
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("idle tick after work with stale v1: wakes=%q err=%v, want none", wakes, err)
		}
		// A new ready save (v2) allows compaction.
		journal = domain.L3Journal{Version: 2, Ready: true}
		if _, _, _, err := sup.tick(t.Context()); err != nil || !slices.Equal(wakes, []string{"/compact"}) {
			t.Fatalf("tick after new ready v2: wakes=%q err=%v, want [/compact]", wakes, err)
		}

		// Same-turn extra work WITHOUT any host tick between the ready save and the extra work:
		// supervisor saves ready v3 at T+1m, does another work call at T+2m, then goes idle before
		// the host ever reads v3. The first idle observation must reject stale v3.
		wakes = nil
		idle = true
		journal = domain.L3Journal{Version: 3, Ready: true, CreatedAt: baseTime.Add(time.Minute)}
		sup.payback = sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 4, lastWorkAt: baseTime.Add(2 * time.Minute)}
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("first idle tick after unobserved same-turn work with stale v3: wakes=%q err=%v, want none", wakes, err)
		}
		// A fresh ready save v4 created at or after the latest work call compacts cleanly on idle.
		journal = domain.L3Journal{Version: 4, Ready: true, CreatedAt: baseTime.Add(2 * time.Minute)}
		if _, _, _, err := sup.tick(t.Context()); err != nil || !slices.Equal(wakes, []string{"/compact"}) {
			t.Fatalf("idle tick after fresh ready v4: wakes=%q err=%v, want [/compact]", wakes, err)
		}

		// Busy-turn path without timestamps: host reads ready v5 while busy, then more work runs
		// before idle. The idle tick must not compact on stale v5.
		wakes = nil
		idle = false
		journal = domain.L3Journal{Version: 5, Ready: true}
		sup.payback = notPaying
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("busy tick with ready v5: wakes=%q err=%v", wakes, err)
		}
		sup.payback = paying // additional model call in the same turn
		idle = true
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("idle tick after same-turn work with stale v5: wakes=%q err=%v, want none", wakes, err)
		}
		// Saving ready v6 while busy and ending the turn with no further model calls compacts on idle.
		idle = false
		journal = domain.L3Journal{Version: 6, Ready: true}
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("busy tick with ready v6: wakes=%q err=%v", wakes, err)
		}
		idle = true
		if _, _, _, err := sup.tick(t.Context()); err != nil || !slices.Equal(wakes, []string{"/compact"}) {
			t.Fatalf("idle tick after clean ready v6: wakes=%q err=%v, want [/compact]", wakes, err)
		}

		// Host-restart path: a ready journal from before host startup must not count after startup work.
		for _, startupJournalErr := range []bool{false, true} {
			j := domain.L3Journal{Version: 7, Ready: true}
			failRead := startupJournalErr
			var restartWakes []string
			restarted := newHostL3Supervisor(Config{NodeID: domain.ID("node-a"), StateDir: t.TempDir()},
				HostL3Spec{Member: "alice", Runtime: "claude", ContextPolicy: HostL3ContextCompact},
				&fakeKernelClient{}, &movingClock{at: baseTime},
				func(context.Context) (string, error) { return "BRIEF", nil },
				func(context.Context) (domain.L3Journal, error) {
					if failRead {
						return domain.L3Journal{}, errors.New("l0 temporarily unavailable")
					}
					return j, nil
				},
				func(context.Context) (*float64, bool, string) { return &pct, true, "" })
			restarted.launchOverride = func(context.Context, string) error { return nil }
			restarted.aliveOverride = func() bool { return true }
			restarted.wakeOverride = func(_ context.Context, m string) error { restartWakes = append(restartWakes, m); return nil }
			restarted.cacheRatio = &ratio

			if _, _, _, err := restarted.tick(t.Context()); err != nil {
				t.Fatalf("restart launch tick (journalErr=%t): %v", startupJournalErr, err)
			}
			failRead = false
			restarted.payback = paying
			if _, _, _, err := restarted.tick(t.Context()); err != nil || len(restartWakes) != 0 {
				t.Fatalf("idle tick after restart with stale v7 (journalErr=%t): wakes=%q err=%v, want none", startupJournalErr, restartWakes, err)
			}
			j = domain.L3Journal{Version: 8, Ready: true}
			if _, _, _, err := restarted.tick(t.Context()); err != nil || !slices.Equal(restartWakes, []string{"/compact"}) {
				t.Fatalf("idle tick after fresh v8 post-restart (journalErr=%t): wakes=%q err=%v, want [/compact]", startupJournalErr, restartWakes, err)
			}
		}
	})

	t.Run("e_messages_during_compaction_delivered_once_and_in_order", func(t *testing.T) {
		h := newNewsHost(t)
		pct := 60.0
		journal := domain.L3Journal{Version: 1, Ready: true}
		h.probe = func(context.Context) (*float64, bool, string) { return &pct, h.status == sessionIdle, "" }
		h.hostL3Supervisor.journal = func(context.Context) (domain.L3Journal, error) { return journal, nil }
		h.cacheRatio = &ratio
		h.payback = paying

		// Tick 1: compacts.
		h.tick()
		if !slices.Equal(h.wakes, []string{"/compact"}) {
			t.Fatalf("wakes = %q, want [/compact]", h.wakes)
		}
		h.wakes = nil

		// Messages arrive during compaction (within quietUntil).
		h.status = "busy"
		h.clock.at = h.clock.at.Add(15 * time.Second)
		h.say("say-1", "First message")
		h.tick()
		h.clock.at = h.clock.at.Add(15 * time.Second)
		h.say("say-2", "Second message")
		h.tick()
		if len(h.wakes) != 0 {
			t.Fatalf("wakes during compaction = %q, want none", h.wakes)
		}

		// Compaction finishes: recovery wake is sent; news stays queued until the next idle tick.
		h.clock.at = h.clock.at.Add(15 * time.Second)
		h.observeUsage(sessionReading{boundary: "b1", usage: domain.HostedTokenUsage{Session: "s1"}, payback: sessionPayback{known: true, base: 15_000, rewritten: 15_000, calls: 4}})
		h.tick()
		if len(h.wakes) != 1 || !strings.Contains(h.wakes[0], "Reread the project guidance") {
			t.Fatalf("recovery wake = %q, want compact recovery message", h.wakes)
		}
		h.wakes = nil

		// Next idle tick: both messages delivered once and in order.
		h.clock.at = h.clock.at.Add(5 * time.Second)
		h.status = sessionIdle
		h.tick()
		if len(h.wakes) != 1 {
			t.Fatalf("queued news wakes = %q, want 1 combined wake", h.wakes)
		}
		i1, i2 := strings.Index(h.wakes[0], "First message"), strings.Index(h.wakes[0], "Second message")
		if i1 < 0 || i2 < 0 || i1 >= i2 {
			t.Fatalf("queued news = %q, want First message before Second message", h.wakes[0])
		}
		if strings.Contains(h.wakes[0], contextPayHintMessage) {
			t.Fatalf("first news after compaction = %q, want no pay hint", h.wakes[0])
		}

		// Subsequent idle tick does not deliver them again.
		h.wakes = nil
		h.clock.at = h.clock.at.Add(5 * time.Second)
		h.tick()
		if len(h.wakes) != 0 {
			t.Fatalf("repeat wakes = %q, want none", h.wakes)
		}
	})

	t.Run("f_nearly_full_asks_to_finish_then_compacts_or_rotates", func(t *testing.T) {
		for _, policy := range []string{HostL3ContextCompact, HostL3ContextRotate} {
			t.Run(policy, func(t *testing.T) {
				clock := &movingClock{at: baseTime}
				pct, idle := 12.0, false
				journal := domain.L3Journal{Version: 1, Ready: true} // older ready save before warning
				sup := newTestHostL3SupervisorWithClock(t, clock,
					func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
					func(context.Context) (domain.L3Journal, error) { return journal, nil }, policy)
				sup.cacheRatio = &ratio
				sup.payback = notPaying
				var wakes []string
				sup.wakeOverride = func(_ context.Context, m string) error { wakes = append(wakes, m); return nil }

				// Crosses 12% while busy: finish request goes out once.
				if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated || !slices.Equal(wakes, []string{contextNearlyFullMessage}) {
					t.Fatalf("hard cross tick: rotated=%t wakes=%q err=%v", rotated, wakes, err)
				}
				// Idle with old ready journal v1: must wait for a NEW ready save.
				idle = true
				if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated || len(wakes) != 1 {
					t.Fatalf("stale journal after hard ask: rotated=%t wakes=%q err=%v", rotated, wakes, err)
				}
				// New ready save v2 while idle -> compacts (or rotates).
				journal = domain.L3Journal{Version: 2, Ready: true}
				_, _, rotated, err := sup.tick(t.Context())
				if err != nil {
					t.Fatalf("after new ready save: %v", err)
				}
				if policy == HostL3ContextRotate {
					if !rotated || len(wakes) != 1 {
						t.Fatalf("rotate policy: rotated=%t wakes=%q", rotated, wakes)
					}
					return
				}
				if rotated || !slices.Equal(wakes, []string{contextNearlyFullMessage, "/compact"}) {
					t.Fatalf("compact policy: rotated=%t wakes=%q", rotated, wakes)
				}
				// Context stays <= 12% after 2 min -> falls back to rotation.
				clock.at = clock.at.Add(kernel.HostL3CompactFallbackDelay)
				if _, _, rotated, err := sup.tick(t.Context()); err != nil || !rotated {
					t.Fatalf("fallback rotation: rotated=%t err=%v, want true", rotated, err)
				}
			})
		}
	})

	t.Run("g_missing_usage_or_ratio_no_compaction_except_nearly_full", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			ratio      *float64
			payback    sessionPayback
			wantReason string
		}{
			{name: "missing ratio", ratio: nil, payback: paying, wantReason: "cache_ratio_unavailable"},
			{name: "missing usage", ratio: &ratio, payback: sessionPayback{}, wantReason: "cache_usage_unavailable"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clock := &movingClock{at: baseTime}
				pct := 50.0
				journal := domain.L3Journal{Version: 1, Ready: true}
				sup := newTestHostL3SupervisorWithClock(t, clock,
					func(context.Context) (*float64, bool, string) { return &pct, true, "" },
					func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
				sup.cacheRatio = tc.ratio
				sup.payback = tc.payback
				var wakes []string
				sup.wakeOverride = func(_ context.Context, m string) error { wakes = append(wakes, m); return nil }

				if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated || len(wakes) != 0 {
					t.Fatalf("tick at 50%%: rotated=%t wakes=%q err=%v", rotated, wakes, err)
				}
				if got := sup.report(false, false, false).ContextUnavailableReason; got != tc.wantReason {
					t.Fatalf("reason = %q, want %q", got, tc.wantReason)
				}

				// Nearly full (12%) still triggers the exception even with missing usage/ratio.
				pct = 12.0
				if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated || !slices.Equal(wakes, []string{contextNearlyFullMessage}) {
					t.Fatalf("hard ask: rotated=%t wakes=%q err=%v", rotated, wakes, err)
				}
				journal = domain.L3Journal{Version: 2, Ready: true}
				if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated || !slices.Equal(wakes, []string{contextNearlyFullMessage, "/compact"}) {
					t.Fatalf("hard compact: rotated=%t wakes=%q err=%v", rotated, wakes, err)
				}
			})
		}
	})
}

func TestHostedL3CustomRuntimeNameAndOneHourCacheRatio(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	t.Run("custom_runtime_name_loads_claude_adapter_and_retries_after_failure", func(t *testing.T) {
		bin := t.TempDir()
		adapterPath := filepath.Join(bin, "teuet-runtime-claude")
		if err := os.WriteFile(adapterPath, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)

		host := &fakeHost{runtimes: map[string]*fakeRuntime{}}
		clock := &movingClock{at: baseTime}
		ag := New(Config{
			NodeID:   domain.ID("node-a"),
			StateDir: t.TempDir(),
			HostL3:   &HostL3Spec{Member: "alice", Runtime: "my-claude", ContextPolicy: HostL3ContextCompact},
		}, &fakeKernelClient{}, host, nil, nil, nil, clock).(*agent)
		sup := ag.hostL3
		pct := 60.0
		sup.brief = func(context.Context) (string, error) { return "BRIEF", nil }
		sup.launchOverride = func(context.Context, string) error { return nil }
		sup.aliveOverride = func() bool { return true }
		sup.probe = func(context.Context) (*float64, bool, string) { return &pct, true, "" }
		sup.journal = func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{Version: 0}, nil }
		sup.waitNews = nil
		var wakes []string
		sup.wakeOverride = func(_ context.Context, m string) error { wakes = append(wakes, m); return nil }

		// Launch tick.
		if _, _, _, err := sup.tick(t.Context()); err != nil {
			t.Fatalf("launch tick: %v", err)
		}
		sup.journal = func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{Version: 1, Ready: true}, nil }
		sup.payback = sessionPayback{known: true, base: 20_000, rewritten1h: 20_000, excessRead: 400_000, calls: 3}
		sup.usageFile.vendor = "claude"

		// Tick 1: adapter lookup fails (host has no registered adapter yet); no compaction and reason reported.
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("tick 1 (failed lookup): wakes=%q err=%v, want none", wakes, err)
		}
		if got := sup.report(false, false, false).ContextUnavailableReason; got != "cache_ratio_unavailable" {
			t.Fatalf("tick 1 reason = %q, want cache_ratio_unavailable", got)
		}

		// Tick 2: the adapter responds but only declares the five-minute price.
		host.runtimes[adapterPath] = &fakeRuntime{
			hs: plugin.Handshake{CacheWriteReadRatio: new(12.5)},
		}
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("tick 2 (partial handshake): wakes=%q err=%v, want none", wakes, err)
		}
		if got := sup.report(false, false, false).ContextUnavailableReason; got != "cache_ratio_unavailable" {
			t.Fatalf("tick 2 reason = %q, want cache_ratio_unavailable", got)
		}

		// Tick 3: the adapter now declares both prices, so the next retry allows compaction.
		delete(host.started, adapterPath)
		host.runtimes[adapterPath] = &fakeRuntime{
			hs: plugin.Handshake{CacheWriteReadRatio: new(12.5), CacheWriteReadRatio1h: new(20.0)},
		}
		if _, _, _, err := sup.tick(t.Context()); err != nil || !slices.Equal(wakes, []string{"/compact"}) {
			t.Fatalf("tick 3 (retried lookup): wakes=%q err=%v, want [/compact]", wakes, err)
		}
		if got := sup.report(false, false, false).ContextUnavailableReason; got != "" {
			t.Fatalf("tick 3 reason = %q, want empty", got)
		}

		// Tick 4: once loaded, the ratios stay cached without restarting the adapter.
		if _, _, _, err := sup.tick(t.Context()); err != nil {
			t.Fatalf("tick 4: %v", err)
		}
		if len(host.extras) != 0 {
			t.Fatalf("adapter started %d extra times after caching, want 0", len(host.extras))
		}
	})

	t.Run("one_hour_writes_compact_at_20x_not_12_5x", func(t *testing.T) {
		clock := &movingClock{at: baseTime}
		pct := 60.0
		journal := domain.L3Journal{Version: 1, Ready: true}
		sup := newTestHostL3SupervisorWithClock(t, clock,
			func(context.Context) (*float64, bool, string) { return &pct, true, "" },
			func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
		sup.cacheRatio = new(12.5)
		sup.cacheRatio1h = new(20.0)
		var wakes []string
		sup.wakeOverride = func(_ context.Context, m string) error { wakes = append(wakes, m); return nil }

		path := filepath.Join(t.TempDir(), "session.jsonl")
		writeTranscript := func(lines string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
				t.Fatal(err)
			}
			sup.payback = readClaudeTranscript(path).payback
		}

		// 20,000 tokens written with 1-hour TTL; 250,000 excess read (12.5x) must NOT compact.
		base := `{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":2,"cache_creation_input_tokens":20000,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":20000},"cache_read_input_tokens":0,"output_tokens":10}}}` + "\n"
		writeTranscript(base + `{"type":"assistant","message":{"id":"m2","usage":{"input_tokens":2,"cache_read_input_tokens":270000,"output_tokens":10}}}` + "\n")
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("at 12.5x with 1h write: wakes=%q err=%v, want none", wakes, err)
		}

		// Still below 20x (399,999 excess read): must NOT compact.
		writeTranscript(base + `{"type":"assistant","message":{"id":"m2","usage":{"input_tokens":2,"cache_read_input_tokens":419999,"output_tokens":10}}}` + "\n")
		journal = domain.L3Journal{Version: 2, Ready: true}
		if _, _, _, err := sup.tick(t.Context()); err != nil || len(wakes) != 0 {
			t.Fatalf("below 20x with 1h write: wakes=%q err=%v, want none", wakes, err)
		}

		// At 20x (400,000 excess read): compacts.
		writeTranscript(base + `{"type":"assistant","message":{"id":"m2","usage":{"input_tokens":2,"cache_read_input_tokens":420000,"output_tokens":10}}}` + "\n")
		journal = domain.L3Journal{Version: 3, Ready: true}
		if _, _, _, err := sup.tick(t.Context()); err != nil || !slices.Equal(wakes, []string{"/compact"}) {
			t.Fatalf("at 20x with 1h write: wakes=%q err=%v, want [/compact]", wakes, err)
		}

		// Without the cache_creation split, the 5-minute price (12.5x) holds.
		wakes = nil
		noSplit := `{"type":"assistant","message":{"id":"s1","usage":{"input_tokens":2,"cache_creation_input_tokens":20000,"cache_read_input_tokens":0,"output_tokens":10}}}
{"type":"assistant","message":{"id":"s2","usage":{"input_tokens":2,"cache_read_input_tokens":270000,"output_tokens":10}}}
`
		writeTranscript(noSplit)
		journal = domain.L3Journal{Version: 4, Ready: true}
		if _, _, _, err := sup.tick(t.Context()); err != nil || !slices.Equal(wakes, []string{"/compact"}) {
			t.Fatalf("without split at 12.5x: wakes=%q err=%v, want [/compact]", wakes, err)
		}
	})
}

// TestHostedL3NoRotationMidTurnOrUnknownWindow covers SPEC §7.8's guard rails: 10% context left
// never rotates a session mid-turn, and an unknown context window never rotates on a guess.
func TestHostedL3NoRotationMidTurnOrUnknownWindow(t *testing.T) {
	pct := 10.0
	cases := []struct {
		name  string
		probe hostL3ContextProbe
	}{
		{"mid_turn", func(context.Context) (*float64, bool, string) { return &pct, false, "" }},
		{"unknown_window", func(context.Context) (*float64, bool, string) { return nil, true, "unknown_context_window" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sup := newTestHostL3Supervisor(t, tc.probe)
			restartAttempted, _, rotated, err := sup.tick(t.Context())
			if err != nil {
				t.Fatalf("tick: %v", err)
			}
			if rotated {
				t.Fatalf("%s: tick rotated; want no rotation", tc.name)
			}
			if restartAttempted {
				t.Fatalf("%s: tick attempted a restart on a still-alive session", tc.name)
			}
		})
	}
}

// movingClock is a domain.Clock whose Now() can be advanced between calls, for tests that
// need to simulate time passing between hosted-L3 ticks without a real sleep (no wall-clock
// assertions: the test drives .at directly).
type movingClock struct{ at time.Time }

func (c *movingClock) Now() time.Time { return c.at }

// newTestHostL3SupervisorWithClock builds a supervisor with controlled clock, probe, and journal.
func newTestHostL3SupervisorWithClock(t *testing.T, clock *movingClock, probe hostL3ContextProbe, journal func(context.Context) (domain.L3Journal, error), policy string) *hostL3Supervisor {
	t.Helper()
	var spec HostL3Spec
	raw := `{"member":"alice","runtime":"claude"}`
	if policy != "" {
		raw = `{"member":"alice","runtime":"claude","context_policy":"` + policy + `"}`
	}
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		t.Fatal(err)
	}
	sup := newHostL3Supervisor(Config{NodeID: domain.ID("node-a"), StateDir: t.TempDir()}, spec, &fakeKernelClient{},
		clock, func(context.Context) (string, error) { return "BRIEF", nil }, nil, probe)
	sup.launchOverride = func(context.Context, string) error { return nil }
	sup.aliveOverride = func() bool { return true }
	if _, _, _, err := sup.tick(t.Context()); err != nil {
		t.Fatalf("initial tick: %v", err)
	}
	sup.journal = journal
	return sup
}

func TestHostedSoftActionRechecksIdleAfterJournalRead(t *testing.T) {
	for _, policy := range []string{HostL3ContextCompact, HostL3ContextRotate} {
		t.Run(policy, func(t *testing.T) {
			clock := &movingClock{at: baseTime}
			pct, idle := 60.0, true
			journal := domain.L3Journal{Version: 1, Ready: true}
			sup := newTestHostL3SupervisorWithClock(t, clock,
				func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
				func(context.Context) (domain.L3Journal, error) {
					idle = false
					return journal, nil
				}, policy)
			sup.cacheRatio = new(12.5)
			sup.payback = sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 3}
			var messages []string
			sup.wakeOverride = func(_ context.Context, message string) error {
				messages = append(messages, message)
				return nil
			}
			if _, _, rotated, err := sup.tick(t.Context()); rotated || err != nil {
				t.Fatalf("session became busy during journal read: rotated=%t, err=%v", rotated, err)
			}
			if len(messages) != 0 {
				t.Fatalf("messages = %q, want none", messages)
			}
		})
	}
}

// TestCompactionByTheRuntimeIsFollowedByTheBrief covers SPEC §7.8: a runtime that compacts
// still gets the brief, which lists what was said to the supervisor.
func TestCompactionByTheRuntimeIsFollowedByTheBrief(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct := 50.0
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, false, "" },
		func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{}, nil }, HostL3ContextCompact)
	fail := false
	var messages []string
	sup.wakeOverride = func(_ context.Context, message string) error {
		messages = append(messages, message)
		if fail {
			return context.DeadlineExceeded
		}
		return nil
	}
	pct, fail, sup.boundary = 80, true, "first"
	if _, _, _, err := sup.tick(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("failed wake: %v", err)
	}
	fail = false
	for range 2 {
		if _, _, _, err := sup.tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	recovery := fmt.Sprintf(compactRecoveryMessage, sup.briefPath())
	if want := []string{recovery, recovery}; !slices.Equal(messages, want) {
		t.Fatalf("messages = %q, want %q", messages, want)
	}
}

func TestHostedCompactWaitsForFreshJournal(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct, idle := 60.0, true
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
		l3CLI{program: fakeTeuet(t, `[ "$*" = "l3 journal show --json --owner alice" ] && printf '%s' "$TEUET_TEST_JOURNAL"`), member: "alice"}.journal, "")
	sup.cacheRatio = new(12.5)
	sup.payback = sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 3}
	dir := t.TempDir()
	log := filepath.Join(dir, "tmux.log")
	pane := filepath.Join(dir, "pane")
	buf := filepath.Join(dir, "buf")
	script := `#!/bin/sh
if [ "$1" = "capture-pane" ]; then
	while IFS= read -r line; do
		printf '%s\n' "$line"
	done < "$TMUX_TEST_PANE"
	exit 0
fi
if [ "$TMUX_TEST_FAIL" = 1 ]; then
	printf 'FAIL:%s\n' "$*" >> "$TMUX_TEST_LOG"
	exit 1
fi
case "$1" in
load-buffer)
	IFS= read -r msg
	printf '%s\n' "$msg" > "$TMUX_TEST_BUF"
	printf 'load-buffer:%s:%s\n' "$*" "$msg" >> "$TMUX_TEST_LOG"
	;;
paste-buffer)
	IFS= read -r msg < "$TMUX_TEST_BUF"
	printf 'prompt\n%s\n' "$msg" > "$TMUX_TEST_PANE"
	printf '%s\n' "$*" >> "$TMUX_TEST_LOG"
	;;
send-keys)
	printf 'prompt\n' > "$TMUX_TEST_PANE"
	printf '%s\n' "$*" >> "$TMUX_TEST_LOG"
	;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pane, []byte("prompt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TEUET_TEST_JOURNAL", "invalid JSON")
	t.Setenv("TMUX_TEST_LOG", log)
	t.Setenv("TMUX_TEST_PANE", pane)
	t.Setenv("TMUX_TEST_BUF", buf)
	t.Setenv("TMUX_TEST_FAIL", "0")
	sup.useTmux = true
	launches := 0
	sup.launchOverride = func(context.Context, string) error { launches++; return nil }

	var want strings.Builder
	tick := func(wantErr bool, sent ...string) {
		t.Helper()
		for _, message := range sent {
			if message == "FAIL" {
				want.WriteString("FAIL:send-keys -t =teuet-l3-alice: C-u\n")
				continue
			}
			want.WriteString("send-keys -t =teuet-l3-alice: C-u\n")
			want.WriteString("load-buffer:load-buffer -b teuet-wake-alice -:" + message + "\n")
			want.WriteString("paste-buffer -d -p -b teuet-wake-alice -t =teuet-l3-alice:\n")
			want.WriteString("send-keys -t =teuet-l3-alice: Enter\n")
		}
		_, _, rotated, err := sup.tick(t.Context())
		if (err != nil) != wantErr || rotated || launches != 0 {
			t.Fatalf("tick: rotated=%t, launches=%d, err=%v (want error=%t)", rotated, launches, err, wantErr)
		}
		got, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want.String() {
			t.Fatalf("tmux calls = %q, want %q", got, want.String())
		}
	}
	tick(true) // The journal cannot be read.
	t.Setenv("TEUET_TEST_JOURNAL", "{}")
	tick(false) // Retry the read.

	journal := domain.L3Journal{Version: 1}
	storeJournal := func() {
		t.Helper()
		data, err := json.Marshal(journal)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TEUET_TEST_JOURNAL", string(data))
	}
	storeJournal()
	tick(false) // Draft.
	journal.Version, journal.Ready = 2, true
	storeJournal()
	idle = false
	tick(false)
	idle = true
	t.Setenv("TMUX_TEST_FAIL", "1")
	tick(true, "FAIL") // Failed /compact is retried.
	t.Setenv("TMUX_TEST_FAIL", "0")
	tick(false, "/compact")
	tick(false)
}

func TestHostedHardCompactClearsPartialTmuxInput(t *testing.T) {
	if !hasTmux() {
		t.Skip("tmux not on PATH")
	}
	dir := testutil.SocketDir(t)
	prior := tmuxSocketArgs
	tmuxSocketArgs = func() []string { return []string{"-S", filepath.Join(dir, "s")} }
	t.Cleanup(func() {
		_ = tmuxCommand(context.Background(), "kill-server").Run()
		tmuxSocketArgs = prior
	})

	pct := 12.0
	journal := domain.L3Journal{Version: 2, Ready: true}
	sup := newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime},
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (domain.L3Journal, error) { return journal, nil }, "")
	sup.useTmux, sup.hardAsked = true, true
	name := tmuxWindowName(sup.spec.Member)
	run := func(args ...string) string {
		t.Helper()
		out, err := tmuxCommand(t.Context(), args...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	run("-f", "/dev/null", "new-session", "-d", "-s", name, "sh", "-c",
		`stty icanon echo kill '^U' && printf 'ready\n' && IFS= read -r line && printf 'submitted <%s>\n' "$line" && exec sleep 60`)
	capture := func() string { return run("capture-pane", "-p", "-t", name) }
	waitFor(t, "pane ready for input", func() bool { return strings.Contains(capture(), "ready\n") })
	run("send-keys", "-t", name, "-l", "/compact")
	waitFor(t, "partial input in pane", func() bool { return strings.Contains(capture(), "/compact") })

	if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated {
		t.Fatalf("hard compact tick: rotated=%t, err=%v", rotated, err)
	}
	var pane string
	waitFor(t, "submitted line", func() bool {
		pane = capture()
		return strings.Contains(pane, "submitted <")
	})
	if !strings.Contains(pane, "\nsubmitted </compact>\n") {
		t.Fatalf("pane did not receive the exact /compact line: %q", pane)
	}
}

func TestHostedL3ContextPolicyModes(t *testing.T) {
	for _, tc := range []struct {
		policy string
		wakes  int
		rotate bool
	}{
		{policy: "compact", wakes: 1},
		{policy: "rotate", rotate: true},
		{policy: "off"},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			clock := &movingClock{at: baseTime}
			pct := 60.0
			sup := newTestHostL3SupervisorWithClock(t, clock,
				func(context.Context) (*float64, bool, string) { return &pct, true, "" },
				func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{Version: 1, Ready: true}, nil }, tc.policy)
			sup.cacheRatio = new(12.5)
			sup.payback = sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 3}
			wakes := 0
			sup.wakeOverride = func(context.Context, string) error { wakes++; return nil }
			live := true
			sup.aliveOverride = func() bool { return live }
			sup.launchOverride = func(context.Context, string) error { live = true; return nil }
			_, _, rotated, err := sup.tick(t.Context())
			if err != nil || rotated != tc.rotate || wakes != tc.wakes {
				t.Fatalf("tick: rotated=%t (want %t), wakes=%d (want %d), err=%v", rotated, tc.rotate, wakes, tc.wakes, err)
			}
			if got := sup.report(false, false, rotated).ContextLeftPct; got == nil || *got != pct {
				t.Fatalf("expected reported context of %g%%, got %v", pct, got)
			}
			clock.at = clock.at.Add(10 * time.Minute)
			pct = 100
			if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated {
				t.Fatalf("stable tick: rotated=%t, err=%v", rotated, err)
			}
			live = false
			if attempted, ok, rotated, err := sup.tick(t.Context()); !attempted || !ok || rotated || err != nil {
				t.Fatalf("crash tick: attempted=%t, ok=%t, rotated=%t, err=%v", attempted, ok, rotated, err)
			}
		})
	}
}

type hostL3TestClient struct {
	*fakeKernelClient
	hostL3Err    error
	hostRequests int
	pullCount    atomic.Int64
	hbCh         chan struct{}
}

func (c *hostL3TestClient) RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error) {
	c.hostRequests++
	if c.hostL3Err != nil {
		return domain.HostedL3Lease{}, c.hostL3Err
	}
	return c.fakeKernelClient.RequestHostL3(ctx, req)
}

func (c *hostL3TestClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	c.pullCount.Add(1)
	return c.fakeKernelClient.PullLease(ctx, req)
}

func (c *hostL3TestClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	res, err := c.fakeKernelClient.Heartbeat(ctx, req)
	if c.hbCh != nil {
		select {
		case c.hbCh <- struct{}{}:
		default:
		}
	}
	return res, err
}

func TestRefusedHostRegistersAgain(t *testing.T) {
	client := &hostL3TestClient{fakeKernelClient: &fakeKernelClient{}, hostL3Err: kernel.ErrHostL3LeaseHeld}
	cfg := Config{NodeID: "node", StateDir: t.TempDir(), HostL3: &HostL3Spec{Member: "alice", Runtime: "alpha"}, Stderr: new(bytes.Buffer)}
	a := New(cfg, client, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)
	for i := range 2 {
		if err := a.sendHeartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(client.heartbeats[i])
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(body, []byte(`"HostRuntime":"alpha"`)) || !bytes.Contains(body, []byte(`"Hosting":true`)) {
			t.Fatalf("heartbeat %d must identify the runtime and register", i)
		}
	}
}

// TestHostedL3StartErrorIsLogged verifies that hosted-L3 tick errors (lease refused, brief
// render failure, session launch failure) are logged once per distinct consecutive error to
// stderr rather than swallowed in sendHeartbeat, and that a recovery resets deduplication.
func TestHostedL3StartErrorIsLogged(t *testing.T) {
	var stderr bytes.Buffer
	client := &hostL3TestClient{fakeKernelClient: &fakeKernelClient{}, hostL3Err: kernel.ErrHostL3LeaseHeld}
	ag := New(Config{
		NodeID:   "node-1",
		StateDir: t.TempDir(),
		HostL3:   &HostL3Spec{Member: "alice", Runtime: "hapi", ExtraArgs: []string{"claude"}},
		Stderr:   &stderr,
	}, client, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)

	var briefErr, launchErr error
	ag.hostL3.brief = func(context.Context) (string, error) {
		if briefErr != nil {
			return "", briefErr
		}
		return `{"cursor":1}`, nil
	}
	ag.hostL3.waitNews = func(context.Context, int64) (domain.WaitInboxResult, error) {
		return domain.WaitInboxResult{Cursor: 1, TimedOut: true}, nil
	}
	ag.hostL3.cfg.FormatL3News = func(res domain.WaitInboxResult) string { return strings.Join(res.Summary, "\n") }
	ag.hostL3.launchOverride = func(context.Context, string) error { return launchErr }
	ag.hostL3.aliveOverride = func() bool { return launchErr == nil }

	// 1. Lease refused twice -> logged once.
	if err := ag.sendHeartbeat(t.Context()); err != nil {
		t.Fatalf("sendHeartbeat (lease refused 1): %v", err)
	}
	if err := ag.sendHeartbeat(t.Context()); err != nil {
		t.Fatalf("sendHeartbeat (lease refused 2): %v", err)
	}
	lines := nonEmptyLines(stderr.String())
	if len(lines) != 1 || !strings.Contains(lines[0], kernel.ErrHostL3LeaseHeld.Error()) {
		t.Fatalf("stderr after 2 lease refusals = %q, want 1 line mentioning %q", stderr.String(), kernel.ErrHostL3LeaseHeld)
	}

	// 2. Lease succeeds, tmux/launch fails twice -> logged once more.
	client.hostL3Err = nil
	launchErr = errors.New("tmux exited 1")
	_ = ag.sendHeartbeat(t.Context())
	_ = ag.sendHeartbeat(t.Context())
	lines = nonEmptyLines(stderr.String())
	if len(lines) != 2 || !strings.Contains(lines[1], "tmux exited 1") {
		t.Fatalf("stderr after 2 launch failures = %q, want 2 lines with launch error second", stderr.String())
	}

	// 3. The session starts without its brief, which fails again twice -> logged once more.
	launchErr, briefErr = nil, errors.New("brief command failed")
	for range 3 {
		_ = ag.sendHeartbeat(t.Context())
	}
	lines = nonEmptyLines(stderr.String())
	if len(lines) != 3 || !strings.Contains(lines[2], "brief command failed") {
		t.Fatalf("stderr after 3 brief failures = %q, want 3 lines with brief error third", stderr.String())
	}

	// 4. The brief succeeds (clears remembered error), then lease fails again -> logged again.
	briefErr = nil
	_ = ag.sendHeartbeat(t.Context())
	client.hostL3Err = kernel.ErrHostL3LeaseHeld
	_ = ag.sendHeartbeat(t.Context())
	lines = nonEmptyLines(stderr.String())
	if len(lines) != 4 || !strings.Contains(lines[3], kernel.ErrHostL3LeaseHeld.Error()) {
		t.Fatalf("stderr after recovery + recurring lease error = %q, want 4 lines", stderr.String())
	}
}

// TestHostedL3ZeroConcurrencyTakesNoWorkerLeases verifies that a node configured with
// Concurrency 0 and HostL3 stays alive heartbeating until cancelled and never calls PullLease.
func TestHostedL3ZeroConcurrencyTakesNoWorkerLeases(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	client := &hostL3TestClient{fakeKernelClient: &fakeKernelClient{}, hbCh: make(chan struct{}, 1)}
	ag := New(Config{
		NodeID:            "node-l3-only",
		StateDir:          t.TempDir(),
		Concurrency:       0,
		HeartbeatInterval: 10 * time.Millisecond,
		PollInterval:      5 * time.Millisecond,
		HostL3:            &HostL3Spec{Member: "alice", Runtime: "hapi"},
		Stderr:            &bytes.Buffer{},
	}, client, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)
	ag.hostL3.brief = func(context.Context) (string, error) { return "BRIEF", nil }
	ag.hostL3.launchOverride = func(context.Context, string) error { return nil }
	ag.hostL3.aliveOverride = func() bool { return true }

	claimCtx, cancelClaim := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(claimCtx, t.Context()) }()

	select {
	case <-client.hbCh:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for hosted-L3 heartbeat")
	}
	cancelClaim()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for Run to stop after cancel")
	}
	if got := client.pullCount.Load(); got != 0 {
		t.Fatalf("PullLease calls = %d, want 0 for a hosting process", got)
	}
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func TestHostedLeaseLossStopsOwnSession(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	bin := t.TempDir()
	for _, name := range []string{"bash", "ps"} {
		program, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(program, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	loss := kernel.ErrForbidden
	var log bytes.Buffer
	client := &hostL3TestClient{fakeKernelClient: &fakeKernelClient{}}
	state := t.TempDir()
	started := filepath.Join(state, "started")
	spec := HostL3Spec{Member: "alice", Runtime: hostedRuntimeForTest(t), ExtraArgs: hostedRuntimeArgs(started, "fresh")}
	cfg := Config{NodeID: "node", StateDir: state, HostL3: &spec, Stderr: &log}
	a := New(cfg, client, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)
	h := a.hostL3
	h.brief = nil
	beat := func(err error) *domain.HostedL3Report {
		t.Helper()
		client.hostL3Err = err
		if err := a.sendHeartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		return client.heartbeats[len(client.heartbeats)-1].HostedL3
	}
	beat(nil)
	if h.cmd == nil {
		t.Fatalf("start failed: %s", &log)
	}
	child := h.cmd.Process
	defer child.Kill()
	waitUntil(t, "runtime launch", func() bool {
		_, err := os.Stat(started)
		return err == nil
	})
	if beat(context.DeadlineExceeded) == nil {
		t.Fatal("lease renewal did not report failure")
	}
	if live, err := h.alive(t.Context()); err != nil || !live || beat(nil) == nil {
		t.Fatal("transient error interrupted hosting")
	}
	client.hostL3Err = loss
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	if err := a.Run(ctx, ctx); !errors.Is(err, loss) {
		t.Fatalf("host run returned %v after losing its lease, want %v", err, loss)
	}
	if last := client.heartbeats[len(client.heartbeats)-1]; last.HostedL3 != nil || last.Draining || client.hostRequests != 4 {
		t.Fatal("continued reporting or requesting a lost lease")
	}
	if strings.Count(log.String(), loss.Error()) != 1 {
		t.Fatalf("lease loss log: %s", &log)
	}
	if !errors.Is(child.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		t.Fatal("child still running after lease loss")
	}
}

func TestHostedLeaseLossRetriesFinalUsage(t *testing.T) {
	client := &hostL3TestClient{fakeKernelClient: &fakeKernelClient{}}
	cfg := Config{NodeID: "alice-node", StateDir: t.TempDir(),
		HostL3: &HostL3Spec{Member: "alice", Runtime: "claude"}, Stderr: new(bytes.Buffer)}
	a := New(cfg, client, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)
	h := a.hostL3
	h.brief = nil
	h.launchOverride = func(context.Context, string) error { return nil }
	beat := func(wantErr error) *domain.HostedL3Report {
		t.Helper()
		if err := a.sendHeartbeat(t.Context()); !errors.Is(err, wantErr) {
			t.Fatalf("heartbeat returned %v, want %v", err, wantErr)
		}
		return client.heartbeats[len(client.heartbeats)-1].HostedL3
	}
	beat(nil)
	epoch := h.leaseEpoch
	path := filepath.Join(t.TempDir(), "alice.jsonl")
	writeContextFixture(t, path, []byte(`{"message":{"usage":{"input_tokens":9}}}`), 0o600)
	h.observeUsage(sessionReading{file: sessionFile{path, "claude", readClaudeTranscript}, usage: domain.HostedTokenUsage{Session: "alice"}})
	client.hostL3Err = kernel.ErrStaleEpoch
	client.heartbeatErr = context.DeadlineExceeded
	failed := beat(context.DeadlineExceeded)
	client.heartbeatErr = nil
	retry := beat(nil)
	for _, report := range []*domain.HostedL3Report{failed, retry} {
		if report == nil || report.MemberID != "alice" || report.Epoch != epoch || len(report.Usage) != 1 {
			t.Fatalf("report = %+v, want one reading for epoch %d", report, epoch)
		}
		usage := report.Usage[0]
		if !usage.Final || usage.Session != "alice" || usage.Tokens == nil || *usage.Tokens != 9 {
			t.Fatalf("usage = %+v, want final reading for alice", usage)
		}
	}
	if report := beat(nil); report != nil || client.hostRequests != 3 {
		t.Fatalf("acknowledged report was sent again or the host did not register: %+v", report)
	}
}

func hostedRestartTicker(t *testing.T, h *hostL3Supervisor, clock *movingClock) func(time.Duration) domain.HostedL3Report {
	return func(after time.Duration) domain.HostedL3Report {
		t.Helper()
		clock.at = clock.at.Add(after)
		attempt, ok, rotated, err := h.tick(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return h.report(attempt, ok, rotated)
	}
}

func TestHostedShortLivedSessionBacksOff(t *testing.T) {
	clock := &movingClock{at: baseTime}
	h := newTestHostL3SupervisorWithClock(t, clock, nil, nil, "off")
	live, launches := true, 0
	h.aliveOverride = func() bool { return live }
	h.launchOverride = func(context.Context, string) error { live = true; launches++; return nil }
	tick := hostedRestartTicker(t, h, clock)
	for i, delay := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute} {
		live = false
		if r := tick(time.Minute); !r.RestartAttempted || r.RestartOK || !r.Exited || launches != i {
			t.Fatalf("early exit %d: %+v, launches=%d", i+1, r, launches)
		}
		if r := tick(delay - time.Second); r.RestartAttempted || !r.Exited || launches != i {
			t.Fatalf("counted the same failure twice or launched early: %+v", r)
		}
		for _, after := range []time.Duration{time.Second, time.Minute} {
			if r := tick(after); !r.Exited || r.RestartAttempted || launches != i+1 {
				t.Fatalf("premature recovery or extra failure: %+v, launches=%d", r, launches)
			}
		}
	}
	if r := tick(9 * time.Minute); r.Exited {
		t.Fatal("still unavailable at ten minutes")
	}
	live = false
	if r := tick(0); !r.RestartOK || launches != 4 {
		t.Fatal("stable session did not restart immediately")
	}
	live = false
	tick(time.Minute)
	tick(5 * time.Minute)
	if launches != 5 {
		t.Fatal("stable session did not reset backoff")
	}
}

func TestHostedUnobservedUptimeIsNotStable(t *testing.T) {
	clock := &movingClock{at: baseTime}
	h := newTestHostL3SupervisorWithClock(t, clock, nil, nil, "off")
	live := true
	h.aliveOverride = func() bool { return live }
	h.launchOverride = func(context.Context, string) error { live = true; return nil }
	tick := hostedRestartTicker(t, h, clock)
	for _, delay := range []time.Duration{5 * time.Minute, 10 * time.Minute} {
		tick(9*time.Minute + 30*time.Second)
		live = false
		if r := tick(30 * time.Second); live || !r.Exited || !r.RestartAttempted || r.RestartOK {
			t.Fatalf("exit before the ten-minute observation: %+v", r)
		}
		tick(delay - time.Second)
		if live {
			t.Fatalf("restarted before %v backoff elapsed", delay)
		}
		tick(time.Second)
		if !live {
			t.Fatalf("did not restart after %v", delay)
		}
	}
}

func TestHostedRestartUsesResumeArgs(t *testing.T) {
	var spec HostL3Spec
	if err := json.Unmarshal([]byte(`{"member":"bob","runtime":"alpha","extra_args":["--fresh"],"resume_args":["--continue"],"context_policy":"rotate"}`), &spec); err != nil {
		t.Fatal(err)
	}
	clock := &movingClock{at: baseTime}
	h := newHostL3Supervisor(Config{StateDir: t.TempDir()}, spec, &fakeKernelClient{}, clock, nil, nil, nil)
	live := false
	h.aliveOverride = func() bool { return live }
	var line string
	h.launchOverride = func(_ context.Context, cmd string) error { live = true; line = cmd; return nil }
	check := func(resume bool) {
		t.Helper()
		line = ""
		if _, _, _, err := h.tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, "--continue") != resume || strings.Contains(line, "--fresh") == resume {
			t.Fatalf("wrong launch arguments for resume=%t: %s", resume, line)
		}
	}
	check(false)
	clock.at = clock.at.Add(10 * time.Minute)
	if _, _, _, err := h.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	live = false
	check(true)
	pct := 60.0
	h.probe = func(context.Context) (*float64, bool, string) { return &pct, true, "" }
	h.journal = func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{Version: 1, Ready: true}, nil }
	h.cacheRatio = new(12.5)
	h.payback = sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 3}
	check(false)
}

func TestHostedDefaultLaunchAndRestart(t *testing.T) {
	for _, tc := range []struct {
		runtime   string
		extraArgs []string
		resume    []string
	}{
		{runtime: "claude", extraArgs: []string{"--extra"}, resume: []string{"--continue", "--extra"}},
		{runtime: "codex", extraArgs: []string{"-c", "trust"}, resume: []string{"resume", "--last", "-c", "trust"}},
		{runtime: "agy", resume: []string{"--continue"}},
		{runtime: "grok", extraArgs: []string{"--extra"}},
	} {
		t.Run(tc.runtime, func(t *testing.T) {
			cfg := Config{StateDir: t.TempDir()}
			rawSpec := map[string]any{
				"member":  "alice",
				"runtime": tc.runtime,
				"dir":     "/example",
			}
			if len(tc.extraArgs) > 0 {
				rawSpec["extra_args"] = tc.extraArgs
			}
			parseSpec := func(resume any) HostL3Spec {
				t.Helper()
				m := make(map[string]any, len(rawSpec)+1)
				for k, v := range rawSpec {
					m[k] = v
				}
				if resume != nil {
					m["resume_args"] = resume
				}
				data, err := json.Marshal(map[string]any{"host_l3": m})
				if err != nil {
					t.Fatal(err)
				}
				settings, err := ParseNodeConfig(data)
				if err != nil {
					t.Fatal(err)
				}
				return *settings.HostL3
			}
			launch := func(spec HostL3Spec) string {
				t.Helper()
				var execLine string
				h := newHostL3Supervisor(cfg, spec, &fakeKernelClient{}, &movingClock{at: baseTime}, nil, nil, nil)
				h.launchOverride = func(_ context.Context, cmd string) error {
					_, after, ok := strings.Cut(cmd, "exec ")
					if !ok {
						t.Fatalf("missing exec in %q", cmd)
					}
					execLine = after
					return nil
				}
				if _, _, _, err := h.tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				return execLine
			}
			wantFirst := tc.extraArgs
			wantResume := tc.resume
			if tc.runtime == "agy" {
				wantFirst = []string{"--no-server", "--add-dir", cfg.StateDir, "--prompt-interactive"}
				wantResume = append(append([]string{}, tc.resume...), wantFirst...)
			}
			checkPrefix := func(label, execLine string, want ...string) {
				t.Helper()
				prefix := shellQuoteAll(append([]string{tc.runtime}, want...)) + " "
				if !strings.HasPrefix(execLine, prefix) {
					t.Fatalf("%s: exec %q, want prefix %q", label, execLine, prefix)
				}
				if (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && tc.runtime == "claude" && !strings.Contains(execLine, ClaudeContextArg) {
					t.Fatalf("%s: missing Claude status line in %q", label, execLine)
				}
			}

			// First start.
			first := launch(parseSpec(nil))
			checkPrefix("first start", first, wantFirst...)

			// Restart by default.
			defaultRestart := launch(parseSpec(nil))
			if len(wantResume) > 0 {
				checkPrefix("default restart", defaultRestart, wantResume...)
			} else if defaultRestart != first {
				t.Fatalf("default restart = %q, want %q", defaultRestart, first)
			}

			// Restart with filled resume_args keeps its meaning (replaces default and extra_args).
			customRestart := launch(parseSpec([]string{"--custom"}))
			checkPrefix("custom restart", customRestart, "--custom")
			for _, arg := range wantFirst {
				if strings.Contains(customRestart, domain.ShellQuote(arg)) {
					t.Fatalf("custom restart unexpectedly kept first-start arg %q: %q", arg, customRestart)
				}
			}

			// Restart with an empty resume_args uses exactly the command line of a first start.
			emptyRestart := launch(parseSpec([]string{}))
			if emptyRestart != first {
				t.Fatalf("empty resume_args restart = %q, want first start %q", emptyRestart, first)
			}
		})
	}
}

func TestHostedDefaultResumeWithoutHistory(t *testing.T) {
	h := newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime}, nil, nil, "")
	h.startedAt = time.Time{} // The previous host launched Claude but left no conversation.
	var launches []bool
	live := false
	h.launchOverride = func(_ context.Context, cmd string) error {
		launches = append(launches, strings.Contains(cmd, "--continue"))
		live = len(launches) > 1
		return nil
	}
	h.aliveOverride = func() bool { return live }
	for range 2 {
		attempted, ok, rotated, err := h.tick(t.Context())
		if err != nil || rotated || attempted && !ok || h.report(attempted, ok, rotated).Exited {
			t.Fatalf("resume without history: attempted=%t ok=%t rotated=%t err=%v", attempted, ok, rotated, err)
		}
	}
	if !slices.Equal(launches, []bool{true, false}) {
		t.Fatalf("resume flags = %v, want a single fresh retry", launches)
	}
}

func TestHostRestartResumesSession(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	clock := &movingClock{at: baseTime}
	spec := HostL3Spec{Member: "alice", Runtime: "alpha", ExtraArgs: []string{"--fresh"}, ResumeArgs: []string{"--continue"}, ContextPolicy: HostL3ContextRotate}
	dir := t.TempDir()
	var h *hostL3Supervisor
	var live bool
	var line string
	host := func() {
		h = newHostL3Supervisor(Config{StateDir: dir}, spec, &fakeKernelClient{}, clock, nil, nil, nil)
		live = false
		h.aliveOverride = func() bool { return live }
		h.launchOverride = func(_ context.Context, cmd string) error { live, line = true, cmd; return nil }
	}
	launch := func(after time.Duration, resume bool) {
		t.Helper()
		clock.at = clock.at.Add(after)
		line = ""
		if _, _, _, err := h.tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, "--continue") != resume || strings.Contains(line, "--fresh") == resume {
			t.Fatalf("wrong launch arguments for resume=%t: %q", resume, line)
		}
	}
	exitEarly := func() {
		t.Helper()
		live = false
		if r, _, _, err := h.tick(t.Context()); err != nil || !r {
			t.Fatalf("early exit not counted: %t, %v", r, err)
		}
	}

	host()
	launch(0, false)
	info, err := os.Stat(h.launchRecord())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("launch record: %v, %v", info, err)
	}
	host()
	launch(0, true)
	pct := 60.0
	h.probe = func(context.Context) (*float64, bool, string) { return &pct, true, "" }
	h.journal = func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{Version: 1, Ready: true}, nil }
	h.cacheRatio = new(12.5)
	h.payback = sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 3}
	launch(0, false)

	host()
	launch(0, true)
	exitEarly()
	launch(kernel.HostL3Backoff(1), false)
	exitEarly()
	launch(kernel.HostL3Backoff(2), true)

	spec.ResumeArgs = nil
	host()
	launch(0, false)
}

type hostedRunClient struct {
	fakeKernelClient
	service   kernel.Service
	node      domain.Principal
	onRelease func(context.Context) error
}

func (c *hostedRunClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	if c.service == nil {
		return c.fakeKernelClient.Heartbeat(ctx, req)
	}
	return c.service.Heartbeat(ctx, c.node, req)
}

func (c *hostedRunClient) RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error) {
	if req.Release && c.onRelease != nil {
		if err := c.onRelease(ctx); err != nil {
			return domain.HostedL3Lease{}, err
		}
	}
	if c.service == nil {
		return c.fakeKernelClient.RequestHostL3(ctx, req)
	}
	return c.service.RequestHostL3(ctx, c.node, req)
}

func TestHostedRunStopAndResume(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	for _, transport := range []string{"tmux", "child"} {
		t.Run(transport, func(t *testing.T) {
			if transport == "tmux" {
				if !hasTmux() {
					t.Skip("tmux not on PATH")
				}
				dir := testutil.SocketDir(t)
				t.Setenv("TMUX_TMPDIR", dir)
				// A service has neither TMUX nor necessarily a UTF-8 locale.
				t.Setenv("TMUX", "")
				os.Unsetenv("TMUX")
				t.Setenv("LC_ALL", "C")
				t.Cleanup(func() { _ = tmuxCommand(context.Background(), "kill-server").Run() })
			} else {
				bin := t.TempDir()
				for _, name := range []string{"bash", "ps"} {
					program, err := exec.LookPath(name)
					if err != nil {
						t.Skip(err)
					}
					if err := os.Symlink(program, filepath.Join(bin, name)); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", bin)
			}
			state := filepath.Join(t.TempDir(), "zoë")
			if err := os.Mkdir(state, 0o700); err != nil {
				t.Fatal(err)
			}
			clock := fixedClock{at: baseTime}
			db := openTestLedger(t)
			svc := kernel.New(db, clock, &atomicIDs{}, kernel.Config{}, nil, nil)
			owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
			node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
			if _, err := svc.RegisterNode(t.Context(), owner, kernel.RegisterNodeRequest{ID: node.ID, TokenHash: domain.SHA256Hex([]byte("node"))}); err != nil {
				t.Fatal(err)
			}
			client := &hostedRunClient{service: svc, node: node}
			started := filepath.Join(state, "started")
			spec := HostL3Spec{Member: owner.ID, Runtime: hostedRuntimeForTest(t),
				ExtraArgs: hostedRuntimeArgs(started, "fresh"), ResumeArgs: hostedRuntimeArgs(started, "resume")}
			spec.ExtraArgs = append(spec.ExtraArgs, "with-child")
			spec.ResumeArgs = append(spec.ResumeArgs, "with-child")
			cfg := Config{NodeID: node.ID, StateDir: state, HostL3: &spec}
			newHost := func() *agent {
				a := New(cfg, client, nil, nil, nil, nil, clock).(*agent)
				a.hostL3.brief, a.hostL3.journal, a.hostL3.probe = nil, nil, nil
				return a
			}
			var pid int
			client.onRelease = func(ctx context.Context) error {
				if live, err := hostedGroupRunning(ctx, pid); live || err != nil {
					return fmt.Errorf("runtime group still up at release: live=%t, %w", live, err)
				}
				return nil
			}
			first := newHost()
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			done := make(chan error, 1)
			go func() { done <- first.Run(ctx, t.Context()) }()
			var path string
			waitUntil(t, "runtime launch", func() bool {
				data, _ := os.ReadFile(started)
				fields := strings.Split(string(data), "\n")
				if len(fields) != 4 || fields[2] != "fresh" {
					return false
				}
				pid, _ = strconv.Atoi(fields[0])
				path = fields[1]
				_, err := os.Stat(first.hostL3.launchRecord())
				return pid > 0 && err == nil
			})
			process, err := os.FindProcess(pid)
			if err != nil {
				t.Fatal(err)
			}
			defer process.Release()
			defer process.Kill()
			stop()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			live, inspectErr := first.hostL3.alive(t.Context())
			if _, err := os.Stat(path); !os.IsNotExist(err) || inspectErr != nil || live {
				t.Fatalf("orderly stop left the runtime or its authority in place: %v", err)
			}
			second := newHost()
			if err := second.sendHeartbeat(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer second.hostL3.stopSession()
			if lease, err := svc.L3Status(t.Context(), owner); err != nil || lease.NodeID != node.ID || lease.Epoch != 3 || !lease.ExpiresAt.After(clock.Now()) {
				t.Fatalf("replacement grant at fixed clock: %+v, %v", lease, err)
			}
			waitUntil(t, "runtime resume", func() bool {
				data, _ := os.ReadFile(started)
				return strings.HasSuffix(string(data), "\nresume\n")
			})
		})
	}
}

func TestHostedShutdownKeepsLeaseOnFailure(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	for _, failedStop := range []bool{true, false} {
		name := "l0_unavailable"
		if failedStop {
			name = "cleanup_failed"
		}
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				client := &hostedRunClient{}
				released := false
				client.onRelease = func(ctx context.Context) error {
					released = true
					<-ctx.Done()
					return ctx.Err()
				}
				var log bytes.Buffer
				cfg := Config{NodeID: "node", StateDir: state, Stderr: &log, HostL3: &HostL3Spec{Member: "alice", Runtime: "alpha"}}
				a := New(cfg, client, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)
				h := a.hostL3
				h.brief, h.journal, h.probe = nil, nil, nil
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				h.launchOverride = func(context.Context, string) error {
					if failedStop {
						if err := os.Remove(h.sessionPath); err != nil {
							return err
						}
						if err := os.Mkdir(h.sessionPath, 0o700); err != nil {
							return err
						}
					}
					stop()
					return nil
				}
				start := time.Now()
				if err := a.Run(ctx, t.Context()); err != nil {
					t.Fatal(err)
				}
				if failedStop {
					if released || !strings.Contains(log.String(), "stop hosted session") {
						t.Fatalf("cleanup failure attempted release or went unreported: %s", &log)
					}
				} else if !released || time.Since(start) != 5*time.Second || !strings.Contains(log.String(), context.DeadlineExceeded.Error()) {
					t.Fatalf("release request did not time out after five seconds of simulated time: %s", &log)
				}
			})
		})
	}
}

func TestHostedRejectsAmbiguousMemberName(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("TMUX_TEST_LOG", filepath.Join(dir, "tmux.log"))
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte("#!/bin/sh\necho called >> \"$TMUX_TEST_LOG\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, member := range []domain.ID{"alice.0", "bob:0"} {
		spec := HostL3Spec{Member: member, Runtime: "alpha"}
		h := newHostL3Supervisor(Config{StateDir: dir}, spec, &fakeKernelClient{}, fixedClock{at: baseTime}, nil, nil, nil)
		if _, _, _, err := h.tick(t.Context()); err == nil || !strings.Contains(err.Error(), "member") || !strings.Contains(err.Error(), "tmux") {
			t.Errorf("expected a tmux member name error for %q, got %v", member, err)
		}
	}
	if _, err := os.Stat(os.Getenv("TMUX_TEST_LOG")); !os.IsNotExist(err) {
		t.Fatal("tmux ran for an ambiguous member name")
	}
}

func hostedRuntimeForTest(t *testing.T) string {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func hostedRuntimeArgs(started, mode string) []string {
	return []string{"-test.run=^TestHostedRuntimeProcess$", "--", started, mode}
}

// The test binary exposes its environment to ps on macOS.
func TestHostedRuntimeProcess(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || len(os.Args[i+1:]) < 2 {
		return
	}
	args := os.Args[i+1:]
	if len(args) == 3 && args[2] == "with-child" {
		cmd := exec.Command("/bin/sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
	}
	file, err := os.OpenFile(args[0], os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(file, "%d\n%s\n%s\n", os.Getpid(), os.Getenv("TEUET_L3_SESSION"), args[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Hour)
}

func TestHostedTmuxProcessOwnership(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	if !hasTmux() {
		t.Skip("tmux not on PATH")
	}
	t.Setenv("TMUX_TMPDIR", testutil.SocketDir(t))
	t.Setenv("TMUX", "")
	t.Setenv("LC_ALL", "C")
	t.Cleanup(func() { _ = tmuxCommand(context.Background(), "kill-server").Run() })
	state := filepath.Join(t.TempDir(), "state with é and '")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{StateDir: state}
	spec := HostL3Spec{Member: "alice"}
	name := tmuxWindowName(spec.Member)
	ctx := t.Context()
	tmux := func(args ...string) string {
		t.Helper()
		out, err := tmuxCommand(ctx, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	start := func(args ...string) string {
		return tmux(append([]string{"-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_pid}", "-s", name}, args...)...)
	}
	started, ready, profile := filepath.Join(state, "started"), filepath.Join(state, "ready"), filepath.Join(state, "profile")
	if err := os.WriteFile(profile, []byte(": > "+domain.ShellQuote(ready)+"\nread -r unused\n"), 0600); err != nil {
		t.Fatal(err)
	}
	await := func(path string) {
		t.Helper()
		waitUntil(t, filepath.Base(path), func() bool {
			_, err := os.Stat(path)
			return err == nil
		})
	}
	runtimeArgs := append([]string{hostedRuntimeForTest(t)}, hostedRuntimeArgs(started, "fresh")...)
	path := filepath.Join(state, "l3-session-123")
	t.Setenv("BASH_ENV", profile)
	pid := start("bash", "-lc", hostedEnvironment(spec.Member, path)+"exec "+shellQuoteAll(runtimeArgs))
	await(ready)
	t.Setenv("BASH_ENV", "")
	tmux("set-environment", "-gu", "BASH_ENV")
	tmux("new-session", "-d", "-s", "unrelated", "sh", "-c", "read -r unused")
	newHost := func() *hostL3Supervisor {
		return newHostL3Supervisor(cfg, spec, &fakeKernelClient{}, fixedClock{at: baseTime}, nil, nil, nil)
	}
	h := newHost()
	if _, _, _, err := h.tick(ctx); err != nil || h.sessionPath != path || strconv.Itoa(h.child.pid) != pid {
		t.Fatalf("adopt pane while its profile is running: path=%q pid=%d err=%v", h.sessionPath, h.child.pid, err)
	}
	tmux("send-keys", "-t", "="+name+":", "Enter")
	await(started)

	h = newHost()
	if _, _, _, err := h.tick(ctx); err != nil || h.sessionPath != path || strconv.Itoa(h.child.pid) != pid {
		t.Fatalf("adopt running pane after restart: path=%q pid=%d err=%v", h.sessionPath, h.child.pid, err)
	}
	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	checkFailure := func(t *testing.T) {
		t.Helper()
		if attempted, _, _, err := h.tick(t.Context()); err == nil || attempted || h.sessionPath != path {
			t.Fatalf("inspection failure changed the session: attempted=%t path=%q err=%v", attempted, h.sessionPath, err)
		}
		if h.report(false, false, false).Exited {
			t.Fatal("inspection failure reported the session as exited")
		}
		if ended, err := EndHostedL3(ctx, state); err == nil || ended {
			t.Fatalf("inspection failure during shutdown: ended=%t err=%v", ended, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("inspection failure removed the authority: %v", err)
		}
	}
	t.Run("ps failure", func(t *testing.T) {
		t.Setenv("PATH", broken+string(os.PathListSeparator)+os.Getenv("PATH"))
		checkFailure(t)
	})
	t.Run("tmux failure", func(t *testing.T) {
		prior := tmuxSocketArgs
		t.Cleanup(func() { tmuxSocketArgs = prior })
		tmuxSocketArgs = func() []string { return []string{"-X-invalid"} }
		checkFailure(t)
	})
	tmux("has-session", "-t", "="+name)
	t.Run("foreign mark wins over legacy environment", func(t *testing.T) {
		target := "=" + name + ":"
		tmux("set-option", "-t", target, hostedTmuxOption, filepath.Join(state+"-other", "l3-session-123"))
		t.Cleanup(func() { tmux("set-option", "-u", "-t", target, hostedTmuxOption) })
		if found, err := newHost().findSession(ctx); found.path != "" || err != nil {
			t.Fatalf("found pane with a foreign mark: %+v, %v", found, err)
		}
		if ended, err := EndHostedL3(ctx, state); ended || err != nil {
			t.Fatalf("ended pane with a foreign mark: ended=%t err=%v", ended, err)
		}
	})
	t.Run("legacy process during exec", func(t *testing.T) {
		ps, err := exec.LookPath("ps")
		if err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		seen := domain.ShellQuote(filepath.Join(bin, "first-inspection"))
		script := "#!/bin/sh\nif [ ! -e " + seen + " ]; then\n" +
			"  touch " + seen + "\n  echo 'runtime without environment'\n  exit 0\nfi\n" +
			"exec " + domain.ShellQuote(ps) + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		if ended, err := EndHostedL3(ctx, state); err != nil || !ended {
			t.Fatalf("end pane after startup: ended=%t err=%v", ended, err)
		}
	})

	for _, foreignPath := range []string{"", filepath.Join(t.TempDir(), "l3-session-123"), filepath.Join(state, "nested", "l3-session-123"), path + "extra", path + " extra"} {
		if err := os.Remove(started); err != nil {
			t.Fatal(err)
		}
		if foreignPath == "" {
			start("bash", "-lc", hostedEnvironment(spec.Member, path)+"exec env -u TEUET_L3_SESSION "+shellQuoteAll(runtimeArgs))
		} else {
			start(append([]string{"env", "TEUET_HOST_L3_MEMBER=" + string(spec.Member), "TEUET_L3_SESSION=" + foreignPath}, runtimeArgs...)...)
		}
		await(started)
		if found, err := newHost().findSession(ctx); err != nil || found.path != "" {
			t.Fatalf("found foreign pane with authority %q: %+v, %v", foreignPath, found, err)
		}
		if ended, err := EndHostedL3(ctx, state); err != nil || ended {
			t.Fatalf("end foreign pane with authority %q: ended=%t err=%v", foreignPath, ended, err)
		}
		tmux("kill-session", "-t", "="+name)
	}
	tmux("has-session", "-t", "=unrelated")
}

func TestHostedTmuxTargetIsExact(t *testing.T) {
	if !hasTmux() {
		t.Skip("tmux not on PATH")
	}
	dir := testutil.SocketDir(t)
	t.Setenv("TMUX_TMPDIR", dir)
	t.Setenv("TMUX", "")
	defer tmuxCommand(context.Background(), "kill-server").Run()
	h := newTestHostL3Supervisor(t, nil)
	h.useTmux, h.aliveOverride = true, nil
	name := tmuxWindowName(h.spec.Member)
	if err := tmuxCommand(t.Context(), "-f", "/dev/null", "new-session", "-d", "-s", name+"2", "sleep", "60").Run(); err != nil {
		t.Fatal(err)
	}
	if live, err := h.alive(t.Context()); err != nil || live || h.sendWake(t.Context(), "/compact") == nil {
		t.Fatal("matched a longer session name")
	}
	has := func(s string) bool { return tmuxCommand(t.Context(), "has-session", "-t", "="+s).Run() == nil }
	started := filepath.Join(h.cfg.StateDir, "started")
	h.spec.Runtime = hostedRuntimeForTest(t)
	h.spec.ExtraArgs = hostedRuntimeArgs(started, "fresh")
	await := func() {
		waitUntil(t, "runtime launch", func() bool {
			_, err := os.Stat(started)
			return err == nil
		})
	}
	// The server created the session but the launch reply was lost.
	h.launchOverride = func(ctx context.Context, line string) error {
		if err := tmuxCommand(ctx, "new-session", "-d", "-s", name, "bash", "-lc", line).Run(); err != nil {
			t.Fatal(err)
		}
		await()
		return context.DeadlineExceeded
	}
	if err := h.start(t.Context(), false); !errors.Is(err, context.DeadlineExceeded) || has(name) {
		t.Fatal("ambiguous launch left a live session")
	}
	h.launchOverride = nil
	if err := os.Remove(started); err != nil {
		t.Fatal(err)
	}
	if err := h.start(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	mark := func(session string) string {
		t.Helper()
		out, err := tmuxCommand(t.Context(), "-u", "list-panes", "-t", "="+session+":", "-F", "#{"+hostedTmuxOption+"}").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(string(out), "\n")
	}
	if own, other := mark(name), mark(name+"2"); own != h.sessionPath || other != "" {
		t.Fatalf("launch marked the wrong sessions: own=%q longer=%q", own, other)
	}
	await()
	if live, err := h.alive(t.Context()); err != nil || !live {
		t.Fatalf("inspect started pane: live=%t err=%v", live, err)
	}
	h.client = &hostL3TestClient{hostL3Err: kernel.ErrStaleEpoch}
	h.tick(t.Context())
	if has(name) || !has(name+"2") {
		t.Fatal("expected only the longer session to survive")
	}
}

func TestHostedSessionReceivesAuthorityFile(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	client := &hostL3TestClient{fakeKernelClient: &fakeKernelClient{}}
	spec := HostL3Spec{Member: "alice", Runtime: "/bin/sh", ExtraArgs: []string{"-c", `printf '%s' "$TEUET_HOST_L3_MEMBER:$TEUET_L3_SESSION"`}}
	cfg := Config{NodeID: "node", StateDir: filepath.Join(t.TempDir(), "alice's state"), HostL3: &spec}
	h := New(cfg, client, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent).hostL3
	h.brief = nil
	var path string
	ambiguous := errors.New("launch interrupted")
	h.launchOverride = func(ctx context.Context, cmd string) error {
		if strings.Contains(cmd, h.proof) {
			t.Fatal("proof in command")
		}
		out, err := exec.CommandContext(ctx, "sh", "-c", cmd).Output()
		if err != nil {
			t.Fatal(err)
		}
		name, file, ok := strings.Cut(string(out), ":")
		if !ok || name != "alice" || filepath.Dir(file) != cfg.StateDir {
			t.Fatal("missing member or session path")
		}
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("missing private file")
		}
		data, err := os.ReadFile(file)
		if err != nil || string(data) != "1."+h.proof {
			t.Fatal("wrong epoch or proof")
		}
		if path == "" {
			path = file
			return ambiguous
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("prior launch still has authority")
		}
		path = file
		return nil
	}
	for _, want := range []error{ambiguous, nil, kernel.ErrForbidden} {
		if want == kernel.ErrForbidden {
			client.hostL3Err = want
		}
		if _, _, _, err := h.tick(t.Context()); !errors.Is(err, want) {
			t.Fatal("unexpected launch or renewal result")
		}
		if want != nil {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("authority file survived stop")
			}
		}
	}
}

func TestHostedWakeCommandReceivesMessage(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	sup := newTestHostL3Supervisor(t, nil)
	sup.spec.Dir = t.TempDir()
	sup.spec.WakeCommand = []string{"/bin/sh", "-c", `printf '%s\n' "$TEUET_HOST_L3_MEMBER" "$TEUET_L3_SESSION" "$#" "$@" > received`, "bob", "fixed"}
	if err := sup.sendWake(t.Context(), contextNearlyFullMessage); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(sup.spec.Dir, "received"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{"alice", sup.sessionPath, "2", "fixed", contextNearlyFullMessage, ""}, "\n")
	if string(got) != want {
		t.Fatalf("wake command received unexpected environment or arguments: %q", got)
	}
}

func TestHostedFailedWakeIsRetried(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	clock := &movingClock{at: baseTime}
	pct := 12.0
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{}, nil }, "")
	sup.spec.WakeCommand = []string{"/bin/sh", "-c", `test -f ready`}
	sup.spec.Dir = t.TempDir()
	if _, _, rotated, err := sup.tick(t.Context()); err == nil || rotated || sup.hardAsked {
		t.Fatalf("failed wake: rotated=%t, hardAsked=%t, err=%v", rotated, sup.hardAsked, err)
	}
	if err := os.WriteFile(filepath.Join(sup.spec.Dir, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated || !sup.hardAsked {
		t.Fatalf("retried wake: rotated=%t, hardAsked=%t, err=%v", rotated, sup.hardAsked, err)
	}
}

func TestHostedFailedHardCompactDoesNotRotate(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct := 12.0
	journal := domain.L3Journal{Version: 2, Ready: true}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (domain.L3Journal, error) { return journal, nil }, "")
	sup.hardAsked = true
	sup.spec.WakeCommand = []string{"/bin/sh", "-c", "exit 1"}
	for range 2 {
		if _, _, rotated, err := sup.tick(t.Context()); err == nil || rotated || !sup.hardWokenAt.IsZero() {
			t.Fatalf("failed hard compact: rotated=%t, wake recorded=%t, err=%v", rotated, !sup.hardWokenAt.IsZero(), err)
		}
		clock.at = clock.at.Add(kernel.HostL3CompactFallbackDelay)
	}
}

func TestCompactWithoutNewTurnRemindsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alice.jsonl")
	writeContextFixture(t, path, []byte(`{"message":{"usage":{"input_tokens":840687}}}`+"\n"), 0o600)
	clock := &movingClock{at: baseTime}
	idle := true
	journal := domain.L3Journal{Version: 2, Ready: true}
	var sup *hostL3Supervisor
	sup = newTestHostL3SupervisorWithClock(t, clock, func(context.Context) (*float64, bool, string) {
		r := readClaudeTranscript(path)
		sup.boundary = r.boundary
		pct, reason := r.contextLeft(900_000)
		return pct, idle, reason
	}, func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
	sup.hardAsked = true
	var messages []string
	sup.wakeOverride = func(_ context.Context, message string) error {
		messages = append(messages, message)
		return nil
	}
	tick := func(want ...string) {
		t.Helper()
		if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated {
			t.Fatalf("tick: rotated=%t, err=%v", rotated, err)
		}
		if !slices.Equal(messages, want) {
			t.Fatalf("messages = %q, want %q", messages, want)
		}
		messages = nil
	}
	tick("/compact")
	idle = false
	transcript, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := transcript.WriteString(compactBoundaryFixture)
	if err := transcript.Close(); err != nil {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	tick(fmt.Sprintf(compactRecoveryMessage, sup.briefPath()))
	clock.at = clock.at.Add(kernel.HostL3CompactFallbackDelay)
	tick()
	idle = true
	tick()
}

// TestEveryCompactionIsFollowedByTheWakeOnce covers SPEC §7.8 with a transcript in which the session
// compacts by itself, far from any threshold and also without a declared window.
func TestEveryCompactionIsFollowedByTheWakeOnce(t *testing.T) {
	for _, window := range []int{0, 1_000_000} {
		t.Run(fmt.Sprint(window), func(t *testing.T) {
			pid := os.Getpid()
			root := hostedContextFixture(t, pid)
			registerClaudeSession(t, root, "/srv/alice", "alice", pid)
			path := filepath.Join(root, "projects", "-srv-alice", "alice.jsonl")
			transcript := `{"message":{"usage":{"input_tokens":100000}}}` + "\n"
			writeContextFixture(t, path, []byte(transcript), 0o600)

			var messages []string
			host := func(stateDir string) *hostL3Supervisor {
				sup := newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime}, nil, nil, HostL3ContextCompact)
				if stateDir != "" {
					sup.cfg.StateDir = stateDir
				}
				sup.spec.ContextWindow = window
				sup.probe = sup.contextProbe()
				sup.brief = func(context.Context) (string, error) { return `{"words":["unread at the compaction"]}`, nil }
				sup.wakeOverride = func(_ context.Context, message string) error {
					messages = append(messages, message)
					return nil
				}
				return sup
			}
			sup := host("")
			tick := func(want ...string) {
				t.Helper()
				if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated {
					t.Fatalf("tick: rotated=%t, err=%v", rotated, err)
				}
				if !slices.Equal(messages, want) {
					t.Fatalf("messages = %q, want %q", messages, want)
				}
				messages = nil
			}
			wake := fmt.Sprintf(compactRecoveryMessage, sup.briefPath())
			compact := func(boundary string) {
				transcript += strings.Replace(compactBoundaryFixture, `"first"`, `"`+boundary+`"`, 1)
				writeContextFixture(t, path, []byte(transcript), 0o600)
			}

			tick()
			compact("first")
			tick(wake)
			tick()
			if brief, err := os.ReadFile(sup.briefPath()); err != nil || !strings.Contains(string(brief), "unread at the compaction") {
				t.Fatalf("brief after the compaction = %q, %v", brief, err)
			}
			sup = host(sup.cfg.StateDir)
			tick() // A restarted host does not repeat it.
			compact("second")
			sup = host(sup.cfg.StateDir)
			tick(wake) // A compaction the last host did not see.
			tick()
			compact("third")
			sup.spec.ContextPolicy = HostL3ContextOff
			tick()
		})
	}
}

func TestHostedSessionWithoutTranscriptNeedsInput(t *testing.T) {
	clock := &movingClock{at: baseTime}
	var pct *float64
	var reason string
	sup := newTestHostL3SupervisorWithClock(t, clock, func(context.Context) (*float64, bool, string) {
		return pct, false, reason
	}, nil, "rotate")
	tick := hostedRestartTicker(t, sup, clock)
	left := 80.0
	for _, step := range []struct {
		after  time.Duration
		pct    *float64
		reason string
		want   domain.L3AttentionKind
	}{
		{time.Minute, nil, "session_registration_unavailable", ""},
		{time.Minute, nil, "session_registration_unavailable", domain.L3AttentionAwaitingInput},
		{time.Second, nil, "transcript_unavailable", domain.L3AttentionAwaitingInput},
		{time.Second, &left, "", ""},
		{time.Second, nil, "transcript_unavailable", domain.L3AttentionAwaitingInput},
		{time.Second, nil, "context_window_undeclared", ""},
	} {
		pct, reason = step.pct, step.reason
		if got := tick(step.after).AttentionKind; got != step.want {
			t.Fatalf("after %v with reason %q: attention = %q, want %q", clock.at.Sub(baseTime), reason, got, step.want)
		}
	}
}

func TestHostedCompactRecoveryRefreshesBriefFileAndRetriesOnError(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct, idle := 60.0, true
	journal := domain.L3Journal{Version: 1, Ready: true}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
		func(context.Context) (domain.L3Journal, error) { return journal, nil },
		HostL3ContextCompact)
	sup.cacheRatio = new(12.5)
	sup.payback = sessionPayback{known: true, base: 20_000, rewritten: 20_000, excessRead: 250_000, calls: 3}
	briefText := `{"known":{"version":1,"entries":[{"id":"k1","text":"Old freeze rule"}]}}`
	var briefErr error
	sup.brief = func(context.Context) (string, error) {
		if briefErr != nil {
			return "", briefErr
		}
		return briefText, nil
	}
	var messages []string
	sup.wakeOverride = func(_ context.Context, message string) error {
		messages = append(messages, message)
		return nil
	}
	// Ready journal + payback sends /compact.
	if _, _, _, err := sup.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	messages = nil

	// Page changes between /compact and recovery. First recovery tick fails to render the brief:
	// must return an error, send no wake, and leave the compaction untold for the retry.
	briefText = `{"known":{"version":2,"entries":[{"id":"k2","text":"New rollout rule"}]}}`
	briefErr = errors.New("l0 temporarily unreachable")
	pct, idle, sup.boundary = 60.0, false, "first"
	if _, _, rotated, err := sup.tick(t.Context()); err == nil || rotated {
		t.Fatalf("failed brief render tick: rotated=%t err=%v, want error", rotated, err)
	}
	if len(messages) != 0 {
		t.Fatalf("unexpected wake on failed brief render: %q", messages)
	}

	// Next tick succeeds: writes refreshed brief file and names it in a single-line recovery wake.
	briefErr = nil
	if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated {
		t.Fatalf("retry recovery tick: rotated=%t err=%v", rotated, err)
	}
	wantPath := sup.briefPath()
	if len(messages) != 1 || !strings.Contains(messages[0], wantPath) || strings.ContainsAny(messages[0], "\r\n") {
		t.Fatalf("compact recovery wake = %q, want single-line message naming %q", messages, wantPath)
	}
	gotBrief, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read refreshed brief %s: %v", wantPath, err)
	}
	if !strings.Contains(string(gotBrief), "New rollout rule") || strings.Contains(string(gotBrief), "Old freeze rule") {
		t.Fatalf("refreshed brief = %q, want New rollout rule and not Old freeze rule", string(gotBrief))
	}

	// Subsequent tick does not resend the recovery reminder.
	messages = nil
	if _, _, _, err := sup.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 0 {
		t.Fatalf("unexpected repeat recovery wake: %q", messages)
	}
}

// waitFor polls cond until it is true or a bounded deadline passes, for a condition driven by
// a real external process's own scheduling rather than a timing budget under test (no
// wall-clock assertion: the deadline only bounds a flaky real-infra wait, it proves nothing by
// itself).
func waitFor(t *testing.T, want string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testcmd.WaitTimeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCombinedNodeKeepsWorkingAfterHostedLeaseLoss(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	client := &hostL3TestClient{fakeKernelClient: &fakeKernelClient{}, hbCh: make(chan struct{}, 1)}
	cfg := Config{NodeID: "node", StateDir: t.TempDir(), Stderr: io.Discard,
		HeartbeatInterval: time.Millisecond, PollInterval: time.Millisecond, NodeConfig: NodeConfig{
			HostL3: &HostL3Spec{Member: "alice", Runtime: "alpha"}, Runtimes: []RuntimeSpec{{Name: "worker"}}, Concurrency: 1,
		}}
	a := New(cfg, client, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)
	a.runtimes["worker"] = &fakeRuntime{}
	a.hostL3.brief, a.hostL3.journal = nil, nil
	a.hostL3.launchOverride = func(context.Context, string) error { return nil }
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(a.sendHostHeartbeat(t.Context()))
	client.hostL3Err = kernel.ErrStaleEpoch

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- a.Run(ctx, ctx)
	}()
	defer func() { stop(); <-done }()
	waitUntil(t, "worker heartbeat and polls after hosting stopped", func() bool {
		beat := client.lastHeartbeat()
		return beat.HostedL3 == nil && strings.Contains(beat.ConfigError, "hosting stopped: stale lease epoch") &&
			slices.Contains(beat.Runtimes, "worker") && client.pullCount.Load() > 0
	})
	stop()
	check(<-done)
}

// The host of a person who planned by hand comes back on its next heartbeat after that session
// ended, with one acquisition and the same conversation.
func TestHostReturnsAfterManualSession(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	t.Run("foreground", func(t *testing.T) { checkHostReturns(t, false) })
	t.Run("service restart", func(t *testing.T) { checkHostReturns(t, true) })
}

func checkHostReturns(t *testing.T, restart bool) {
	ctx := t.Context()
	clock := &movingClock{at: baseTime}
	svc := kernel.New(openTestLedger(t), clock, &atomicIDs{}, kernel.Config{}, nil, nil)
	owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	if _, err := svc.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{ID: node.ID, TokenHash: domain.SHA256Hex([]byte("node"))}); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	var line string
	cfg := Config{NodeID: node.ID, StateDir: t.TempDir(), Stderr: &log,
		HostL3: &HostL3Spec{Member: owner.ID, Runtime: "alpha", ExtraArgs: []string{"--fresh"}, ResumeArgs: []string{"--continue"}}}
	host := func() *agent {
		a := New(cfg, &hostedRunClient{service: svc, node: node}, nil, nil, nil, nil, clock).(*agent)
		a.hostL3.brief, a.hostL3.journal, a.hostL3.probe, a.hostL3.waitNews = nil, nil, nil, nil
		a.hostL3.launchOverride = func(_ context.Context, cmd string) error { line = cmd; return nil }
		a.hostL3.aliveOverride = func() bool { return line != "" }
		return a
	}
	beat := func(a *agent) {
		t.Helper()
		if err := a.sendHeartbeat(ctx); err != nil {
			t.Fatal(err)
		}
	}
	a := host()
	beat(a)
	if !strings.Contains(line, "--fresh") {
		t.Fatalf("first launch: %q, log %s", line, &log)
	}
	manual := func(epoch int64) context.Context {
		t.Helper()
		proof := domain.SHA256Hex([]byte(strconv.FormatInt(epoch, 10)))
		if _, err := svc.SwitchL3(ctx, owner, kernel.L3SwitchRequest{Mode: domain.L3Manual, Runtime: "beta", ExpectedEpoch: &epoch, ProofHash: proof}); err != nil {
			t.Fatal(err)
		}
		return kernel.WithL3Session(ctx, epoch+1, proof)
	}
	for epoch := int64(1); epoch < 73; epoch++ {
		manual(epoch)
	}
	session := manual(73)

	line = ""
	if restart {
		a = host()
	}
	for range 6 {
		beat(a)
		if a.hostL3.stopErr != nil {
			t.Fatalf("foreground host would exit: %v", a.hostL3.stopErr)
		}
		clock.at = clock.at.Add(30 * time.Second)
		if _, err := svc.RenewL3(session, owner); err != nil {
			t.Fatal(err)
		}
	}
	if line != "" {
		t.Fatal("the host started beside a live manual session")
	}
	if lines := nonEmptyLines(log.String()); len(lines) != 1 || strings.Contains(lines[0], kernel.ErrStaleEpoch.Error()) ||
		!strings.Contains(lines[0], "a manual session plans until") || !strings.Contains(lines[0], "--expected-epoch 74") {
		t.Fatalf("log of the waiting host: %q", lines)
	}
	clock.at = clock.at.Add(dispatch.LeaseTTL)
	beat(a)
	if lease, err := svc.L3Status(ctx, owner); err != nil || lease.Epoch != 75 || lease.NodeID != node.ID || lease.Mode != domain.L3Hosted {
		t.Fatalf("lease after the manual session: %+v, %v", lease, err)
	}
	if !strings.Contains(line, "--continue") {
		t.Fatalf("the host did not continue its session: %q", line)
	}
	if _, err := svc.RenewL3(session, owner); !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("the ended manual session: %v", err)
	}
	epoch := int64(75)
	if _, err := svc.SwitchL3(ctx, owner, kernel.L3SwitchRequest{Mode: domain.L3Paused, ExpectedEpoch: &epoch}); err != nil {
		t.Fatal(err)
	}
	line = ""
	beat(a)
	clock.at = clock.at.Add(24 * time.Hour)
	beat(a)
	if a.hostL3.stopErr != nil || line != "" || !strings.Contains(log.String(), "planning is paused since") {
		t.Fatalf("paused host: %q, %v, log %s", line, a.hostL3.stopErr, &log)
	}
	epoch++
	if _, err := svc.SwitchL3(ctx, owner, kernel.L3SwitchRequest{Mode: domain.L3Hosted, ExpectedEpoch: &epoch}); err != nil {
		t.Fatal(err)
	}
	beat(a)
	if !strings.Contains(line, "--continue") {
		t.Fatalf("the host did not resume after pause: %q", line)
	}

	// The host sees none of these selections while they block it, only that its grant is gone.
	returns := func(cause string, want int64) {
		t.Helper()
		line = ""
		for range 2 {
			beat(a)
			if a.hostL3.stopErr != nil {
				t.Fatalf("host would exit after %s: %v", cause, a.hostL3.stopErr)
			}
		}
		if lease, err := svc.L3Status(ctx, owner); err != nil || lease.Epoch != want || !strings.Contains(line, "--continue") {
			t.Fatalf("after %s: %+v, %v, launched %q", cause, lease, err, line)
		}
	}
	session = manual(78)
	clock.at = clock.at.Add(time.Hour)
	returns("a manual session during missed heartbeats", 80)
	if _, err := svc.RenewL3(session, owner); !errors.Is(err, kernel.ErrStaleEpoch) {
		t.Fatalf("the missed manual session: %v", err)
	}
	for i, mode := range []string{domain.L3Paused, domain.L3Hosted} {
		epoch := int64(80 + i)
		if _, err := svc.SwitchL3(ctx, owner, kernel.L3SwitchRequest{Mode: mode, ExpectedEpoch: &epoch}); err != nil {
			t.Fatal(err)
		}
	}
	returns("a pause between two heartbeats", 83)

	// Another host that took over keeps the lease while the first one waits.
	clock.at = clock.at.Add(time.Hour)
	other := host()
	beat(other)
	line = ""
	for range 3 {
		_ = a.sendHeartbeat(ctx)
	}
	if lease, err := svc.L3Status(ctx, owner); err != nil || lease.Epoch != 84 || line != "" || a.hostL3.stopErr != nil || a.hostL3.leaseEpoch != 0 {
		t.Fatalf("second host: %+v, %v, launched %q, stop %v", lease, err, line, a.hostL3.stopErr)
	}
}
