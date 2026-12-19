package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// regressedPostMergeFixture carries postMergeFixture's dossier through two post-merge probe
// failures in a row, exactly as TestPostMergeProbeFailureRetriesOnceThenRecordsRegression does,
// and returns the open post_merge_regression Ask that leaves the owner no consequence to choose
// (ask.go's answerL3Hold has no case for it on current main).
func regressedPostMergeFixture(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact, domain.Ask) {
	t.Helper()
	ff, d, commit := postMergeFixture(t)
	ctx := ff.t.Context()
	oid := strings.Repeat("a", 40)

	first := ff.leasePublishedVerifier(oid)
	ev1 := artifact(domain.ArtifactLog, "post-merge-regression-fail-1")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(first, commit, ev1, domain.VerificationFail)))(t)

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
	return ff, d, commit, *regression
}

// TestPostMergeRegressionNoActionConfirms proves requirement 1: no_action records an audited
// disposition of the failed post-merge evidence, and acceptance is re-evaluated so the item --
// whose only other required evidence already passed -- reaches confirmed. Before this fix,
// answerL3Hold had no case for a post_merge_regression Ask: the failed probe stayed pending
// forever and the item never left delivered.
func TestPostMergeRegressionNoActionConfirms(t *testing.T) {
	ff, d, _, ask := regressedPostMergeFixture(t)
	ctx := ff.t.Context()

	answered := unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "no_action"}))(t)
	equal(t, "ask answered", answered.State, domain.AskAnswered)
	equal(t, "answer option recorded", *answered.AnswerOption, "no_action")

	d = ff.dossier(d.ID)
	equal(t, "no_action disposes the regression and the item confirms", d.State, domain.DossierConfirmed)
}

// TestPostMergeRegressionFixForwardFilesOneItem proves requirement 2: file_fix_forward creates
// one follow-up work item under the same KR, depending on nothing, naming the failing check and
// its evidence, and the original item confirms (the merge stands; the regression is tracked by
// the new item). Answering the same Ask twice must still create only one item.
func TestPostMergeRegressionFixForwardFilesOneItem(t *testing.T) {
	ff, d, _, ask := regressedPostMergeFixture(t)
	ctx := ff.t.Context()

	before := len(ff.db.tx.dossiers)

	answered := unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "file_fix_forward"}))(t)
	equal(t, "ask answered", answered.State, domain.AskAnswered)

	// Answering the same Ask a second time (same request) must not file a second item.
	unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "file_fix_forward"}))(t)

	after := len(ff.db.tx.dossiers)
	equal(t, "exactly one follow-up work item filed", after-before, 1)

	var followUp domain.Dossier
	found := 0
	for _, dd := range ff.db.tx.dossiers {
		if dd.ID != d.ID {
			followUp = dd
			found++
		}
	}
	equal(t, "exactly one new dossier", found, 1)
	equal(t, "follow-up filed under the same KR", followUp.KRID, d.KRID)
	equal(t, "follow-up depends on nothing", len(followUp.DependsOn), 0)
	if !strings.Contains(followUp.Intent.Goal, "probe-1") {
		t.Fatalf("follow-up goal = %q, want it to name the failing check probe-1", followUp.Intent.Goal)
	}

	d = ff.dossier(d.ID)
	equal(t, "the original item confirms; the merge stands", d.State, domain.DossierConfirmed)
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
