package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil"
)

// newTestHostL3Supervisor builds a supervisor whose process launch/liveness are faked (so a
// test never spawns tmux or a real child process) and that is already in its "first session
// running, alive" state, matching a hosted L3 idling in `teuet l3 wait` mid-run.
func newTestHostL3Supervisor(t *testing.T, probe hostL3ContextProbe) *hostL3Supervisor {
	t.Helper()
	return newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime}, probe, nil, "rotate")
}

// TestHostedL3RotatesFreshAtLowContextWhenIdle covers SPEC §7.8's requirement 3's hard
// threshold: 10% context left while idle in `l3 wait` ends the session and starts a fresh one
// — a Start, not a Resume — whose rendered prompt carries the brief, immediately and
// regardless of journal readiness or rotation interval.
func TestHostedL3RotatesFreshAtLowContextWhenIdle(t *testing.T) {
	pct := 10.0
	sup := newTestHostL3Supervisor(t, func(context.Context) (*float64, bool, string) { return &pct, true, "" })
	resumeBefore := sup.sessionID

	restartAttempted, restartOK, rotated, err := sup.tick(t.Context())
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if restartAttempted {
		t.Fatal("rotation must not report RestartAttempted")
	}
	if !rotated {
		t.Fatal("tick did not rotate at 15% context left while idle")
	}
	briefPath := filepath.Join(sup.cfg.StateDir, "l3-brief-"+string(sup.spec.Member)+".json")
	if b, err := os.ReadFile(briefPath); err != nil || !strings.Contains(string(b), "BRIEF") || !strings.Contains(sup.lastCmdline, briefPath) {
		t.Fatalf("rotated session's prompt = %q, want it to point at %s holding the brief (read err %v)", sup.lastCmdline, briefPath, err)
	}
	// The recorded session id is the hosting tmux session name (`teuet-l3-<member>`).
	if sup.sessionID != resumeBefore {
		t.Fatalf("rotated session id = %q, want %q", sup.sessionID, resumeBefore)
	}

	report := sup.report(restartAttempted, restartOK, rotated)
	if !report.Rotated {
		t.Fatal("report.Rotated = false, want true")
	}
	if report.RestartAttempted {
		t.Fatal("report.RestartAttempted = true, want false for a rotation")
	}
}

// TestHostedL3NoRotationMidTurnOrUnknownWindow covers SPEC §7.8's requirement 3's
// guard rails: 10% context left (below even the hard threshold) never rotates a session that
// is mid-turn (not idle), and an unknown context window never rotates on a guess, however low
// the reported usage looks.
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

// newTestHostL3SupervisorWithClock is newTestHostL3Supervisor's variant for the soft-rotation
// handshake tests, which need to control the clock and the journal-ready probe directly.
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
		clock, func(context.Context) (string, error) { return "BRIEF", nil }, journal, probe)
	sup.launchOverride = func(context.Context, string) error { return nil }
	sup.aliveOverride = func() bool { return true }
	if _, _, _, err := sup.tick(t.Context()); err != nil {
		t.Fatalf("initial tick: %v", err)
	}
	return sup
}

