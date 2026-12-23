package kernel

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// manifestOf is the delivery artifact of these commits for repo-1 and repo-2.
func manifestOf(commits ...domain.Artifact) (domain.Artifact, []domain.RepositoryDelivery) {
	repos := []domain.RepositoryDelivery{{RepoID: "repo-1", CommitSHA256: commits[0].SHA256}, {RepoID: "repo-2", CommitSHA256: commits[1].SHA256}}
	out := artifact(domain.ArtifactCommit, "")
	out.SHA256 = domain.SHA256Hex(plugin.DeliveryManifest(repos))
	out.CASRef = "cas:sha256:" + string(out.SHA256)
	return out, repos
}

// deliverSeveral records a multi-repo worker delivery of repos, whose required check passed.
func (ff *fleetFixture) deliverSeveral(d domain.Dossier, manifest domain.Artifact, repos []domain.RepositoryDelivery, approved bool) domain.Dossier {
	ff.t.Helper()
	ctx := ff.t.Context()
	d.State, d.Delivery = domain.DossierDelivered, &domain.Delivery{ArtifactSHA256: manifest.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
	d.Intent.Acceptance = []domain.Check{{ID: "check-1", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}}
	put(&ff.db.tx.dossiers, d.ID, d)
	raw := unwrap(json.Marshal(repos))(ff.t)
	done := processorEvent(ff.ids, domain.EventRunCompleted, domain.EntityRun, "worker", &d.ID, ff.clock.at)
	done.Detail.ArtifactHashes, done.Detail.Changes = []domain.Hash{manifest.SHA256}, []domain.FieldChange{
		{Field: dispatch.RepoDeliveriesField, After: raw}, {Field: dispatch.FileStatsField, After: json.RawMessage(`[{"path":"a.go","added":1}]`)}}
	check(ff.t, ff.db.tx.AppendEvent(ctx, done))
	delivered := processorEvent(ff.ids, domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID, ff.clock.at)
	delivered.Detail.ReasonCode, delivered.Detail.ArtifactHashes = "run_receipt", []domain.Hash{manifest.SHA256}
	check(ff.t, ff.db.tx.AppendEvent(ctx, delivered))
	probe := domain.ProbeResult{
		ID: ff.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, DeliverySHA256: manifest.SHA256,
		CheckID: "check-1", RunID: "run-1", Result: domain.VerificationPass, RecordedAt: ff.clock.at,
	}
	ff.db.tx.probes = append(ff.db.tx.probes, probe)
	check(ff.t, ff.db.tx.AppendEvent(ctx, processorEvent(ff.ids, domain.EventProbeRecorded, domain.EntityProbe, probe.ID, &d.ID, ff.clock.at)))
	if approved {
		revRun := domain.Run{
			ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunReviewer, Runtime: "claude", NodeID: ff.node.ID,
			LeaseEpoch: 1, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at, EndedAt: ptr(ff.clock.at), Outcome: ptr(domain.RunSucceeded),
		}
		put(&ff.db.tx.runs, revRun.ID, revRun)
		leased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, revRun.ID, &d.ID, ff.clock.at)
		leased.Detail.ArtifactHashes = []domain.Hash{manifest.SHA256}
		check(ff.t, ff.db.tx.AppendEvent(ctx, leased))
		v := domain.Verdict{
			ID: ff.ids.NewID(), DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: manifest.SHA256,
			Principal: domain.Principal{ID: revRun.ID, Kind: domain.PrincipalRun}, Provenance: domain.VerdictAgent,
			Decision: domain.DecisionApprove, IdempotencyKey: dispatch.ReviewDispositionKey(revRun), CreatedAt: ff.clock.at,
		}
		ff.db.tx.verdicts = append(ff.db.tx.verdicts, v)
		ev := processorEvent(ff.ids, domain.EventVerdictRecorded, domain.EntityVerdict, v.ID, &d.ID, ff.clock.at)
		ev.Detail.ReasonCode = dispatch.ReviewDispositionCode
		ev.Detail.RelatedIDs = []domain.ID{revRun.ID}
		ev.Detail.ArtifactHashes = []domain.Hash{manifest.SHA256, manifest.SHA256}
		check(ff.t, ff.db.tx.AppendEvent(ctx, ev))
	}
	return d
}

