package kernel

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// TestSubmittedChange follows one external change through L0 alone: the wait, who may report
// it, the deadline, and the withdrawal after a cancel.
func TestSubmittedChange(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	const target = "example.invalid/alice/project:main"
	ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Rev: 1, PublishTo: "fake=" + target}}
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	commit := artifact(domain.ArtifactCommit, "alice's delivery")
	d.State, d.Delivery = domain.DossierDelivered, &domain.Delivery{ArtifactSHA256: commit.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
	put(&ff.db.tx.dossiers, d.ID, d)
	run := domain.Run{
		ID: "merge-1", DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID, LeaseEpoch: 1,
		LeaseNonceHash: dispatch.LeaseNonceHash("nonce"), IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, run.ID, run)
	leased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID, ff.clock.at)
	leased.Detail.ArtifactHashes = []domain.Hash{commit.SHA256}
	check(t, ff.db.tx.AppendEvent(ctx, leased))
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{
		OpID: op, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target,
		Irreversible: true, State: domain.SideEffectRequested, RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at,
		LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID,
	})
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: op, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: "nonce", State: domain.SideEffectSubmitted, ResultRef: "change-1",
	}))(t)
	run.EndedAt, run.Outcome = &ff.clock.at, ptr(domain.RunSucceeded)
	put(&ff.db.tx.runs, run.ID, run)

	listed := func() []ExternalChange {
		return unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t).External
	}
	asks := func(topic string) int {
		return len(slices.DeleteFunc(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t), func(ask domain.Ask) bool {
			return ask.State == domain.AskWithdrawn || !strings.HasSuffix(ask.RootCauseKey, topic)
		}))
	}
	want := ExternalChange{
		OpID: op, RunID: run.ID, RepoID: "repo-1", PublishTo: "fake=" + target, LocalRef: "refs/heads/main",
		DeliverySHA256: commit.SHA256, ExternalRef: "change-1",
	}
	if got := listed(); len(got) != 1 || got[0] != want {
		t.Fatalf("listed changes = %+v, want %+v", got, want)
	}

	report := ResolveSideEffectRequest{OpID: op, RunID: run.ID, State: domain.SideEffectSubmitted, ResultRef: "change-1"}
	events := len(ff.db.tx.events)
	unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, report))(t)
	stale := report
	stale.RunID = "merge-0"
	if _, err := ff.svc.ResolveSideEffect(ctx, ff.nodeAct, stale); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("report for another run = %v", err)
	}
	if _, err := ff.svc.ResolveSideEffect(ctx, owner, ResolveSideEffectRequest{OpID: op, State: domain.SideEffectCommitted}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a person settled a submitted change: %v", err)
	}
	equal(t, "events after answers that change nothing", len(ff.db.tx.events), events)

	ff.clock.at = ff.clock.at.Add(8 * 24 * time.Hour)
	for range 2 {
		check(t, ff.svc.Sweep(ctx))
	}
	equal(t, "item past the inactivity period", ff.dossier(d.ID).State, domain.DossierDelivered)
	equal(t, "wait", ff.dossier(d.ID).WaitingOn, domain.WaitExternal)
	equal(t, "deadline questions", asks(":deadline"), 1)

	ff.steer(ff.dossier(d.ID), domain.SteerCancel, domain.SteerPayload{})
	if got := listed(); len(got) != 1 || !got[0].Withdraw {
		t.Fatalf("changes after the cancel = %+v, want one to withdraw", got)
	}
	report.Reason = merge.ReasonWithdrawUnsupported
	for range 2 {
		unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, report))(t)
	}
	equal(t, "questions to close the change", asks(":close"), 1)
	report.State, report.Reason = domain.SideEffectFenceRejected, merge.ReasonExternalClosed+": bob closed it"
	equal(t, "reason", unwrap(ff.svc.ResolveSideEffect(ctx, ff.nodeAct, report))(t).Reason, merge.ReasonExternalWithdrawn)
	equal(t, "questions after the end", asks(""), 0)
	equal(t, "listed changes after the end", len(listed()), 0)
}
