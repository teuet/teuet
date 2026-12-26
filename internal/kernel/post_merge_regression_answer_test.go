package kernel

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// regressedPostMergeFixture carries postMergeFixture's item through two post-merge probe failures
// in a row and returns the open regression Ask: L0 retries once, the second failure is the
// owner's to decide, and the merged item stays delivered throughout.
func regressedPostMergeFixture(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact, domain.Ask) {
	t.Helper()
	ff, d, commit := postMergeFixture(t)
	ctx := ff.t.Context()
	oid := strings.Repeat("a", 40)

	first := ff.leasePublishedVerifier(oid)
	ev1 := artifact(domain.ArtifactLog, "post-merge-regression-fail-1")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(first, commit, ev1, domain.VerificationFail)))(t)

	equal(t, "first failure keeps the item delivered", ff.dossier(d.ID).State, domain.DossierDelivered)
	second := ff.leasePublishedVerifier(oid)
	ev2 := artifact(domain.ArtifactLog, "post-merge-regression-fail-2")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(second, commit, ev2, domain.VerificationFail)))(t)

	d = ff.dossier(d.ID)
	equal(t, "still delivered after the regression is recorded", d.State, domain.DossierDelivered)

	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	var regression *domain.Ask
	for i, ask := range asks {
		if strings.HasPrefix(ask.RootCauseKey, "post_merge_regression:") && ask.State == domain.AskOpen {
			regression = &asks[i]
		}
	}
	if regression == nil {
		t.Fatalf("expected an open post-merge regression ask, got %+v", asks)
	}
	equal(t, "regression ask lets the owner decide on a fix-forward item", regression.Kind, domain.AskProductTradeoff)
	_, queued := countRunsByRole(t, &ff.db.tx, d.ID, domain.RunVerifier)
	equal(t, "no third verifier queued", queued, 0)
	return ff, d, commit, *regression
}

// TestPostMergeRegressionNoActionConfirms proves requirement 1: no_action records an audited
// disposition of the failed post-merge evidence, and acceptance is re-evaluated so the item --
// whose only other required evidence already passed -- reaches confirmed.
func TestPostMergeRegressionNoActionConfirms(t *testing.T) {
	ff, d, _, ask := regressedPostMergeFixture(t)
	ctx := ff.t.Context()

	answered := unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "no_action"}))(t)
	equal(t, "ask answered", answered.State, domain.AskAnswered)
	equal(t, "answer option recorded", *answered.AnswerOption, "no_action")

	d = ff.dossier(d.ID)
	equal(t, "no_action disposes the regression and the item confirms", d.State, domain.DossierConfirmed)
}

