package kernel

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestPlanningAndIntentValidation(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	l3 := domain.Principal{ID: "coordinator", Kind: domain.PrincipalL3}
	_, err := f.svc.CreateObjective(ctx, l3, "Objective", 1)
	equal(t, "objective authority", errors.Is(err, ErrForbidden), true)
	_, err = f.svc.CreateKeyResult(ctx, owner, "missing", "Result")
	equal(t, "unknown objective", errors.Is(err, store.ErrNotFound), true)
	check(t, f.svc.SetObjectivePriority(ctx, owner, f.kr.ObjectiveID, 3))
	before := len(f.db.tx.events)
	check(t, f.svc.SetObjectivePriority(ctx, owner, f.kr.ObjectiveID, 3))
	equal(t, "priority replay", len(f.db.tx.events), before)

	// P0 budget exemption (SPEC §10.1): Emergency may be set only by a human, never L3.
	equal(t, "emergency authority", errors.Is(f.svc.SetObjectiveEmergency(ctx, l3, f.kr.ObjectiveID, true), ErrForbidden), true)
	obj, err := f.db.tx.Objective(ctx, f.kr.ObjectiveID)
	check(t, err)
	equal(t, "emergency default false", obj.Emergency, false)
	check(t, f.svc.SetObjectiveEmergency(ctx, owner, f.kr.ObjectiveID, true))
	obj, err = f.db.tx.Objective(ctx, f.kr.ObjectiveID)
	check(t, err)
	equal(t, "emergency set by human", obj.Emergency, true)
	beforeEmergency := len(f.db.tx.events)
	check(t, f.svc.SetObjectiveEmergency(ctx, owner, f.kr.ObjectiveID, true))
	equal(t, "emergency replay", len(f.db.tx.events), beforeEmergency)
	check(t, f.svc.SetObjectiveEmergency(ctx, owner, f.kr.ObjectiveID, false))
	obj, err = f.db.tx.Objective(ctx, f.kr.ObjectiveID)
	check(t, err)
	equal(t, "emergency cleared by human", obj.Emergency, false)
	before = len(f.db.tx.events)
	for _, tc := range []struct {
		name string
		edit func(*domain.DossierDraft)
		want error
	}{
		{"empty KR", func(d *domain.DossierDraft) { d.KRID = "" }, ErrInvalid},
		{"unknown KR", func(d *domain.DossierDraft) { d.KRID = "missing" }, store.ErrNotFound},
		{"empty goal", func(d *domain.DossierDraft) { d.Intent.Goal = " " }, ErrInvalid},
		{"unknown complexity", func(d *domain.DossierDraft) { d.ComplexityTier = ptr(domain.ComplexityTier("XL")) }, ErrInvalid},
		{"duplicate check", func(d *domain.DossierDraft) {
			c := domain.Check{ID: "probe", Kind: domain.CheckProbe, Spec: "Run the fixture"}
			d.Intent.Acceptance = []domain.Check{c, c}
		}, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draft := f.draft()
			tc.edit(&draft)
			_, err := f.svc.CreateDossier(ctx, owner, draft)
			equal(t, "rejection", errors.Is(err, tc.want), true)
			equal(t, "no new events", len(f.db.tx.events), before)
		})
	}
	d := f.create()
	equal(t, "initial state", d.State, domain.DossierOpen)
	equal(t, "initial wait", d.WaitingOn, domain.WaitNone)
	equal(t, "initial revision", d.Rev, 1)
	equal(t, "initial intent revision", d.Intent.Rev, 1)
	equal(t, "default policy", d.PolicyPackVer, "phase0-v1")
	equal(t, "normalized command time", d.CreatedAt, utc(f.clock.at))
	equal(t, "canonical intent hash", d.Intent.SHA256, domain.SHA256Hex([]byte(`{"goal":"Deliver the fixture","acceptance":[]}`)))
	if d.Attempts == nil || d.Intent.Acceptance == nil || d.RepoTargets == nil || d.DependsOn == nil {
		t.Fatal("dossier creation returned a null list")
	}
}