func TestHostedResumedSessionPreparesAtOnce(t *testing.T) {
	pct := 21.0
	var journal domain.L3Journal
	woken := 0
	clock := &movingClock{at: baseTime}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (domain.L3Journal, error) { return journal, nil }, "rotate")
	sup.spec.ResumeArgs = []string{"--continue"}
	sup.launchOverride = func(_ context.Context, command string) error {
		if !strings.Contains(command, "--continue") {
			t.Fatalf("expected resume arguments in %q", command)
		}
		return nil
	}
	if err := sup.start(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	sup.launchOverride = func(context.Context, string) error { return nil }
	sup.wakeOverride = func(_ context.Context, message string) error {
		if message != sup.prepareMessage() {
			t.Fatalf("unexpected wake: %q", message)
		}
		woken++
		return nil
	}

	resumeBefore := sup.sessionID
	_, _, rotated, err := sup.tick(t.Context())
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if rotated {
		t.Fatal("tick rotated before the journal was marked ready")
	}
	if woken != 1 {
		t.Fatalf("woken = %d, want 1 wake sent once the soft threshold was crossed", woken)
	}

	// A second idle tick while still not ready does not send the fixed message again.
	if _, _, _, err := sup.tick(t.Context()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if woken != 1 {
		t.Fatalf("woken = %d after a second tick, want still 1 (sent once per crossing)", woken)
	}

	// The journal is marked ready: the very next tick rotates.
	journal = domain.L3Journal{Version: 1, Ready: true, Content: sup.contextCode}
	_, _, rotated, err = sup.tick(t.Context())
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if !rotated {
		t.Fatal("tick did not rotate once the journal was marked ready")
	}
	if sup.sessionID != resumeBefore {
		t.Fatalf("rotated session id = %q, want %q", sup.sessionID, resumeBefore)
	}
}

func TestHostedCompactIgnoresOlderReadyJournal(t *testing.T) {
	for _, policy := range []string{HostL3ContextCompact, HostL3ContextRotate} {
		t.Run(policy, func(t *testing.T) {
			pct := 30.0
			clock := &movingClock{at: baseTime}
			journal := domain.L3Journal{Version: 2, Ready: true}
			sup := newTestHostL3SupervisorWithClock(t, clock,
				func(context.Context) (*float64, bool, string) { return &pct, true, "" },
				func(context.Context) (domain.L3Journal, error) { return journal, nil }, policy)
			var messages []string
			sup.wakeOverride = func(_ context.Context, message string) error {
				messages = append(messages, message)
				if len(messages) == 1 {
					return context.DeadlineExceeded
				}
				return nil
			}
			if _, _, rotated, err := sup.tick(t.Context()); !errors.Is(err, context.DeadlineExceeded) || rotated {
				t.Fatalf("failed wake: rotated=%t, err=%v", rotated, err)
			}
			tick := func(wantRotate bool) {
				t.Helper()
				if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated != wantRotate {
					t.Fatalf("tick: rotated=%t, want %t, err=%v", rotated, wantRotate, err)
				}
			}
			tick(false) // Retry preparation.
			tick(false) // A ready journal from before preparation cannot complete it.
			want := []string{sup.prepareMessage(), sup.prepareMessage()}
			if !slices.Equal(messages, want) {
				t.Fatalf("messages = %q, want %q", messages, want)
			}

			journal.Version, journal.Content = 3, sup.contextCode
			tick(policy == HostL3ContextRotate)
			if policy == HostL3ContextCompact {
				want = append(want, "/compact")
			}
			if !slices.Equal(messages, want) {
				t.Fatalf("messages = %q, want %q", messages, want)
			}
		})
	}
}

func TestHostedSoftActionRechecksIdleAfterJournalRead(t *testing.T) {
	for _, policy := range []string{HostL3ContextCompact, HostL3ContextRotate} {
		t.Run(policy, func(t *testing.T) {
			clock := &movingClock{at: baseTime}
			pct, idle := 30.0, true
			var journal domain.L3Journal
			sup := newTestHostL3SupervisorWithClock(t, clock,
				func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
				func(context.Context) (domain.L3Journal, error) {
					if journal.Ready {
						idle = false
					}
					return journal, nil
				}, policy)
			var messages []string
			sup.wakeOverride = func(_ context.Context, message string) error {
				messages = append(messages, message)
				return nil
			}
			if _, _, rotated, err := sup.tick(t.Context()); rotated || err != nil {
				t.Fatalf("prepare: rotated=%t, err=%v", rotated, err)
			}
			journal = domain.L3Journal{Version: 1, Ready: true, Content: sup.contextCode}
			if _, _, rotated, err := sup.tick(t.Context()); rotated || err != nil {
				t.Fatalf("session became busy during journal read: rotated=%t, err=%v", rotated, err)
			}
			if !slices.Equal(messages, []string{sup.prepareMessage()}) {
				t.Fatalf("messages = %q, want preparation only", messages)
			}
		})
	}
}

// TestJournalWithoutTheCodeDoesNotAllowCompaction covers SPEC §7.8: a journal stored by chance
// after the reminder says nothing about whether the reminder was read.
func TestJournalWithoutTheCodeDoesNotAllowCompaction(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct := 30.0
	journal := domain.L3Journal{Version: 4, Ready: true}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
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
	code := sup.contextCode
	tick(sup.prepareMessage())
	journal.Version++
	tick()
	journal.Content, journal.Ready = "status, code "+code, false
	tick()
	journal.Ready = true
	tick("/compact")

	pct, sup.boundary = 80, "first"
	tick(fmt.Sprintf(compactRecoveryMessage, sup.briefPath()))
	pct = 30
	if sup.contextCode == code {
		t.Fatal("the next crossing reuses the code of the last one")
	}
	tick(sup.prepareMessage())
	tick() // The journal still holds only the old code.
}

// TestCompactionByTheRuntimeIsFollowedByTheBrief covers SPEC §7.8: a runtime that compacts before
// the reminder was read still gets the brief, which lists what was said to the supervisor.
func TestCompactionByTheRuntimeIsFollowedByTheBrief(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct := 30.0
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
	prepare := sup.prepareMessage()
	if _, _, _, err := sup.tick(t.Context()); err != nil {
		t.Fatal(err)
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
	if want := []string{prepare, recovery, recovery}; !slices.Equal(messages, want) {
		t.Fatalf("messages = %q, want %q", messages, want)
	}
}

func TestBusySessionIsPreparedAtSoftThreshold(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct, idle := 30.0, false
	journal := domain.L3Journal{Version: 1}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
		func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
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

	tick(sup.prepareMessage())
	tick()
	journal = domain.L3Journal{Version: 2, Ready: true, Content: sup.contextCode}
	tick()
	idle = true
	tick("/compact")
	tick()
}

// TestHardRotationUsesLatestJournal covers SPEC §7.8's requirement 3's hard threshold: it
// rotates at the very next idle tick even though the latest journal was never marked ready
// (or none was ever set).
func TestHardRotationUsesLatestJournal(t *testing.T) {
	pct := 8.0 // at or below the hard threshold (12)
	journalCalls := 0
	clock := &movingClock{at: baseTime}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (domain.L3Journal, error) {
			journalCalls++
			return domain.L3Journal{}, nil
		}, "rotate")

	_, _, rotated, err := sup.tick(t.Context())
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if !rotated {
		t.Fatal("hard threshold did not rotate despite an unready (or absent) journal")
	}
	if journalCalls != 0 {
		t.Fatalf("journal readiness was checked %d times; the hard path never needs it", journalCalls)
	}
}

func TestHostedCompactWaitsForFreshJournal(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct, idle := 35.0, true
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
		l3CLI{program: fakeTeuet(t, `[ "$*" = "l3 journal show --json --owner alice" ] && printf '%s' "$TEUET_TEST_JOURNAL"`), member: "alice"}.journal, "")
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
	t.Setenv("TEUET_TEST_JOURNAL", "{}")
	t.Setenv("TMUX_TEST_LOG", log)
	t.Setenv("TMUX_TEST_PANE", pane)
	t.Setenv("TMUX_TEST_BUF", buf)
	t.Setenv("TMUX_TEST_FAIL", "1")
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
	idle = false
	tick(true, "FAIL")
	idle = true
	t.Setenv("TMUX_TEST_FAIL", "0")
	t.Setenv("TEUET_TEST_JOURNAL", "invalid JSON")
	tick(false, sup.prepareMessage())
	tick(true) // The journal cannot be read.
	t.Setenv("TEUET_TEST_JOURNAL", "{}")
	tick(false) // Retry the read.

	journal := domain.L3Journal{Version: 1, Content: sup.contextCode}
	storeJournal := func() {
		t.Helper()
		data, err := json.Marshal(journal)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TEUET_TEST_JOURNAL", string(data))
	}
	storeJournal()
	tick(false) // Fresh draft.
	journal.Version, journal.Ready = 2, true
	storeJournal()
	idle = false
	tick(false)
	idle = true
	tick(false, "/compact")
	tick(false)
}

