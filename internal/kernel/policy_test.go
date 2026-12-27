package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

func TestPolicyDisposition(t *testing.T) {
	ap := domain.AutonomyPolicy{Taxonomy: map[domain.UncertaintyClass]bool{
		domain.UncertaintyDetailNaming: true, domain.UncertaintyDetailParameter: true,
		domain.UncertaintyDirectionScope: false, domain.UncertaintyDirectionIntent: false,
	}}
	for _, tc := range []struct {
		name  string
		facts domain.EffectFacts
		want  domain.DispositionKind
	}{
		{"verified reversible", domain.EffectFacts{Reversibility: domain.Reversible}, domain.DispositionProceed},
		{"staged reversible", domain.EffectFacts{Reversibility: domain.StagedReversible}, domain.DispositionProceed},
		{"detail uncertainty never holds", domain.EffectFacts{Reversibility: domain.Reversible,
			PendingAssumptions: []domain.UncertaintyClass{domain.UncertaintyDetailNaming, domain.UncertaintyDetailParameter}}, domain.DispositionProceed},
		{"direction uncertainty holds", domain.EffectFacts{Reversibility: domain.Reversible,
			PendingAssumptions: []domain.UncertaintyClass{domain.UncertaintyDetailNaming, domain.UncertaintyDirectionScope}}, domain.DispositionHold},

		{"irreversible holds", domain.EffectFacts{Reversibility: domain.Irreversible}, domain.DispositionHold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := policy(tc.facts, ap, "policy-v1", domain.IrreversibleBudgetCounter{})
			if got.Kind != tc.want {
				t.Fatalf("got %+v, want %s", got, tc.want)
			}
			if (got.Kind == domain.DispositionHold) != (got.HeldPredicate != "") {
				t.Fatalf("held predicate must be set exactly on Hold: %+v", got)
			}
		})
	}
}

func TestPolicyIrreversibleBudget(t *testing.T) {
	budgeted := domain.AutonomyPolicy{Envelope: domain.DelegatedEnvelope{
		IrreversibleActionBudget: domain.IrreversibleBudget{MaxActions: 2, WindowSeconds: 3600},
	}}
	irreversible := domain.EffectFacts{Reversibility: domain.Irreversible}
	for _, tc := range []struct {
		name  string
		facts domain.EffectFacts
		ap    domain.AutonomyPolicy
		used  int
		want  domain.DispositionKind
	}{
		{"within budget proceeds", irreversible, budgeted, 1, domain.DispositionProceed},
		{"over budget holds", irreversible, budgeted, 2, domain.DispositionHold},
		{"no budget cannot bound exposure: abstain", irreversible, domain.AutonomyPolicy{}, 0, domain.DispositionHold},
		{"reversible ignores an exhausted budget", domain.EffectFacts{Reversibility: domain.Reversible}, budgeted, 2, domain.DispositionProceed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := policy(tc.facts, tc.ap, "policy-v1", domain.IrreversibleBudgetCounter{Used: tc.used})
			if got.Kind != tc.want {
				t.Fatalf("got %+v, want %s", got, tc.want)
			}
			if got.Kind == domain.DispositionHold && got.Reason == "" {
				t.Fatal("hold must name the budget or abstain")
			}
		})
	}
}

func TestReversibilityAndFleetExposure(t *testing.T) {
	for _, tc := range []struct {
		action domain.SideEffectAction
		target string
		want   domain.Reversibility
	}{
		{domain.ActionPush, "refs/heads/fleet/x", domain.Reversible},
		{domain.ActionPush, "refs/heads/main", domain.StagedReversible},
		{domain.ActionMerge, "refs/heads/main", domain.StagedReversible},
		{domain.ActionPublish, "refs/heads/main", domain.StagedReversible},
		{domain.ActionMessage, "ops", domain.Irreversible}, {domain.ActionDelete, "x", domain.Irreversible}, {domain.ActionDeploy, "prod", domain.Irreversible},
	} {
		equal(t, string(tc.action)+" "+tc.target, reversibilityOf(tc.action, tc.target), tc.want)
	}
	ff := newFleetFixture(t)
	now := ff.clock.at
	effect := func(op string, dossier domain.ID, action domain.SideEffectAction, age time.Duration) {
		put(&ff.db.tx.sideEffects, domain.Hash(op), domain.SideEffect{
			OpID: domain.Hash(op), DossierID: dossier, Action: action, Irreversible: true,
			State: domain.SideEffectCommitted, RequestedAt: now.Add(-age),
		})
	}
	effect("a", "dossier-a", domain.ActionMessage, time.Minute)
	effect("b", "dossier-b", domain.ActionDelete, time.Minute)  // another dossier still shares the counter
	effect("c", "dossier-a", domain.ActionMerge, time.Minute)   // reversible: no debit
	effect("d", "dossier-a", domain.ActionMessage, 3*time.Hour) // outside the window
	c := command{s: ff.svc.(*service), ctx: t.Context(), tx: &ff.db.tx, actor: l0, at: now}
	counter := unwrap(c.fleetExposure(time.Hour, "self"))(t)
	equal(t, "fleet-wide debits only irreversible effects in window", counter.Used, 2)
}

