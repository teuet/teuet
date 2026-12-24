package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// preMergeFixture builds a dossier with one required probe check and optional repository targets, and
// carries it through worker delivery. With no repository target, VerifierBeforeMerge is false
// (SPEC §3.4), so there is no merge to gate and dispatch.PublishedVerifierRuns always reports
// nil: every probe result recorded from here on is judged on the pre-merge leg.
func preMergeFixture(t *testing.T, targets ...domain.RepoTarget) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	ff := newFleetFixture(t)
	ctx := t.Context()

	draft := ff.draft()
	for _, target := range targets {
		ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: target.RepoID})
	}
	draft.RepoTargets = targets
	draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	req := workReceipt(t, d, *worker.Run, "pre-merge-work")
	commit := req.Artifacts[0]
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

	review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "reviewer leased before the pre-merge verifier", review.Run.Role, domain.RunReviewer)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: review.Run.ID, LeaseEpoch: review.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")},
		Review:    &ReviewDisposition{ArtifactSHA256: commit.SHA256, Decision: domain.DecisionApprove},
	}))(t)

	return ff, ff.dossier(d.ID), commit
}

// returnedAfter tallies why deliveries were sent back when another one follows rows.
func returnedAfter(rows []domain.AuditRow) domain.Returns {
	return domain.TallyDeliveries(append(rows, domain.AuditRow{Kind: domain.EventDossierStateChanged,
		Detail: domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{"next"}}})).Returned
}

