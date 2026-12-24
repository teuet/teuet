package kernel

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// actionFleet runs the real kernel on a real SQLite ledger: the replay key lives in the audit
// rows, so the in-memory test store cannot exercise it.
type actionFleet struct {
	t   *testing.T
	db  store.Database
	svc Service
	d   domain.Dossier
}

func newActionFleet(t *testing.T) *actionFleet {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{Audit: audit.New(ids)}, steer.New(ids), nil)
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Result"))(t)
	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Deliver"}}))(t)
	return &actionFleet{t, db, svc, d}
}

func (f *actionFleet) events(kind domain.EventKind) int {
	var n int
	check(f.t, f.db.View(f.t.Context(), func(r store.Reader) error {
		rows, err := r.Audit(f.t.Context(), store.AuditFilter{Kinds: []domain.EventKind{kind}})
		n = len(rows)
		return err
	}))
	return n
}

func (f *actionFleet) park(token string, note string) (steer.Result, error) {
	d := unwrap(f.svc.Dossier(f.t.Context(), f.d.ID))(f.t)
	return f.svc.ApplySteer(f.t.Context(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
		Payload: domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: note}}, ActionToken: token,
	})
}

func TestActionTokenSteerReplayAndConflict(t *testing.T) {
	f := newActionFleet(t)
	first := unwrap(f.park("portal:one", "pause"))(t)
	equal(t, "applied", first.Outcome, steer.Applied)
	equal(t, "token recorded on the event", f.events(domain.EventSteerApplied), 1)

	// A phone retry after the revision moved: same token, same request body, no second steer.
	again := unwrap(f.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: f.d.ID, BaseRev: &f.d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
		Payload: domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "pause"}}, ActionToken: "portal:one",
	}))(t)
	equal(t, "replayed steer", again.Steer.ID, first.Steer.ID)
	equal(t, "nothing new written", f.events(domain.EventSteerApplied), 1)

	again = unwrap(f.park("portal:one", "pause"))(t)
	equal(t, "replayed from a newer revision", again.Steer.ID, first.Steer.ID)

	_, err := f.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: f.d.ID, BaseRev: &f.d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
		Payload: domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "another reason"}}, ActionToken: "portal:one",
	})
	equal(t, "different request under one token conflicts", errors.Is(err, store.ErrConflict), true)
	equal(t, "conflict wrote nothing", f.events(domain.EventSteerApplied), 1)
}

func TestActionTokenReplayNamesTheOriginalCheckChanges(t *testing.T) {
	f := newActionFleet(t)
	checks := func(token string, specs ...string) steer.Result {
		d := unwrap(f.svc.Dossier(t.Context(), f.d.ID))(t)
		acceptance := []domain.Check{}
		for _, spec := range specs {
			acceptance = append(acceptance, domain.Check{ID: domain.ID(spec), Kind: domain.CheckHuman, Spec: spec, Required: true})
		}
		return unwrap(f.svc.ApplySteer(t.Context(), owner, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Acceptance: acceptance}}, ActionToken: token,
		}))(t)
	}
	checks("portal:set", "prose", "tables")
	first := checks("portal:clear")
	equal(t, "removed", len(first.Checks.Removed), 2)
	checks("portal:later", "figures")
	again := checks("portal:clear")
	equal(t, "replayed steer", again.Steer.ID, first.Steer.ID)
	if !slices.Equal(again.Checks.Removed, first.Checks.Removed) || len(again.Checks.Added)+len(again.Checks.Kept) != 0 {
		t.Fatalf("replayed checks = %+v, want %+v", again.Checks, first.Checks)
	}
}

func TestActionTokenStaleSteerIsRefusedNotApplied(t *testing.T) {
	f := newActionFleet(t)
	stale := f.d.Rev
	unwrap(f.park("portal:a", "pause"))(t)
	res := unwrap(f.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: f.d.ID, BaseRev: &stale, Kind: domain.SteerStateMutating, Scope: domain.SteerReactivate, ActionToken: "portal:b",
	}))(t)
	equal(t, "stale outcome", res.Outcome, steer.Stale)
	equal(t, "no second steer applied", f.events(domain.EventSteerApplied), 1)
	got, err := f.svc.ActionResult(t.Context(), owner, "portal:b")
	check(t, err)
	equal(t, "a refused attempt leaves no action entry", got.Found, false)
}