func TestCircuitBreakerHoldsDefectClassTransiently(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d, defect := ff.create(), ff.create()
	d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/a"}}}
	defect.RepoTargets = d.RepoTargets
	put(&ff.db.tx.dossiers, defect.ID, defect)
	put(&ff.db.tx.sideEffects, "op-merge", domain.SideEffect{
		OpID: "op-merge", DossierID: defect.ID, Action: domain.ActionMerge, State: domain.SideEffectCommitted, RequestedAt: ff.clock.at,
	})
	disposition := func(action domain.SideEffectAction) domain.Disposition {
		c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: l0, at: ff.clock.at}
		return unwrap(c.policyDisposition(d, CheckSideEffectRequest{OpID: "op-next", Action: action}))(t).Disposition
	}
	equal(t, "no defect: merge proceeds", disposition(domain.ActionMerge).Kind, domain.DispositionProceed)

	unwrap(write(ctx, ff.svc.(*service), l0, func(c command) (domain.Dossier, error) {
		return d, c.tx.AppendEvent(ctx, c.event(domain.EventDefectReported, domain.EntityDossier, defect.ID, &defect.ID))
	}))(t)
	before := maps.Clone(ff.db.tx.genomes)
	got := disposition(domain.ActionMerge)
	equal(t, "defect holds the affected class", got.Kind, domain.DispositionHold)
	if got.HeldPredicate == "" || !strings.Contains(got.Reason, "circuit-breaker") {
		t.Fatalf("breaker hold = %+v", got)
	}
	equal(t, "other classes keep proceeding", disposition(domain.ActionPush).Kind, domain.DispositionProceed)
	equal(t, "the breaker writes no policy", reflect.DeepEqual(before, ff.db.tx.genomes), true)
}

// reportDefect appends a defect.reported event naming dossier and a committed merge side effect
// on it, so breakerTripped sees a defect-bearing dossier that already ran a merge.
func reportDefect(t *testing.T, ff *fleetFixture, ctx context.Context, dossier domain.Dossier) {
	t.Helper()
	put(&ff.db.tx.sideEffects, domain.Hash("op-merge-"+dossier.ID), domain.SideEffect{
		OpID: domain.Hash("op-merge-" + dossier.ID), DossierID: dossier.ID, Action: domain.ActionMerge,
		State: domain.SideEffectCommitted, RequestedAt: ff.clock.at,
	})
	unwrap(write(ctx, ff.svc.(*service), l0, func(c command) (domain.Dossier, error) {
		return dossier, c.tx.AppendEvent(ctx, c.event(domain.EventDefectReported, domain.EntityDossier, dossier.ID, &dossier.ID))
	}))(t)
}

func mergeDisposition(t *testing.T, ff *fleetFixture, ctx context.Context, d domain.Dossier) domain.Disposition {
	t.Helper()
	c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: l0, at: ff.clock.at}
	return unwrap(c.policyDisposition(d, CheckSideEffectRequest{OpID: domain.Hash("op-next-" + d.ID), Action: domain.ActionMerge}))(t).Disposition
}

// recordDelivery makes commit the delivery of d, with the files that its run recorded.
func recordDelivery(t *testing.T, ff *fleetFixture, d domain.Dossier, commit domain.Hash, field, files string, more ...domain.FieldChange) domain.Dossier {
	t.Helper()
	d.Delivery = &domain.Delivery{ArtifactSHA256: commit, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
	put(&ff.db.tx.dossiers, d.ID, d)
	done := processorEvent(ff.ids, domain.EventRunCompleted, domain.EntityRun, ff.ids.NewID(), &d.ID, ff.clock.at)
	done.Detail.ArtifactHashes = []domain.Hash{commit}
	done.Detail.Changes = append(more, domain.FieldChange{Field: field, After: json.RawMessage(files)})
	check(t, ff.db.tx.AppendEvent(t.Context(), done))
	return d
}

// landDelivery records that the current delivery of d landed on target through a merge run of its own.
func landDelivery(t *testing.T, ff *fleetFixture, d domain.Dossier, target string) {
	t.Helper()
	run := ff.ids.NewID()
	leased := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, run, &d.ID, ff.clock.at)
	leased.Detail.ArtifactHashes = []domain.Hash{d.Delivery.ArtifactSHA256}
	check(t, ff.db.tx.AppendEvent(t.Context(), leased))
	op := domain.Hash("op-" + run)
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{OpID: op, DossierID: d.ID, RunID: run, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: target, State: domain.SideEffectCommitted, RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at})
}

func defectEvent(t *testing.T, ff *fleetFixture, d domain.Dossier) {
	t.Helper()
	runCmd(t, ff, func(c command) error {
		return c.tx.AppendEvent(c.ctx, c.event(domain.EventDefectReported, domain.EntityDossier, d.ID, &d.ID))
	})
}

