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
	run := domain.Run{ID: "run-1", DossierID: ptr(domain.ID("d-1")), LeaseEpoch: 1, Role: domain.RunWorker, Runtime: "fake", StartedAt: baseTime}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "work"}}}
	start := make(chan struct{})
	finish := make(chan struct{})
	rt := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
		<-start
		for _, line := range []string{"first", "second", "third"} {
			if err := emit(plugin.Event{Output: line}); err != nil {
				return err
			}
		}
		<-finish // stay active until the test has read all three lines
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	ag := &agent{
		cfg:          Config{StateDir: stateDir},
		client:       client,
		runtimes:     map[string]plugin.Runtime{"fake": rt},
		activeLeases: make(map[domain.ID]int64),
		activeRuns:   newActiveRunRegistry(stateDir),
	}

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		if worked, err := ag.RunOnce(t.Context()); err != nil || !worked {
			t.Errorf("RunOnce = (%v, %v)", worked, err)
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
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
	go func() { followDone <- FollowRunStream(t.Context(), stateDir, "run-1", &buf, 2*time.Millisecond) }()
	close(start) // let the adapter emit now that attach is already watching

	readDeadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(buf.String(), "third") {
		if time.Now().After(readDeadline) {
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
	case <-time.After(5 * time.Second):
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
