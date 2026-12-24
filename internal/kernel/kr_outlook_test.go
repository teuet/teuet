package kernel

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func TestKROutlookOwnerAndETA(t *testing.T) {
	f, kr := krOutlookFixture(t)
	tx := &f.db.tx
	before := f.clock.Now().Add(-time.Hour)
	for i, tier := range []domain.ComplexityTier{domain.ComplexityM, domain.ComplexityM, domain.ComplexityS, domain.ComplexityM} {
		id := []domain.ID{"history-1", "history-2", "history-3", "future"}[i]
		confirmed := before
		if id == "future" {
			confirmed = f.clock.Now().Add(time.Minute)
		}
		put(&tx.dossiers, id, domain.Dossier{ID: id, State: domain.DossierConfirmed, ComplexityTier: &tier, ConfirmedAt: &confirmed})
		elapsed := []time.Duration{10, 20, 4, 90}[i] * time.Minute
		put(&tx.runs, id, domain.Run{ID: id, DossierID: &id, QueuedAt: before.Add(-elapsed), LeasedAt: new(before.Add(-elapsed)), EndedAt: &before})
	}
	put(&tx.runs, "shadow", domain.Run{ID: "shadow", DossierID: ptr(domain.ID("history-1")), ShadowProposalID: ptr(domain.ID("proposal")), QueuedAt: before.Add(-time.Hour), EndedAt: &before})
	for _, d := range []domain.Dossier{
		{ID: "open-1", Owner: "bob", State: domain.DossierOpen, ComplexityTier: ptr(domain.ComplexityM)},
		{ID: "open-2", Owner: "bob", State: domain.DossierOpen, ComplexityTier: ptr(domain.ComplexityM)},
		{ID: "open-3", Owner: "carol", State: domain.DossierOpen, ComplexityTier: ptr(domain.ComplexityS)},
		{ID: "running", Owner: "bob", State: domain.DossierRunning, ComplexityTier: ptr(domain.ComplexityS)},
		{ID: "cancelled", Owner: "carol", State: domain.DossierCancelled},
	} {
		d.KRID = kr.ID
		put(&tx.dossiers, d.ID, d)
	}

	goals := unwrap(f.svc.GoalsView(t.Context()))(t)
	assertOutlook := func(progress domain.KRProgress) {
		t.Helper()
		owner, eta := readKROutlook(t, progress)
		equal(t, "owner", owner, domain.ID("bob"))
		if eta.Value == nil {
			t.Fatalf("ETA unavailable: %q", eta.Unavailable)
		}
		equal(t, "ETA in seconds", *eta.Value, (38 * time.Minute).Seconds())
		if eta.Basis == nil || *eta.Basis != domain.BasisEstimated {
			t.Fatalf("ETA basis = %v, want estimated", eta.Basis)
		}
	}
	assertOutlook(goals.Objectives[0].KeyResults[1])
	board := unwrap(f.svc.BoardView(t.Context(), owner.ID))(t)
	assertOutlook(board.Lanes[0].KeyResults[1].Progress)

	t.Run("lifecycle", func(t *testing.T) {
		f, kr := krOutlookFixture(t)
		ctx := t.Context()
		history := domain.ID("history")
		put(&f.db.tx.dossiers, history, domain.Dossier{
			ID: history, KRID: kr.ID, Owner: "carol", State: domain.DossierConfirmed,
			ComplexityTier: ptr(domain.ComplexityM), ConfirmedAt: &before,
		})
		put(&f.db.tx.runs, history, domain.Run{
			ID: history, DossierID: &history, QueuedAt: before.Add(-15 * time.Minute), LeasedAt: new(before.Add(-15 * time.Minute)), EndedAt: &before,
		})
		draft := f.draft()
		draft.KRID, draft.ComplexityTier = kr.ID, ptr(domain.ComplexityM)
		d := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
		assertState := func(state domain.DossierState) {
			t.Helper()
			d = f.dossier(d.ID)
			equal(t, "dossier state", d.State, state)
			goals := unwrap(f.svc.GoalsView(ctx))(t)
			board := unwrap(f.svc.BoardView(ctx, owner.ID))(t)
			for _, progress := range []domain.KRProgress{goals.Objectives[0].KeyResults[1], board.Lanes[0].KeyResults[1].Progress} {
				owner, eta := readKROutlook(t, progress)
				if state == domain.DossierCancelled {
					equal(t, "remaining after cancellation", progress.Remaining, 0)
					equal(t, "creator after cancellation", owner, kr.CreatedBy.ID)
					equal(t, "unavailable after cancellation", eta.Unavailable, "kr_eta_no_open_dossiers")
					equal(t, "ETA after cancellation", eta.Value, nil)
					continue
				}
				equal(t, "remaining", progress.Remaining, 1)
				equal(t, "owner", owner, draft.Owner)
				if eta.Value == nil {
					t.Fatalf("ETA unavailable in %s: %q", state, eta.Unavailable)
				}
				equal(t, "ETA in seconds", *eta.Value, 900)
			}
		}
		assertState(domain.DossierOpen)
		run := f.start(d, domain.RunWorker)
		assertState(domain.DossierRunning)
		req := bundleReceipt(t, run, string(run.ID))
		unwrap(f.svc.RecordReceipt(ctx, actorFor(run), req))(t)
		assertState(domain.DossierDelivered)
		f.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Revisit later"}})
		assertState(domain.DossierParked)
		f.steer(d, domain.SteerCancel, domain.SteerPayload{})
		assertState(domain.DossierCancelled)
	})
}