func TestHostedCompactRemindsOnceAfterRecovery(t *testing.T) {
	for _, tc := range []struct {
		name string
		pct  float64
	}{
		{name: "soft", pct: 35},
		{name: "hard", pct: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &movingClock{at: baseTime}
			pct, idle := tc.pct, true
			var journal domain.L3Journal
			sup := newTestHostL3SupervisorWithClock(t, clock,
				func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
				func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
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
			for _, boundary := range []string{"first", "second"} {
				pct = tc.pct
				tick(sup.prepareMessage())
				journal.Content, journal.Ready = sup.contextCode, true
				tick("/compact")
				pct = 35
				tick()
				pct, idle, sup.boundary = 36, false, boundary
				tick(fmt.Sprintf(compactRecoveryMessage, sup.briefPath()))
				idle = true
				tick()
			}
		})
	}
}

func TestHostedHardCompactNeedsTheCode(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct, idle, known := 12.0, false, true
	journal := domain.L3Journal{Version: 1, Ready: true}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) {
			if !known {
				return nil, idle, "unavailable"
			}
			return &pct, idle, ""
		}, func(context.Context) (domain.L3Journal, error) {
			return journal, nil
		}, "")
	launches, wakes := 0, 0
	sup.launchOverride = func(context.Context, string) error { launches++; return nil }
	var attention domain.L3AttentionKind
	sup.attentionProbe = func(context.Context) domain.L3AttentionKind { return attention }
	var wakeErr error
	tick := func(wantWakes, wantLaunches int, wantErr bool) {
		t.Helper()
		_, _, rotated, err := sup.tick(t.Context())
		if (err != nil) != wantErr || (wakeErr != nil && !errors.Is(err, wakeErr)) ||
			rotated != (wantLaunches > 0) || launches != wantLaunches || wakes != wantWakes {
			t.Fatalf("tick: rotated=%t, launches=%d (want %d), wakes=%d (want %d), err=%v (want error=%t)", rotated, launches, wantLaunches, wakes, wantWakes, err, wantErr)
		}
	}
	idle, known = true, false
	tick(0, 0, false)
	known = true
	tick(0, 0, true) // No tmux session.
	wantMessage := sup.prepareMessage()
	sup.wakeOverride = func(_ context.Context, message string) error {
		wakes++
		if message != wantMessage {
			t.Errorf("message = %q, want %q", message, wantMessage)
		}
		clock.at = clock.at.Add(30 * time.Second)
		return wakeErr
	}
	tick(1, 0, false)
	tick(1, 0, false) // Ready, but without the code.
	clock.at = clock.at.Add(kernel.HostL3CompactFallbackDelay)
	tick(1, 0, false) // An unread reminder does not rotate either.
	journal.Content, journal.Ready = sup.contextCode, false
	tick(1, 0, false)
	journal.Ready = true
	wantMessage, wakes = "/compact", 0
	wakeErr = context.DeadlineExceeded
	attention = domain.L3AttentionAwaitingInput
	tick(1, 0, true)
	if got := sup.report(false, false, false).AttentionKind; got != domain.L3AttentionAwaitingInput {
		t.Fatalf("attention after delivery error = %q", got)
	}
	clock.at = clock.at.Add(3 * time.Minute)
	tick(2, 0, true)
	wakeErr = nil
	tick(3, 0, false)
	clock.at = clock.at.Add(2*time.Minute - time.Second)
	tick(3, 0, false)
	pct, idle = 13, false
	tick(3, 0, false)
	idle = true
	tick(3, 0, false)
	pct = 12
	tick(4, 0, false)
	clock.at = clock.at.Add(2*time.Minute - time.Second)
	tick(4, 0, false)
	clock.at = clock.at.Add(time.Second)
	idle = false
	tick(4, 0, false)
	idle, known = true, false
	tick(4, 0, false)
	known = true
	tick(4, 1, false)

	t.Run("clears partial tmux input", func(t *testing.T) {
		if !hasTmux() {
			t.Skip("tmux not on PATH")
		}
		// Keep the socket under the Unix socket path length limit.
		dir, err := os.MkdirTemp(testutil.ShortTempDir(), "teuet-tmux-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		prior := tmuxSocketArgs
		tmuxSocketArgs = func() []string { return []string{"-S", filepath.Join(dir, "s")} }
		t.Cleanup(func() {
			_ = tmuxCommand(context.Background(), "kill-server").Run()
			tmuxSocketArgs = prior
		})

		sup := newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime},
			func(context.Context) (*float64, bool, string) { return &pct, true, "" },
			func(context.Context) (domain.L3Journal, error) { return journal, nil }, "")
		sup.useTmux, sup.softPrepared = true, true
		journal.Content = sup.contextCode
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
	})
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
			pct := 12.0
			sup := newTestHostL3SupervisorWithClock(t, clock,
				func(context.Context) (*float64, bool, string) { return &pct, true, "" },
				func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{}, nil }, tc.policy)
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

