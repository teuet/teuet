package kernel

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// TestReworkDeliveryQueuesReviewerNotVerifier: a dossier whose history already contains one
// genuine merge-conflict rebase rework (changed nothing outside the conflicting hunks, so that
// rework itself needed no fresh reviewer) must still get a reviewer for a later, unrelated
// rework that happens to touch the same paths. reworkRebaseKeepsReviewer must match the run
// that produced the *current* delivery, not any earlier rebase rework in this intent revision,
// or acceptance waits on a reviewer nothing ever queues (dossier goal). The pre-merge verifier
// is queued alongside it, concurrently, since the required probe has not passed yet either
// (dossier goal: review and the pre-merge verifier run concurrently).
func TestReworkDeliveryQueuesReviewerNotVerifier(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/a.go"}}}
	draft.Intent.Acceptance = []domain.Check{
		{ID: "chk-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	changedPathsEvent := func(runID domain.ID, paths []string) domain.AuditRow {
		raw, err := json.Marshal(paths)
		check(t, err)
		return domain.AuditRow{
			EventID: ff.ids.NewID(), Kind: domain.EventRunCompleted, EntityKind: domain.EntityRun,
			EntityID: runID, DossierID: &d.ID, Actor: ff.nodeAct, At: ff.clock.at,
			Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: dispatch.ChangedPathsField, After: raw}}},
		}
	}

	// Round 0: the delivery a later, genuine merge-conflict rebase replaced.
	predecessor := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev,
		Outcome: ptr(domain.RunSucceeded), EndedAt: ptr(ff.clock.at), StartedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, predecessor.ID, predecessor)
	ff.db.tx.events = append(ff.db.tx.events, changedPathsEvent(predecessor.ID, []string{"pkg/a.go"}))

	// Round 1: a genuine merge-conflict rebase rework of that delivery -- identical changed
	// paths, exactly the case reworkRebaseKeepsReviewer is meant to excuse from review.
	rebase := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev,
		Provenance: ptr(domain.RunFromRework), Outcome: ptr(domain.RunSucceeded), EndedAt: ptr(ff.clock.at), StartedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, rebase.ID, rebase)
	ff.db.tx.events = append(ff.db.tx.events, changedPathsEvent(rebase.ID, []string{"pkg/a.go"}))

	// Round 2: an ordinary, unrelated rework (e.g. an L2-guided fix, queued from_scheduled, not
	// from_rework) that happens to touch the same paths. This is the delivery under test.
	d = ff.dossier(d.ID)
	d.State, d.WaitingOn = domain.DossierRunning, domain.WaitNone
	put(&ff.db.tx.dossiers, d.ID, d)
	worker := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake", NodeID: ff.node.ID,
		LeaseEpoch: 1, RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: d.PolicyPackVer,
		IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, worker.ID, worker)

	req := receipt(worker, artifact(domain.ArtifactCommit, "new-fix"))
	req.ChangedPaths = []string{"pkg/a.go"}
	unwrap(ff.svc.RecordReceipt(ctx, actorFor(worker), req))(t)

	var queuedRoles []domain.RunRole
	for _, run := range ff.db.tx.runs {
		if run.DossierID != nil && *run.DossierID == d.ID && run.LeaseEpoch == 0 && run.EndedAt == nil {
			queuedRoles = append(queuedRoles, run.Role)
		}
	}
	hasReviewer := slices.Contains(queuedRoles, domain.RunReviewer)
	hasVerifier := slices.Contains(queuedRoles, domain.RunVerifier)
	if len(queuedRoles) != 2 || !hasReviewer || !hasVerifier {
		t.Fatalf("queued roles for the new delivery = %v, want exactly [reviewer verifier]", queuedRoles)
	}
}