func TestInterruptingCorrectionLimit(t *testing.T) {
	ctx := t.Context()
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}

	newEnv := func(t *testing.T) (*fixture, *service, domain.Dossier) {
		t.Helper()
		f := newFixture(t)
		s := f.svc.(*service)
		s.steering = steer.New(s.ids)
		return f, s, f.create()
	}
	seedRun := func(f *fixture, d domain.Dossier, id domain.ID, role domain.RunRole, leased bool) {
		run := domain.Run{
			ID: id, DossierID: &d.ID, Role: role, Runtime: "codex",
			IntentRev: d.Intent.Rev, StartedAt: f.clock.at,
		}
		if leased {
			run.NodeID = "node-1"
			run.LeaseEpoch = 1
		}
		put(&f.db.tx.runs, run.ID, run)
	}
	approach := func(s *service, d domain.Dossier, actor domain.Principal, text string, overrides ...domain.ID) steer.Result {
		return unwrap(s.ApplySteer(ctx, actor, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
			Overrides: overrides, Payload: domain.SteerPayload{Approach: &text},
		}))(t)
	}
	goal := func(s *service, d domain.Dossier, actor domain.Principal, text string, now bool, overrides ...domain.ID) steer.Result {
		intent := domain.IntentDraft{Goal: text}
		return unwrap(s.ApplySteer(ctx, actor, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Now: now, Overrides: overrides, Payload: domain.SteerPayload{Intent: &intent},
		}))(t)
	}

	t.Run("no run, queued run, and parked do not count", func(t *testing.T) {
		f, s, d := newEnv(t)
		for i, text := range []string{"a1", "a2", "a3"} {
			res := approach(s, f.dossier(d.ID), alice, text)
			equal(t, "no-run approach "+text, res.Outcome, steer.Applied)
			res = goal(s, f.dossier(d.ID), alice, "goal-"+text, true)
			equal(t, "no-run goal "+text, res.Outcome, steer.Applied)
			seedRun(f, f.dossier(d.ID), domain.ID("queued-"+text), domain.RunWorker, false)
			res = approach(s, f.dossier(d.ID), alice, "queued-"+text)
			equal(t, "queued-run approach "+text, res.Outcome, steer.Applied)
			if i == 0 {
				res = goal(s, f.dossier(d.ID), alice, "queued-goal-"+text, true)
				equal(t, "queued-run goal", res.Outcome, steer.Applied)
			}
		}
		cur := f.dossier(d.ID)
		unwrap(s.ApplySteer(ctx, alice, steer.Request{
			DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
			Payload: domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "pause"}},
		}))(t)
		for _, text := range []string{"p1", "p2", "p3"} {
			equal(t, "parked approach "+text, approach(s, f.dossier(d.ID), alice, text).Outcome, steer.Applied)
			equal(t, "parked goal "+text, goal(s, f.dossier(d.ID), alice, "parked-"+text, true).Outcome, steer.Applied)
		}
	})

	t.Run("leased worker, pre-start corrections, refusal, and two authors", func(t *testing.T) {
		f, s, d := newEnv(t)
		// Corrections before work starts do not use up the interrupting limit.
		equal(t, "pre-start 1", approach(s, f.dossier(d.ID), alice, "prep-1").Outcome, steer.Applied)
		equal(t, "pre-start 2", goal(s, f.dossier(d.ID), alice, "prep-goal", false).Outcome, steer.Applied)

		seedRun(f, f.dossier(d.ID), "w-1", domain.RunWorker, true)
		// A goal steer without --now leaves the leased worker running, so it does not interrupt.
		equal(t, "non-ending goal", goal(s, f.dossier(d.ID), alice, "non-ending", false).Outcome, steer.Applied)

		t0 := utc(f.clock.at)
		first := approach(s, f.dossier(d.ID), alice, "interrupt-1")
		equal(t, "first interrupting", first.Outcome, steer.Applied)

		f.clock.at = t0.Add(time.Minute)
		seedRun(f, f.dossier(d.ID), "w-2", domain.RunWorker, true)
		second := goal(s, f.dossier(d.ID), alice, "interrupt-2", true)
		equal(t, "second interrupting", second.Outcome, steer.Applied)

		f.clock.at = t0.Add(2 * time.Minute)
		seedRun(f, f.dossier(d.ID), "w-3", domain.RunWorker, true)
		third := approach(s, f.dossier(d.ID), alice, "interrupt-3")
		equal(t, "third interrupting refused", third.Outcome, steer.RateLimited)
		wantRetry := t0.Add(steer.CorrectionWindow)
		if third.RetryAt == nil || !third.RetryAt.Equal(wantRetry) {
			t.Fatalf("RetryAt = %v, want %v", third.RetryAt, wantRetry)
		}
		msg := third.RateLimitMessage()
		if !strings.Contains(msg, wantRetry.UTC().Format(time.RFC3339)) || !strings.Contains(msg, "teuet say") {
			t.Fatalf("refusal message = %q", msg)
		}
		equal(t, "no consolidation ask opened", len(unwrap(f.db.tx.Asks(ctx, &d.ID))(t)), 0)

		// Bob has an independent limit on the same item.
		equal(t, "second author allowed", approach(s, f.dossier(d.ID), bob, "bob-approach", first.Steer.ID).Outcome, steer.Applied)

		// Once the window clears, alice can interrupt again.
		f.clock.at = wantRetry
		seedRun(f, f.dossier(d.ID), "w-4", domain.RunWorker, true)
		equal(t, "accepted at retry time", goal(s, f.dossier(d.ID), alice, "after-window", true).Outcome, steer.Applied)
	})

	for _, role := range []domain.RunRole{domain.RunReviewer, domain.RunVerifier} {
		t.Run("leased "+string(role), func(t *testing.T) {
			f, s, d := newEnv(t)
			for i, name := range []string{"r1", "r2", "r3"} {
				seedRun(f, f.dossier(d.ID), domain.ID(name), role, true)
				res := goal(s, f.dossier(d.ID), alice, "rev-"+name, false)
				want := steer.Applied
				if i == 2 {
					want = steer.RateLimited
				}
				equal(t, string(role)+" "+name, res.Outcome, want)
			}
		})
	}

	t.Run("approved delivery", func(t *testing.T) {
		f, s, d := newEnv(t)
		approveDelivery := func(tag string) {
			cur := f.dossier(d.ID)
			art := domain.SHA256Hex([]byte("delivery-" + tag))
			revArt := domain.SHA256Hex([]byte("review-" + tag))
			cur.State = domain.DossierDelivered
			cur.Delivery = &domain.Delivery{ArtifactSHA256: art, IntentRev: cur.Intent.Rev, DeliveredAt: f.clock.at}
			put(&f.db.tx.dossiers, cur.ID, cur)
			delivEv := domain.AuditRow{
				EventID: domain.ID("deliv-" + tag), Kind: domain.EventDossierStateChanged,
				EntityKind: domain.EntityDossier, EntityID: cur.ID, DossierID: &cur.ID, Actor: l0, At: f.clock.at,
				Detail: domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{art}},
			}
			f.db.tx.events = append(f.db.tx.events, delivEv)
			runID := domain.ID("rev-run-" + tag)
			ended := f.clock.at
			out := domain.RunSucceeded
			revRun := domain.Run{
				ID: runID, DossierID: &cur.ID, Role: domain.RunReviewer, Runtime: "codex",
				NodeID: "node-1", LeaseEpoch: 1, IntentRev: cur.Intent.Rev,
				StartedAt: f.clock.at, EndedAt: &ended, Outcome: &out,
			}
			put(&f.db.tx.runs, revRun.ID, revRun)
			f.db.tx.events = append(f.db.tx.events, domain.AuditRow{
				EventID: domain.ID("lease-" + tag), Kind: domain.EventRunLeased,
				EntityKind: domain.EntityRun, EntityID: runID, DossierID: &cur.ID, Actor: l0, At: f.clock.at,
				Detail: domain.EventDetail{ArtifactHashes: []domain.Hash{art}},
			})
			v := domain.Verdict{
				ID: domain.ID("verdict-" + tag), DossierID: cur.ID, IntentRev: cur.Intent.Rev,
				ArtifactSHA256: art, Principal: domain.Principal{ID: runID, Kind: domain.PrincipalRun},
				Decision: domain.DecisionApprove, Provenance: domain.VerdictAgent,
				IdempotencyKey: dispatch.ReviewDispositionKey(revRun), CreatedAt: f.clock.at,
			}
			f.db.tx.verdicts = append(f.db.tx.verdicts, v)
			f.db.tx.events = append(f.db.tx.events, domain.AuditRow{
				EventID: domain.ID("verdict-ev-" + tag), Kind: domain.EventVerdictRecorded,
				EntityKind: domain.EntityVerdict, EntityID: v.ID, DossierID: &cur.ID, Actor: v.Principal, At: f.clock.at,
				Detail: domain.EventDetail{
					ReasonCode:     dispatch.ReviewDispositionCode,
					RelatedIDs:     []domain.ID{runID},
					ArtifactHashes: []domain.Hash{art, revArt},
				},
			})
		}
		for i, tag := range []string{"1", "2", "3"} {
			approveDelivery(tag)
			res := goal(s, f.dossier(d.ID), alice, "take-back-"+tag, false)
			want := steer.Applied
			if i == 2 {
				want = steer.RateLimited
			}
			equal(t, "approved delivery "+tag, res.Outcome, want)
		}
	})

	t.Run("reaffirming a goal never interrupts or uses a slot", func(t *testing.T) {
		openGoalContest := func(f *fixture, s *service, d domain.Dossier, useAliceSlots bool) (domain.Dossier, domain.ID) {
			d.Owner = alice.ID
			put(&f.db.tx.dossiers, d.ID, d)
			if useAliceSlots {
				seedRun(f, f.dossier(d.ID), "w-1", domain.RunWorker, true)
				g1 := goal(s, f.dossier(d.ID), alice, "goal-1", true)
				equal(t, "alice slot 1", g1.Outcome, steer.Applied)
				g2 := goal(s, f.dossier(d.ID), bob, "goal-2", false, g1.Steer.ID)
				equal(t, "bob override", g2.Outcome, steer.Applied)
				seedRun(f, f.dossier(d.ID), "w-2", domain.RunWorker, true)
				g3 := goal(s, f.dossier(d.ID), alice, "goal-3", true, g2.Steer.ID)
				equal(t, "alice slot 2 opens contest", g3.Outcome, steer.Contested)
				return f.dossier(d.ID), g3.Conflict.ID
			}
			g1 := goal(s, f.dossier(d.ID), bob, "goal-1", false)
			equal(t, "bob goal", g1.Outcome, steer.Applied)
			g2 := goal(s, f.dossier(d.ID), alice, "goal-2", false, g1.Steer.ID)
			equal(t, "alice override", g2.Outcome, steer.Applied)
			contested := goal(s, f.dossier(d.ID), bob, "goal-1", false, g2.Steer.ID)
			equal(t, "bob opens contest", contested.Outcome, steer.Contested)
			return f.dossier(d.ID), contested.Conflict.ID
		}

		// After two interrupting corrections by alice, reaffirmation with Now succeeds
		// and keeps the leased worker and delivery in place.
		f, s, d := newEnv(t)
		cur, conflictID := openGoalContest(f, s, d, true)
		cur.State = domain.DossierDelivered
		art := domain.SHA256Hex([]byte("kept-delivery"))
		cur.Delivery = &domain.Delivery{ArtifactSHA256: art, IntentRev: cur.Intent.Rev, DeliveredAt: f.clock.at}
		put(&f.db.tx.dossiers, cur.ID, cur)
		seedRun(f, cur, "w-keep", domain.RunWorker, true)
		intent := cur.Intent.IntentDraft
		res := unwrap(s.ApplySteer(ctx, alice, steer.Request{
			DossierID: cur.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Now: true, ResolvesConflictID: &conflictID, Payload: domain.SteerPayload{Intent: &intent},
		}))(t)
		equal(t, "reaffirmation applied after limit", res.Outcome, steer.Applied)
		keptRun := unwrap(f.db.tx.Run(ctx, "w-keep"))(t)
		equal(t, "leased worker kept", keptRun.EndedAt == nil && keptRun.LeaseEpoch == 1, true)
		after := f.dossier(cur.ID)
		equal(t, "delivery state kept", after.State, domain.DossierDelivered)
		equal(t, "delivery kept", after.Delivery != nil && after.Delivery.ArtifactSHA256 == art, true)

		// With slots free, a reaffirmation does not consume an interrupting slot.
		f2, s2, d2 := newEnv(t)
		cur2, conflict2 := openGoalContest(f2, s2, d2, false)
		seedRun(f2, cur2, "w-free", domain.RunWorker, true)
		intent2 := cur2.Intent.IntentDraft
		reaff := unwrap(s2.ApplySteer(ctx, alice, steer.Request{
			DossierID: cur2.ID, BaseRev: &cur2.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Now: true, ResolvesConflictID: &conflict2, Payload: domain.SteerPayload{Intent: &intent2},
		}))(t)
		equal(t, "reaffirmation applied with free slots", reaff.Outcome, steer.Applied)
		equal(t, "leased worker still running", unwrap(f2.db.tx.Run(ctx, "w-free"))(t).EndedAt == nil, true)
		// Alice still has both interrupting slots available.
		equal(t, "first interrupting after reaffirmation", approach(s2, f2.dossier(cur2.ID), alice, "int-1").Outcome, steer.Applied)
		seedRun(f2, f2.dossier(cur2.ID), "w-free-2", domain.RunWorker, true)
		equal(t, "second interrupting after reaffirmation", approach(s2, f2.dossier(cur2.ID), alice, "int-2").Outcome, steer.Applied)
		seedRun(f2, f2.dossier(cur2.ID), "w-free-3", domain.RunWorker, true)
		equal(t, "third interrupting refused", approach(s2, f2.dossier(cur2.ID), alice, "int-3").Outcome, steer.RateLimited)
	})

	t.Run("leased shadow run interrupts while queued shadow run does not", func(t *testing.T) {
		f, s, d := newEnv(t)
		seedShadow := func(id domain.ID, leased bool) {
			cur := f.dossier(d.ID)
			prop := domain.ID("prop-1")
			run := domain.Run{
				ID: id, DossierID: &cur.ID, Role: domain.RunWorker, Runtime: "codex",
				IntentRev: cur.Intent.Rev, StartedAt: f.clock.at, ShadowProposalID: &prop,
			}
			if leased {
				run.NodeID = "node-1"
				run.LeaseEpoch = 1
			}
			put(&f.db.tx.runs, run.ID, run)
		}
		for _, tag := range []string{"q1", "q2", "q3"} {
			seedShadow(domain.ID("shadow-"+tag), false)
			res := approach(s, f.dossier(d.ID), alice, "queued-"+tag)
			equal(t, "queued shadow "+tag, res.Outcome, steer.Applied)
		}
		for _, tag := range []string{"l1", "l2"} {
			id := domain.ID("shadow-" + tag)
			seedShadow(id, true)
			res := approach(s, f.dossier(d.ID), alice, "leased-"+tag)
			equal(t, "leased shadow "+tag, res.Outcome, steer.Applied)
			equal(t, "leased shadow ended "+tag, unwrap(f.db.tx.Run(ctx, id))(t).EndedAt != nil, true)
		}
		seedShadow("shadow-l3", true)
		third := approach(s, f.dossier(d.ID), alice, "leased-l3")
		equal(t, "third leased shadow refused", third.Outcome, steer.RateLimited)
		kept := unwrap(f.db.tx.Run(ctx, "shadow-l3"))(t)
		equal(t, "shadow run stays leased", kept.EndedAt == nil && kept.LeaseEpoch == 1, true)
	})
}