func TestActionTokenAnswerAskReplay(t *testing.T) {
	f := newActionFleet(t)
	ask := unwrap(f.svc.OpenAsk(t.Context(), owner, AskRequest{
		Kind: domain.AskFieldAcceptance, Addressee: owner.ID, DossierIDs: []domain.ID{f.d.ID},
		Question: "Accept?", Options: []string{"yes", "no"},
	}))(t)
	answer := AskAnswer{AskID: ask.ID, Option: "yes", ActionToken: "portal:ask"}
	unwrap(f.svc.AnswerAsk(t.Context(), owner, answer))(t)
	replay := unwrap(f.svc.AnswerAsk(t.Context(), owner, answer))(t)
	equal(t, "replayed answer", *replay.AnswerOption, "yes")
	equal(t, "one answered event", f.events(domain.EventAskAnswered), 1)
	answer.Option = "no"
	_, err := f.svc.AnswerAsk(t.Context(), owner, answer)
	equal(t, "other option under the same token conflicts", errors.Is(err, store.ErrConflict), true)

	got := unwrap(f.svc.ActionResult(t.Context(), owner, "portal:ask"))(t)
	equal(t, "lookup finds the entry", got.Found, true)
	equal(t, "lookup entity", got.EntityID, ask.ID)
	other := domain.Principal{ID: "someone-else", Kind: domain.PrincipalHuman}
	equal(t, "lookup is scoped to the caller", unwrap(f.svc.ActionResult(t.Context(), other, "portal:ask"))(t).Found, false)
	equal(t, "unknown token is empty", unwrap(f.svc.ActionResult(t.Context(), owner, "portal:none"))(t).Found, false)
}

func TestActionTokenFindingReplay(t *testing.T) {
	f := newActionFleet(t)
	ctx := t.Context()
	finding := domain.AuditFinding{
		ID: "f1", DossierID: f.d.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
		EvidenceRefs: []string{"x"}, EvidenceHash: domain.SHA256Hex([]byte("x")), DedupeKey: "k", RecommendedAction: "Trim scope", Scope: "s", ShardKey: "s", PolicyPackVer: "p", State: domain.FindingOpen, Addressee: owner.ID,
		CreatedAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	run := domain.Run{
		ID: "audit-run", DossierID: &f.d.ID, IntentRev: f.d.Intent.Rev, Role: domain.RunAuditor, Runtime: "audit",
		LeaseEpoch: 1, NodeID: "audit-node", RouterStateVer: "router-v1", PolicyPackVer: "p", QueuedAt: finding.CreatedAt,
	}
	finding.AuditorRunID = run.ID
	check(t, f.db.Update(ctx, func(tx store.Tx) error {
		runStarted := domain.AuditRow{EventID: "ev-run", Kind: domain.EventRunStarted, EntityKind: domain.EntityRun, EntityID: run.ID,
			DossierID: &f.d.ID, Actor: l0, At: finding.CreatedAt}
		if err := tx.InsertRun(ctx, run, runStarted); err != nil {
			return err
		}
		return tx.InsertAuditFinding(ctx, finding, domain.AuditRow{
			EventID: "ev-f1", Kind: domain.EventFindingOpened, EntityKind: domain.EntityFinding, EntityID: finding.ID,
			DossierID: &f.d.ID, Actor: l0, At: finding.CreatedAt,
		})
	}))
	req := DecideFindingRequest{FindingID: finding.ID, Action: domain.FindingAcknowledged, ActionToken: "portal:f"}
	unwrap(f.svc.DecideFinding(ctx, owner, req))(t)
	// Acknowledged -> acknowledged is not a legal transition, so only the token can replay it.
	again := unwrap(f.svc.DecideFinding(ctx, owner, req))(t)
	equal(t, "replayed state", again.State, domain.FindingAcknowledged)
	equal(t, "one decision event", f.events(domain.EventFindingAcknowledged), 1)
	req.Action = domain.FindingDismissed
	_, err := f.svc.DecideFinding(ctx, owner, req)
	equal(t, "different decision under the same token conflicts", errors.Is(err, store.ErrConflict), true)
}
