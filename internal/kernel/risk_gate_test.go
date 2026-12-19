package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// riskDelivered creates a dossier from draft and delivers a commit through a worker receipt.
func riskDelivered(t *testing.T, f *fixture, draft domain.DossierDraft) domain.Dossier {
	t.Helper()
	ctx := t.Context()
	d := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
	worker := f.start(d, domain.RunWorker)
	unwrap(f.svc.RecordReceipt(ctx, actorFor(worker), receipt(worker, artifact(domain.ArtifactCommit, "change"))))(t)
	return f.dossier(d.ID)
}

func (f *fixture) riskDraft(goal, taskType string, targets []domain.RepoTarget, probe bool) domain.DossierDraft {
	draft := f.draft()
	draft.Intent.Goal, draft.TaskType, draft.RepoTargets = goal, taskType, targets
	if probe {
		draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
	}
	return draft
}

func (f *fixture) probePass(d domain.Dossier) {
	f.t.Helper()
	run := f.start(d, domain.RunVerifier)
	unwrap(f.svc.RecordReceipt(f.t.Context(), actorFor(run), probeReceipt(run, d, domain.VerificationPass)))(f.t)
}

func (f *fixture) approve(d domain.Dossier) {
	f.t.Helper()
	unwrap(f.svc.RecordVerdict(f.t.Context(), owner, verdict(d, "approve", domain.DecisionApprove)))(f.t)
}

// The irreversible class owes a passing probe and adds no human: the policy already decided who
// authorizes the effect itself (SPEC §9.7, §9.10), so a T=0 envelope stays zero-touch.
func TestRiskIrreversibleConfirmsOnProbeWithoutHuman(t *testing.T) {
	f := newFixture(t)
	d := riskDelivered(t, f, f.riskDraft("Roll out", "deploy", nil, true))
	f.probePass(d)
	d = f.dossier(d.ID)
	equal(t, "probe confirms", d.State, domain.DossierConfirmed)
	equal(t, "basis", *d.ConfirmBasis, domain.ConfirmProbe)
	board := unwrap(f.svc.BoardView(t.Context()))(t)
	steps := board.Lanes[0].KeyResults[0].Rows[0].Pipeline
	confirm := steps[len(steps)-1]
	if confirm.Stage != domain.StageConfirm || confirm.EndedAt == nil || !confirm.EndedAt.Equal(*d.ConfirmedAt) {
		t.Fatalf("probe confirmation = %+v, want ended_at %v", confirm, d.ConfirmedAt)
	}
}

// Only the one reversibility classifier makes an effect irreversible: SideEffect.Irreversible
// marks every fenced effect, including a protected merge a revert undoes.
func TestRiskStagedReversibleMergeIsNotIrreversible(t *testing.T) {
	merge := domain.SideEffect{Action: domain.ActionMerge, Target: "refs/heads/main", Irreversible: true, State: domain.SideEffectCommitted}
	deploy := domain.SideEffect{Action: domain.ActionDeploy, Target: "production", Irreversible: true, State: domain.SideEffectCommitted}
	equal(t, "merge", hasIrreversibleEffect([]domain.SideEffect{merge}), false)
	equal(t, "deploy", hasIrreversibleEffect([]domain.SideEffect{merge, deploy}), true)
	deploy.State = domain.SideEffectFenceRejected
	equal(t, "rejected deploy", hasIrreversibleEffect([]domain.SideEffect{deploy}), false)
}

func TestRiskIrreversibleCannotConfirmOnHumanAlone(t *testing.T) {
	f := newFixture(t)
	d := riskDelivered(t, f, f.riskDraft("Migrate data", "migration", nil, false))
	f.approve(d)
	equal(t, "human without probe", f.dossier(d.ID).State, domain.DossierDelivered)
}

func TestRiskDocsOnlyIsNotOverGated(t *testing.T) {
	f := newFixture(t)
	docs := []domain.RepoTarget{{RepoID: "r", PathsHint: []string{"docs/a.md"}}}
	equal(t, "class", domain.DeriveRisk(domain.Dossier{RepoTargets: docs}, false).Class, domain.RiskDocsMechanical)
	d := riskDelivered(t, f, f.riskDraft("Fix typo", "", nil, false))
	equal(t, "docs risk on view", unwrap(f.svc.DossierView(t.Context(), d.ID))(t).Risk.Class, domain.RiskDocsMechanical)
	f.approve(d)
	equal(t, "docs confirms on human approval", f.dossier(d.ID).State, domain.DossierConfirmed)
}

func TestRiskCodeConfigNeedsGatingProbe(t *testing.T) {
	code := []domain.RepoTarget{{RepoID: "r", PathsHint: []string{"internal/x.go"}}}
	if got := domain.DeriveRisk(domain.Dossier{RepoTargets: code}, false).Class; got != domain.RiskCodeConfig {
		t.Fatalf("class = %s", got)
	}
}

func TestRiskNegativePhrasingDoesNotLowerClass(t *testing.T) {
	d := domain.Dossier{RepoTargets: []domain.RepoTarget{{RepoID: "r"}}}
	d.Intent.Goal = "Do NOT deploy. No migration. Not a release."
	equal(t, "negated prose stays code_config", domain.DeriveRisk(d, false).Class, domain.RiskCodeConfig)
	d.TaskType = "deploy"
	d.Intent.Goal = "just docs, nothing irreversible"
	equal(t, "task_type still irreversible", domain.DeriveRisk(d, false).Class, domain.RiskIrreversible)
	equal(t, "ledger effect raises", domain.DeriveRisk(domain.Dossier{}, true).Class, domain.RiskIrreversible)
}

func TestRiskIsPure(t *testing.T) {
	d := domain.Dossier{TaskType: " Deploy ", RepoTargets: []domain.RepoTarget{{RepoID: "r", PathsHint: []string{"a.go"}}}}
	for range 3 {
		equal(t, "stable", domain.DeriveRisk(d, false).Class, domain.RiskIrreversible)
	}
}
