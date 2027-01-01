package kernel

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

const recoveredMergeOID = "0123456789abcdef0123456789abcdef01234567"

func expireMergeLease(t *testing.T, probe bool) (*fleetFixture, domain.Dossier, CheckSideEffectRequest) {
	t.Helper()
	ff := newFleetFixture(t)
	ctx := t.Context()
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	draft := ff.repoDraft()
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"},
		OK: true, AllowedRepos: []domain.ID{"repo-1"},
	}))(t)
	draft.Intent.Acceptance = []domain.Check{{ID: "review", Kind: domain.CheckReview, Spec: "review", Required: true}}
	if probe {
		draft.Intent.Acceptance = append(draft.Intent.Acceptance, domain.Check{
			ID: "probe-1", Kind: domain.CheckProbe, Spec: "true", Required: true,
		})
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	worker := pullRole(t, ff, domain.RunWorker)
	commit := artifact(domain.ArtifactCommit, "reviewed commit")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)
	if probe {
		passReviewProbe(t, ff, commit.SHA256)
	}
	ff.passReview()

	merge := pullRole(t, ff, domain.RunMerge)
	const target = "refs/heads/main"
	req := CheckSideEffectRequest{
		OpID:      domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target),
		DossierID: d.ID, RunID: merge.Run.ID, LeaseEpoch: merge.Run.LeaseEpoch, LeaseNonce: merge.LeaseNonce,
		IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target,
		Publish: &MergeRefUpdate{RepoID: "repo-1", NewOID: recoveredMergeOID},
	}
	equal(t, "merge fence allowed", unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t).Allowed, true)
	ff.clock.advanceWithSweeps(t, ff.svc, *merge.Run.LeaseExpiresAt)
	check(t, ff.svc.Sweep(ctx))
	return ff, d, req
}

func (ff *fleetFixture) waitForOutcomeAsk(t *testing.T, leases ...domain.LeaseHeartbeat) {
	t.Helper()
	for range 2 {
		ff.clock.at = ff.clock.at.Add(outcomeGrace / 2)
		unwrap(ff.svc.Heartbeat(t.Context(), ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID, Leases: leases}))(t)
	}
	check(t, ff.svc.Sweep(t.Context()))
}

func TestUnknownOutcomeQuestionWaitsForNode(t *testing.T) {
	for _, recovered := range []bool{true, false} {
		ff, d, req := expireMergeLease(t, false)
		ctx := t.Context()
		unknown := unwrap(ff.db.tx.SideEffect(ctx, req.OpID))(t)
		equal(t, "outcome", unknown.State, domain.SideEffectOutcomeUnknown)
		equal(t, "questions at lease loss", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)
		ff.clock.at = unknown.UpdatedAt.Add(3*time.Minute - time.Second)
		check(t, ff.svc.Sweep(ctx))
		equal(t, "questions before deadline", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)
		if recovered {
			unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, ResolveSideEffectRequest{
				OpID: req.OpID, RunID: req.RunID, State: domain.SideEffectCommitted, ResultRef: recoveredMergeOID,
			}))(t)
		}
		ff.clock.at = ff.clock.at.Add(time.Second)
		check(t, ff.svc.Sweep(ctx))
		check(t, ff.svc.Sweep(ctx))
		asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		if recovered {
			equal(t, "questions after read-back", len(asks), 0)
			continue
		}
		equal(t, "questions without an answer", len(asks), 1)
		equal(t, "urgency", asks[0].Tier, domain.InboxP0)
		equal(t, "question", asks[0].RootCauseKey, domain.AboutUnknownOutcome.Key(string(req.OpID)))
		equal(t, "opened", asks[0].OpenedAt, ff.clock.at)
	}
}

func loseMergeLease(t *testing.T, probe bool) (*fleetFixture, domain.Dossier, CheckSideEffectRequest, domain.Ask) {
	t.Helper()
	ff, d, req := expireMergeLease(t, probe)
	ff.waitForOutcomeAsk(t)
	ctx := t.Context()

	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	for _, ask := range asks {
		if ask.Kind == domain.AskIrreversibleRisk && ask.State == domain.AskOpen {
			equal(t, "Ask addressee", ask.Addressee, owner.ID)
			return ff, d, req, ask
		}
	}
	t.Fatal("expected an open irreversible-risk Ask")
	return nil, domain.Dossier{}, CheckSideEffectRequest{}, domain.Ask{}
}

func TestUnknownSideEffectRequiresOwner(t *testing.T) {
	ff, _, req, ask := loseMergeLease(t, false)
	ctx := t.Context()
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: bob.ID, Timezone: "UTC"}))(t)

	_, err := ff.svc.AnswerAsk(ctx, bob, AskAnswer{AskID: ask.ID, Option: "resolved_not_applied"})
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "item owner") {
		t.Errorf("another member answering the Ask returned %v, want an owner-only refusal", err)
	}
	_, err = ff.svc.ResolveSideEffect(ctx, bob, ResolveSideEffectRequest{
		OpID: req.OpID, State: domain.SideEffectFenceRejected,
	})
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "item owner") {
		t.Errorf("another member resolving the effect returned %v, want an owner-only refusal", err)
	}
	equal(t, "Ask stays open", unwrap(ff.svc.Ask(ctx, ask.ID))(t).State, domain.AskOpen)
	equal(t, "outcome stays unknown", unwrap(ff.db.tx.SideEffect(ctx, req.OpID))(t).State, domain.SideEffectOutcomeUnknown)
}