// TestPostMergeRegressionRejectsFileFixForward proves file_fix_forward is removed: a post-merge
// regression Ask only offers rerun_check and no_action, and never creates a follow-up item.
func TestRevisedGoalDoesNotWaitOnPriorDeliveryRegression(t *testing.T) {
	for _, state := range []domain.AskState{domain.AskOpen, domain.AskTimedOut} {
		t.Run(string(state), func(t *testing.T) {
			ff, d, _, ask := regressedPostMergeFixture(t)
			ctx := t.Context()
			if state == domain.AskTimedOut {
				ff.clock.at = ask.Deadline.Add(time.Second)
				check(t, ff.svc.Sweep(ctx))
				equal(t, "question timed out", unwrap(ff.svc.Ask(ctx, ask.ID))(t).State, state)
				d = ff.dossier(d.ID)
			}
			before := unwrap(ff.db.tx.ProbeResults(ctx, d.ID))(t)
			ff.svc.(*service).steering = steer.New(ff.ids)
			result := unwrap(ff.svc.ApplySteer(ctx, owner, steer.Request{
				DossierID: d.ID, BaseRev: &d.Rev, Scope: domain.SteerGoalAcceptance, Kind: domain.SteerStateMutating,
				Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Fix the failure in the merged delivery"}},
			}))(t)
			equal(t, "new goal applied", result.Outcome, steer.Applied)
			next := ff.dossier(d.ID)
			equal(t, "new intent revision", next.Intent.Rev, d.Intent.Rev+1)
			equal(t, "checks carried forward", slices.Equal(next.Intent.Acceptance, d.Intent.Acceptance), true)
			old := unwrap(ff.svc.Ask(ctx, ask.ID))(t)
			equal(t, "old question withdrawn", old.State, domain.AskWithdrawn)
			equal(t, "failure evidence retained", slices.EqualFunc(unwrap(ff.db.tx.ProbeResults(ctx, d.ID))(t), before,
				func(a, b domain.ProbeResult) bool { return a.ID == b.ID && a.Result == b.Result }), true)
			rows := unwrap(ff.svc.Audit(ctx, store.AuditFilter{EntityID: &ask.ID, Kinds: []domain.EventKind{domain.EventAskWithdrawn}}))(t)
			equal(t, "one withdrawal recorded", len(rows), 1)
			equal(t, "withdrawal reason", rows[0].Detail.ReasonCode, "obsolete")

			check(t, ff.svc.Sweep(ctx))
			lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if lease.Run == nil || lease.Run.Role != domain.RunWorker {
				t.Fatalf("lease after goal revision = %+v, want a worker run", lease.Run)
			}
			equal(t, "worker intent revision", lease.Run.IntentRev, next.Intent.Rev)
		})
	}
}

func TestPostMergeRegressionRejectsFileFixForward(t *testing.T) {
	ff, _, _, ask := regressedPostMergeFixture(t)
	ctx := ff.t.Context()

	equal(t, "options exclude file_fix_forward", len(ask.Options), 2)
	_, err := ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "file_fix_forward"})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("file_fix_forward err = %v, want ErrInvalid", err)
	}
	equal(t, "no follow-up item created", len(ff.db.tx.dossiers), 1)
}

// TestPostMergeRegressionAnswerAudited proves requirement 3: answering a post_merge_regression
// Ask records an audited event in the same transaction as the state change it causes (K3). The
// Ask's own ask.answered event and the kernel's post_merge_regression disposition event must
// carry the same commit timestamp, which only happens when both are appended inside the same
// write() transaction.
func TestPostMergeRegressionAnswerAudited(t *testing.T) {
	ff, d, _, ask := regressedPostMergeFixture(t)
	ctx := ff.t.Context()

	// Advance the clock so this answer's commit timestamp is distinguishable from anything
	// already on the ledger.
	ff.clock.at = ff.clock.at.Add(time.Hour)

	unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "no_action"}))(t)

	rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID,
		Kinds:     []domain.EventKind{domain.EventAskAnswered, domain.EventPostMergeRegressionDisposed},
	}))(t)

	var answeredAt, disposedAt *domain.AuditRow
	for i, ev := range rows {
		switch ev.Kind {
		case domain.EventAskAnswered:
			if ev.EntityID == ask.ID {
				answeredAt = &rows[i]
			}
		case domain.EventPostMergeRegressionDisposed:
			disposedAt = &rows[i]
		}
	}
	if answeredAt == nil {
		t.Fatalf("no ask.answered event found for %s: %+v", ask.ID, rows)
	}
	if disposedAt == nil {
		t.Fatalf("no post_merge_regression_disposed event found: %+v", rows)
	}
	equal(t, "disposed event names the answered ask's root cause", disposedAt.Detail.ReasonCode, ask.RootCauseKey)
	if !answeredAt.At.Equal(disposedAt.At) {
		t.Fatalf("ask.answered at %v, post_merge_regression_disposed at %v: not the same transaction",
			answeredAt.At, disposedAt.At)
	}
	equal(t, "both committed at the new clock time", answeredAt.At.Equal(ff.clock.at), true)
}

