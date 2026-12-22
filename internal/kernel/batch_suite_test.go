package kernel

import (
	"context"
	"encoding/json"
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
