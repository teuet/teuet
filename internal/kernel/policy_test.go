package kernel

import (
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

func TestToleranceHoldsActions(t *testing.T) {
	for _, tc := range []struct {
		action    domain.SideEffectAction
		tolerance domain.Reversibility
		required  domain.Reversibility
	}{
		{domain.ActionMerge, domain.Reversible, domain.StagedReversible},
		{domain.ActionPublish, domain.Reversible, domain.StagedReversible},
		{domain.ActionPush, domain.Reversible, domain.StagedReversible},
		{domain.ActionDeploy, domain.Reversible, domain.Irreversible},
		{domain.ActionDeploy, domain.StagedReversible, domain.Irreversible},
		{domain.ActionDelete, domain.StagedReversible, domain.Irreversible},
		{domain.ActionMessage, domain.StagedReversible, domain.Irreversible},
	} {
		t.Run(string(tc.action)+"/"+string(tc.tolerance), func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			_, ap, err := genome.ReadAutonomyPolicy(ctx, &ff.db.tx, "")
			check(t, err)
			ap.Envelope.IrreversibilityTolerance = tc.tolerance
			unwrap(ff.svc.SetAutonomy(ctx, owner, ap))(t)
			d, req := setupGreenMerge(t, ff, "")
			req.Uncertainties = nil
			req.Action = tc.action
			req.OpID = domain.SideEffectOpID(d.ID, req.IntentRev, req.Action, req.Target)
			result := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
			equal(t, "allowed", result.Allowed, false)
			equal(t, "held", result.Reason, authorizationRequired)
			asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
			equal(t, "questions", len(asks), 1)
			equal(t, "owner", asks[0].Addressee, d.Owner)
			equal(t, "kind", asks[0].Kind, domain.AskAuthorization)
			view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
			equal(t, "decisions", len(view.Decisions), 1)
			reason := view.Decisions[0].Decision.Disposition.Reason
			for _, message := range []string{reason, asks[0].Question} {
				if !strings.Contains(message, "irreversibility tolerance "+string(tc.tolerance)) ||
					!strings.Contains(message, "teuet autonomy set --tolerance "+string(tc.required)) {
					t.Fatalf("hold explanation = %q", message)
				}
			}
			unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: asks[0].ID, Option: "approve"}))(t)
			equal(t, "approved retry", unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t).Allowed, true)
		})
	}
	for _, level := range []domain.Reversibility{domain.Reversible, domain.StagedReversible} {
		ap := domain.AutonomyPolicy{Envelope: domain.DelegatedEnvelope{IrreversibilityTolerance: level}}
		got := policy(domain.EffectFacts{Reversibility: level}, ap, "policy-v1", domain.IrreversibleBudgetCounter{})
		equal(t, string(level)+" at tolerance", got.Kind, domain.DispositionProceed)
	}
}

func TestDefaultToleranceUnchanged(t *testing.T) {
	f := newL3HoldFixture(t)
	d := f.createDossier(t)
	f.write(t, func(c command) error {
		_, ap, err := genome.ReadAutonomyPolicy(c.ctx, c.tx, d.PolicyPackVer)
		check(t, err)
		equal(t, "default tolerance", ap.Envelope.IrreversibilityTolerance, domain.Irreversible)
		for _, action := range []domain.SideEffectAction{domain.ActionMerge, domain.ActionPublish, domain.ActionDeploy} {
			req := CheckSideEffectRequest{Action: action, Target: "refs/heads/main"}
			got := unwrap(c.policyDisposition(d, req))(t)
			equal(t, string(action), got.Disposition.Kind, domain.DispositionProceed)
		}
		return nil
	})
}

