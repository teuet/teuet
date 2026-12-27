package kernel

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// reportChecks reports the commands the verifier runs on the fixture's replayed tree.
func (ff *fleetFixture) reportChecks(commit domain.Artifact, name string, results map[domain.ID]domain.VerificationResult) {
	ff.t.Helper()
	lease := ff.leasePreMergeVerifier()
	var brief struct {
		Checks         []domain.Check
		Replay         bool
		PreviousPasses map[domain.ID]map[domain.ID]domain.ReplayBasis `json:"previous_passes"`
	}
	check(ff.t, json.Unmarshal([]byte(lease.Brief), &brief))
	equal(ff.t, "verifier replays the delivery", brief.Replay, true)
	basis := map[domain.ID]domain.ReplayBasis{
		"repo-1": {Tree: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)},
	}
	if _, runs := results["probe-2"]; runs {
		equal(ff.t, "both commands run", len(brief.PreviousPasses), 0)
	} else {
		equal(ff.t, "one prior pass may be reused", len(brief.PreviousPasses), 1)
		previous := brief.PreviousPasses["probe-2"]
		equal(ff.t, "prior pass names the repository", len(previous), len(basis))
		equal(ff.t, "prior pass names the checked tree and base", previous["repo-1"], basis["repo-1"])
	}
	equal(ff.t, "brief keeps both commands for the tree comparison", len(brief.Checks), 2)
	evidence := artifact(domain.ArtifactLog, name)
	req := RunReceipt{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{evidence}}
	for _, c := range brief.Checks {
		if len(brief.PreviousPasses[c.ID]) != 0 {
			continue
		}
		result, ok := results[c.ID]
		if !ok {
			ff.t.Fatalf("%s: check %s runs, want only %v", name, c.ID, results)
		}
		req.Probes = append(req.Probes, ProbeEvidence{DeliverySHA256: commit.SHA256, CheckID: c.ID, EvidenceSHA256: evidence.SHA256, Result: result, ReplayBasis: basis})
	}
	equal(ff.t, name+": checks run", len(req.Probes), len(results))
	unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, req))(ff.t)
}

// failedCheckFixture is an approved delivery whose check probe-1 failed twice while probe-2 passed.
// The reworks are used up, so the supervisor is asked at once.
func failedCheckFixture(t *testing.T) (*fleetFixture, domain.Dossier, domain.Artifact) {
	t.Helper()
	ff, d, commit := preMergeFixture(t, domain.RepoTarget{RepoID: "repo-1"})
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids) // its verifier brief names the checks
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", OK: true, AllowedRepos: []domain.ID{"repo-1"},
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}},
	}))(t)
	stored := ff.db.tx.dossiers[d.ID]
	stored.Intent.Acceptance = append(slices.Clone(stored.Intent.Acceptance),
		domain.Check{ID: "probe-2", Kind: domain.CheckProbe, Spec: "go vet ./...", Required: true})
	stored.Attempts = append(stored.Attempts, countedAttempts(stored, domain.WakeRules[domain.WakeAcceptanceFailure].Times)...)
	ff.db.tx.dossiers[d.ID] = stored
	for _, name := range []string{"first", "second"} {
		ff.reportChecks(commit, name, map[domain.ID]domain.VerificationResult{"probe-1": domain.VerificationFail, "probe-2": domain.VerificationPass})
	}
	d = ff.dossier(d.ID)
	equal(t, "the failed check sends the item back", d.State, domain.DossierRunning)
	return ff, d, commit
}

func (ff *fleetFixture) openRunRoles(id domain.ID) []domain.RunRole {
	var roles []domain.RunRole
	for _, run := range ff.db.tx.runs {
		if run.DossierID != nil && *run.DossierID == id && run.EndedAt == nil {
			roles = append(roles, run.Role)
		}
	}
	return roles
}

func (ff *fleetFixture) openRerunAsk(id domain.ID) domain.Ask {
	ff.t.Helper()
	for _, ask := range unwrap(ff.db.tx.Asks(ff.t.Context(), &id))(ff.t) {
		if ask.State == domain.AskOpen && slices.Contains(ask.Options, domain.RerunCheckOption) {
			return ask
		}
	}
	ff.t.Fatal("no open question offers to run the failed check again")
	return domain.Ask{}
}

