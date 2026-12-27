package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func scopedTimeoutLease(t *testing.T, ff *fleetFixture, role domain.RunRole) PullLeaseResult {
	t.Helper()
	got := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if got.Run == nil || got.Run.Role != role {
		t.Fatalf("lease = %+v, want %s", got.Run, role)
	}
	return got
}

func TestUndeclaredScopedInconclusiveRetriesBeforeMerge(t *testing.T) {
	ff, _, commit := preMergeFixture(t, domain.RepoTarget{RepoID: "repo-1"})
	ctx := t.Context()
	for _, result := range []domain.VerificationResult{domain.VerificationInconclusive, domain.VerificationPass} {
		lease := ff.leasePreMergeVerifier()
		req := preMergeProbeReceipt(lease, commit, artifact(domain.ArtifactLog, "probe-pass"), domain.VerificationPass)
		scoped := req.Probes[0]
		scoped.CheckID, scoped.Result = domain.ScopedCheckID, result
		req.Probes = append(req.Probes, scoped)
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
		if result == domain.VerificationInconclusive {
			next := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			equal(t, "no merge or verifier lease during backoff", next.Leased, false)
			ff.clock.at = ff.clock.at.Add(environmentRetryBackoff[0])
			check(t, ff.svc.Sweep(ctx))
		}
	}
	scopedTimeoutLease(t, ff, domain.RunMerge)
}

func TestScopedTimeoutRetriesAndRepeatedTestFails(t *testing.T) {
	for _, declared := range []bool{true, false} {
		name := "undeclared"
		if declared {
			name = "declared"
		}
		t.Run(name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			draft := ff.draft()
			draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "go vet ./...", Required: true}}
			if declared {
				draft.Intent.Acceptance = append(draft.Intent.Acceptance, domain.Check{
					ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: domain.ScopedCheckSpec,
				})
			}
			d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
			check(t, ff.svc.Sweep(ctx))
			worker := scopedTimeoutLease(t, ff, domain.RunWorker)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, bundleReceipt(t, *worker.Run, "work")))(t)
			ff.passReview()
			before := len(ff.dossier(d.ID).Attempts)
			for i, test := range []string{"example.invalid/a: TestAlice", "example.invalid/a: TestBob", "example.invalid/a: TestAlice", "example.invalid/a: TestAlice"} {
				run := *scopedTimeoutLease(t, ff, domain.RunVerifier).Run
				req := probeReceipt(run, ff.dossier(d.ID), domain.VerificationPass)
				scope := req.Probes[0]
				scope.CheckID, scope.Result = domain.ScopedCheckID, domain.VerificationInconclusive
				scope.ScopedTimeout = &domain.ScopedTimeout{Tests: []string{test}}
				req.Probes = append(req.Probes, scope)
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

				rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded}}))(t)
				if i == 3 {
					equal(t, "repeated test is a failure", rows[len(rows)-1].Detail.ReasonCode, domain.ReasonScopedHang)
					equal(t, "likely hang goes back to work", ff.dossier(d.ID).State, domain.DossierRunning)
					changes := rows[len(rows)-1].Detail.Changes
					if !slices.ContainsFunc(changes, func(c domain.FieldChange) bool {
						return c.Field == domain.ProbeFailureField && strings.Contains(string(c.After), test)
					}) {
						t.Fatalf("failure does not name %s: %+v", test, changes)
					}
					break
				}
				equal(t, "timeout reason", rows[len(rows)-1].Detail.ReasonCode, domain.ReasonScopedTimeout)
				got := ff.dossier(d.ID)
				equal(t, "item stays delivered", got.State, domain.DossierDelivered)
				equal(t, "no new rework", len(got.Attempts), before)
				notices := openNotices(t, ff.fixture, domain.ReasonScopedTimeout)
				if i == 0 {
					equal(t, "no notice on first timeout", len(notices), 0)
				} else if len(notices) != 1 || !strings.Contains(notices[0].Message, "TestAlice") || !strings.Contains(notices[0].Message, "TestBob") {
					t.Fatalf("notice should name the tests from both timeouts: %+v", notices)
				}
				check(t, ff.svc.Sweep(ctx))
				next := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
				equal(t, "retry backs off", next.Leased, false)
				ff.clock.at = ff.clock.at.Add(environmentRetryBackoff[i])
				check(t, ff.svc.Sweep(ctx))
			}
		})
	}
}