func TestRepoTargetDefaultsOnlyWhenUnambiguous(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	none := unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)
	if len(none.RepoTargets) != 0 {
		t.Fatalf("zero repositories defaulted %+v", none.RepoTargets)
	}
	f.db.tx.repositories = []domain.Repository{{ID: "repo-only"}}
	one := unwrap(f.svc.CreateDossier(ctx, owner, f.draft()))(t)
	if len(one.RepoTargets) != 1 || one.RepoTargets[0].RepoID != "repo-only" {
		t.Fatalf("single repository targets = %+v", one.RepoTargets)
	}
	f.db.tx.repositories = append(f.db.tx.repositories, domain.Repository{ID: "repo-other"})
	explicit := f.draft()
	explicit.RepoTargets = []domain.RepoTarget{{RepoID: "repo-other"}}
	kept := unwrap(f.svc.CreateDossier(ctx, owner, explicit))(t)
	if len(kept.RepoTargets) != 1 || kept.RepoTargets[0].RepoID != "repo-other" {
		t.Fatalf("explicit target replaced: %+v", kept.RepoTargets)
	}
}

func TestDependenciesAcrossKRs(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	a := f.create()
	otherKR := unwrap(f.svc.CreateKeyResult(ctx, owner, f.kr.ObjectiveID, "Second result"))(t)
	draft := f.draft(a.ID)
	draft.KRID = otherKR.ID
	b := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
	c := f.create(b.ID)
	for _, tc := range []struct {
		name string
		dep  domain.ID
	}{{"self", a.ID}, {"indirect across KRs", c.ID}} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.svc.SetDependencies(ctx, owner, a.ID, a.Rev, domain.Order{After: []domain.ID{tc.dep}})
			equal(t, "cycle blocked", errors.Is(err, ErrInvalid), true)
			equal(t, "unchanged revision", f.dossier(a.ID).Rev, a.Rev)
		})
	}
	equal(t, "known upstream takes precedence", b.WaitingOn, domain.WaitDeps)
	var enq dispatch.EnqueueResult
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		var err error
		enq, err = dispatch.New(f.ids).Enqueue(ctx, tx, dispatch.EnqueueRequest{
			DossierID: b.ID, Role: domain.RunWorker, Now: f.clock.at,
		})
		return err
	}))
	equal(t, "dispatch before prerequisites", enq.Queued, false)
	equal(t, "prerequisite wait reason", enq.WaitReason, domain.WaitDeps)
	a = f.deliver(a)
	unwrap(f.svc.RecordVerdict(ctx, owner, verdict(a, "accept-a", domain.DecisionApprove)))(t)
	b = f.dossier(b.ID)
	b = unwrap(f.svc.SetDependencies(ctx, owner, b.ID, b.Rev, domain.Order{After: []domain.ID{a.ID, a.ID}}))(t)
	equal(t, "dependency set size", len(b.DependsOn), 1)
	equal(t, "dependency wait cleared", b.WaitingOn, domain.WaitNone)
	f.start(b, domain.RunWorker)
	_, err := f.svc.SetDependencies(ctx, owner, b.ID, b.Rev, domain.Order{})
	equal(t, "stale dependency revision", errors.Is(err, store.ErrConflict), true)
}

