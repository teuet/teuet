package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func TestUpstreamChangedAlertNarrowsAndResolvesOnClose(t *testing.T) {
	f, ctx := newFixture(t), t.Context()
	up := f.create()
	d1 := unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: f.kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "First dependent"}, DependsOn: []domain.ID{up.ID},
	}))(t)
	d2 := unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: f.kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Second dependent"}, DependsOn: []domain.ID{up.ID},
	}))(t)
	// Start both dependents so upstream goal changes matter to them.
	f.start(d1, domain.RunWorker)
	f.start(d2, domain.RunWorker)

	// Revise upstream goal; with no coordinator pool L0 raises one upstream_changed alert naming both.
	f.steer(up, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised upstream"}})

	openAlerts := func() []domain.Alert {
		t.Helper()
		open := domain.AlertOpen
		return unwrap(f.db.tx.Alerts(ctx, &open))(t)
	}
	inStatus := func(alertID domain.ID) bool {
		t.Helper()
		now := unwrap(f.svc.Now(ctx, owner.ID))(t)
		return slices.ContainsFunc(now.Status, func(l domain.StatusLine) bool {
			return l.Group == domain.StatusNeedsYou && l.Ref == alertID
		})
	}

	alerts := openAlerts()
	equal(t, "one open upstream alert", len(alerts), 1)
	alertID := alerts[0].ID
	if !slices.Equal(alerts[0].DossierIDs, domain.OrderedIDs([]domain.ID{d1.ID, d2.ID})) {
		t.Fatalf("dossier IDs = %v, want %v", alerts[0].DossierIDs, domain.OrderedIDs([]domain.ID{d1.ID, d2.ID}))
	}
	equal(t, "shown under Needs you", inStatus(alertID), true)

	// Closing the first dependent narrows the alert to only the second.
	f.steer(f.dossier(d1.ID), domain.SteerCancel, domain.SteerPayload{})
	alerts = openAlerts()
	equal(t, "alert stays open with one remaining", len(alerts), 1)
	if !slices.Equal(alerts[0].DossierIDs, []domain.ID{d2.ID}) {
		t.Fatalf("dossier IDs after first close = %v, want [%s]", alerts[0].DossierIDs, d2.ID)
	}
	if strings.Contains(alerts[0].Message, d1.DisplayTitle()) || !strings.Contains(alerts[0].Message, d2.DisplayTitle()) {
		t.Fatalf("message after first close = %q", alerts[0].Message)
	}
	equal(t, "still shown under Needs you", inStatus(alertID), true)

	// Closing the second dependent resolves the alert and removes it from status.
	f.steer(f.dossier(d2.ID), domain.SteerCancel, domain.SteerPayload{})
	equal(t, "no open alerts left", len(openAlerts()), 0)
	equal(t, "gone from Needs you", inStatus(alertID), false)
	all := unwrap(f.db.tx.Alerts(ctx, nil))(t)
	equal(t, "alert resolved", all[0].State, domain.AlertResolved)
}

