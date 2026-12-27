package kernel

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

func TestStatusLineRunFieldsMergeQueueAndProbeFailures(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	blob, err := cas.NewLocal(cas.LocalConfig{Root: t.TempDir()})
	check(t, err)
	ff.svc.(*service).cfg.CAS = blob

	repo := domain.Repository{ID: "repo-1"}
	ff.db.tx.repositories = append(ff.db.tx.repositories, repo)
	d1 := ff.create()
	d2 := ff.create()
	d3 := ff.create()
	for _, id := range []domain.ID{d1.ID, d2.ID, d3.ID} {
		d := ff.dossier(id)
		d.RepoTargets = []domain.RepoTarget{{RepoID: repo.ID, Branch: "refs/heads/main"}}
		d.State = domain.DossierDelivered
		d.Delivery = &domain.Delivery{ArtifactSHA256: domain.Hash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
		put(&ff.db.tx.dossiers, id, d)
	}

	m1 := "gpt-5"
	t0 := ff.clock.at
	// d1 has an earlier ended worker run (#1) and an active merge run (#1).
	put(&ff.db.tx.runs, "r-w1", domain.Run{
		ID: "r-w1", DossierID: &d1.ID, Role: domain.RunWorker, Runtime: "codex", Model: &m1,
		LeaseEpoch: 1, IntentRev: 1, QueuedAt: t0.Add(-10 * time.Minute), LeasedAt: ptr(t0.Add(-9 * time.Minute)),
		EndedAt: ptr(t0.Add(-5 * time.Minute)), Outcome: ptr(domain.RunSucceeded),
	})
	put(&ff.db.tx.runs, "r-m1", domain.Run{
		ID: "r-m1", DossierID: &d1.ID, Role: domain.RunMerge, Runtime: "builtin",
		LeaseEpoch: 1, NodeID: ff.node.ID, IntentRev: 1, QueuedAt: t0.Add(-4 * time.Minute), LeasedAt: ptr(t0.Add(-3 * time.Minute)),
	})
	// d2 and d3 have queued merge runs waiting behind d1 on repo-1.
	put(&ff.db.tx.runs, "r-m2", domain.Run{
		ID: "r-m2", DossierID: &d2.ID, Role: domain.RunMerge, Runtime: "builtin",
		LeaseEpoch: 0, IntentRev: 1, QueuedAt: t0.Add(-2 * time.Minute),
	})
	put(&ff.db.tx.runs, "r-m3", domain.Run{
		ID: "r-m3", DossierID: &d3.ID, Role: domain.RunMerge, Runtime: "builtin",
		LeaseEpoch: 0, IntentRev: 1, QueuedAt: t0.Add(-1 * time.Minute),
	})

	// Store a failed probe with real evidence on d1 so DossierView extracts ProbeFailures.
	evidenceBytes, err := json.Marshal(checkOutput{
		ExitCode: 1,
		Stdout:   "--- FAIL: TestAlpha (0.01s)\n    alpha_test.go:19: expected 2, got 1\nFAIL\n",
	})
	check(t, err)
	art, err := blob.Put(ctx, domain.ArtifactAcceptanceReceipt, 1, "evidence", evidenceBytes)
	check(t, err)
	put(&ff.db.tx.artifacts, art.SHA256, art)
	put(&ff.db.tx.runs, "r-v1", domain.Run{
		ID: "r-v1", DossierID: &d1.ID, Role: domain.RunVerifier, Runtime: "builtin",
		LeaseEpoch: 1, IntentRev: 1, QueuedAt: t0.Add(-6 * time.Minute), LeasedAt: ptr(t0.Add(-6 * time.Minute)),
		EndedAt: ptr(t0.Add(-5 * time.Minute)), Outcome: ptr(domain.RunFailed),
	})
	dur := int64(820)
	ff.db.tx.probes = append(ff.db.tx.probes, domain.ProbeResult{
		ID: "probe-fail", DossierID: d1.ID, IntentRev: 1, DeliverySHA256: ff.dossier(d1.ID).Delivery.ArtifactSHA256,
		CheckID: "scoped-go-test", RunID: "r-v1", EvidenceSHA256: art.SHA256,
		Result: domain.VerificationFail, DurationMs: &dur, RecordedAt: t0.Add(-5 * time.Minute),
	})

	nowView := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	byDossier := map[domain.ID]domain.StatusLine{}
	for _, l := range nowView.Status {
		if l.DossierID != "" {
			byDossier[l.DossierID] = l
		}
	}
	equal(t, "d1 running role", byDossier[d1.ID].Role, domain.RunMerge)
	equal(t, "d1 running round", byDossier[d1.ID].Round, 1)
	equal(t, "d1 running model", byDossier[d1.ID].Model, "builtin")
	equal(t, "d2 waiting role", byDossier[d2.ID].Role, domain.RunMerge)
	equal(t, "d2 waiting round", byDossier[d2.ID].Round, 1)
	equal(t, "d2 merge queue pos", byDossier[d2.ID].MergeQueuePos, 1)
	equal(t, "d3 merge queue pos", byDossier[d3.ID].MergeQueuePos, 2)

	dv := unwrap(ff.svc.DossierView(ctx, d1.ID))(t)
	if got := dv.ProbeFailures["probe-fail"]; got != "TestAlpha: alpha_test.go:19: expected 2, got 1" {
		t.Fatalf("DossierView.ProbeFailures[probe-fail] = %q, want TestAlpha failure line", got)
	}
}

func TestQueuedWorkerModelAndMergeWaitSince(t *testing.T) {
	ff, held, commit := reviewFixture(t, domain.ComplexityS, 10)
	ctx := t.Context()
	deliveredAt := ff.clock.at
	probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)

	// Verification finishes 1 minute after delivery, enqueueing the merge run later.
	ff.clock.at = deliveredAt.Add(time.Minute)
	mergeQueuedAt := ff.clock.at
	completeReviewProbe(t, ff, *probe.Run, commit.SHA256)

	// Another item holds an active merge on repo-1, so held's merge waits in the queue.
	running := unwrap(ff.svc.CreateDossier(ctx, owner, ff.repoDraft()))(t)
	runningRunID := ff.ids.NewID()
	put(&ff.db.tx.runs, runningRunID, domain.Run{
		ID: runningRunID, DossierID: &running.ID, Role: domain.RunMerge, Runtime: "merge",
		IntentRev: running.Intent.Rev, QueuedAt: deliveredAt, LeaseEpoch: 1, NodeID: ff.node.ID,
	})
	claimID := ff.ids.NewID()
	put(&ff.db.tx.pathClaims, claimID, domain.PathClaim{
		ID: claimID, RepoID: "repo-1", DossierID: running.ID, RunID: runningRunID,
		Paths: []string{"internal/cli"}, ClaimedAt: deliveredAt,
	})

	// A queued worker (with no Model/Runtime stored yet, as scheduler.Enqueue writes) waiting for a busy node.
	waiting := unwrap(ff.svc.CreateDossier(ctx, owner, ff.repoDraft()))(t)
	waitingRunID := ff.ids.NewID()
	put(&ff.db.tx.runs, waitingRunID, domain.Run{
		ID: waitingRunID, DossierID: &waiting.ID, Role: domain.RunWorker,
		IntentRev: waiting.Intent.Rev, QueuedAt: mergeQueuedAt, LeaseEpoch: 0,
	})
	unwrap(ff.svc.Heartbeat(ctx, domain.Principal{ID: ff.node.ID, Kind: domain.PrincipalNode}, HeartbeatRequest{
		NodeID:   ff.node.ID,
		Capacity: &domain.NodeCapacity{Active: 1, More: 0, Reason: "memory"},
	}))(t)

	status := statusFixture{fleetFixture: ff}
	mergeLine := status.line(held.ID)
	equal(t, "merge wait group", mergeLine.Group, domain.StatusWaiting)
	equal(t, "merge wait role", mergeLine.Role, domain.RunMerge)
	equal(t, "merge wait since uses QueuedAt", mergeLine.Since, mergeQueuedAt)
	if dv := unwrap(ff.svc.DossierView(ctx, held.ID))(t); dv.Wait == nil || !dv.Wait.Since.Equal(mergeQueuedAt) {
		t.Fatalf("DossierView.Wait.Since = %v, want %v", dv.Wait, mergeQueuedAt)
	}

	workerLine := status.line(waiting.ID)
	equal(t, "queued worker group", workerLine.Group, domain.StatusWaiting)
	equal(t, "queued worker role", workerLine.Role, domain.RunWorker)
	equal(t, "queued worker round", workerLine.Round, 1)
	if workerLine.Model == "" {
		t.Fatalf("queued worker waiting for busy node has empty Model: %+v", workerLine)
	}
}