func TestResolveMergeAfterLeaseLoss(t *testing.T) {
	t.Run("an answer cannot confirm the candidate", func(t *testing.T) {
		ff, d, req, ask := loseMergeLease(t, false)
		ctx := t.Context()
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "resolved_committed"}))(t)
		equal(t, "waiting for observation", ff.dossier(d.ID).State, domain.DossierDelivered)
		equal(t, "outcome", unwrap(ff.db.tx.SideEffect(ctx, req.OpID))(t).State, domain.SideEffectOutcomeUnknown)
		check(t, ff.svc.Sweep(ctx))
		assertOnlyOriginalMerge(t, ff, d.ID, req.RunID)
	})
	t.Run("direct resolution also waits for the node", func(t *testing.T) {
		ff, d, req, ask := loseMergeLease(t, true)
		ctx := t.Context()
		pending := unwrap(ff.svc.ResolveSideEffect(ctx, owner, ResolveSideEffectRequest{
			OpID: req.OpID, State: domain.SideEffectCommitted, ResultRef: strings.Repeat("b", 40),
		}))(t)
		equal(t, "Ask withdrawn", unwrap(ff.svc.Ask(ctx, ask.ID))(t).State, domain.AskWithdrawn)
		equal(t, "candidate preserved", pending.ResultRef, recoveredMergeOID)
		equal(t, "waiting for observation", pending.State, domain.SideEffectOutcomeUnknown)
		equal(t, "delivery checks alone cannot confirm", ff.dossier(d.ID).State, domain.DossierDelivered)
		check(t, ff.svc.Sweep(ctx))
		assertOnlyOriginalMerge(t, ff, d.ID, req.RunID)
		report := ResolveSideEffectRequest{OpID: req.OpID, RunID: req.RunID, State: domain.SideEffectCommitted}
		if _, err := ff.svc.ResolveSideEffect(ctx, ff.nodeAct, report); err == nil {
			t.Fatal("accepted a landing without a commit")
		}
		report.ResultRef = recoveredMergeOID
		stale := report
		stale.RunID = "older-run"
		if _, err := ff.svc.ResolveSideEffect(ctx, ff.nodeAct, stale); !errors.Is(err, ErrStaleEpoch) {
			t.Fatalf("older run's observation: %v", err)
		}
		unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, report))(t)
		equal(t, "observed", unwrap(ff.db.tx.SideEffect(ctx, req.OpID))(t).State, domain.SideEffectCommitted)
		completeObservedMerge(t, ff, d, req)
	})
	t.Run("node read-back allows a completion receipt", func(t *testing.T) {
		ff, d, req, ask := loseMergeLease(t, false)
		ctx := t.Context()
		unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, ResolveSideEffectRequest{
			OpID: req.OpID, RunID: req.RunID, State: domain.SideEffectCommitted, ResultRef: recoveredMergeOID,
		}))(t)
		equal(t, "Ask withdrawn", unwrap(ff.svc.Ask(ctx, ask.ID))(t).State, domain.AskWithdrawn)
		completeObservedMerge(t, ff, d, req)
	})
	t.Run("unapplied merge is retried", func(t *testing.T) {
		ff, _, req, ask := loseMergeLease(t, false)
		ctx := t.Context()
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "resolved_not_applied"}))(t)
		check(t, ff.svc.Sweep(ctx))
		retry := pullRole(t, ff, domain.RunMerge)
		if retry.Run.ID == req.RunID {
			t.Fatal("expected a new merge run")
		}
		req.RunID, req.LeaseEpoch, req.LeaseNonce = retry.Run.ID, retry.Run.LeaseEpoch, retry.LeaseNonce
		equal(t, "retry fence allowed", unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t).Allowed, true)
	})
}

func completeObservedMerge(t *testing.T, ff *fleetFixture, d domain.Dossier, req CheckSideEffectRequest) {
	t.Helper()
	ctx := t.Context()
	next := pullRole(t, ff, domain.RunMerge)
	req.RunID, req.LeaseEpoch, req.LeaseNonce = next.Run.ID, next.Run.LeaseEpoch, next.LeaseNonce
	fence := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
	equal(t, "operation already committed", fence.SideEffect.State, domain.SideEffectCommitted)
	equal(t, "no second publication", fence.Allowed, false)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: next.Run.ID, LeaseEpoch: next.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)
	equal(t, "confirmed after receipt", ff.dossier(d.ID).State, domain.DossierConfirmed)
}

func assertOnlyOriginalMerge(t *testing.T, ff *fleetFixture, id, original domain.ID) {
	t.Helper()
	view := unwrap(ff.svc.DossierView(t.Context(), id))(t)
	for _, run := range view.Runs {
		if run.Role == domain.RunMerge && run.ID != original {
			t.Fatalf("unexpected second merge run: %s", run.ID)
		}
	}
}