func TestClosedItemAlertsResolveOnOrdinarySweep(t *testing.T) {
	f, ctx := newFixture(t), t.Context()
	up := f.create()
	closed1 := f.create()
	closed2 := f.create()
	f.steer(closed1, domain.SteerCancel, domain.SteerPayload{})
	c2 := f.dossier(closed2.ID)
	c2.State = domain.DossierConfirmed
	c2.ConfirmedAt = &f.clock.at
	c2.ConfirmBasis = ptr(domain.ConfirmHuman)
	put(&f.db.tx.dossiers, c2.ID, c2)

	// Seed pre-existing open alerts left in the ledger before upgrade.
	put(&f.db.tx.alerts, "up-alert", domain.Alert{
		ID: "up-alert", Kind: domain.AlertUpstreamChanged,
		RootCauseKey: "upstream_changed:" + string(owner.ID) + ":" + string(up.ID),
		Addressee:    owner.ID, Tier: domain.InboxP1,
		DossierIDs: domain.OrderedIDs([]domain.ID{closed1.ID, closed2.ID}),
		Message:    "Upstream changed: " + up.DisplayTitle() + " (" + string(up.ID) + "): new_goal — affects " + closed1.DisplayTitle() + ", " + closed2.DisplayTitle(),
		State:      domain.AlertOpen, OpenedAt: f.clock.at,
	})
	put(&f.db.tx.alerts, "tw-alert", domain.Alert{
		ID: "tw-alert", Kind: domain.AlertTokenWaste,
		RootCauseKey: metrics.SupervisorTokensRoot + string(closed1.ID),
		Addressee:    owner.ID, Tier: domain.InboxP1,
		DossierIDs: []domain.ID{closed1.ID},
		Message:    "The supervisor spent over 30% of the workers' tokens",
		State:      domain.AlertOpen, OpenedAt: f.clock.at,
	})

	put(&f.db.tx.alerts, "routing-alert", domain.Alert{
		ID: "routing-alert", Kind: domain.AlertReadyUnrunnable,
		RootCauseKey: "ready_unrunnable:routing:" + string(closed1.ID),
		Addressee:    owner.ID, Tier: domain.InboxP1, DossierIDs: []domain.ID{closed1.ID},
		Message: "No registered candidate to review because routing rules exclude every runtime",
		State:   domain.AlertOpen, OpenedAt: f.clock.at,
	})

	check(t, f.svc.Sweep(ctx))

	open := domain.AlertOpen
	equal(t, "no open alerts after one ordinary sweep", len(unwrap(f.db.tx.Alerts(ctx, &open))(t)), 0)
	equal(t, "routing alert resolved", f.db.tx.alerts["routing-alert"].State, domain.AlertResolved)
	equal(t, "upstream alert resolved", f.db.tx.alerts["up-alert"].State, domain.AlertResolved)
	equal(t, "token_waste alert resolved", f.db.tx.alerts["tw-alert"].State, domain.AlertResolved)
}

func TestSupervisorTokenWasteAlertResolvesOnItemClose(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	put(&f.db.tx.alerts, "tw-open", domain.Alert{
		ID: "tw-open", Kind: domain.AlertTokenWaste,
		RootCauseKey: metrics.SupervisorTokensRoot + string(d.ID),
		Addressee:    owner.ID, Tier: domain.InboxP1,
		DossierIDs: []domain.ID{d.ID},
		Message:    "The supervisor spent over 30% of the workers' tokens",
		State:      domain.AlertOpen, OpenedAt: f.clock.at,
	})

	f.steer(d, domain.SteerCancel, domain.SteerPayload{})
	equal(t, "resolved on close", f.db.tx.alerts["tw-open"].State, domain.AlertResolved)
}

func TestReopenedUpstreamAlertStaysUntilReopenedItemCloses(t *testing.T) {
	ff, upstream, _ := confirmPostMergeItem(t)
	ctx := t.Context()
	closedDep := unwrap(ff.svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: ff.kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Closed dependent"},
		DependsOn: []domain.ID{upstream.ID},
	}))(t)
	// Confirm closedDep.
	cd := ff.dossier(closedDep.ID)
	cd.State = domain.DossierConfirmed
	cd.ConfirmedAt = &ff.clock.at
	cd.ConfirmBasis = ptr(domain.ConfirmHuman)
	put(&ff.db.tx.dossiers, cd.ID, cd)

	statusAlert := func() domain.ID {
		t.Helper()
		now := unwrap(ff.svc.Now(ctx, owner.ID))(t)
		for _, line := range now.Status {
			if line.Group == domain.StatusNeedsYou && line.DossierID == closedDep.ID &&
				line.Why == "alert" && strings.Contains(line.Question, "reopened") {
				return line.Ref
			}
		}
		return ""
	}
	up := unwrap(ff.svc.ReopenDossier(ctx, owner, ReopenRequest{
		DossierID: upstream.ID, Reason: "regression found", Evidence: []string{"file.go:5"},
	}))(t)
	alertID := statusAlert()
	if alertID == "" {
		t.Fatal("ReopenDossier did not alert the confirmed dependent's owner")
	}
	check(t, ff.svc.Sweep(ctx))
	equal(t, "reopened alert stays while upstream open", statusAlert(), alertID)

	unwrap(ff.svc.CloseAsRight(ctx, owner, CloseAsRightRequest{DossierID: up.ID, Reason: "earlier result stood", Evidence: []string{"run:r-1"}}))(t)
	equal(t, "reopened alert removed from status", statusAlert(), "")
	equal(t, "reopened alert resolves when upstream closes", ff.db.tx.alerts[alertID].State, domain.AlertResolved)
}