func TestKROutlookUnavailableReason(t *testing.T) {
	f, kr := krOutlookFixture(t)
	confirmed := f.clock.Now().Add(-time.Hour)
	put(&f.db.tx.dossiers, "history", domain.Dossier{
		ID: "history", State: domain.DossierConfirmed, ComplexityTier: ptr(domain.ComplexityM), ConfirmedAt: &confirmed,
	})
	for _, id := range []domain.ID{"bob", "carol"} {
		put(&f.db.tx.dossiers, id, domain.Dossier{ID: id, KRID: kr.ID, Owner: id, State: domain.DossierOpen, ComplexityTier: ptr(domain.ComplexityM)})
	}
	goals := unwrap(f.svc.GoalsView(t.Context()))(t)
	owner, eta := readKROutlook(t, goals.Objectives[0].KeyResults[1])
	equal(t, "creator on an ownership tie", owner, domain.ID("alice"))
	code, params, ok := metrics.DecodeReasonCode(eta.Unavailable)
	equal(t, "coded reason", ok, true)
	equal(t, "missing wall-time history", code, "kr_eta_no_wall_history")
	equal(t, "missing tier", params["tier"], any("M"))
	equal(t, "unavailable ETA value", eta.Value, nil)

	d := f.db.tx.dossiers["bob"]
	d.ComplexityTier, d.Owner = nil, ""
	f.db.tx.dossiers["bob"] = d
	delete(f.db.tx.dossiers, "carol")
	goals = unwrap(f.svc.GoalsView(t.Context()))(t)
	owner, eta = readKROutlook(t, goals.Objectives[0].KeyResults[1])
	equal(t, "creator for unassigned work", owner, domain.ID("alice"))
	equal(t, "missing tier", eta.Unavailable, "kr_eta_missing_tier")

	delete(f.db.tx.dossiers, "bob")
	check(t, f.svc.SetObjectiveClosed(t.Context(), domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, kr.ObjectiveID, true))
	goals = unwrap(f.svc.GoalsView(t.Context()))(t)
	owner, eta = readKROutlook(t, goals.Closed[0].KeyResults[1])
	equal(t, "creator for closed result", owner, domain.ID("alice"))
	equal(t, "no remaining work", eta.Unavailable, "kr_eta_no_open_dossiers")
}

func krOutlookFixture(t *testing.T) (*fixture, domain.KeyResult) {
	t.Helper()
	f := newFixture(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	kr := unwrap(f.svc.CreateKeyResult(t.Context(), alice, f.kr.ObjectiveID, "Ship the release"))(t)
	return f, kr
}

func readKROutlook(t *testing.T, progress domain.KRProgress) (domain.ID, domain.Reading[float64]) {
	t.Helper()
	var outlook struct {
		Owner      domain.ID               `json:"owner"`
		ETASeconds domain.Reading[float64] `json:"eta_seconds"`
	}
	raw := unwrap(json.Marshal(progress))(t)
	check(t, json.Unmarshal(raw, &outlook))
	return outlook.Owner, outlook.ETASeconds
}