func (ff *fleetFixture) leasePreMergeVerifier() PullLeaseResult {
	ff.t.Helper()
	lease := unwrap(ff.svc.PullLease(ff.t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(ff.t)
	equal(ff.t, "a pre-merge verifier checks the required probe", lease.Run.Role, domain.RunVerifier)
	return lease
}

func preMergeProbeReceipt(lease PullLeaseResult, commit, evidence domain.Artifact, result domain.VerificationResult) RunReceipt {
	return RunReceipt{
		RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence},
		Probes: []ProbeEvidence{{
			DeliverySHA256: commit.SHA256, CheckID: "probe-1", EvidenceSHA256: evidence.SHA256, Result: result,
		}},
	}
}

// A pre-merge probe failure owes one re-run on the same delivery before it costs a rework (SPEC
// §4.5): a first failure schedules exactly one fresh verifier; passing on that re-run
// proceeds to confirmation with both receipts kept and the check flagged flaky for L3, while
// failing again sends the dossier to rework with both receipts in the brief.
func TestPreMergeProbeFlakeRerunsOnceBeforeRework(t *testing.T) {
	t.Run("fail then pass proceeds to confirmation with a flaky mark", func(t *testing.T) {
		ff, d, commit := preMergeFixture(t)
		ctx := ff.t.Context()

		first := ff.leasePreMergeVerifier()
		evFail := artifact(domain.ArtifactLog, "pre-merge-probe-fail")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(first, commit, evFail, domain.VerificationFail)))(t)

		d = ff.dossier(d.ID)
		equal(t, "first pre-merge failure does not rework", d.State, domain.DossierDelivered)
		equal(t, "rework count unchanged by the first failure", d.ReworkCount, 0)

		retryRuns := 0
		for _, run := range ff.db.tx.runs {
			if run.Role == domain.RunVerifier && run.IntentRev == d.Intent.Rev && run.EndedAt == nil {
				retryRuns++
			}
		}
		equal(t, "exactly one retry verifier queued", retryRuns, 1)

		second := ff.leasePreMergeVerifier()
		evPass := artifact(domain.ArtifactLog, "pre-merge-probe-pass")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(second, commit, evPass, domain.VerificationPass)))(t)

		d = ff.dossier(d.ID)
		equal(t, "a flake that passes on re-run proceeds to confirmation, not rework", d.State, domain.DossierConfirmed)
		equal(t, "rework count unchanged by a flake", d.ReworkCount, 0)

		probes := unwrap(ff.db.tx.ProbeResults(ctx, d.ID))(t)
		preMergeRuns := map[domain.ID]bool{first.Run.ID: true, second.Run.ID: true}
		n := 0
		for _, p := range probes {
			if p.CheckID == "probe-1" && p.DeliverySHA256 == commit.SHA256 && preMergeRuns[p.RunID] {
				n++
			}
		}
		equal(t, "both the failing and passing pre-merge probe receipts are recorded", n, 2)

		rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{
			DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeFlakyNoted},
		}))(t)
		var flaky *domain.AuditRow
		for i, row := range rows {
			if strings.HasPrefix(row.Detail.ReasonCode, "pre_merge_probe_flaky:") {
				flaky = &rows[i]
			}
		}
		if flaky == nil {
			t.Fatalf("expected a pre-merge flaky-check finding for L3, got %+v", rows)
		}

		// The flaky mark is a passive finding, not an Ask: nothing about it should wait on
		// anyone's decision.
		asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		for _, ask := range asks {
			if strings.HasPrefix(ask.RootCauseKey, "pre_merge_probe_flaky:") {
				t.Fatalf("the flaky mark must not be an Ask, got %+v", ask)
			}
		}
	})

	t.Run("fail then fail goes to rework with both receipts", func(t *testing.T) {
		ff, d, commit := preMergeFixture(t)
		ctx := ff.t.Context()

		first := ff.leasePreMergeVerifier()
		evFail1 := artifact(domain.ArtifactLog, "pre-merge-probe-fail-1")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(first, commit, evFail1, domain.VerificationFail)))(t)

		d = ff.dossier(d.ID)
		equal(t, "first failure retries, not rework", d.State, domain.DossierDelivered)

		second := ff.leasePreMergeVerifier()
		evFail2 := artifact(domain.ArtifactLog, "pre-merge-probe-fail-2")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(second, commit, evFail2, domain.VerificationFail)))(t)

		d = ff.dossier(d.ID)
		equal(t, "a second failure in a row reworks the dossier", d.State, domain.DossierRunning)

		rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{
			DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierStateChanged},
		}))(t)
		var failedEvent *domain.AuditRow
		for i := range rows {
			if rows[i].Detail.ReasonCode == "acceptance_failed" {
				failedEvent = &rows[i]
			}
		}
		if failedEvent == nil {
			t.Fatalf("expected an acceptance_failed event, got %+v", rows)
		}
		equal(t, "a delivery now follows a failed check", returnedAfter(rows), domain.Returns{Checks: 1})

		probes := unwrap(ff.db.tx.ProbeResults(ctx, d.ID))(t)
		probeIDs := make(map[domain.ID]bool)
		for _, p := range probes {
			if p.CheckID == "probe-1" {
				probeIDs[p.ID] = true
			}
		}
		equal(t, "exactly two pre-merge probe receipts exist", len(probeIDs), 2)

		carried := 0
		for _, id := range failedEvent.Detail.RelatedIDs {
			if probeIDs[id] {
				carried++
			}
		}
		equal(t, "both receipts are carried into the rework brief evidence", carried, 2)

		// No further verifier is left queued once the dossier reworks.
		retryRuns := 0
		for _, run := range ff.db.tx.runs {
			if run.Role == domain.RunVerifier && run.IntentRev == d.Intent.Rev && run.EndedAt == nil {
				retryRuns++
			}
		}
		equal(t, "no third verifier queued after rework", retryRuns, 0)
	})
}

