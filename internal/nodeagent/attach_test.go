package nodeagent

import (
	"bytes"
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// syncBuffer is a bytes.Buffer safe for one writer goroutine and one concurrent
// reader goroutine, as a test's FollowRunStream (writer) and polling assertions
// (reader) are here.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestNodeAttachStreamsActiveRunEvents covers requirement 1 (`teuet node attach`,
// SPEC; dossier id-SIDWNWIYLIMY7PIE2QH4MKX4NZ): while a fake runtime emits three
// events, FollowRunStream's output shows them in order, and it exits cleanly once the
// run ends (drops off the node's active-run list).
func TestNodeAttachStreamsActiveRunEvents(t *testing.T) {
	stateDir := t.TempDir()
	run := domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake", QueuedAt: baseTime}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, RepoIDs: []domain.ID{"repo"}, Brief: "work"}}}
	start := make(chan struct{})
	finish := make(chan struct{})
	rt := &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
		select {
		case <-start:
		case <-ctx.Done():
			return ctx.Err()
		}
		for _, line := range []string{"first", "second", "third"} {
			if err := emit(plugin.Event{Output: line}); err != nil {
				return err
			}
		}
		select {
		case <-finish:
		case <-ctx.Done():
			return ctx.Err()
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	ag := &agent{
		cfg:          Config{StateDir: stateDir},
		client:       client,
		runtimes:     map[string]plugin.Runtime{"fake": rt},
		activeLeases: make(map[domain.ID]int64),
		activeRuns:   newActiveRunRegistry(stateDir),
	}

	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		if worked, err := ag.RunOnce(ctx); err != nil || !worked {
			t.Errorf("RunOnce = (%v, %v)", worked, err)
		}
	}()

	t.Cleanup(func() { cancel(); <-runDone })
	deadline := time.Now().Add(testcmd.WaitTimeout)
	for {
		rows, err := ListActiveRuns(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(rows, func(r ActiveRun) bool { return r.RunID == "run-1" }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("run-1 never appeared on the node's active-run list")
		}
		time.Sleep(time.Millisecond)
	}

	var buf syncBuffer
	followDone := make(chan error, 1)
	go func() {
		defer close(followDone)
		followDone <- FollowRunStream(ctx, stateDir, "run-1", &buf, 2*time.Millisecond)
	}()
	t.Cleanup(func() { cancel(); <-followDone })
	close(start) // let the adapter write to the active stream

	for !strings.Contains(buf.String(), "third") {
		if ctx.Err() != nil {
			t.Fatalf("attach output = %q, never saw all three events", buf.String())
		}
		time.Sleep(time.Millisecond)
	}
	close(finish) // let the run end now that attach has seen every event

	select {
	case err := <-followDone:
		if err != nil {
			t.Fatalf("FollowRunStream = %v, want a clean exit once the run ended", err)
		}
	case <-ctx.Done():
		t.Fatal("FollowRunStream never exited after the run ended")
	}
	<-runDone

	text := buf.String()
	first, second, third := strings.Index(text, "first"), strings.Index(text, "second"), strings.Index(text, "third")
	if first < 0 || second < 0 || third < 0 || !(first < second && second < third) {
		t.Fatalf("attach output = %q, want the three events in order", text)
	}
}

// TestNodeAttachRefusesUnknownOrForeignRun covers requirement 2: a run id not active
// on this node (unknown, ended, or leased elsewhere) is refused with ErrRunNotActive
// and FollowRunStream never creates its stream file.
func TestNodeAttachRefusesUnknownOrForeignRun(t *testing.T) {
	stateDir := t.TempDir()
	err := FollowRunStream(t.Context(), stateDir, "unknown-run", io.Discard, time.Millisecond)
	if err != ErrRunNotActive {
		t.Fatalf("FollowRunStream = %v, want ErrRunNotActive", err)
	}
	if _, statErr := os.Stat(runStreamPath(stateDir, "unknown-run")); !os.IsNotExist(statErr) {
		t.Fatalf("FollowRunStream must not create a stream file for an unknown run (stat err = %v)", statErr)
	}
}

// TestProgressCountsAsActivity verifies that Event.Progress updates the active lease's
// last-event timestamp (for silent-run detection) and appears in the live stream, while
// staying out of the final output and parsed answer.
func TestProgressCountsAsActivity(t *testing.T) {
	stateDir := t.TempDir()
	clock := &stepClock{at: baseTime}
	progressAt := baseTime.Add(5 * time.Minute)
	run := domain.Run{ID: "run-progress", LeaseEpoch: 1, Role: domain.RunAuditor, Runtime: "fake", QueuedAt: baseTime}
	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: `{"triggered":[]}`}},
	}

	activeReady := make(chan struct{})
	emitProgress := make(chan struct{})
	progressDone := make(chan struct{})
	finish := make(chan struct{})
	rt := &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
		close(activeReady)
		select {
		case <-emitProgress:
		case <-ctx.Done():
			return ctx.Err()
		}
		clock.at = progressAt
		for _, line := range []string{"init agy-model", "tool read_file", `{"findings":`} {
			if err := emit(plugin.Event{Progress: line}); err != nil {
				return err
			}
		}
		close(progressDone)
		select {
		case <-finish:
		case <-ctx.Done():
			return ctx.Err()
		}
		if err := emit(plugin.Event{Output: `{"findings":[]}`}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	ag := &agent{
		cfg:          Config{StateDir: stateDir},
		client:       client,
		clock:        clock,
		runtimes:     map[string]plugin.Runtime{"fake": rt},
		activeLeases: make(map[domain.ID]int64),
		activeRuns:   newActiveRunRegistry(stateDir),
	}

	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		if worked, err := ag.RunOnce(ctx); err != nil || !worked {
			t.Errorf("RunOnce = (%v, %v)", worked, err)
		}
	}()

	t.Cleanup(func() { cancel(); <-runDone })
	select {
	case <-activeReady:
	case <-ctx.Done():
		t.Fatal("run did not start")
	}
	var buf syncBuffer
	followDone := make(chan error, 1)
	go func() {
		defer close(followDone)
		followDone <- FollowRunStream(ctx, stateDir, run.ID, &buf, time.Millisecond)
	}()
	t.Cleanup(func() { cancel(); <-followDone })

	// Before any event arrives, lastEvent has not been set yet.
	leases := ag.snapshotLeases()
	if len(leases) != 1 || !leases[0].LastEventAt.IsZero() {
		t.Fatalf("initial leases = %+v, want zero LastEventAt", leases)
	}

	close(emitProgress)
	select {
	case <-progressDone:
	case <-ctx.Done():
		t.Fatal("run did not report progress")
	}

	// Progress events advance lastEvent so silent-run detection sees activity.
	leases = ag.snapshotLeases()
	if len(leases) != 1 || !leases[0].LastEventAt.Equal(progressAt) {
		t.Fatalf("leases after progress = %+v, want LastEventAt %v", leases, progressAt)
	}

	// Wait until the follower has attached and read the progress line before letting the run exit.
	for !strings.Contains(buf.String(), "init agy-model") {
		if ctx.Err() != nil {
			t.Fatalf("attach output = %q, never saw progress", buf.String())
		}
		time.Sleep(time.Millisecond)
	}
	close(finish)
	if err := <-followDone; err != nil {
		t.Fatalf("FollowRunStream = %v, want nil", err)
	}
	<-runDone

	// Progress lines and final output appear in order in the live stream.
	streamText := buf.String()
	p1 := strings.Index(streamText, "init agy-model")
	p2 := strings.Index(streamText, "tool read_file")
	p3 := strings.Index(streamText, `{"findings":`)
	outIdx := strings.Index(streamText, `{"findings":[]}`)
	if p1 < 0 || p2 < 0 || p3 < 0 || outIdx < 0 || !(p1 < p2 && p2 < p3 && p3 < outIdx) {
		t.Fatalf("live stream = %q, want progress lines followed by final output", streamText)
	}

	// Progress fragments were not added to the final output or parsed answer:
	// the auditor JSON decoded cleanly on the first attempt with no format retry.
	if len(client.receipts) != 1 || client.receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipts = %+v, want single succeeded receipt", client.receipts)
	}
	if len(rt.startReqs) != 1 {
		t.Fatalf("start count = %d, want 1 (progress must not corrupt parsed JSON output)", len(rt.startReqs))
	}
}