func TestSupervisorReopenAlertStaysUntilReopenedItemCloses(t *testing.T) {
	f, upstream, _ := confirmPostMergeItem(t)
	ctx := t.Context()
	recipient := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	d := unwrap(f.svc.CreateDossier(ctx, recipient, domain.DossierDraft{
		KRID: f.kr.ID, Owner: recipient.ID, DependsOn: []domain.ID{upstream.ID},
		Intent: domain.IntentDraft{Goal: "Dependent report"},
	}))(t)
	d.State = domain.DossierConfirmed
	d.ConfirmedAt = &f.clock.at
	d.ConfirmBasis = ptr(domain.ConfirmHuman)
	put(&f.db.tx.dossiers, d.ID, d)
	supervisor := domain.Principal{ID: upstream.Owner, Kind: domain.PrincipalL3}
	routeTestSupervisor(t, f.fixture, supervisor, upstream.Owner)
	unwrap(f.svc.ReopenDossier(ctx, supervisor, ReopenRequest{
		DossierID: upstream.ID, Reason: "Regression found", Evidence: []string{"file.go:5"},
	}))(t)
	alertID := domain.ID("")
	before := unwrap(f.db.tx.Alerts(ctx, nil))(t)
	for _, a := range before {
		if a.Addressee == recipient.ID && a.Kind == domain.AlertUpstreamChanged && a.State == domain.AlertOpen {
			alertID = a.ID
			if !strings.Contains(a.Message, "reopened by the supervisor of ") {
				t.Fatalf("unexpected alert wording: %q", a.Message)
			}
		}
	}
	if alertID == "" {
		t.Fatal("no alert created for Bob")
	}
	check(t, f.svc.Sweep(ctx))
	if state := f.db.tx.alerts[alertID].State; state != domain.AlertOpen {
		t.Fatalf("Bob's reopen alert after Sweep = %s, want open while upstream is %s", state, f.dossier(upstream.ID).State)
	}
	unwrap(f.svc.CloseAsRight(ctx, owner, CloseAsRightRequest{
		DossierID: upstream.ID, Reason: "earlier result stood", Evidence: []string{"run:r-1"},
	}))(t)
	equal(t, "Bob's reopen alert resolves when upstream closes", f.db.tx.alerts[alertID].State, domain.AlertResolved)
}

func TestBaseBrokenAlertStaysWhenItemsClosed(t *testing.T) {
	f, ctx := newFixture(t), t.Context()
	d := f.create()
	f.steer(d, domain.SteerCancel, domain.SteerPayload{})

	put(&f.db.tx.alerts, "bb-alert", domain.Alert{
		ID: "bb-alert", Kind: domain.AlertBaseBroken,
		RootCauseKey: "base_broken:repo-1",
		Addressee:    owner.ID, Tier: domain.InboxFYI,
		DossierIDs: []domain.ID{d.ID},
		Message:    "Base is red on repo-1",
		State:      domain.AlertOpen, OpenedAt: f.clock.at,
	})

	_, err := write(ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
		return struct{}{}, c.reconcileClosedItemAlerts()
	})
	check(t, err)
	equal(t, "base_broken stays open", f.db.tx.alerts["bb-alert"].State, domain.AlertOpen)
}