// The flaky mark is a passive audit finding for L3, not an Ask (SPEC §4.5): nothing about a
// flaky test needs anyone's decision, so it must never gate
// waitingForAsk, delay confirmation, or reach the owner's Needs-you list, and it must dedupe per
// (dossier, check id).
func TestPreMergeFlakyMarkIsFindingAndDoesNotBlockConfirm(t *testing.T) {
	ff, d, commit := preMergeFixture(t)
	ctx := ff.t.Context()

	first := ff.leasePreMergeVerifier()
	evFail := artifact(domain.ArtifactLog, "pre-merge-probe-fail")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(first, commit, evFail, domain.VerificationFail)))(t)

	second := ff.leasePreMergeVerifier()
	evPass := artifact(domain.ArtifactLog, "pre-merge-probe-pass")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(second, commit, evPass, domain.VerificationPass)))(t)

	// The same receipt that recorded the pass also confirmed the dossier: the flaky mark did
	// not hold up confirmation behind a decision.
	d = ff.dossier(d.ID)
	equal(t, "the flaky mark does not block confirmation", d.State, domain.DossierConfirmed)

	// No Ask exists for the flaky mark, so nothing about it can gate waitingForAsk.
	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	for _, ask := range asks {
		if strings.HasPrefix(ask.RootCauseKey, preMergeProbeFlakeRootCause) {
			t.Fatalf("the flaky mark must not be an Ask, got %+v", ask)
		}
	}

	// The flaky mark itself is an audit event, not an Ask or an AuditFinding, so it cannot ever
	// surface in AttentionView: a confirmed dossier carries no attention item for it at all,
	// Needs-you or otherwise (an open Ask addressed to the owner may still exist for something
	// else, such as a missing repository target; that is unrelated to this feature).
	view := unwrap(ff.svc.AttentionView(ctx, owner, owner.ID))(t)
	for _, it := range append(view.Owner, view.L3...) {
		if it.DossierID == d.ID && (it.Why == "finding" || strings.Contains(it.Question, "flaky")) {
			t.Fatalf("the flaky mark must never reach the owner's attention, Needs-you or otherwise: %+v", it)
		}
	}

	rowsBefore := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeFlakyNoted},
	}))(t)
	equal(t, "exactly one flaky-check finding recorded", len(rowsBefore), 1)

	// Recording the same check id again on the same dossier is a no-op: it dedupes.
	unwrap(write(ctx, ff.svc.(*service), l0, func(c command) (struct{}, error) {
		_, err := c.notePreMergeFlakes(d, []domain.ID{"probe-1"}, map[domain.ID][]domain.ID{"probe-1": {first.Run.ID}})
		return struct{}{}, err
	}))(t)

	rowsAfter := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeFlakyNoted},
	}))(t)
	equal(t, "a repeat note for the same check id is a no-op", len(rowsAfter), 1)
}

// A first post-merge probe failure gets only its single post-merge retry: the pre-merge
// flaky logic never adds its own mark or a second verifier on the post-merge leg (SPEC §4.5).
func TestPostMergeFirstFailureGetsNoFlakyMarkOrExtraRetry(t *testing.T) {
	ff, d, commit := postMergeFixture(t)
	ctx := ff.t.Context()
	oid := strings.Repeat("a", 40)

	first := ff.leasePublishedVerifier(oid)
	evFail := artifact(domain.ArtifactLog, "post-merge-probe-fail")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(first, commit, evFail, domain.VerificationFail)))(t)

	d = ff.dossier(d.ID)
	equal(t, "first post-merge failure does not rework", d.State, domain.DossierDelivered)

	retryRuns := 0
	for _, run := range ff.db.tx.runs {
		if run.Role == domain.RunVerifier && run.IntentRev == d.Intent.Rev && run.EndedAt == nil {
			retryRuns++
		}
	}
	equal(t, "exactly one post-merge retry verifier queued, not two", retryRuns, 1)

	flaky := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeFlakyNoted},
	}))(t)
	equal(t, "a post-merge failure never gets the pre-merge flaky mark", len(flaky), 0)

	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	for _, ask := range asks {
		if strings.HasPrefix(ask.RootCauseKey, domain.PostMergeRegressionAskPrefix) {
			t.Fatalf("a first post-merge failure must not record a regression yet: %+v", ask)
		}
	}
}
