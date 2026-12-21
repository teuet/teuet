package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// newTestHostL3Supervisor builds a supervisor whose process launch/liveness are faked (so a
// test never spawns tmux or a real child process) and that is already in its "first session
// running, alive" state, matching a hosted L3 idling in `teuet l3 wait` mid-run.
func newTestHostL3Supervisor(t *testing.T, probe hostL3ContextProbe) *hostL3Supervisor {
	t.Helper()
	spec := HostL3Spec{Member: domain.ID("alice"), Runtime: "claude"}
	sup := newHostL3Supervisor(Config{NodeID: domain.ID("node-a"), StateDir: t.TempDir()}, spec, &fakeKernelClient{},
		fixedClock{at: baseTime}, func(context.Context) (string, error) { return "BRIEF", nil },
		func(context.Context) (bool, error) { return false, nil }, probe)
	launches := 0
	sup.launchOverride = func(context.Context, string) error { launches++; return nil }
	alive := true
	sup.aliveOverride = func() bool { return alive }
	t.Cleanup(func() { _ = launches })
	// Bring the session up once, as the node's very first tick would.
	if _, _, _, err := sup.tick(t.Context()); err != nil {
		t.Fatalf("initial tick: %v", err)
	}
	launches = 0
	return sup
}

// TestHostedL3RotatesFreshAtLowContextWhenIdle covers SPEC §8.3's requirement 3's hard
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

// TestHostedL3NoRotationMidTurnOrUnknownWindow covers SPEC §8.3's requirement 3's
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
func newTestHostL3SupervisorWithClock(t *testing.T, clock *movingClock, probe hostL3ContextProbe, journalReady func(context.Context) (bool, error)) *hostL3Supervisor {
	t.Helper()
	spec := HostL3Spec{Member: domain.ID("alice"), Runtime: "claude"}
	sup := newHostL3Supervisor(Config{NodeID: domain.ID("node-a"), StateDir: t.TempDir()}, spec, &fakeKernelClient{},
		clock, func(context.Context) (string, error) { return "BRIEF", nil }, journalReady, probe)
	sup.launchOverride = func(context.Context, string) error { return nil }
	sup.aliveOverride = func() bool { return true }
	if _, _, _, err := sup.tick(t.Context()); err != nil {
		t.Fatalf("initial tick: %v", err)
	}
	return sup
}

// TestSoftRotationRequiresReadyHandshake covers SPEC §8.3's requirement 3's soft threshold:
// crossing it while idle, past the minimum rotation interval since the session started, only
// wakes the session with the fixed prepare-rotation message and does not rotate until its
// journal is marked ready — at which point the very next tick rotates.
func TestSoftRotationRequiresReadyHandshake(t *testing.T) {
	pct := 30.0 // at or below the soft threshold (35), above the hard one (12)
	ready := false
	woken := 0
	clock := &movingClock{at: baseTime}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (bool, error) { return ready, nil })
	sup.wakeOverride = func(context.Context, string) error { woken++; return nil }

	// Still inside the minimum interval since the session started: neither a wake nor a
	// rotation.
	if _, _, rotated, err := sup.tick(t.Context()); err != nil {
		t.Fatalf("tick: %v", err)
	} else if rotated || woken != 0 {
		t.Fatalf("tick within the minimum interval: rotated=%v woken=%d, want neither", rotated, woken)
	}

	// Past the minimum interval, journal not ready yet: woken, not rotated.
	clock.at = clock.at.Add(kernel.HostL3SoftRotateMinInterval + time.Minute)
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
	ready = true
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

// TestSoftRotationStaleReadyJournalStillWaitsForWake covers the gap the ready-from-the-start
// case in TestSoftRotationRequiresReadyHandshake leaves open: a journal already marked ready
// from a prior session (never cleared) must not let the very first idle tick past the soft
// threshold rotate immediately — the prepare-rotation wake still has to happen at least once
// per crossing before a ready journal completes it.
func TestSoftRotationStaleReadyJournalStillWaitsForWake(t *testing.T) {
	pct := 30.0 // at or below the soft threshold (35), above the hard one (12)
	woken := 0
	clock := &movingClock{at: baseTime}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (bool, error) { return true, nil }) // already ready, stale
	sup.wakeOverride = func(context.Context, string) error { woken++; return nil }
	clock.at = clock.at.Add(kernel.HostL3SoftRotateMinInterval + time.Minute)

	resumeBefore := sup.sessionID
	if _, _, rotated, err := sup.tick(t.Context()); err != nil {
		t.Fatalf("tick: %v", err)
	} else if rotated {
		t.Fatal("tick rotated on a stale ready journal without ever sending the prepare-rotation wake")
	} else if woken != 1 {
		t.Fatalf("woken = %d, want 1: the handshake wake must still happen once per crossing", woken)
	}

	// The next idle tick, now that the wake has happened, rotates on the still-ready journal.
	_, _, rotated, err := sup.tick(t.Context())
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if !rotated {
		t.Fatal("tick did not rotate once the wake had happened and the journal was ready")
	}
	if sup.sessionID != resumeBefore {
		t.Fatalf("rotated session id = %q, want %q", sup.sessionID, resumeBefore)
	}
}

// TestHardRotationUsesLatestJournal covers SPEC §8.3's requirement 3's hard threshold: it
// rotates at the very next idle tick even though the latest journal was never marked ready
// (or none was ever set), and it never consults the journal readiness check or waits for the
// soft threshold's minimum rotation interval to decide.
func TestHardRotationUsesLatestJournal(t *testing.T) {
	pct := 8.0 // at or below the hard threshold (12)
	journalCalls := 0
	clock := &movingClock{at: baseTime}
	sup := newTestHostL3SupervisorWithClock(t, clock,
		func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		func(context.Context) (bool, error) { journalCalls++; return false, nil })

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

type hostL3TestClient struct {
	*fakeKernelClient
	hostL3Err error
	pullCount atomic.Int64
	hbCh      chan struct{}
}

func (c *hostL3TestClient) RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error) {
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
	a := New(cfg, client, nil, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)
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
	}, client, nil, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)

	var briefErr, launchErr error
	ag.hostL3.brief = func(context.Context) (string, error) {
		if briefErr != nil {
			return "", briefErr
		}
		return "BRIEF", nil
	}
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

	// 2. Lease succeeds, brief render fails twice -> logged once more.
	client.hostL3Err = nil
	briefErr = errors.New("brief command failed")
	_ = ag.sendHeartbeat(t.Context())
	_ = ag.sendHeartbeat(t.Context())
	lines = nonEmptyLines(stderr.String())
	if len(lines) != 2 || !strings.Contains(lines[1], "brief command failed") {
		t.Fatalf("stderr after 2 brief failures = %q, want 2 lines with brief error second", stderr.String())
	}

	// 3. Brief succeeds, tmux/launch fails twice -> logged once more.
	briefErr = nil
	launchErr = errors.New("tmux exited 1")
	_ = ag.sendHeartbeat(t.Context())
	_ = ag.sendHeartbeat(t.Context())
	lines = nonEmptyLines(stderr.String())
	if len(lines) != 3 || !strings.Contains(lines[2], "tmux exited 1") {
		t.Fatalf("stderr after 2 launch failures = %q, want 3 lines with launch error third", stderr.String())
	}

	// 4. Launch succeeds (clears remembered error), then lease fails again -> logged again.
	launchErr = nil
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
	}, client, nil, nil, nil, nil, nil, fixedClock{at: baseTime}).(*agent)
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
		t.Fatalf("PullLease calls = %d, want 0 for --concurrency 0 --host-l3", got)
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