func TestIrreversibleBudgetStillApplies(t *testing.T) {
	ap := domain.AutonomyPolicy{Envelope: domain.DelegatedEnvelope{
		IrreversibilityTolerance: domain.Irreversible,
		IrreversibleActionBudget: domain.IrreversibleBudget{MaxActions: 1, WindowSeconds: 3600},
	}}
	facts := domain.EffectFacts{Reversibility: domain.Irreversible}
	got := policy(facts, ap, "policy-v1", domain.IrreversibleBudgetCounter{Used: 1})
	equal(t, "exhausted", got.Kind, domain.DispositionHold)
	if !strings.Contains(got.Reason, "irreversible-action budget exhausted") {
		t.Fatal(got.Reason)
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
		OpID: "op-merge", DossierID: defect.ID, Action: domain.ActionDeploy, State: domain.SideEffectCommitted, RequestedAt: ff.clock.at,
	})
	disposition := func(action domain.SideEffectAction) domain.Disposition {
		c := command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, actor: l0, at: ff.clock.at}
		return unwrap(c.policyDisposition(d, CheckSideEffectRequest{OpID: "op-next", Action: action, Target: "refs/heads/main"}))(t).Disposition
	}
	equal(t, "no defect: merge proceeds", disposition(domain.ActionMerge).Kind, domain.DispositionProceed)

	unwrap(write(ctx, ff.svc.(*service), l0, func(c command) (domain.Dossier, error) {
		return d, c.tx.AppendEvent(ctx, c.event(domain.EventDefectReported, domain.EntityDossier, defect.ID, &defect.ID))
	}))(t)
	before := maps.Clone(ff.db.tx.genomes)
	got := disposition(domain.ActionDeploy)
	equal(t, "defect holds the affected class", got.Kind, domain.DispositionHold)
	if got.HeldPredicate == "" || !strings.Contains(got.Reason, "circuit-breaker") {
		t.Fatalf("breaker hold = %+v", got)
	}
	equal(t, "other classes keep proceeding", disposition(domain.ActionPush).Kind, domain.DispositionProceed)
	equal(t, "the breaker writes no policy", reflect.DeepEqual(before, ff.db.tx.genomes), true)
}

func defectEvent(t *testing.T, ff *fleetFixture, d domain.Dossier) {
	t.Helper()
	runCmd(t, ff, func(c command) error {
		return c.tx.AppendEvent(c.ctx, c.event(domain.EventDefectReported, domain.EntityDossier, d.ID, &d.ID))
	})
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

func TestLegacyMergePreferenceIsIgnored(t *testing.T) {
	ff := newFleetFixture(t)
	d, req := setupGreenMerge(t, ff, `{"protected_merge":"auto_when_green"}`)
	result := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, req))(t)
	equal(t, "authorization still required", result.Reason, authorizationRequired)
	asks := unwrap(ff.db.tx.Asks(t.Context(), &d.ID))(t)
	equal(t, "authorization question opened", len(asks), 1)
}

func TestHeldWaitDerivedFromLatestRejection(t *testing.T) {
	d := domain.Dossier{ID: "d1", State: domain.DossierRunning, WaitingOn: domain.WaitNone}
	se := func(state domain.SideEffectState, predicate string) domain.SideEffect {
		return domain.SideEffect{OpID: "op", DossierID: d.ID, State: state, HeldPredicate: predicate}
	}
	held := dossierWaits([]domain.Dossier{d}, nil, nil, nil, []domain.SideEffect{se(domain.SideEffectFenceRejected, "X")}, nil, nil, nil, time.Time{})
	if len(held) != 1 || held[0].Detail == nil || held[0].Detail.Token != "X" || held[0].Detail.HeldPredicate != "X" {
		t.Fatalf("held wait = %+v", held)
	}
	released := dossierWaits([]domain.Dossier{d}, nil, nil, nil, []domain.SideEffect{se(domain.SideEffectRequested, "")}, nil, nil, nil, time.Time{})
	equal(t, "a granted check lifts the hold", released[0].Detail.HeldPredicate, "")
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
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	verifier := pullRole(t, ff, domain.RunVerifier)
	completeReviewProbe(t, ff, *verifier.Run, commit.SHA256)
	reviewer := pullRole(t, ff, domain.RunReviewer)
	pull := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "merge waits for approval", pull.Leased, false)
	req := dispositionReceipt(t, *reviewer.Run, commit.SHA256, domain.DecisionApprove)
	req.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 reviewed")}
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, req))(t)
	lease := pullRole(t, ff, domain.RunMerge)
	result := unwrap(ff.svc.CheckSideEffect(t.Context(), ff.nodeAct, reviewPublicationRequest(d, lease, commit.SHA256)))(t)
	equal(t, "reviewed and checked delivery gets a permit", result.Allowed, true)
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
			got, err := c.escapedDefect(d, domain.SideEffect{DossierID: d.ID, Action: domain.ActionDeploy, Target: "place"}, time.Hour)
			check(t, err)
			equal(t, "held", got.predicate != "", tc.shared != "")
			if !strings.Contains(got.predicate, tc.shared) {
				t.Errorf("%q does not name %s", got.predicate, tc.shared)
			}
		})
	}
}
