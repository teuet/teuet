package kernel

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// TestPostMergeVerifierRunsOnlyDeliveryLegOfFailOnBase covers requirement 1 of the dossier
// goal: post-merge, a fail_on_base probe runs only the delivery leg (the base leg was proven
// before merge on the same artifact and is recorded there); its result alone decides the
// post-merge check. The old behaviour -- guessing no base means nothing can be proven -- made
// this Inconclusive forever once a dossier merged before its pre-publish tip was recorded
// (SPEC §3.4, K7).
func TestPostMergeVerifierRunsOnlyDeliveryLegOfFailOnBase(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := merge.RunGit(t.Context(), repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	git("init", "-b", "main")
	write("README.md", "base\n")
	git("add", "-A")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "base")
	write("README.md", "delivery\n")
	write("fixed.txt", "fixed\n")
	git("add", "-A")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "delivery")

	casRoot := t.TempDir()
	result, err := plugin.NewCommandVerifier(casRoot).Verify(t.Context(), plugin.VerifyRequest{
		Check:    domain.Check{Kind: domain.CheckProbe, Required: true, Spec: `test -f fixed.txt`, FailOnBase: true},
		Worktree: repo, // BaseOID intentionally empty: a post-merge run with no recorded base
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Result != domain.VerificationPass {
		t.Fatalf("post-merge fail_on_base result = %v, want pass from the delivery leg alone", result.Result)
	}
}

// TestPostMergeMissingBaseNeverHoldsNode covers requirement 2 of the dossier goal: a post-merge
// inconclusive caused only by a missing base never becomes an environment hold, and a dossier
// already held for that reason releases on the next sweep and proceeds to confirmation once the
// delivery leg passes.
func TestPostMergeMissingBaseNeverHoldsNode(t *testing.T) {
	t.Run("repeated inconclusive rounds never escalate to a node hold", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		draft := ff.draft()
		draft.Weight = domain.WeightLight
		draft.Intent.Acceptance = []domain.Check{
			{ID: "check", Kind: domain.CheckProbe, Spec: "go build ./...", Required: true, FailOnBase: true},
		}
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, artifact(domain.ArtifactCommit, "work"))))(t)
		for _, ask := range unwrap(ff.db.tx.Asks(ctx, &d.ID))(t) {
			unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "acknowledge"}))(t)
		}

		inconclusive := func() {
			lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			equal(t, "leased role", lease.Run.Role, domain.RunVerifier)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(*lease.Run, ff.dossier(d.ID), domain.VerificationInconclusive)))(t)
		}
		advance := func(by time.Duration) {
			ff.clock.at = ff.clock.at.Add(by)
			check(t, ff.svc.Sweep(ctx))
		}
		verifiers := func() int {
			n := 0
			for _, run := range unwrap(ff.svc.DossierView(ctx, d.ID))(t).Runs {
				if run.Role == domain.RunVerifier {
					n++
				}
			}
			return n
		}

		unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID, Build: "old"}))(t)
		for round, backoff := range environmentRetryBackoff {
			inconclusive()
			equal(t, "never held on the node", ff.dossier(d.ID).WaitingOn == domain.WaitNode, false)
			if round < len(environmentRetryBackoff)-1 {
				advance(backoff)
			}
		}
		// A genuine environment problem would be held by now (see
		// TestNodeHoldReleasesOnNewBuildAndOnReactivate). A fourth and fifth round queue
		// immediately, with no backoff and no hold, because the only cause on file is the
		// missing base.
		equal(t, "a fourth verifier queued immediately, no hold", verifiers(), 4)
		inconclusive()
		equal(t, "still not held", ff.dossier(d.ID).WaitingOn == domain.WaitNode, false)
		equal(t, "a fifth verifier queued immediately too", verifiers(), 5)

		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "leased role", lease.Run.Role, domain.RunVerifier)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(*lease.Run, ff.dossier(d.ID), domain.VerificationPass)))(t)
		equal(t, "proceeds to confirmation once the delivery leg passes", ff.dossier(d.ID).State, domain.DossierConfirmed)
	})

	t.Run("a hold already on file for that reason releases on the next sweep", func(t *testing.T) {
		ff := newFleetFixture(t)
		ctx := t.Context()
		draft := ff.draft()
		draft.Weight = domain.WeightLight
		draft.Intent.Acceptance = []domain.Check{
			{ID: "check", Kind: domain.CheckProbe, Spec: "go build ./...", Required: true, FailOnBase: true},
		}
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, artifact(domain.ArtifactCommit, "work"))))(t)
		for _, ask := range unwrap(ff.db.tx.Asks(ctx, &d.ID))(t) {
			unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "acknowledge"}))(t)
		}
		// The required probe's verifier is already auto-queued after the worker delivery; lease
		// and complete it with the only result that fix-forward over 7b5f337 could ever produce
		// for a fail_on_base check with no recorded merge base -- Inconclusive.
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "leased role", lease.Run.Role, domain.RunVerifier)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(*lease.Run, ff.dossier(d.ID), domain.VerificationInconclusive)))(t)
		d = ff.dossier(d.ID)

		// Reproduce the state a hold from before this fix left behind: the dossier parked on
		// the node for that round, with no heartbeat and no elapsed backoff to release it, the
		// way the old environmentRetry escalation would after three such rounds in a row.
		stuck := d
		stuck.WaitingOn = domain.WaitNode
		put(&ff.db.tx.dossiers, d.ID, stuck)

		check(t, ff.svc.Sweep(ctx))
		after := ff.dossier(d.ID)
		if after.WaitingOn == domain.WaitNode {
			t.Fatal("a hold caused only by a missing merge base must release on the very next sweep")
		}

		fresh := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "a fresh verifier was queued", fresh.Run.Role, domain.RunVerifier)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(*fresh.Run, after, domain.VerificationPass)))(t)
		equal(t, "proceeds to confirmation once the delivery leg passes", ff.dossier(d.ID).State, domain.DossierConfirmed)
	})
}