// The question about a failed required check can be answered with another run of that check on the
// delivered commit, also by the owner's L3 without a grant. Nothing else runs, no attempt counts,
// and another failure asks again.
func TestAnswerRepeatsFailedCheck(t *testing.T) {
	for _, result := range []domain.VerificationResult{domain.VerificationPass, domain.VerificationFail} {
		t.Run(string(result), func(t *testing.T) {
			ff, d, commit := failedCheckFixture(t)
			ctx := t.Context()
			equal(t, "the item waits for the supervisor", d.WaitingOn, domain.WaitL3)
			ask := ff.openRerunAsk(d.ID)
			aliceL3 := domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}
			put(&ff.db.tx.tokens, "tok-alice", domain.PrincipalToken{ID: "tok-alice", Principal: aliceL3, Owner: owner.ID, CreatedAt: ff.clock.at})
			attempts := domain.ReworkAttempts(d)
			unwrap(ff.svc.AnswerAsk(ctx, aliceL3, AskAnswer{AskID: ask.ID, Option: domain.RerunCheckOption}))(t)
			d = ff.dossier(d.ID)
			equal(t, "the delivery stands again", d.State, domain.DossierDelivered)
			check(t, ff.svc.Sweep(ctx))
			equal(t, "a sweep keeps it", ff.dossier(d.ID).State, domain.DossierDelivered)
			if roles := ff.openRunRoles(d.ID); !slices.Equal(roles, []domain.RunRole{domain.RunVerifier}) {
				t.Fatalf("open runs = %v, want one verifier", roles)
			}

			ff.reportChecks(commit, "repeated", map[domain.ID]domain.VerificationResult{"probe-1": result})
			d = ff.dossier(d.ID)
			equal(t, "no attempt is counted", domain.ReworkAttempts(d), attempts)
			if result == domain.VerificationPass {
				if roles := ff.openRunRoles(d.ID); !slices.Equal(roles, []domain.RunRole{domain.RunMerge}) {
					t.Fatalf("open runs = %v, want the merge", roles)
				}
				return
			}
			equal(t, "a check that fails again stops the item", d.State, domain.DossierRunning)
			equal(t, "the supervisor has it", d.WaitingOn, domain.WaitL3)
			if again := ff.openRerunAsk(d.ID); again.ID == ask.ID {
				t.Fatal("the failed repetition opened no new question")
			}
		})
	}
}

// A correction that ends without a new commit repeats the failed check, once for the commit.
func TestCorrectionWithoutCommitRepeatsFailedCheckOnce(t *testing.T) {
	// The first correction ends with message; stop ends another one after the item was asked about.
	correct := func(t *testing.T, message string) (*fleetFixture, domain.Dossier, domain.Artifact, func(string)) {
		ff, d, commit := failedCheckFixture(t)
		stop := func(message string) {
			t.Helper()
			ctx := t.Context()
			unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ff.openRerunAsk(d.ID).ID, Option: "retry"}))(t)
			check(t, ff.svc.Sweep(ctx))
			worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			if !worker.Leased || worker.Run.Role != domain.RunWorker {
				t.Fatalf("lease = %+v, want a correction", worker)
			}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunFailed,
				ErrorClass: "failure", ErrorMessage: message,
			}))(t)
		}
		stop(message)
		return ff, ff.dossier(d.ID), commit, stop
	}

	t.Run("pass", func(t *testing.T) {
		ff, d, commit, _ := correct(t, domain.NoCommitMessage+": the check is wrong")
		equal(t, "the delivery stands again", d.State, domain.DossierDelivered)
		equal(t, "no attempt is counted", domain.ReworkAttempts(d), domain.WakeRules[domain.WakeAcceptanceFailure].Times)
		ff.reportChecks(commit, "repeated", map[domain.ID]domain.VerificationResult{"probe-1": domain.VerificationPass})
		if roles := ff.openRunRoles(d.ID); !slices.Equal(roles, []domain.RunRole{domain.RunMerge}) {
			t.Fatalf("open runs = %v, want the merge", roles)
		}
	})
	t.Run("fail stops the item and is not repeated again", func(t *testing.T) {
		ff, d, commit, stop := correct(t, domain.NoCommitMessage)
		ff.reportChecks(commit, "repeated", map[domain.ID]domain.VerificationResult{"probe-1": domain.VerificationFail})
		equal(t, "the item stops", ff.dossier(d.ID).State, domain.DossierRunning)
		stop(domain.NoCommitMessage)
		equal(t, "the commit is not checked a third time", ff.dossier(d.ID).State, domain.DossierRunning)
	})
	t.Run("a worker that broke off goes on", func(t *testing.T) {
		_, d, _, _ := correct(t, "runtime exited with code 1")
		equal(t, "the item stays in work", d.State, domain.DossierRunning)
	})
}