func TestUnknownItemReferences(t *testing.T) {
	f := newWaitFixture(t)
	ctx := t.Context()
	d := f.create()
	draft := f.draft("missing-item")
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "missing-repo"}}
	checkError := func(err error, fields ...string) {
		t.Helper()
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("error = %v, want invalid reference", err)
		}
		for _, field := range fields {
			if !strings.Contains(err.Error(), field) {
				t.Fatalf("error = %q, want %q", err, field)
			}
		}
	}
	_, err := f.svc.CreateDossier(ctx, owner, draft)
	checkError(err, `repo_id "missing-repo"`, `depends_on "missing-item"`)
	_, err = f.svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{Intent: &draft.Intent, RepoTargets: &draft.RepoTargets, DependsOn: &draft.DependsOn},
	})
	checkError(err, `repo_id "missing-repo"`, `depends_on "missing-item"`)
	_, err = f.svc.SetDependencies(ctx, owner, d.ID, d.Rev, domain.Order{After: draft.DependsOn})
	checkError(err, `depends_on "missing-item"`)
	equal(t, "unchanged item revision", f.dossier(d.ID).Rev, d.Rev)
}

func TestMutationIntentRejectsMultipleRepositories(t *testing.T) {
	f := newFixture(t)
	f.db.tx.repositories = []domain.Repository{{ID: "repo-a"}, {ID: "repo-b"}}
	valid := `{"command":"go test ./...","assertion":"answer"}`
	mutation := func(spec string) domain.IntentDraft {
		return domain.IntentDraft{Goal: "Deliver the fixture", Acceptance: []domain.Check{
			{ID: "mutation", Kind: domain.CheckMutation, Spec: spec, Required: true},
		}}
	}
	t.Run("single repository", func(t *testing.T) {
		draft := f.draft()
		draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-a"}}
		draft.Intent = mutation(valid)
		if _, err := f.svc.CreateDossier(t.Context(), owner, draft); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("create", func(t *testing.T) {
		draft := f.draft()
		draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-a"}, {RepoID: "repo-b"}}
		draft.Intent = mutation(valid)
		_, err := f.svc.CreateDossier(t.Context(), owner, draft)
		equal(t, "multi-repository mutation rejected", errors.Is(err, ErrInvalid), true)
	})
	t.Run("revise", func(t *testing.T) {
		draft := f.draft()
		draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-a"}, {RepoID: "repo-b"}}
		d := unwrap(f.svc.CreateDossier(t.Context(), owner, draft))(t)
		intent := mutation(valid)
		_, err := f.svc.ApplySteer(t.Context(), owner, steer.Request{
			DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			BaseRev: &d.Rev, Payload: domain.SteerPayload{Intent: &intent},
		})
		equal(t, "multi-repository mutation rejected", errors.Is(err, ErrInvalid), true)
	})
	t.Run("no repository", func(t *testing.T) {
		draft := f.draft()
		draft.RepoTargets = []domain.RepoTarget{}
		draft.Intent = mutation(valid)
		_, err := f.svc.CreateDossier(t.Context(), owner, draft)
		equal(t, "mutation without a repository rejected", errors.Is(err, ErrInvalid), true)
	})
	t.Run("sole registered repository is the target", func(t *testing.T) {
		f.db.tx.repositories = []domain.Repository{{ID: "repo-only"}}
		t.Cleanup(func() { f.db.tx.repositories = []domain.Repository{{ID: "repo-a"}, {ID: "repo-b"}} })
		draft := f.draft()
		draft.Intent = mutation(valid)
		d := unwrap(f.svc.CreateDossier(t.Context(), owner, draft))(t)
		if len(d.RepoTargets) != 1 || d.RepoTargets[0].RepoID != "repo-only" {
			t.Fatalf("defaulted targets = %+v", d.RepoTargets)
		}
	})
	t.Run("missing assertion", func(t *testing.T) {
		draft := f.draft()
		draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-a"}}
		draft.Intent = mutation("go test ./...")
		_, err := f.svc.CreateDossier(t.Context(), owner, draft)
		equal(t, "mutation without an assertion rejected", errors.Is(err, ErrInvalid), true)
	})
}

func TestLocalRegistrationAndReceiptGuards(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(*RunReceipt)
		prepare func(*fixture, domain.Dossier)
		want    error
	}{
		{"stale epoch", func(r *RunReceipt) { r.LeaseEpoch++ }, nil, ErrStaleEpoch},
		{"park revoked lease", nil, func(f *fixture, d domain.Dossier) {
			f.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Review the design"}})
		}, ErrStaleEpoch},
		{"immediate goal steer revoked lease", nil, func(f *fixture, d domain.Dossier) {
			unwrap(f.svc.ApplySteer(f.t.Context(), owner, steer.Request{
				DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, Now: true,
				Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revise the design"}},
			}))(f.t)
		}, ErrStaleEpoch},
		{"blocked content", func(r *RunReceipt) { r.Artifacts[0].SecretScan = domain.ScanBlocked }, nil, ErrInvalid},
		{"non-content address", func(r *RunReceipt) { r.Artifacts[0].CASRef = "invalid-reference" }, nil, ErrInvalid},
		{"unscanned content", func(r *RunReceipt) { r.Artifacts[0].SecretScan = "" }, nil, ErrInvalid},
		{"unmeasured cost expressed as zero", func(r *RunReceipt) { r.CostBasis = nil }, nil, ErrInvalid},
		{"non-delivery artifact", func(r *RunReceipt) { r.Artifacts[0].Type = domain.ArtifactLog }, nil, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			d := f.create()
			run := f.start(d, domain.RunWorker)
			d = f.dossier(d.ID)
			equal(t, "T2", d.State, domain.DossierRunning)
			equal(t, "briefed intent", run.IntentRev, d.Intent.Rev)
			equal(t, "run policy", run.PolicyPackVer, d.PolicyPackVer)
			r := receipt(run, artifact(domain.ArtifactCommit, "delivery"))
			if tc.edit != nil {
				tc.edit(&r)
			}
			if tc.prepare != nil {
				tc.prepare(f, d)
			}
			before := f.dossier(d.ID)
			events := len(f.db.tx.events)
			_, err := f.svc.RecordReceipt(t.Context(), actorFor(run), r)
			equal(t, "rejected receipt", errors.Is(err, tc.want), true)
			equal(t, "no artifact stored", len(f.db.tx.artifacts), 0)
			equal(t, "no artifact links", len(f.db.tx.links), 0)
			equal(t, "no accepted mutation", len(f.db.tx.events), events)
			equal(t, "no revision advance", f.dossier(d.ID).Rev, before.Rev)
		})
	}
}

