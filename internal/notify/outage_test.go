package notify

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEvaluateOutageFiresOncePerOutage(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	maxUnreachable := 15 * time.Minute

	state := OutageState{}
	for i := 0; i < 16; i++ {
		now := t0.Add(time.Duration(i) * time.Minute)
		alarm := EvaluateOutage(state, false, now, maxUnreachable)
		if i < 15 && alarm.Fire {
			t.Fatalf("tick %d: fired before the threshold (now=%s since=%s)", i, now, t0)
		}
		if i == 15 && !alarm.Fire {
			t.Fatalf("tick %d: did not fire once past the threshold", i)
		}
		state = alarm.State
	}

	// Still unreachable: no second page for the same outage.
	alarm := EvaluateOutage(state, false, t0.Add(20*time.Minute), maxUnreachable)
	if alarm.Fire {
		t.Fatalf("fired a second time for the same outage")
	}

	// Recovery clears state silently.
	alarm = EvaluateOutage(alarm.State, true, t0.Add(21*time.Minute), maxUnreachable)
	if alarm.Fire {
		t.Fatalf("recovery must not fire")
	}
	if alarm.State != (OutageState{}) {
		t.Fatalf("recovery must clear state, got %+v", alarm.State)
	}

	// A later, independent outage pages again.
	state = OutageState{}
	for i := 0; i < 16; i++ {
		alarm = EvaluateOutage(state, false, t0.Add(time.Duration(i)*time.Minute), maxUnreachable)
		state = alarm.State
	}
	if !alarm.Fire {
		t.Fatalf("a fresh outage after recovery must page again")
	}
}

func TestOutageStateRoundTripsAndToleratesMissingOrCorruptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "deadman-state.json")

	state, err := LoadOutageState(path)
	if err != nil {
		t.Fatalf("missing file must not error: %v", err)
	}
	if state != (OutageState{}) {
		t.Fatalf("missing file must load as zero state, got %+v", state)
	}

	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	want := OutageState{UnreachableSince: &since}
	if err := SaveOutageState(path, want); err != nil {
		t.Fatalf("SaveOutageState: %v", err)
	}
	got, err := LoadOutageState(path)
	if err != nil {
		t.Fatalf("LoadOutageState: %v", err)
	}
	if got.UnreachableSince == nil || !got.UnreachableSince.Equal(since) {
		t.Fatalf("round trip mismatch: got %+v, want %+v", got, want)
	}

	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatalf("corrupt fixture: %v", err)
	}
	state, err = LoadOutageState(path)
	if err != nil {
		t.Fatalf("corrupt file must not error: %v", err)
	}
	if state != (OutageState{}) {
		t.Fatalf("corrupt file must load as zero state, got %+v", state)
	}
}