// TestBreakerHoldsOnlyTheSameFiles: both items are of one key result and one repository. Only a
// file that both change holds the merge; paths_hint counts where no files are recorded.
func TestBreakerHoldsOnlyTheSameFiles(t *testing.T) {
	const main = "refs/heads/main"
	for _, tc := range []struct {
		name                 string
		landedHint, landed   string // hint, then recorded files as JSON; empty when there are none
		waitingHint, waiting string
		shared               string // the file the hold names, empty when the merge proceeds
	}{
		{"other files under the same hint", "pkg/a", `["pkg/a/x.go"]`, "pkg/a", `["pkg/a/y.go"]`, ""},
		{"the same file under other hints", "pkg/a", `["pkg/b/x.go","z.go"]`, "pkg/c", `["a.go","pkg/b/x.go"]`, "pkg/b/x.go"},
		{"no hints, other files", "", `["x.go"]`, "", `["y.go"]`, ""},
		{"a hinted directory covers a changed file", "pkg/a/", "", "", `["pkg/a/b/x.go"]`, "pkg/a/b/x.go"},
		{"a changed file under the waiting hint", "", `["pkg/a/x.go"]`, "pkg/a", "", "pkg/a/x.go"},
		{"a name that only begins the same", "pkg/a", "", "", `["pkg/ab/x.go"]`, ""},
		{"the landed side is unknown", "", "", "pkg/a", `["pkg/a/x.go"]`, ""},
		{"the waiting side is unknown", "pkg/a", `["pkg/a/x.go"]`, "", "", ""},
		{"the same hint alone", "pkg/a", "", "pkg/a", "", "pkg/a"},
		{"a hint of the whole repository", ".", "", "", `["x.go"]`, "x.go"},
		{"only the change log and documents", "", `["CHANGELOG.md","docs/SPEC.md","x.go"]`, "", `["CHANGELOG.md","docs/SPEC.md","y.go"]`, ""},
		{"code beside the change log", "", `["CHANGELOG.md","x.go"]`, "", `["CHANGELOG.md","x.go"]`, "x.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			item := func(hint, files string, commit domain.Hash) domain.Dossier {
				d := ff.create()
				d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
				if hint != "" {
					d.RepoTargets[0].PathsHint = []string{hint}
				}
				if files == "" {
					d.Delivery = &domain.Delivery{ArtifactSHA256: commit, IntentRev: d.Intent.Rev}
					put(&ff.db.tx.dossiers, d.ID, d)
					return d
				}
				return recordDelivery(t, ff, d, commit, dispatch.ChangedPathsField, files)
			}
			defect := item(tc.landedHint, tc.landed, "commit-1")
			landDelivery(t, ff, defect, main)
			defectEvent(t, ff, defect)
			got := mergeDisposition(t, ff, t.Context(), item(tc.waitingHint, tc.waiting, "commit-2"))
			equal(t, "held", got.Kind == domain.DispositionHold, tc.shared != "")
			if tc.shared != "" && !strings.Contains(got.HeldPredicate, "which shares "+tc.shared+" with this one") {
				t.Errorf("%q does not name %s", got.HeldPredicate, tc.shared)
			}
		})
	}
}

// TestBreakerComparesWhatLanded: the repair of a reopened item is not on the target yet, so its
// files hold nothing, while those of every landed round do. Committed files win over leftovers.
func TestBreakerComparesWhatLanded(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	defect := ff.create()
	defect.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"first.go", "leftover.go", "repair.go", "second.go"}}}
	defect = recordDelivery(t, ff, defect, "commit-1", dispatch.FileStatsField, `[{"path":"first.go","added":1}]`,
		domain.FieldChange{Field: dispatch.ChangedPathsField, After: json.RawMessage(`["first.go","leftover.go"]`)})
	landDelivery(t, ff, defect, "refs/heads/main")
	defect = recordDelivery(t, ff, defect, "commit-2", dispatch.ChangedPathsField, `["second.go"]`)
	landDelivery(t, ff, defect, "refs/heads/main")
	defectEvent(t, ff, defect)
	recordDelivery(t, ff, defect, "commit-3", dispatch.ChangedPathsField, `["repair.go"]`)

	for file, want := range map[string]domain.DispositionKind{
		"first.go": domain.DispositionHold, "second.go": domain.DispositionHold,
		"repair.go": domain.DispositionProceed, "leftover.go": domain.DispositionProceed,
	} {
		d := ff.create()
		d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		d = recordDelivery(t, ff, d, domain.Hash("commit-"+file), dispatch.ChangedPathsField, `["`+file+`"]`)
		equal(t, file, mergeDisposition(t, ff, ctx, d).Kind, want)
	}
}

// TestBreakerKeepsRepositoriesApart lands an item over two repositories, whose last round kept the
// commit of the first. The same path counts only in the repository where it changed.
func TestBreakerKeepsRepositoriesApart(t *testing.T) {
	ff := newFleetFixture(t)
	defect, waiting := ff.create(), ff.create()
	ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Root: "/srv/app"}, {ID: "repo-2", Root: "/srv/web"}}
	defect.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}
	round := func(files, second string) {
		manifest, repos := manifestOf(artifact(domain.ArtifactCommit, "one"), artifact(domain.ArtifactCommit, second))
		defect = recordDelivery(t, ff, defect, manifest.SHA256, dispatch.FileStatsField, files,
			domain.FieldChange{Field: dispatch.RepoDeliveriesField, After: unwrap(json.Marshal(repos))(t)})
	}
	round(`[{"path":"1-app/one.go"},{"path":"2-web/old.go"}]`, "two")
	round(`[{"path":"2-web/two.go"}]`, "two again")
	for _, repo := range []domain.ID{"repo-1", "repo-2"} {
		landDelivery(t, ff, defect, merge.RepositoryTarget(repo, "refs/heads/main"))
	}
	defectEvent(t, ff, defect)

	for _, tc := range []struct {
		repo domain.ID
		file string
		want domain.DispositionKind
	}{
		{"repo-1", "one.go", domain.DispositionHold}, {"repo-2", "two.go", domain.DispositionHold},
		{"repo-2", "one.go", domain.DispositionProceed}, {"repo-1", "two.go", domain.DispositionProceed},
		{"repo-2", "old.go", domain.DispositionProceed},
	} {
		waiting.RepoTargets = []domain.RepoTarget{{RepoID: tc.repo}}
		d := recordDelivery(t, ff, waiting, domain.Hash("commit-"+string(tc.repo)+tc.file), dispatch.ChangedPathsField, `["`+tc.file+`"]`)
		equal(t, string(tc.repo)+" "+tc.file, mergeDisposition(t, ff, t.Context(), d).Kind, tc.want)
	}
}