func TestRunBudgetsAndReceiptReplay(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	draft := f.draft()
	draft.Budget.CostCap, draft.Budget.TokensCap = ptr(1.0), ptr(int64(1000))
	d := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
	r := f.start(d, domain.RunWorker)
	d = f.dossier(d.ID)
	// Cost is observe-only (SPEC §10.1): a reservation at the cost cap never blocks.
	equal(t, "cost cap never blocks dispatch", f.dossier(d.ID).WaitingOn, domain.WaitNone)
	equal(t, "cost cap never trips budget gate", dispatch.NewBudgetFacts([]domain.Dossier{d}, []domain.Run{r}, f.clock.at, "").Dossier(d).CapReached(d.Budget), "")
	// Finished work that hides its tokens cannot establish headroom under the token cap.
	log := artifact(domain.ArtifactLog, "completed without reported usage")
	req := RunReceipt{RunID: r.ID, LeaseEpoch: r.LeaseEpoch, Outcome: domain.RunFailed, Artifacts: []domain.Artifact{log}}
	r = unwrap(f.svc.RecordReceipt(ctx, actorFor(r), req))(t)
	equal(t, "unknown cost stays absent", r.Cost == nil, true)
	equal(t, "reservation retained", r.ReservedCost, 1)
	equal(t, "exhausted budget is visible", f.dossier(d.ID).WaitingOn, domain.WaitBudget)
	before := len(f.db.tx.events)
	unwrap(f.svc.RecordReceipt(ctx, actorFor(r), req))(t)
	equal(t, "receipt retry is a no-op", len(f.db.tx.events), before)
	for _, mutate := range []func(*RunReceipt){
		func(r *RunReceipt) { r.ErrorClass = "environment" },
		func(r *RunReceipt) { r.RetryAt = new(f.clock.at.Add(time.Minute)) },
		func(r *RunReceipt) { r.ChangedPaths = []string{"changed.txt"} },
	} {
		changed := req
		mutate(&changed)
		_, err := f.svc.RecordReceipt(ctx, actorFor(r), changed)
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("changed receipt replay = %v, want ErrConflict: %+v", err, changed)
		}
	}
	req.Tokens = ptr(int64(0))
	_, err := f.svc.RecordReceipt(ctx, actorFor(r), req)
	equal(t, "different usage is a collision", errors.Is(err, store.ErrConflict), true)

	other := f.create()
	otherRun := f.start(other, domain.RunWorker)
	deliver := bundleReceipt(t, otherRun, "accepted work")
	f.db.failOn = domain.EventRunCompleted
	_, err = f.svc.RecordReceipt(ctx, actorFor(otherRun), deliver)
	if err == nil {
		t.Fatal("receipt did not propagate the write failure")
	}
	equal(t, "receipt rolls back artifacts", len(f.db.tx.artifacts), 1)
	equal(t, "receipt rolls back state", f.dossier(other.ID).State, domain.DossierRunning)
	f.db.failOn = ""
	unwrap(f.svc.RecordReceipt(ctx, actorFor(otherRun), deliver))(t)
	equal(t, "receipt settles measured zero", *f.db.tx.runs[otherRun.ID].Cost, 0)
	equal(t, "T3 delivery", f.dossier(other.ID).State, domain.DossierDelivered)
	deliver.DeliverySHA256, deliver.BundleFiles = nil, nil
	_, err = f.svc.RecordReceipt(ctx, actorFor(otherRun), deliver)
	equal(t, "changed delivery selector is a collision", errors.Is(err, store.ErrConflict), true)
}