func TestRefusedHostRegistersOnce(t *testing.T) {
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
		if !bytes.Contains(body, []byte(`"HostRuntime":"alpha"`)) || bytes.Contains(body, []byte(`"Hosting":true`)) != (i == 0) {
			t.Fatalf("heartbeat %d must identify the runtime and register only on startup", i)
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
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hosted-L3 heartbeat")
	}
	cancelClaim()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(2 * time.Second):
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
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(bash, filepath.Join(bin, "bash")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for _, loss := range []error{kernel.ErrStaleEpoch, kernel.ErrHostL3LeaseHeld, kernel.ErrForbidden} {
		t.Run(loss.Error(), func(t *testing.T) {
			var log bytes.Buffer
			client := &hostL3TestClient{fakeKernelClient: &fakeKernelClient{}}
			spec := HostL3Spec{Member: "alice", Runtime: "/bin/sh", ExtraArgs: []string{"-c", "exec /bin/sleep 60"}}
			cfg := Config{NodeID: "node", StateDir: t.TempDir(), HostL3: &spec, Stderr: &log}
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
			if beat(context.DeadlineExceeded) == nil || !h.alive() || beat(nil) == nil {
				t.Fatal("transient error interrupted hosting")
			}
			if beat(loss) != nil || beat(loss) != nil || beat(nil) != nil || client.hostRequests != 4 {
				t.Fatal("continued reporting or requesting a lost lease")
			}
			if strings.Count(log.String(), loss.Error()) != 1 {
				t.Fatalf("lease loss log: %s", &log)
			}
			if !errors.Is(child.Signal(syscall.Signal(0)), os.ErrProcessDone) {
				t.Fatal("child still running after lease loss")
			}
		})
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
	h.observeUsage(path, "", domain.HostedTokenUsage{Session: "alice"})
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
	if report := beat(nil); report != nil || client.hostRequests != 2 {
		t.Fatalf("acknowledged report was sent again or lease was retried: %+v", report)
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
	pct := 10.0
	h.probe = func(context.Context) (*float64, bool, string) { return &pct, true, "" }
	check(false)
}

func TestHostRestartResumesSession(t *testing.T) {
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
	pct := 10.0
	h.probe = func(context.Context) (*float64, bool, string) { return &pct, true, "" }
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

func TestHostedTmuxTargetIsExact(t *testing.T) {
	if !hasTmux() {
		t.Skip("tmux not on PATH")
	}
	dir, err := os.MkdirTemp(testutil.ShortTempDir(), "teuet-tmux-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("TMUX_TMPDIR", dir)
	t.Setenv("TMUX", "")
	defer tmuxCommand(context.Background(), "kill-server").Run()
	h := newTestHostL3Supervisor(t, nil)
	h.useTmux, h.aliveOverride = true, nil
	name := tmuxWindowName(h.spec.Member)
	if err := tmuxCommand(t.Context(), "-f", "/dev/null", "new-session", "-d", "-s", name+"2", "sleep", "60").Run(); err != nil {
		t.Fatal(err)
	}
	if h.alive() || h.sendWake(t.Context(), "/compact") == nil {
		t.Fatal("matched a longer session name")
	}
	has := func(s string) bool { return tmuxCommand(t.Context(), "has-session", "-t", "="+s).Run() == nil }
	h.spec.Runtime = "/bin/sh"
	h.spec.ExtraArgs = []string{"-c", "exec /bin/sleep 60"}
	// The server created the session but the launch reply was lost.
	h.launchOverride = func(ctx context.Context, line string) error {
		if err := tmuxCommand(ctx, "new-session", "-d", "-s", name, "sh", "-c", line).Run(); err != nil {
			t.Fatal(err)
		}
		return context.DeadlineExceeded
	}
	if err := h.start(t.Context(), false); !errors.Is(err, context.DeadlineExceeded) || has(name) {
		t.Fatal("ambiguous launch left a live session")
	}
	h.launchOverride = nil
	if err := h.start(t.Context(), false); err != nil || !h.alive() {
		t.Fatalf("start: %v", err)
	}
	h.client = &hostL3TestClient{hostL3Err: kernel.ErrStaleEpoch}
	h.tick(t.Context())
	if has(name) || !has(name+"2") {
		t.Fatal("expected only the longer session to survive")
	}
}

func TestHostedSessionReceivesAuthorityFile(t *testing.T) {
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
	sup := newTestHostL3Supervisor(t, nil)
	sup.spec.Dir = t.TempDir()
	sup.spec.WakeCommand = []string{"/bin/sh", "-c", `printf '%s\n' "$TEUET_HOST_L3_MEMBER" "$TEUET_L3_SESSION" "$#" "$@" > received`, "bob", "fixed"}
	if err := sup.sendWake(t.Context(), sup.prepareMessage()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(sup.spec.Dir, "received"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{"alice", sup.sessionPath, "2", "fixed", sup.prepareMessage(), ""}, "\n")
	if string(got) != want {
		t.Fatalf("wake command received unexpected environment or arguments: %q", got)
	}
}

func TestHostedFailedWakeIsRetried(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct := 30.0
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{}, nil }, "")
	sup.spec.WakeCommand = []string{"/bin/sh", "-c", `test -f ready`}
	sup.spec.Dir = t.TempDir()
	if _, _, rotated, err := sup.tick(t.Context()); err == nil || rotated || sup.softPrepared {
		t.Fatalf("failed wake: rotated=%t, prepared=%t, err=%v", rotated, sup.softPrepared, err)
	}
	if err := os.WriteFile(filepath.Join(sup.spec.Dir, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated || !sup.softPrepared {
		t.Fatalf("retried wake: rotated=%t, prepared=%t, err=%v", rotated, sup.softPrepared, err)
	}
}

func TestHostedFailedHardCompactDoesNotRotate(t *testing.T) {
	clock := &movingClock{at: baseTime}
	pct := 12.0
	journal := domain.L3Journal{Ready: true}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (domain.L3Journal, error) { return journal, nil }, "")
	sup.softPrepared, journal.Content = true, sup.contextCode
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
	journal := domain.L3Journal{Ready: true}
	var sup *hostL3Supervisor
	sup = newTestHostL3SupervisorWithClock(t, clock, func(context.Context) (*float64, bool, string) {
		tokens, reason, boundary, _ := readClaudeTranscript(path)
		sup.boundary = boundary
		pct, reason := contextLeftPct(tokens, reason, 900_000)
		return pct, idle, reason
	}, func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
	sup.softPrepared, journal.Content = true, sup.contextCode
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
				sup.probe = claudeContextProbe(sup.spec, sup.observeUsage)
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

func TestTokenLineRemindsOnce(t *testing.T) {
	const window = 1_000_000
	tokens, idle := 249_999, false
	journal := domain.L3Journal{}
	sup := newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime},
		func(context.Context) (*float64, bool, string) {
			pct, reason := contextLeftPct(tokens, "", window)
			return pct, idle, reason
		}, func(context.Context) (domain.L3Journal, error) { return journal, nil }, HostL3ContextCompact)
	sup.spec.ContextWindow, sup.spec.ContextRemindTokens = window, 250_000
	var messages []string
	sup.wakeOverride = func(_ context.Context, message string) error {
		messages = append(messages, message)
		return nil
	}
	tick := func(at int, want ...string) {
		t.Helper()
		tokens = at
		if _, _, rotated, err := sup.tick(t.Context()); err != nil || rotated {
			t.Fatalf("tick: rotated=%t, err=%v", rotated, err)
		}
		if !slices.Equal(messages, want) {
			t.Fatalf("messages at %d tokens = %q, want %q", at, messages, want)
		}
		messages = nil
	}
	tick(249_999)
	tick(250_000, sup.prepareMessage())
	idle = true
	tick(300_000) // Nothing is done before the supervisor answers.
	tick(650_000) // The later line belongs to the same crossing.
	journal = domain.L3Journal{Version: 1, Ready: true, Content: sup.contextCode}
	tick(650_000, "/compact")
	tick(20_000)
	tick(250_000, sup.prepareMessage())

	tick(20_000)
	sup.spec.ContextRemindTokens = 900_000
	tick(649_999)
	tick(650_000, sup.prepareMessage()) // The soft threshold comes first.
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
	pct, idle := 35.0, true
	journal := domain.L3Journal{Version: 1}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, idle, "" },
		func(context.Context) (domain.L3Journal, error) { return journal, nil },
		HostL3ContextCompact)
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
	// Initial start writes v1 brief, then soft prepare + journal ready + /compact run.
	if _, _, _, err := sup.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	journal.Content, journal.Ready = sup.contextCode, true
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