// TestSeveralRepositoriesChangedOutside: the first of two repositories lands with other content.
// Only its entry changes, the new manifest owes a review and its checks before the second starts,
// and what landed is final from then on.
func TestSeveralRepositoriesChangedOutside(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	const first, second = "example.invalid/alice/project:main", "example.invalid/bob/project:main"
	entry := func(to string) []domain.PublicationTarget {
		return []domain.PublicationTarget{{Branch: "refs/heads/main", PublishTo: "fake=" + to}}
	}
	ff.db.tx.repositories = []domain.Repository{
		{ID: "repo-1", Root: "/alice/project", Rev: 1, Targets: entry(first)}, {ID: "repo-2", Root: "/bob/project", Rev: 1, Targets: entry(second)}}
	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	alice, bob, edited := artifact(domain.ArtifactCommit, "alice"), artifact(domain.ArtifactCommit, "bob"), artifact(domain.ArtifactCommit, "edited outside")
	old, repos := manifestOf(alice, bob)
	d = ff.deliverSeveral(d, old, repos, true)
	expires := ff.clock.at.Add(dispatch.LeaseTTL)
	run := domain.Run{ID: "merge-1", DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID, LeaseEpoch: 1, LeaseExpiresAt: &expires,
		LeaseNonceHash: dispatch.LeaseNonceHash("nonce"), IntentRev: d.Intent.Rev, PolicyPackVer: d.PolicyPackVer, StartedAt: ff.clock.at}
	put(&ff.db.tx.runs, run.ID, run)
	lease := func() {
		leased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID, ff.clock.at)
		leased.Detail.ArtifactHashes = []domain.Hash{ff.dossier(d.ID).Delivery.ArtifactSHA256}
		check(t, ff.db.tx.AppendEvent(ctx, leased))
	}
	lease()
	permit := func(target string) CheckSideEffectResult {
		return unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, CheckSideEffectRequest{DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: "nonce",
			IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: target}))(t)
	}
	equal(t, "the second before the first", permit(second).Reason, "earlier_repository_not_landed")
	if res := permit(first); !res.Allowed {
		t.Fatalf("first publication refused: %s", res.Reason)
	}
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, first)
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: op, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: "nonce", State: domain.SideEffectSubmitted, ResultRef: "change-1"}))(t)
	listed := unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t).External
	equal(t, "listed changes", len(listed), 1)
	equal(t, "content to compare with", listed[0].DeliverySHA256, alice.SHA256)
	equal(t, "entries", listed[0].Manifest, string(unwrap(json.Marshal(repos))(t)))

	landed := strings.Repeat("a", 40)
	report := func(commits ...domain.Artifact) error {
		manifest, entries := manifestOf(commits...)
		_, err := ff.svc.ResolveSideEffect(ctx, ff.nodeAct, ResolveSideEffectRequest{OpID: op, RunID: run.ID, State: domain.SideEffectCommitted, ResultRef: landed,
			ObservedArtifact: &manifest, ObservedFiles: commits, RepoDeliveries: entries})
		return err
	}
	if err := report(edited, artifact(domain.ArtifactCommit, "not bob")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a report that changes the second entry = %v, want invalid", err)
	}
	check(t, report(edited, bob))
	next, _ := manifestOf(edited, bob)
	d = ff.dossier(d.ID)
	equal(t, "delivery", d.Delivery.ArtifactSHA256, next.SHA256)
	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	if want := []domain.RepositoryPublication{{RepoID: "repo-1", Name: "project", State: "landed", Ref: landed}, {RepoID: "repo-2", Name: "project", State: "not_started"}}; !slices.Equal(view.Repositories, want) {
		t.Fatalf("repositories = %+v, want %+v", view.Repositories, want)
	}
	equal(t, "review queued", slices.ContainsFunc(view.Runs, func(r domain.Run) bool { return r.Role == domain.RunReviewer && r.EndedAt == nil }), true)
	review := unwrap(dispatch.DeliveryReview(ctx, &ff.db.tx, d))(t)
	equal(t, "cleared", review.Cleared, false)
	equal(t, "old checks count", unwrap(dispatch.MutationAllowsMerge(ctx, &ff.db.tx, d))(t), false)
	lease()
	equal(t, "the second before the review", permit(second).Reason, "delivery_review_not_cleared")

	// A small rework of the second repository repeats content nobody approved: still reviewed.
	fixed := artifact(domain.ArtifactCommit, "bob's correction")
	rework, entries := manifestOf(edited, fixed)
	d = ff.deliverSeveral(d, rework, entries, false)
	equal(t, "rework cleared by its size", unwrap(dispatch.DeliveryReview(ctx, &ff.db.tx, d))(t).Cleared, false)

	c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: l0, at: ff.clock.at}
	final := unwrap(c.landedEntries(d))(t)
	accept := func(commits ...domain.Artifact) error {
		manifest, entries := manifestOf(commits...)
		return validateRepositoryDelivery(d, entries, receiptEvidence{delivery: &manifest.SHA256, artifacts: map[domain.Hash]domain.Artifact{
			manifest.SHA256: manifest, commits[1].SHA256: commits[1], alice.SHA256: alice}}, final)
	}
	check(t, accept(edited, bob))
	if err := accept(alice, bob); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "repo-1") {
		t.Fatalf("a manifest that changes a landed entry = %v, want it refused", err)
	}
	if _, err := c.setTargets(ff.db.tx.repositories[0], entry("example.invalid/alice/other:main")); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("moving the target of a landed repository = %v, want a conflict", err)
	}

	// Even after both repositories landed, another round can queue a worker without a no-new-test hold.
	other := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, second)
	put(&ff.db.tx.sideEffects, other, domain.SideEffect{OpID: other, DossierID: d.ID, RunID: run.ID, IntentRev: d.Intent.Rev, Action: domain.ActionMerge,
		Target: second, State: domain.SideEffectCommitted, ResultRef: strings.Repeat("b", 40), RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at})
	res := unwrap(c.enqueueRun(&d, dispatch.EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker}))(t)
	equal(t, "worker queued", res.Queued, true)
	equal(t, "not held on L3", ff.dossier(d.ID).WaitingOn, domain.WaitNone)
}