// TestBreakerAsksForChecksOnTheMergedTree: a merge on the code of a fault proceeds only when its
// required probes passed on a tree that contains the faulty code, not on the worker's own commit.
func TestBreakerAsksForChecksOnTheMergedTree(t *testing.T) {
	const commit = "0123456789012345678901234567890123456789"
	for _, tc := range []struct {
		name         string
		commit       string
		tree         string
		leased       time.Duration // after the faulty code landed
		laterFailure bool
		want         domain.DispositionKind
	}{
		{"on the worker's own commit", "", "", time.Minute, false, domain.DispositionHold},
		{"on a commit without the tree", commit, "", time.Minute, false, domain.DispositionHold},
		{"before the faulty code landed", commit, commit, -time.Minute, false, domain.DispositionHold},
		{"on the merged tree", commit, commit, time.Minute, false, domain.DispositionProceed},
		{"a later failure on this delivery", commit, commit, time.Minute, true, domain.DispositionHold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ff.db.tx.repositories = []domain.Repository{{ID: "repo-1"}}
			defect, d := ff.create(), ff.create()
			target := []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/a"}}}
			defect.RepoTargets, d.RepoTargets = target, target
			put(&ff.db.tx.dossiers, defect.ID, defect)
			defect = recordDelivery(t, ff, defect, "faulty", dispatch.ChangedPathsField, `["pkg/a/x.go"]`)
			landDelivery(t, ff, defect, "refs/heads/main")
			defectEvent(t, ff, defect)

			d.Intent.Acceptance = []domain.Check{{ID: "check-1", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}}
			d = recordDelivery(t, ff, d, "waiting", dispatch.ChangedPathsField, `["pkg/a/x.go"]`)
			leased := ff.clock.at.Add(tc.leased)
			put(&ff.db.tx.runs, "run-1", domain.Run{ID: "run-1", DossierID: &d.ID, Role: domain.RunVerifier, IntentRev: d.Intent.Rev, LeasedAt: &leased, EndedAt: &leased, Outcome: ptr(domain.RunSucceeded)})
			ff.db.tx.probes = append(ff.db.tx.probes, domain.ProbeResult{ID: "probe-1", DossierID: d.ID, IntentRev: d.Intent.Rev,
				DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "check-1", RunID: "run-1", Result: domain.VerificationPass, RecordedAt: leased})
			recorded := processorEvent(ff.ids, domain.EventProbeRecorded, domain.EntityProbe, "probe-1", &d.ID, leased)
			if tc.commit != "" {
				recorded.Detail.Changes = unwrap(fieldChange(nil, domain.TestedCommitField, "", tc.commit))(t)
			}
			if tc.tree != "" {
				recorded.Detail.Changes = unwrap(fieldChange(recorded.Detail.Changes, domain.TestedTreeField, "", tc.tree))(t)
				recorded.Detail.Changes = unwrap(fieldChange(recorded.Detail.Changes, domain.TargetCommitField, "", commit))(t)
			}
			check(t, ff.db.tx.AppendEvent(t.Context(), recorded))
			if tc.laterFailure {
				put(&ff.db.tx.runs, "run-2", domain.Run{ID: "run-2", DossierID: &d.ID, Role: domain.RunVerifier,
					IntentRev: d.Intent.Rev, LeasedAt: &leased, EndedAt: &leased, Outcome: ptr(domain.RunSucceeded)})
				failed := ff.db.tx.probes[len(ff.db.tx.probes)-1]
				failed.ID, failed.RunID, failed.Result = "probe-2", "run-2", domain.VerificationFail
				ff.db.tx.probes = append(ff.db.tx.probes, failed)
				check(t, ff.db.tx.AppendEvent(t.Context(), processorEvent(ff.ids, domain.EventProbeRecorded,
					domain.EntityProbe, failed.ID, &d.ID, leased)))
			}
			equal(t, "disposition", mergeDisposition(t, ff, t.Context(), d).Kind, tc.want)
		})
	}
}