func TestSteerTransitionsAndFencing(t *testing.T) {
	for _, from := range []domain.DossierState{domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered, domain.DossierParked} {
		for _, scope := range []domain.SteerScope{domain.SteerPark, domain.SteerCancel, domain.SteerReactivate} {
			t.Run(string(from)+"/"+string(scope), func(t *testing.T) {
				f := newFixture(t)
				d := f.create()
				var run domain.Run
				switch from {
				case domain.DossierRunning:
					run = f.start(d, domain.RunWorker)
					d = f.dossier(d.ID)
				case domain.DossierDelivered:
					d = f.deliver(d)
				case domain.DossierParked:
					f.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Await a decision"}})
					d = f.dossier(d.ID)
				}
				payload := domain.SteerPayload{}
				if scope == domain.SteerPark {
					payload.Park = &domain.ParkReason{Text: "Await a decision"}
				}
				want := map[domain.SteerScope]domain.DossierState{
					domain.SteerPark: domain.DossierParked, domain.SteerCancel: domain.DossierCancelled, domain.SteerReactivate: domain.DossierOpen,
				}[scope]
				result, err := f.svc.ApplySteer(t.Context(), owner, steer.Request{
					DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: scope, Payload: payload,
				})
				got := f.dossier(d.ID)
				if (scope == domain.SteerPark && from == domain.DossierParked) || (scope == domain.SteerReactivate && from != domain.DossierParked) {
					equal(t, "illegal transition", errors.Is(err, ErrInvalid), true)
					equal(t, "state preserved", got.State, from)
					equal(t, "revision preserved", got.Rev, d.Rev)
					return
				}
				check(t, err)
				equal(t, "steer applied", result.Outcome, steer.Applied)
				equal(t, "new state", got.State, want)
				equal(t, "new revision", got.Rev, d.Rev+1)
				if run.ID != "" {
					gotRun := f.db.tx.runs[run.ID]
					equal(t, "run fenced", gotRun.LeaseEpoch, run.LeaseEpoch+1)
					equal(t, "run ended", gotRun.EndedAt != nil, true)
				}
			})
		}
	}
}

