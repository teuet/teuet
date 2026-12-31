package kernel

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var deliveredOID, branchTip = strings.Repeat("d", 40), strings.Repeat("b", 40)

// landedChecks is an approved delivery that landed on main and whose checks have not run.
func landedChecks(t *testing.T, checks ...domain.Check) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	ff := newFleetFixture(t)
	draft := ff.repoDraft()
	draft.Intent.Acceptance = checks
	ff.useScheduler()
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, AllowedRepos: []domain.ID{"repo-1"},
		ModelCapabilities: []domain.ModelCapability{{Name: "fake-model", Tier: domain.TierStrong}}, OK: true,
	}))(t)
	d := unwrap(ff.svc.CreateDossier(t.Context(), owner, draft))(t)
	check(t, ff.svc.Sweep(t.Context()))
	delivery := ff.deliverWork("alice-work", 1)
	ff.land(d.ID, "refs/heads/main", landedCommit)
	ff.review(delivery, domain.DecisionApprove)
	return ff, ff.dossier(d.ID), delivery
}

func requiredProbe(id domain.ID) domain.Check {
	return domain.Check{ID: id, Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}
}

// answerChecks answers the queued verifier with result, run on commit. It returns the checks the
// brief named and the landing after which they run on the branch tip.
func (ff *fleetFixture) answerChecks(delivery domain.Artifact, commit string, result domain.VerificationResult) (ids []domain.ID, landed string) {
	ff.t.Helper()
	lease := pullRole(ff.t, ff, domain.RunVerifier)
	var brief struct {
		Checks []domain.Check
		Landed map[domain.ID]string
	}
	check(ff.t, json.Unmarshal([]byte(lease.Brief), &brief))
	log := artifact(domain.ArtifactLog, string(lease.Run.ID))
	req := RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{log}}
	for _, c := range brief.Checks {
		ids = append(ids, c.ID)
		req.Probes = append(req.Probes, ProbeEvidence{DeliverySHA256: delivery.SHA256, CheckID: c.ID,
			EvidenceSHA256: log.SHA256, Result: result, TestedCommit: commit})
	}
	unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, req))(ff.t)
	return ids, brief.Landed["repo-1"]
}

func (ff *fleetFixture) answerUnchanged(delivery domain.Artifact) {
	ff.t.Helper()
	worker := pullRole(ff.t, ff, domain.RunWorker)
	unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, RunReceipt{
		RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunFailed, ErrorClass: "failure",
		ErrorMessage: domain.NoCommitMessage + ": the branch holds the repair", UnchangedDelivery: delivery.SHA256,
	}))(ff.t)
}

// confirmedOn checks that the item closed on a pass at commit, which is no flake.
func (ff *fleetFixture) confirmedOn(id domain.ID, commit string) {
	ff.t.Helper()
	equal(ff.t, "state", ff.dossier(id).State, domain.DossierConfirmed)
	rows := unwrap(ff.db.tx.Audit(ff.t.Context(), store.AuditFilter{DossierID: &id}))(ff.t)
	var tested []string
	for _, row := range rows {
		if row.Kind == domain.EventProbeFlakyNoted {
			ff.t.Fatal("a repaired failure is marked as a flake")
		}
		if row.Detail.ReasonCode == "acceptance_satisfied" {
			tested = append(tested, auditTestedCommit(row))
		}
	}
	equal(ff.t, "commit named by the evidence", strings.Join(tested, " "), commit)
	for _, ask := range unwrap(ff.db.tx.Asks(ff.t.Context(), &id))(ff.t) {
		if ask.State == domain.AskOpen {
			ff.t.Fatalf("someone is asked: %+v", ask)
		}
	}
}

// A check that failed on a landed delivery runs once more, on the tip of a branch that went on.
func TestFailedCheckOfLandedDeliveryRunsOnBranchTip(t *testing.T) {
	for _, id := range []domain.ID{"probe-1", domain.ScopedCheckID} {
		for _, result := range []domain.VerificationResult{domain.VerificationPass, domain.VerificationFail} {
			t.Run(string(id)+" "+string(result), func(t *testing.T) {
				ff, d, delivery := landedChecks(t, requiredProbe(id))
				ff.landOther(owner, branchTip)
				_, landed := ff.answerChecks(delivery, deliveredOID, domain.VerificationFail)
				equal(t, "first run stays on the delivery", landed, "")
				equal(t, "the first failure sends nothing back", ff.dossier(d.ID).State, domain.DossierDelivered)
				_, landed = ff.answerChecks(delivery, branchTip, result)
				equal(t, "landing the tip must contain", landed, landedCommit)
				if result == domain.VerificationPass {
					ff.confirmedOn(d.ID, branchTip)
					return
				}
				equal(t, "a fault still there sends the item back", ff.dossier(d.ID).State, domain.DossierRunning)
				if roles := ff.openRunRoles(d.ID); !slices.Equal(roles, []domain.RunRole{domain.RunWorker}) {
					t.Fatalf("open runs = %v, want the writer", roles)
				}
			})
		}
	}
}