func TestBreakerRejectsMovedPublicationTree(t *testing.T) {
	for _, tc := range []struct {
		name    string
		advance time.Duration
	}{
		{"during the breaker window", 0},
		{"after the breaker window", 48 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const checked = "0123456789012345678901234567890123456789"
			const moved = "9876543210987654321098765432109876543210"
			ff := newFleetFixture(t)
			ctx := t.Context()
			d, req := setupGreenMerge(t, ff, "")
			req.Uncertainties = nil
			d.RepoTargets[0].PathsHint = []string{"a.go"}
			put(&ff.db.tx.dossiers, d.ID, d)
			ff.db.tx.repositories[0].Targets = []domain.PublicationTarget{{Branch: req.Target}}
			defect := ff.create()
			defect.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"a.go"}}}
			defect = recordDelivery(t, ff, defect, "faulty", dispatch.ChangedPathsField, `["a.go"]`)
			landDelivery(t, ff, defect, req.Target)
			defectEvent(t, ff, defect)

			recordPass := func(tree string, reused bool) {
				ff.clock.at = ff.clock.at.Add(time.Minute)
				runID := ff.ids.NewID()
				put(&ff.db.tx.runs, runID, domain.Run{ID: runID, DossierID: &d.ID, Role: domain.RunVerifier,
					IntentRev: d.Intent.Rev, LeasedAt: ptr(ff.clock.at), EndedAt: ptr(ff.clock.at), Outcome: ptr(domain.RunSucceeded)})
				probeID := ff.ids.NewID()
				ff.db.tx.probes = append(ff.db.tx.probes, domain.ProbeResult{ID: probeID, DossierID: d.ID,
					IntentRev: d.Intent.Rev, DeliverySHA256: d.Delivery.ArtifactSHA256, CheckID: "check-1",
					RunID: runID, Result: domain.VerificationPass, RecordedAt: ff.clock.at})
				event := processorEvent(ff.ids, domain.EventProbeRecorded, domain.EntityProbe, probeID, &d.ID, ff.clock.at)
				event.Detail.Changes = unwrap(fieldChange(nil, domain.TestedCommitField, "", checked))(t)
				event.Detail.Changes = unwrap(fieldChange(event.Detail.Changes, domain.TestedTreeField, "", tree))(t)
				event.Detail.Changes = unwrap(fieldChange(event.Detail.Changes, domain.TargetCommitField, "", checked))(t)
				if reused {
					event.Detail.ReasonCode = "reused_from:" + string(d.Delivery.ArtifactSHA256)
				}
				check(t, ff.db.tx.AppendEvent(ctx, event))
			}

			initial := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "initial hold", initial.SideEffect.Reason, authorizationRequired)
			recordPass(checked, false)
			ff.clock.at = ff.clock.at.Add(tc.advance)
			preflight := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "preliminary reservation", preflight.Allowed, true)
			req.Publish = &MergeRefUpdate{RepoID: "repo-1", OldOID: moved, NewOID: checked, TreeOID: checked}
			cmd := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: l0, at: ff.clock.at}
			disposition := unwrap(cmd.policyDisposition(d, req))(t).Disposition
			equal(t, "the checked tree on a different base still needs proof", disposition.Kind, domain.DispositionHold)
			req.Publish.OldOID = checked
			first := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "checked tree reserved", first.SideEffect.ResultRef, checked)
			req.Publish = &MergeRefUpdate{RepoID: "repo-1", OldOID: checked, NewOID: moved, TreeOID: moved, NotAppliedOID: moved}
			unmatched := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "mismatched stale candidate preserves the grant", unmatched.SideEffect.State, domain.SideEffectRequested)
			equal(t, "mismatched stale candidate cannot publish", unmatched.Allowed, false)
			req.Publish.NotAppliedOID = checked
			denied := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "moved tree denied", denied.Allowed, false)
			equal(t, "operation held again", denied.SideEffect.State, domain.SideEffectFenceRejected)
			equal(t, "waiting for fresh proof", denied.SideEffect.Reason, authorizationRequired)
			hold, err := cmd.decideDefectHold(d, denied.SideEffect)
			check(t, err)
			equal(t, "previous evidence does not release the hold", hold.over, false)

			recordPass(moved, true)
			reused := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "reused proof cannot authorize publication", reused.Allowed, false)
			recordPass(moved, false)
			allowed := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "new tree authorized with fresh proof", allowed.Allowed, true)
			equal(t, "permit names the checked candidate", allowed.SideEffect.ResultRef, moved)
		})
	}
}

