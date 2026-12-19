package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestBatchSuiteDue(t *testing.T) {
	policy := BatchSuitePolicy{MergeThreshold: 5, IdleWindow: 15 * time.Minute}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name  string
		state batchSuiteState
		now   time.Time
		want  bool
	}{
		{"no merges pending", batchSuiteState{}, base, false},
		{"below threshold and within window", batchSuiteState{mergesSinceLast: 2, lastMergeAt: base}, base.Add(time.Minute), false},
		{"merge threshold reached", batchSuiteState{mergesSinceLast: 5, lastMergeAt: base}, base.Add(time.Minute), true},
		{"idle window elapsed with one merge pending", batchSuiteState{mergesSinceLast: 1, lastMergeAt: base}, base.Add(15 * time.Minute), true},
		{"idle window not yet elapsed", batchSuiteState{mergesSinceLast: 1, lastMergeAt: base}, base.Add(14 * time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := BatchSuiteDue(tc.state, tc.now, policy); got != tc.want {
				t.Fatalf("BatchSuiteDue(%+v, %v) = %v, want %v", tc.state, tc.now, got, tc.want)
			}
		})
	}
}

// TestBatchSuiteRedBisectsToCulprit proves the full suite running red on main's head
// bisects the batch's commits to the single earliest-failing commit, using O(log n)
// probe calls rather than one per commit (SPEC §4, requirement 3).
func TestBatchSuiteRedBisectsToCulprit(t *testing.T) {
	commits := []string{"c1", "c2", "c3", "c4", "c5", "c6", "c7"}
	const culprit = "c4"
	red := map[string]bool{"c4": true, "c5": true, "c6": true, "c7": true}

	calls := 0
	probe := func(commit string) (bool, error) {
		calls++
		return !red[commit], nil
	}

	got, err := BisectCulprit(commits, probe)
	if err != nil {
		t.Fatalf("BisectCulprit: %v", err)
	}
	if got != culprit {
		t.Fatalf("culprit = %q, want %q", got, culprit)
	}
	// 7 commits bisect in at most ceil(log2(7))+1 probes; anything near one-per-commit
	// would defeat the point of bisecting instead of testing every merge individually.
	if calls > 4 {
		t.Fatalf("bisect made %d probe calls for %d commits, want at most 4 (O(log n))", calls, len(commits))
	}
}

func TestBisectCulpritAllGreenIsAnError(t *testing.T) {
	commits := []string{"c1", "c2", "c3"}
	_, err := BisectCulprit(commits, func(string) (bool, error) { return true, nil })
	if err == nil {
		t.Fatal("BisectCulprit must error when no commit is red")
	}
}

func TestBisectCulpritPropagatesProbeError(t *testing.T) {
	boom := errors.New("boom")
	_, err := BisectCulprit([]string{"c1"}, func(string) (bool, error) { return false, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("BisectCulprit error = %v, want it to wrap %v", err, boom)
	}
}

func TestBisectCulpritRequiresCommits(t *testing.T) {
	if _, err := BisectCulprit(nil, func(string) (bool, error) { return true, nil }); err == nil {
		t.Fatal("BisectCulprit must error on an empty commit list")
	}
}

// TestSweepBatchSuiteNeedsVerifierScripts checks that a due batch is only sent to a
// node when the policy pack has verifier scripts to run: the batch-suite brief
// carries exactly those scripts as its checks, so with none the node could only
// fail the run on an empty check list.
func TestSweepBatchSuiteNeedsVerifierScripts(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	var batches int
	ff.dispatch.enqueueFn = func(_ context.Context, _ store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		if req.TriggerKind == "batch_suite" {
			batches++
		}
		return dispatch.EnqueueResult{}, nil
	}
	svc := ff.svc.(*service)
	due := func() {
		for range DefaultBatchSuitePolicy.MergeThreshold {
			svc.recordMergeCompletion(ff.clock.Now())
		}
	}

	due()
	check(t, ff.svc.Sweep(ctx))
	equal(t, "batch-suite runs without verifier scripts", batches, 0)

	pack := domain.PolicyPackPayload{VerifierScripts: []domain.VerifierScript{{ID: "full-suite", Name: "full suite", Spec: "go test ./..."}}}
	ff.db.tx.genomes[domain.TrackPolicyPack] = domain.GenomeVersion{
		Track: domain.TrackPolicyPack, Version: 2, Label: "phase1-v2", PayloadJSON: string(unwrap(json.Marshal(pack))(t)),
	}
	due()
	check(t, ff.svc.Sweep(ctx))
	equal(t, "batch-suite runs with a verifier script", batches, 1)
}