// The writer's answer without a commit costs one run on the tip, and a person only if that fails.
func TestAnswerWithoutCommitChecksBranchTip(t *testing.T) {
	for _, id := range []domain.ID{"probe-1", domain.ScopedCheckID} {
		for _, result := range []domain.VerificationResult{domain.VerificationPass, domain.VerificationFail} {
			t.Run(string(id)+" "+string(result), func(t *testing.T) {
				ff, d, delivery := landedChecks(t, requiredProbe(id))
				for ff.dossier(d.ID).State == domain.DossierDelivered {
					ff.answerChecks(delivery, deliveredOID, domain.VerificationFail)
				}
				ff.landOther(owner, branchTip)
				ff.answerUnchanged(delivery)
				equal(t, "the delivery stands again", ff.dossier(d.ID).State, domain.DossierDelivered)
				_, landed := ff.answerChecks(delivery, branchTip, result)
				equal(t, "landing the tip must contain", landed, landedCommit)
				if result == domain.VerificationPass {
					ff.confirmedOn(d.ID, branchTip)
					return
				}
				equal(t, "state after another failure", ff.dossier(d.ID).State, domain.DossierRunning)
				if slices.Contains(ff.openRunRoles(d.ID), domain.RunVerifier) {
					t.Fatal("the check runs yet again")
				}
			})
		}
	}
}

// Without a later landing the tip holds no repair: no run is added, and the node, which finds no
// later commit that contains the landing, repeats the check on the delivery as before.
func TestBranchWithoutLaterLandingAddsNoRun(t *testing.T) {
	for id, runs := range map[domain.ID]int{"probe-1": 2, domain.ScopedCheckID: 1} {
		t.Run(string(id), func(t *testing.T) {
			ff, d, delivery := landedChecks(t, requiredProbe(id))
			for range runs {
				equal(t, "state before the last run", ff.dossier(d.ID).State, domain.DossierDelivered)
				ff.answerChecks(delivery, deliveredOID, domain.VerificationFail)
			}
			equal(t, "state after the last run", ff.dossier(d.ID).State, domain.DossierRunning)
			ff.answerUnchanged(delivery)
			equal(t, "the answer goes on as before", ff.dossier(d.ID).State, domain.DossierRunning)
			if slices.Contains(ff.openRunRoles(d.ID), domain.RunVerifier) {
				t.Fatal("the answer added a run")
			}
		})
	}
	t.Run("landing before this one", func(t *testing.T) {
		ff, d, _ := landedChecks(t, requiredProbe("probe-1"))
		ff.clock.at = ff.clock.at.Add(-time.Hour)
		ff.landOther(owner, branchTip)
		followed := unwrap(write(t.Context(), ff.svc.(*service), l0, func(c command) (bool, error) { return c.landingFollowed(d) }))(t)
		equal(t, "followed", followed, false)
	})
}

// A check that compares the delivery with its base is repeated on the delivery, apart from the others.
func TestCheckAgainstBaseStaysOnDelivery(t *testing.T) {
	compares := requiredProbe("compares")
	compares.Spec = `git diff --quiet "$TEUET_ITEM_BASE" -- docs`
	ff, d, delivery := landedChecks(t, compares, requiredProbe("probe-1"))
	ff.landOther(owner, branchTip)
	for _, step := range []struct {
		checks []domain.ID
		landed string
		result domain.VerificationResult
	}{
		{[]domain.ID{"compares", "probe-1"}, "", domain.VerificationFail},
		{[]domain.ID{"probe-1"}, landedCommit, domain.VerificationPass},
		{[]domain.ID{"compares"}, "", domain.VerificationFail},
	} {
		equal(t, "state before a run", ff.dossier(d.ID).State, domain.DossierDelivered)
		ids, landed := ff.answerChecks(delivery, deliveredOID, step.result)
		if !slices.Equal(ids, step.checks) || landed != step.landed {
			t.Fatalf("run of %v after landing %q, want %v after %q", ids, landed, step.checks, step.landed)
		}
	}
	equal(t, "state after the comparison failed twice", ff.dossier(d.ID).State, domain.DossierRunning)
	ff.answerUnchanged(delivery)
	equal(t, "the answer goes on as before", ff.dossier(d.ID).State, domain.DossierRunning)
}

// An item over several repositories needs all its landings first.
func TestPartlyLandedDeliveryKeepsItsRepeat(t *testing.T) {
	ff := newFleetFixture(t)
	draft := ff.repoDraft()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-2"})
	draft.RepoTargets = append(draft.RepoTargets, domain.RepoTarget{RepoID: "repo-2"})
	d := unwrap(ff.svc.CreateDossier(t.Context(), owner, draft))(t)
	manifest, entries := manifestOf(artifact(domain.ArtifactCommit, "alice"), artifact(domain.ArtifactCommit, "bob"))
	d = ff.deliverSeveral(d, manifest, entries, true)
	leased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, "merge-1", &d.ID, ff.clock.at)
	leased.Detail.ArtifactHashes = []domain.Hash{manifest.SHA256}
	check(t, ff.db.tx.AppendEvent(t.Context(), leased))
	for i, target := range []string{"repo-1:refs/heads/main", "repo-2:refs/heads/main"} {
		op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, target)
		put(&ff.db.tx.sideEffects, op, domain.SideEffect{OpID: op, DossierID: d.ID, RunID: "merge-1", IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: target, State: domain.SideEffectCommitted, ResultRef: landedCommit, UpdatedAt: ff.clock.at})
		ff.landOther(owner, branchTip)
		followed := unwrap(write(t.Context(), ff.svc.(*service), l0, func(c command) (bool, error) { return c.landingFollowed(d) }))(t)
		equal(t, "followed after "+target, followed, i == 1)
	}
}
