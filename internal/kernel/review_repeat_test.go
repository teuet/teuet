package kernel

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestReviewWithoutConclusionIsRepeatedOnce(t *testing.T) {
	for _, approve := range []bool{true, false} {
		name := "second missing conclusion"
		if approve {
			name = "approval"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
			ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
			first := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			completeReviewProbe(t, ff, *probe.Run, commit.SHA256)

			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: first.Run.ID, LeaseEpoch: first.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
			}))(t)
			got := ff.dossier(d.ID)
			equal(t, "state", got.State, domain.DossierDelivered)
			equal(t, "rework count", got.ReworkCount, d.ReworkCount)
			equal(t, "no wake", len(unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)), 0)
			assertOneQueuedReview(t, &ff.db.tx, d)

			second := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			req := RunReceipt{RunID: second.Run.ID, LeaseEpoch: second.Run.LeaseEpoch, Outcome: domain.RunSucceeded}
			if approve {
				req.Review = &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove}
				req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
			}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
			if approve {
				pullReviewFixtureRole(t, ff, domain.RunMerge)
				return
			}
			equal(t, "second missing conclusion enters rework", ff.dossier(d.ID).State, domain.DossierRunning)
			wakes := unwrap(ff.db.tx.WakeTriggers(ctx, "", true))(t)
			equal(t, "one wake", len(wakes), 1)
			equal(t, "wake cause", wakes[0].Cause, domain.WakeReviewBlock)
		})
	}
}

func assertOneQueuedReview(t *testing.T, r store.Reader, d domain.Dossier) {
	t.Helper()
	var reviewers, queued int
	for _, run := range unwrap(r.Runs(t.Context(), &d.ID))(t) {
		if run.Role == domain.RunReviewer {
			reviewers++
			if run.EndedAt == nil && run.LeaseEpoch == 0 {
				queued++
			}
		}
	}
	equal(t, "reviewer runs", reviewers, 2)
	equal(t, "queued reviewer runs", queued, 1)
}

func TestUpgradedLedgerKeepsDeliveredItems(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	db := unwrap(store.OpenSQLite(ctx, path))(t)
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	cfg := Config{Broker: broker.New(ids), Dispatch: dispatch.New(ids), Coord: coord.New(ids)}
	svc := New(db, clock, ids, cfg, nil, nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	o := unwrap(svc.CreateObjective(ctx, alice, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, alice, o.ID, "Result"))(t)
	node := unwrap(svc.RegisterNode(ctx, alice, RegisterNodeRequest{
		ID: "node", Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("test token")),
		AcceptFrom: []domain.ID{alice.ID}, Runtimes: []string{"fake"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		PoolID: "pool", NodeID: node.ID, Runtime: "fake", Models: []string{"fake-mid"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	var delivered []domain.Dossier
	var reviews []domain.Run
	for _, human := range []bool{false, true} {
		draft := domain.DossierDraft{KRID: kr.ID, Owner: alice.ID, Weight: domain.WeightStandard,
			Intent: domain.IntentDraft{Goal: "Deliver the fixture"}}
		if human {
			draft.Intent.Acceptance = []domain.Check{{ID: "human", Kind: domain.CheckHuman, Spec: "Approve the result", Required: true}}
		}
		d := unwrap(svc.CreateDossier(ctx, alice, draft))(t)
		check(t, svc.Sweep(ctx))
		worker := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
		if worker.Run == nil || worker.Run.Role != domain.RunWorker {
			t.Fatalf("wanted worker, got %+v", worker.Run)
		}
		unwrap(svc.RecordReceipt(ctx, nodeActor, receipt(*worker.Run, artifact(domain.ArtifactDeployReceipt, string(d.ID)))))(t)
		review := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
		if review.Run == nil || review.Run.Role != domain.RunReviewer {
			t.Fatalf("wanted reviewer, got %+v", review.Run)
		}
		reviews = append(reviews, *review.Run)
		delivered = append(delivered, unwrap(svc.Dossier(ctx, d.ID))(t))
	}
	for _, run := range reviews {
		run.EndedAt, run.Outcome = &clock.at, ptr(domain.RunSucceeded)
		check(t, db.Update(ctx, func(tx store.Tx) error {
			event := processorEvent(ids, domain.EventRunCompleted, domain.EntityRun, run.ID, run.DossierID, clock.at)
			return tx.UpdateRun(ctx, run.LeaseEpoch, run, event)
		}))
	}
	check(t, db.Close())

	db = unwrap(store.OpenSQLite(ctx, path))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	svc = New(db, clock, ids, cfg, nil, nil)
	check(t, svc.Sweep(ctx))
	check(t, svc.Sweep(ctx))
	for _, d := range delivered {
		got := unwrap(svc.Dossier(ctx, d.ID))(t)
		equal(t, "state", got.State, domain.DossierDelivered)
		equal(t, "rework count", got.ReworkCount, d.ReworkCount)
	}
	check(t, db.View(ctx, func(r store.Reader) error {
		equal(t, "no wakes", len(unwrap(r.WakeTriggers(ctx, "", true))(t)), 0)
		for _, d := range delivered {
			assertOneQueuedReview(t, r, d)
		}
		return nil
	}))
}