// setupGreenMerge builds a dossier delivered with every required probe passing, a leased merge run
// on it, and a member record for its owner. req carries an undeclared direction uncertainty so the
// autonomy policy holds the merge (SPEC §9.10), the same way an unauthorized protected merge holds today.
func setupGreenMerge(t *testing.T, ff *fleetFixture, authPrefs string) (domain.Dossier, CheckSideEffectRequest) {
	t.Helper()
	d := unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.repoDraft()))(t)
	artifact := domain.Hash(strings.Repeat("e", 64))
	d.Delivery = &domain.Delivery{ArtifactSHA256: artifact, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
	d.State = domain.DossierDelivered
	delivery := processorEvent(ff.ids, domain.EventDossierStateChanged, domain.EntityDossier, d.ID, &d.ID, ff.clock.at)
	delivery.Detail.ReasonCode, delivery.Detail.ArtifactHashes = "run_receipt", []domain.Hash{artifact}
	check(t, ff.db.tx.AppendEvent(t.Context(), delivery))
	d = ff.smallDelivery(d)
	if authPrefs != "" {
		put(&ff.db.tx.members, d.Owner, domain.TeamMember{ID: d.Owner, AuthorizationPrefs: json.RawMessage(authPrefs)})
	}
	run := domain.Run{
		ID: "merge-run", Role: domain.RunMerge, DossierID: &d.ID, IntentRev: d.Intent.Rev,
		LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash("nonce-1"), NodeID: ff.node.ID,
	}
	put(&ff.db.tx.runs, run.ID, run)
	lease := processorEvent(ff.ids, domain.EventRunLeased, domain.EntityRun, run.ID, &d.ID, ff.clock.at)
	lease.Detail.ArtifactHashes = []domain.Hash{artifact}
	check(t, ff.db.tx.AppendEvent(t.Context(), lease))
	req := CheckSideEffectRequest{
		OpID:      domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main"),
		DossierID: d.ID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, LeaseNonce: "nonce-1",
		IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: "refs/heads/main",
		Uncertainties: []domain.UncertaintyClass{domain.UncertaintyDirectionIntent},
	}
	return d, req
}

// TestAutoWhenGreenAuthorizesMergeWithoutAsk requirement: a member who opted into
// {"protected_merge":"auto_when_green"} gets a held protected merge authorized by L0, with no
// authorization Ask opened, once the delivery's required probes all passed and no open P0/P1
// finding names the dossier (SPEC §9.10).
func TestAutoWhenGreenAuthorizesMergeWithoutAsk(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d, req := setupGreenMerge(t, ff, `{"protected_merge":"auto_when_green"}`)

	res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
	equal(t, "merge authorized without an Ask", res.Allowed, true)
	equal(t, "no rejection reason", res.Reason, "")

	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	equal(t, "no authorization Ask opened", len(asks), 0)

	rows := unwrap(ff.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventSideEffectRequested}}))(t)
	equal(t, "side effect requested row recorded", len(rows), 1)
	decision := rows[0].Detail.Decision
	if decision == nil {
		t.Fatal("decision log not recorded with the effect")
	}
	equal(t, "decision carries the policy version", decision.PolicyVersion != "", true)
	if !slices.Contains(decision.Facts.EvidenceRefs, autoWhenGreenEvidenceRef) {
		t.Fatalf("decision facts = %+v, want the auto_when_green pref recorded", decision.Facts)
	}
}

// TestAutoWhenGreenStillAsksWithOpenP1Finding requirement: an open P1 finding naming the dossier
// still opens the usual authorization Ask, even though the owner opted into auto_when_green and
// every required probe passed (SPEC §9.10).
func TestAutoWhenGreenStillAsksWithOpenP1Finding(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d, req := setupGreenMerge(t, ff, `{"protected_merge":"auto_when_green"}`)
	ff.db.tx.findings = append(ff.db.tx.findings, domain.AuditFinding{
		ID: "finding-1", DossierID: d.ID, Severity: domain.SeverityP1, State: domain.FindingOpen,
	})

	res := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
	equal(t, "merge still held", res.Allowed, false)
	equal(t, "authorization required", res.Reason, authorizationRequired)

	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	equal(t, "authorization Ask opened", len(asks), 1)
	equal(t, "ask kind", asks[0].Kind, domain.AskAuthorization)
}

func TestHeldWaitDerivedFromLatestRejection(t *testing.T) {
	d := domain.Dossier{ID: "d1", State: domain.DossierRunning, WaitingOn: domain.WaitNone}
	se := func(state domain.SideEffectState, predicate string) domain.SideEffect {
		return domain.SideEffect{OpID: "op", DossierID: d.ID, State: state, HeldPredicate: predicate}
	}
	held := dossierWaits([]domain.Dossier{d}, nil, nil, nil, []domain.SideEffect{se(domain.SideEffectFenceRejected, "X")}, nil, nil)
	if len(held) != 1 || held[0].Detail == nil || held[0].Detail.Token != "X" || held[0].Detail.HeldPredicate != "X" {
		t.Fatalf("held wait = %+v", held)
	}
	released := dossierWaits([]domain.Dossier{d}, nil, nil, nil, []domain.SideEffect{se(domain.SideEffectRequested, "")}, nil, nil)
	equal(t, "a granted check lifts the hold", len(released), 0)
}

