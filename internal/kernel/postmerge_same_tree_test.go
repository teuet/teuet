package kernel

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

func TestPostMergeVerifierSkippedOnSameTree(t *testing.T) {
	const gitOID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name      string
		published string
		mutation  bool
		opaque    bool
		tree      string
		wantSkip  bool
	}{
		{name: "fast-forward", published: gitOID, wantSkip: true},
		{name: "replayed", published: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		{name: "missing commit mapping", published: gitOID, opaque: true},
		{name: "mutation", published: gitOID, mutation: true},
		{name: "same replay tree with a different commit", published: strings.Repeat("b", 40), tree: strings.Repeat("c", 40), wantSkip: true},
		{name: "changed tree after replay", published: gitOID, tree: strings.Repeat("d", 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPostMergeVerifier(t, gitOID, tc.published, tc.tree, tc.mutation, tc.opaque, tc.wantSkip)
		})
	}
}

func checkPostMergeVerifier(t *testing.T, gitOID, published, publishedTree string, mutation, opaque, wantSkip bool) {
	t.Helper()
	ff := newFleetFixture(t)
	ctx := t.Context()
	draft := ff.repoDraft()
	draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
	if mutation {
		draft.Intent.Acceptance = append(draft.Intent.Acceptance, domain.Check{
			ID: "mutation", Kind: domain.CheckMutation, Required: true,
			Spec: `{"command":"go test ./...","assertion":"boom"}`,
		})
	}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	check(t, ff.svc.Sweep(ctx))
	worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	commit := artifact(domain.ArtifactCommit, "opaque delivery")
	if !opaque {
		commit = unwrap(plugin.PutCommit(t.TempDir(), gitOID))(t)
	}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)

	ff.passReview()

	verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "pre-merge verifier role", verifier.Run.Role, domain.RunVerifier)
	evidence := artifact(domain.ArtifactLog, "pre-merge-probe-pass")
	verified := RunReceipt{
		RunID: verifier.Run.ID, LeaseEpoch: verifier.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence},
		Probes: []ProbeEvidence{{
			DeliverySHA256: commit.SHA256, CheckID: "probe-1", EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
		}},
	}
	if mutation {
		verified.Probes = append(verified.Probes, ProbeEvidence{
			DeliverySHA256: commit.SHA256, CheckID: "mutation", EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
		})
	}
	testedTree, testedBase := strings.Repeat("c", 40), strings.Repeat("e", 40)
	if publishedTree != "" {
		verified.Probes[0].TestedCommit = strings.Repeat("f", 40)
		verified.Probes[0].ReplayBasis = map[domain.ID]domain.ReplayBasis{"repo-1": {Tree: testedTree, Base: testedBase}}
	}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, verified))(t)
	if publishedTree != "" {
		rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}}))(t)
		var basis map[domain.ID]domain.ReplayBasis
		for _, change := range rows[0].Detail.Changes {
			if change.Field == domain.ReplayBasisField {
				check(t, json.Unmarshal(change.After, &basis))
			}
		}
		equal(t, "tree and target tip recorded", basis["repo-1"], domain.ReplayBasis{Tree: testedTree, Base: testedBase})
	}

	mergeLease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "merge role", mergeLease.Run.Role, domain.RunMerge)

	opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	fence := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, CheckSideEffectRequest{
		OpID: opID, DossierID: d.ID, RunID: mergeLease.Run.ID, LeaseEpoch: mergeLease.Run.LeaseEpoch, LeaseNonce: mergeLease.LeaseNonce,
		IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: "refs/heads/main",
		Publish: &MergeRefUpdate{RepoID: "repo-1", NewOID: published, TreeOID: publishedTree},
	}))(t)
	equal(t, "merge fence allowed", fence.Allowed, true)
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: opID, RunID: mergeLease.Run.ID, LeaseEpoch: mergeLease.Run.LeaseEpoch, LeaseNonce: mergeLease.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: published,
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: mergeLease.Run.ID, LeaseEpoch: mergeLease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
	}))(t)

	verifiers := 0
	for _, run := range ff.db.tx.runs {
		if run.Role == domain.RunVerifier {
			verifiers++
		}
	}
	after := ff.dossier(d.ID)
	if !wantSkip {
		equal(t, "waits for post-merge verification", after.State, domain.DossierDelivered)
		equal(t, "verifier runs", verifiers, 2)
		return
	}
	equal(t, "verifier runs", verifiers, 1)
	equal(t, "confirms without a post-merge verifier", after.State, domain.DossierConfirmed)

	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	if len(view.CurrentProbes) != 1 || view.CurrentProbes[0].RunID != verifier.Run.ID {
		t.Fatalf("same published tree must keep its pre-merge probe: %+v", view.CurrentProbes)
	}

	rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDossierTouched}}))(t)
	found := false
	for _, row := range rows {
		if row.Detail.ReasonCode == reasonPostMergeVerifierSkippedSameTree {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a noted %q decision, got rows = %+v", reasonPostMergeVerifierSkippedSameTree, rows)
	}
}