// TestPostMergeRegressionCanBeRerun proves rerun_check records no disposition and queues a
// verification of the merged delivery: a pass confirms the item, another failure opens a new
// Ask. The owner's L3 may choose it with its own token, and nothing else.
func TestPostMergeRegressionCanBeRerun(t *testing.T) {
	rerun := func(t *testing.T, result domain.VerificationResult) (*fleetFixture, domain.Dossier, domain.Ask) {
		ff, d, commit, ask := regressedPostMergeFixture(t)
		ctx := ff.t.Context()
		unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "rerun_check"}))(t)
		rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{
			DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventPostMergeRegressionDisposed},
		}))(t)
		equal(t, "rerun_check records no disposition", len(rows), 0)
		equal(t, "the item stays delivered until the rerun reports", ff.dossier(d.ID).State, domain.DossierDelivered)

		lease := ff.leasePublishedVerifier(strings.Repeat("a", 40))
		evidence := artifact(domain.ArtifactLog, "post-merge-regression-rerun-"+string(result))
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(lease, commit, evidence, result)))(t)
		return ff, ff.dossier(d.ID), ask
	}

	t.Run("pass confirms the item", func(t *testing.T) {
		_, d, _ := rerun(t, domain.VerificationPass)
		equal(t, "a passing rerun confirms the item", d.State, domain.DossierConfirmed)
	})

	t.Run("failure opens a new Ask", func(t *testing.T) {
		ff, d, first := rerun(t, domain.VerificationFail)
		equal(t, "a failing rerun keeps the item delivered", d.State, domain.DossierDelivered)
		var open []domain.Ask
		for _, ask := range unwrap(ff.db.tx.Asks(ff.t.Context(), &d.ID))(t) {
			if strings.HasPrefix(ask.RootCauseKey, "post_merge_regression:") && ask.State == domain.AskOpen {
				open = append(open, ask)
			}
		}
		equal(t, "one new open regression Ask", len(open), 1)
		if open[0].ID == first.ID || open[0].RootCauseKey == first.RootCauseKey {
			t.Fatalf("new Ask %+v repeats the answered one %+v", open[0], first)
		}
		equal(t, "rerun_check is the first option", open[0].Options[0], "rerun_check")
	})

	t.Run("owner L3 may only rerun", func(t *testing.T) {
		ff, d, _, ask := regressedPostMergeFixture(t)
		ctx := ff.t.Context()
		aliceL3 := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
		bobL3 := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
		put(&ff.db.tx.tokens, "tok-alice", domain.PrincipalToken{ID: "tok-alice", Principal: aliceL3, Owner: owner.ID, CreatedAt: ff.clock.at})
		put(&ff.db.tx.tokens, "tok-bob", domain.PrincipalToken{ID: "tok-bob", Principal: bobL3, Owner: "bob", CreatedAt: ff.clock.at})
		other := domain.Ask{
			ID: "ask-other", Kind: domain.AskProductTradeoff, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: "other", Question: "q", Options: []string{"rerun_check", "no_action"},
			Deadline: ff.clock.at.Add(time.Hour), State: domain.AskOpen, OpenedAt: ff.clock.at,
		}
		put(&ff.db.tx.asks, other.ID, other)

		refused := func(actor domain.Principal, id domain.ID, option string) {
			t.Helper()
			_, err := ff.svc.AnswerAsk(ctx, actor, AskAnswer{AskID: id, Option: option})
			if !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s answering %s with %s: err = %v, want forbidden", actor.ID, id, option, err)
			}
		}
		refused(aliceL3, ask.ID, "no_action")
		refused(aliceL3, ask.ID, "no_action")
		refused(aliceL3, other.ID, "rerun_check")
		refused(bobL3, ask.ID, "rerun_check")

		answered := unwrap(ff.svc.AnswerAsk(ctx, aliceL3, AskAnswer{AskID: ask.ID, Option: "rerun_check"}))(t)
		equal(t, "ask answered by the owner's L3", answered.State, domain.AskAnswered)
	})
}