// A scoped regression the goal does not declare gates no merge, so its repetition is not offered.
func TestUndeclaredScopedRegressionIsNotRepeated(t *testing.T) {
	ff, d, commit := preMergeFixture(t, domain.RepoTarget{RepoID: "repo-1"})
	lease := ff.leasePreMergeVerifier()
	req := preMergeProbeReceipt(lease, commit, artifact(domain.ArtifactLog, "scoped"), domain.VerificationPass)
	scoped := req.Probes[0]
	scoped.CheckID, scoped.Result = domain.ScopedCheckID, domain.VerificationFail
	req.Probes = append(req.Probes, scoped)
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
	equal(t, "the regression sends the item back", ff.dossier(d.ID).State, domain.DossierRunning)
	for _, ask := range unwrap(ff.db.tx.Asks(t.Context(), &d.ID))(t) {
		if slices.Contains(ask.Options, domain.RerunCheckOption) {
			t.Fatalf("question offers the repetition: %+v", ask)
		}
	}
	d = ff.dossier(d.ID)
	err := ff.svc.(*service).update(t.Context(), l0, func(c command) error {
		_, repeated, err := c.repeatFailedChecks(d, false)
		if repeated {
			return errors.New("repeated")
		}
		return err
	})
	check(t, err)
}

func TestFinalCheckCanBeRerunAfterInconclusiveAndFailure(t *testing.T) {
	ff, d, commit := preMergeFixture(t)
	stored := ff.db.tx.dossiers[d.ID]
	stored.Intent.Acceptance = slices.Clone(stored.Intent.Acceptance)
	stored.Intent.Acceptance[0].Final = true
	stored.Attempts = append(stored.Attempts, countedAttempts(stored, domain.WakeRules[domain.WakeAcceptanceFailure].Times)...)
	ff.db.tx.dossiers[d.ID] = stored

	ctx := t.Context()
	first := ff.leasePreMergeVerifier()
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(first, commit, artifact(domain.ArtifactLog, "unavailable"), domain.VerificationInconclusive)))(t)
	equal(t, "inconclusive leaves the delivery pending", ff.dossier(d.ID).State, domain.DossierDelivered)
	ff.clock.at = ff.clock.at.Add(environmentRetryBackoff[0])
	check(t, ff.svc.Sweep(ctx))

	second := ff.leasePreMergeVerifier()
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(second, commit, artifact(domain.ArtifactLog, "first failure"), domain.VerificationFail)))(t)
	equal(t, "the first final failure sends the item back", ff.dossier(d.ID).State, domain.DossierRunning)
	if roles := ff.openRunRoles(d.ID); slices.Contains(roles, domain.RunVerifier) {
		t.Fatalf("a final failure queued another verifier: %v", roles)
	}
	ask := ff.openRerunAsk(d.ID)
	unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: domain.RerunCheckOption}))(t)
	third := ff.leasePreMergeVerifier()
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, preMergeProbeReceipt(third, commit, artifact(domain.ArtifactLog, "explicit pass"), domain.VerificationPass)))(t)
	equal(t, "a person can rerun a final check", ff.dossier(d.ID).State, domain.DossierConfirmed)
}

func TestFinalPostMergeCheckGoesStraightToRegression(t *testing.T) {
	ff, d, commit := postMergeFixture(t)
	stored := ff.db.tx.dossiers[d.ID]
	stored.Intent.Acceptance = slices.Clone(stored.Intent.Acceptance)
	stored.Intent.Acceptance[0].Final = true
	ff.db.tx.dossiers[d.ID] = stored

	ctx := t.Context()
	oid := strings.Repeat("a", 40)
	first := ff.leasePublishedVerifier(oid)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(first, commit, artifact(domain.ArtifactLog, "first failure"), domain.VerificationFail)))(t)
	if roles := ff.openRunRoles(d.ID); slices.Contains(roles, domain.RunVerifier) {
		t.Fatalf("a final failure queued another verifier: %v", roles)
	}
	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	for _, ask := range asks {
		if ask.Is(domain.AboutRegression) && ask.State == domain.AskOpen {
			unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: domain.RerunCheckOption}))(t)
			next := ff.leasePublishedVerifier(oid)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, publishedProbeReceipt(next, commit, artifact(domain.ArtifactLog, "explicit pass"), domain.VerificationPass)))(t)
			equal(t, "published final check can run again on request", ff.dossier(d.ID).State, domain.DossierConfirmed)
			return
		}
	}
	t.Fatalf("no regression question after the first final failure: %+v", asks)
}
