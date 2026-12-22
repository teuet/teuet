package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// An approval that leaves the item open says why in its response (SPEC §4.5).
func TestApprovalReportsWhyItemStaysOpen(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	ctx := t.Context()

	wantReason := func(t *testing.T, got domain.Verdict, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(got.OpenReason, part) {
				t.Fatalf("open reason %q lacks %q", got.OpenReason, part)
			}
		}
	}

	t.Run("review still running", func(t *testing.T) {
		ff := newFleetFixture(t)
		ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})
		draft := ff.draft()
		draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		commit := artifact(domain.ArtifactCommit, "review-pending")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)
		review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "reviewer is running", review.Run.Role, domain.RunReviewer)

		v := unwrap(ff.svc.RecordVerdict(ctx, owner, verdict(ff.dossier(d.ID), "approve", domain.DecisionApprove)))(t)
		wantReason(t, v, "the review")
		equal(t, "still delivered", ff.dossier(d.ID).State, domain.DossierDelivered)
	})

	t.Run("required check missing", func(t *testing.T) {
		f := newFixture(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{Goal: "Needs a probe", Acceptance: []domain.Check{
				{ID: "unit-tests", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}},
		})
		v := unwrap(f.svc.RecordVerdict(ctx, alice, verdict(d, "approve", domain.DecisionApprove)))(t)
		wantReason(t, v, "required check unit-tests")
	})

	t.Run("human check open", func(t *testing.T) {
		f := newFixture(t)
		grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{GranteeID: aliceL3.ID, Scope: "verdict"}))(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{Goal: "Needs a human", Acceptance: []domain.Check{
				{ID: "h1", Kind: domain.CheckHuman, Spec: "sign-off", Required: true}}},
		})
		v := unwrap(f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "delegated", grant.ID)))(t)
		wantReason(t, v, "the human check")
	})

	t.Run("item waits on L2", func(t *testing.T) {
		f := newFixture(t)
		d := deliverWithDraft(f, domain.DossierDraft{Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Parked on L2"}})
		waiting := d
		waiting.State, waiting.WaitingOn = domain.DossierRunning, domain.WaitL2
		put(&f.db.tx.dossiers, d.ID, waiting)
		v := unwrap(f.svc.RecordVerdict(ctx, alice, verdict(d, "approve", domain.DecisionApprove)))(t)
		wantReason(t, v, "running", "l2")
	})

	t.Run("closed item has no reason", func(t *testing.T) {
		f := newFixture(t)
		d := deliverWithDraft(f, domain.DossierDraft{Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Closes"}})
		v := unwrap(f.svc.RecordVerdict(ctx, alice, verdict(d, "approve", domain.DecisionApprove)))(t)
		equal(t, "state", f.dossier(d.ID).State, domain.DossierConfirmed)
		equal(t, "reason", v.OpenReason, "")
	})
}

func TestApprovalNamesTheMerge(t *testing.T) {
	ctx := t.Context()
	ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
	review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
	probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
	completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID:      review.Run.ID,
		LeaseEpoch: review.Run.LeaseEpoch,
		Outcome:    domain.RunSucceeded,
		Artifacts:  []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
		Review:     &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)

	v := unwrap(ff.svc.RecordVerdict(ctx, owner, verdict(ff.dossier(d.ID), "approve-before-merge", domain.DecisionApprove)))(t)
	equal(t, "open reason", v.OpenReason, "waiting for the merge")
	equal(t, "still delivered", ff.dossier(d.ID).State, domain.DossierDelivered)
}

func TestReplayedApprovalKeepsOpenReason(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	ctx := t.Context()

	t.Run("replay updates reason and writes nothing", func(t *testing.T) {
		ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
		req := verdict(ff.dossier(d.ID), "replay-open", domain.DecisionApprove)
		v := unwrap(ff.svc.RecordVerdict(ctx, owner, req))(t)
		equal(t, "initial reason", v.OpenReason, "waiting for the review")

		review := pullReviewFixtureRole(t, ff, domain.RunReviewer)
		probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
		completeReviewProbe(t, ff, *probe.Run, commit.SHA256)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID:      review.Run.ID,
			LeaseEpoch: review.Run.LeaseEpoch,
			Outcome:    domain.RunSucceeded,
			Artifacts:  []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
			Review:     &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
		}))(t)

		verdictCount := len(ff.db.tx.verdicts)
		auditCount := len(unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{}))(t))
		replayed := unwrap(ff.svc.RecordVerdict(ctx, owner, req))(t)
		equal(t, "same verdict", replayed.ID, v.ID)
		equal(t, "updated reason", replayed.OpenReason, "waiting for the merge")
		equal(t, "no verdicts written", len(ff.db.tx.verdicts), verdictCount)
		equal(t, "no audit written", len(unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{}))(t)), auditCount)
	})

	t.Run("confirmed item clears reason on replay", func(t *testing.T) {
		f := newFixture(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{
				Goal: "Needs probe",
				Acceptance: []domain.Check{
					{ID: "unit", Kind: domain.CheckProbe, Spec: "go test", Required: true},
				},
			},
		})
		req := verdict(d, "replay-confirm", domain.DecisionApprove)
		v := unwrap(f.svc.RecordVerdict(ctx, alice, req))(t)
		equal(t, "initial reason", v.OpenReason, "waiting for required check unit")

		confirmed := f.dossier(d.ID)
		confirmed.State = domain.DossierConfirmed
		put(&f.db.tx.dossiers, d.ID, confirmed)

		replayed := unwrap(f.svc.RecordVerdict(ctx, alice, req))(t)
		equal(t, "same verdict", replayed.ID, v.ID)
		equal(t, "confirmed reason empty", replayed.OpenReason, "")
	})

	t.Run("earlier delivery clears reason on replay", func(t *testing.T) {
		f := newFixture(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{
				Goal: "Reworked delivery",
				Acceptance: []domain.Check{
					{ID: "unit", Kind: domain.CheckProbe, Spec: "go test", Required: true},
				},
			},
		})
		req := verdict(d, "replay-earlier-delivery", domain.DecisionApprove)
		v := unwrap(f.svc.RecordVerdict(ctx, alice, req))(t)
		equal(t, "initial reason", v.OpenReason, "waiting for required check unit")

		f.clock.at = f.clock.at.Add(time.Second)
		f.deliver(d)

		replayed := unwrap(f.svc.RecordVerdict(ctx, alice, req))(t)
		equal(t, "same verdict", replayed.ID, v.ID)
		equal(t, "earlier delivery reason empty", replayed.OpenReason, "")
	})

	t.Run("earlier goal revision clears reason on replay", func(t *testing.T) {
		f := newFixture(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{
				Goal: "Revised goal",
				Acceptance: []domain.Check{
					{ID: "unit", Kind: domain.CheckProbe, Spec: "go test", Required: true},
				},
			},
		})
		req := verdict(d, "replay-earlier-rev", domain.DecisionApprove)
		v := unwrap(f.svc.RecordVerdict(ctx, alice, req))(t)
		equal(t, "initial reason", v.OpenReason, "waiting for required check unit")

		revised := f.dossier(d.ID)
		revised.Intent.Rev++
		put(&f.db.tx.dossiers, d.ID, revised)

		replayed := unwrap(f.svc.RecordVerdict(ctx, alice, req))(t)
		equal(t, "same verdict", replayed.ID, v.ID)
		equal(t, "earlier rev reason empty", replayed.OpenReason, "")
	})

	t.Run("spot check round keeps empty reason on replay", func(t *testing.T) {
		f, draft := spotCheckFixture(t, 0)
		d := f.deliver(unwrap(f.svc.CreateDossier(ctx, owner, draft))(t))
		f.clock.at = f.clock.at.Add(24 * time.Hour)
		_ = f.deliver(unwrap(f.svc.CreateDossier(ctx, owner, draft))(t))
		check(t, f.svc.Sweep(ctx))

		rows := sampleRows(f, domain.EventSpotCheckBatchSampled)
		equal(t, "sampled", len(rows), 1)
		var askID domain.ID
		var sampledID domain.ID
		for _, m := range rows[0].Detail.SpotCheck.Members {
			if m.AskID != "" {
				askID = m.AskID
				sampledID = m.DossierID
				break
			}
		}
		if askID == "" {
			t.Fatalf("expected a sampled ask for %s", d.ID)
		}
		req := verdict(f.dossier(sampledID), "replay-spotcheck", domain.DecisionApprove)
		req.AskID = &askID
		v := unwrap(f.svc.RecordVerdict(ctx, owner, req))(t)
		equal(t, "initial spot check reason empty", v.OpenReason, "")

		replayed := unwrap(f.svc.RecordVerdict(ctx, owner, req))(t)
		equal(t, "same verdict", replayed.ID, v.ID)
		equal(t, "replayed spot check reason empty", replayed.OpenReason, "")
	})
}