// TestDispositionsAreWhiteBoxLedgerRecords checks that both outcomes of the policy function are committed
// with the effect they govern, carrying the policy version and the facts that produced them.
func TestDispositionsAreWhiteBoxLedgerRecords(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	d := ff.create()
	req := CheckSideEffectRequest{OpID: domain.Hash(strings.Repeat("a", 64)), DossierID: d.ID, Action: domain.ActionMessage, Target: "ops-channel"}
	run := domain.Run{ID: "run-1", Role: domain.RunWorker, DossierID: &d.ID, IntentRev: d.Intent.Rev, LeaseEpoch: 1}
	exp := ff.clock.at.Add(time.Hour)
	run.LeaseExpiresAt = &exp
	req.RunID, req.LeaseEpoch, req.IntentRev = run.ID, run.LeaseEpoch, d.Intent.Rev
	req.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
	put(&ff.db.tx.runs, run.ID, run)

	decisions := func() []domain.AuditRow {
		rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventSideEffectRequested, domain.EventSideEffectFenceRejected}}))(t)
		return slices.DeleteFunc(rows, func(r domain.AuditRow) bool { return r.Detail.Decision == nil })
	}
	c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: l0, at: ff.clock.at}
	check(t, c.declareUncertainties(d, run, req))
	held := unwrap(c.policyDisposition(d, req))(t)
	equal(t, "undeclared direction uncertainty holds", held.Disposition.Kind, domain.DispositionHold)

	held2, err := c.persistSideEffectCheck(nil, d, run, req, true, authorizationRequired, held.Disposition.HeldPredicate, &held)
	check(t, err)
	rows := decisions()
	equal(t, "hold logged with its effect", len(rows), 1)
	got := rows[0].Detail.Decision
	equal(t, "hold carries policy version", got.PolicyVersion, held.PolicyVersion)
	equal(t, "hold carries reversibility", got.Facts.Reversibility, domain.Irreversible)
	equal(t, "hold carries blast radius", got.Facts.BlastRadius, "ops-channel")
	equal(t, "hold carries fleet exposure ref", got.Facts.FleetExposureRef, domain.ID("fleet"))
	equal(t, "hold carries predicate", got.Disposition.HeldPredicate != "" && got.Disposition.Reason != "", true)
	equal(t, "effect row and decision share a transaction", held2.HeldPredicate, got.Disposition.HeldPredicate)

	proceed := domain.DecisionLog{PolicyVersion: "policy-v9", Facts: domain.EffectFacts{ID: "x", Reversibility: domain.Reversible, FleetExposureRef: "fleet"},
		Disposition: domain.Disposition{Kind: domain.DispositionProceed, Reason: "policy policy-v9"}}
	req.OpID = domain.Hash(strings.Repeat("b", 64))
	_, err = c.persistSideEffectCheck(nil, d, run, req, true, "", "", &proceed)
	check(t, err)
	rows = decisions()
	equal(t, "proceed logged too", len(rows), 2)
	got = rows[1].Detail.Decision
	equal(t, "proceed kind", got.Disposition.Kind, domain.DispositionProceed)
	equal(t, "proceed carries policy version", got.PolicyVersion, "policy-v9")
	equal(t, "proceed carries facts", got.Facts.Reversibility, domain.Reversible)
}

func TestDossierViewSurfacesDecisions(t *testing.T) {
	ff := newFleetFixture(t)
	d := ff.create()
	op := domain.Hash(strings.Repeat("c", 64))
	// As an earlier release stored it: the breaker had tripped, and another condition gave the reason.
	var decision domain.DecisionLog
	check(t, json.Unmarshal([]byte(`{"policy_version":"policy-v1","facts":{"escaped_defect":true},"disposition":{"kind":"Hold","held_predicate":"X"}}`), &decision))
	ev := domain.AuditRow{EventID: "e1", Kind: domain.EventSideEffectFenceRejected, EntityKind: domain.EntitySideEffect, EntityID: domain.ID(op), DossierID: &d.ID,
		Detail: domain.EventDetail{Decision: &decision}}
	unwrap(write(t.Context(), ff.svc.(*service), l0, func(c command) (struct{}, error) { return struct{}{}, c.tx.AppendEvent(t.Context(), ev) }))(t)
	view := unwrap(ff.svc.DossierView(t.Context(), d.ID))(t)
	if len(view.Decisions) != 1 || view.Decisions[0].OpID != op || view.Decisions[0].Decision.Disposition.HeldPredicate != "X" {
		t.Fatalf("decisions = %+v", view.Decisions)
	}
	if shown := string(unwrap(json.Marshal(view.Decisions[0]))(t)); !strings.Contains(shown, `"escaped_defect":true`) {
		t.Errorf("the tripped breaker is lost: %s", shown)
	}
}

func TestSetAutonomyIsHumanRatified(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	ids := &sequentialIDs{}
	svc := New(db, &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}, ids, Config{}, nil, nil)
	read := func() domain.AutonomyPolicy {
		var ap domain.AutonomyPolicy
		check(t, db.View(ctx, func(r store.Reader) (err error) { _, ap, err = genome.ReadAutonomyPolicy(ctx, r, ""); return }))
		return ap
	}
	want := domain.AutonomyPolicy{
		Envelope: domain.DelegatedEnvelope{
			AcceptableUncertainties:  []domain.UncertaintyClass{domain.UncertaintyDetailNaming, domain.UncertaintyDirectionScope},
			IrreversibleActionBudget: domain.IrreversibleBudget{MaxActions: 7, WindowSeconds: 3600},
			IrreversibilityTolerance: domain.StagedReversible,
		},
		Taxonomy: map[domain.UncertaintyClass]bool{domain.UncertaintyDetailNaming: true, domain.UncertaintyDirectionScope: true},
	}
	for _, kind := range []domain.PrincipalKind{domain.PrincipalL3, domain.PrincipalRun, domain.PrincipalKernel} {
		if _, err := svc.SetAutonomy(ctx, domain.Principal{ID: "bot", Kind: kind}, want); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s principal: err = %v, want ErrForbidden", kind, err)
		}
	}
	for range 2 { // a second direct edit is not held by the promotion cooldown
		gv := unwrap(svc.SetAutonomy(ctx, owner, want))(t)
		if !gv.Active || gv.Track != domain.TrackPolicyPack {
			t.Fatalf("version = %+v", gv)
		}
		want.Envelope.IrreversibleActionBudget.MaxActions++
		equal(t, "stored autonomy", read().Envelope.IrreversibleActionBudget.MaxActions, want.Envelope.IrreversibleActionBudget.MaxActions-1)
	}
	if !read().Acceptable(domain.UncertaintyDirectionScope) {
		t.Fatal("taxonomy was not stored")
	}
}