func TestConcurrentSteerCASAndDelta(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	var wg sync.WaitGroup
	out := make(chan steer.Result, 2)
	for _, scope := range []domain.SteerScope{domain.SteerPriority, domain.SteerApproach} {
		wg.Go(func() {
			result, err := f.svc.ApplySteer(t.Context(), owner, steer.Request{
				DossierID: d.ID, BaseRev: &d.Rev, Scope: scope, Kind: domain.SteerStateMutating,
				Payload: domain.SteerPayload{Priority: ptr(1), Approach: ptr("Check the fixture first")},
			})
			if err != nil {
				t.Error(err)
			}
			out <- result
		})
	}
	wg.Wait()
	close(out)
	counts := make(map[steer.Outcome]int)
	for result := range out {
		counts[result.Outcome]++
		if result.Outcome == steer.Stale {
			equal(t, "revision delta length", len(result.Delta), 1)
			equal(t, "delta revision", *result.Delta[0].DossierRev, d.Rev+1)
			if len(result.Delta[0].Detail.Changes) != 1 {
				t.Fatal("missing field diff")
			}
		}
	}
	equal(t, "one winner", counts[steer.Applied], 1)
	equal(t, "one stale outcome", counts[steer.Stale], 1)
}

func TestTerminalDossiersAndDefects(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancelled", true: "confirmed"}[confirmed], func(t *testing.T) {
			f := newFixture(t)
			d := f.create()
			if confirmed {
				d = f.deliver(d)
				unwrap(f.svc.RecordVerdict(t.Context(), owner, verdict(d, "approval", domain.DecisionApprove)))(t)
			} else {
				f.steer(d, domain.SteerCancel, domain.SteerPayload{})
			}
			d = f.dossier(d.ID)
			for _, scope := range []domain.SteerScope{domain.SteerPark, domain.SteerCancel, domain.SteerReactivate, domain.SteerGoalAcceptance} {
				_, err := f.svc.ApplySteer(t.Context(), owner, steer.Request{
					DossierID: d.ID, BaseRev: &d.Rev, Scope: scope, Kind: domain.SteerStateMutating,
				})
				equal(t, "terminal steer rejected", errors.Is(err, ErrInvalid), true)
			}
			var enq dispatch.EnqueueResult
			check(t, f.db.Update(t.Context(), func(tx store.Tx) error {
				var err error
				enq, err = dispatch.New(f.ids).Enqueue(t.Context(), tx, dispatch.EnqueueRequest{
					DossierID: d.ID, Role: domain.RunWorker, Now: f.clock.at,
				})
				return err
			}))
			equal(t, "terminal run rejected", enq.Queued, false)
			follow := f.create()
			req := DefectReport{DossierID: d.ID, FollowUpDossierID: &follow.ID}
			err := f.svc.ReportDefect(t.Context(), owner, req)
			if confirmed {
				check(t, err)
				before := len(f.db.tx.events)
				check(t, f.svc.ReportDefect(t.Context(), owner, req))
				equal(t, "defect replay", len(f.db.tx.events), before)
				rows := unwrap(f.svc.Audit(t.Context(), store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventDefectReported}}))(t)
				equal(t, "defect recorded", len(rows), 1)
				equal(t, "defect points to follow-up", rows[0].Detail.RelatedIDs[0], follow.ID)
			} else {
				equal(t, "defect only applies to confirmed", errors.Is(err, ErrInvalid), true)
			}
			f.clock.at = f.clock.at.Add(time.Minute)
			unwrap(f.svc.ApplySteer(t.Context(), owner, steer.Request{
				DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: ptr("Progress note")},
			}))(t)
			got := f.dossier(d.ID)
			equal(t, "append leaves state", got.State, d.State)
			equal(t, "append leaves revision", got.Rev, d.Rev)
			equal(t, "append touches activity", got.LastEventAt, utc(f.clock.at))
			outbox := unwrap(f.svc.Outbox(t.Context(), 0, len(f.db.tx.events)+1))(t)
			for i, ev := range f.db.tx.events {
				if !reflect.DeepEqual(outbox[i].Event, ev) {
					t.Fatalf("outbox event mismatch at %d", i)
				}
			}
		})
	}
}