func TestStandardMergeAuthorizationRequiresApprovedReview(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		noPreference, noApproval bool
		severity                 domain.Severity
	}{
		{name: "approved and green"},
		{name: "missing preference", noPreference: true},
		{name: "missing approval", noApproval: true},
		{name: "open P0", severity: domain.SeverityP0},
		{name: "open P1", severity: domain.SeverityP1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
			ctx := t.Context()
			if !tc.noPreference {
				put(&ff.db.tx.members, d.Owner, domain.TeamMember{ID: d.Owner, AuthorizationPrefs: json.RawMessage(`{"protected_merge":"auto_when_green"}`)})
			}
			reviewer := pullReviewFixtureRole(t, ff, domain.RunReviewer)
			verifier := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			completeReviewProbe(t, ff, *verifier.Run, commit.SHA256)
			if tc.noApproval {
				pull := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{
					NodeID: ff.node.ID,
				}))(t)
				equal(t, "merge leased", pull.Leased, false)
				return
			}
			req := dispositionReceipt(t, *reviewer.Run, commit.SHA256, domain.DecisionApprove)
			req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
			lease := pullReviewFixtureRole(t, ff, domain.RunMerge)
			if tc.severity != "" {
				ff.db.tx.findings = append(ff.db.tx.findings, domain.AuditFinding{
					ID: "finding", DossierID: d.ID, Severity: tc.severity, State: domain.FindingOpen,
				})
			}
			request := reviewPublicationRequest(d, lease, commit.SHA256)
			request.Uncertainties = []domain.UncertaintyClass{domain.UncertaintyDirectionIntent}
			result := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, request))(t)
			asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
			if tc.noPreference || tc.severity != "" {
				equal(t, "permit", result.Allowed, false)
				equal(t, "reason", result.Reason, authorizationRequired)
				equal(t, "ask count", len(asks), 1)
				equal(t, "ask kind", asks[0].Kind, domain.AskAuthorization)
				return
			}
			equal(t, "permit", result.Allowed, true)
			equal(t, "ask count", len(asks), 0)
			rows := unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventSideEffectRequested}}))(t)
			if len(rows) != 1 || rows[0].Detail.Decision == nil || !slices.Contains(rows[0].Detail.Decision.Facts.EvidenceRefs, autoWhenGreenEvidenceRef) {
				t.Fatal("missing automatic authorization audit evidence")
			}
		})
	}
}

// TestBreakerHoldsOtherEffectsOfRelatedWork: a deployment changes no file to compare, so after a
// defect the key result or a repository without paths_hint still relates it to the defective item.
func TestBreakerHoldsOtherEffectsOfRelatedWork(t *testing.T) {
	target := func(repo domain.ID, hints ...string) []domain.RepoTarget {
		return []domain.RepoTarget{{RepoID: repo, PathsHint: hints}}
	}
	for _, tc := range []struct {
		name            string
		sameKR          bool
		landed, waiting []domain.RepoTarget
		shared          string // empty when the deployment proceeds
	}{
		{"the same key result", true, nil, nil, "the key result"},
		{"a repository without a hint", false, target("repo-1"), target("repo-1", "pkg/a"), "the repository"},
		{"the same hint", false, target("repo-1", "pkg/a"), target("repo-1", "pkg/a"), "pkg/a"},
		{"other hints", false, target("repo-1", "pkg/a"), target("repo-1", "pkg/b"), ""},
		{"another repository", false, target("repo-1"), target("repo-2"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			defect, d := ff.create(), ff.create()
			defect.RepoTargets, d.RepoTargets = tc.landed, tc.waiting
			if !tc.sameKR {
				d.KRID = "kr-other"
			}
			put(&ff.db.tx.dossiers, defect.ID, defect)
			put(&ff.db.tx.sideEffects, "op-deploy", domain.SideEffect{OpID: "op-deploy", DossierID: defect.ID,
				Action: domain.ActionDeploy, Target: "place", State: domain.SideEffectCommitted, RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at})
			defectEvent(t, ff, defect)
			c := command{s: ff.svc.(*service), ctx: t.Context(), tx: &ff.db.tx, actor: l0, at: ff.clock.at}
			got, _, err := c.escapedDefect(d, domain.SideEffect{DossierID: d.ID, Action: domain.ActionDeploy, Target: "place"}, time.Hour, time.Time{}, nil)
			check(t, err)
			equal(t, "held", got.predicate != "", tc.shared != "")
			if !strings.Contains(got.predicate, tc.shared) {
				t.Errorf("%q does not name %s", got.predicate, tc.shared)
			}
		})
	}
}
