package audit_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// issueL3Token records that owner has an L3 principal, the detector's precondition for being
// capable of "absence" at all (a member with no L3 ever configured has nothing to be absent).
func (f *auditFixture) issueL3Token(t *testing.T, principalID, owner domain.ID) {
	t.Helper()
	tok := domain.PrincipalToken{
		ID: domain.ID("token-" + string(principalID)), Principal: domain.Principal{ID: principalID, Kind: domain.PrincipalL3},
		Owner: owner, TokenHash: domain.Hash(strings.Repeat("d", 64)), CreatedBy: human, CreatedAt: baseTime,
	}
	f.update(func(tx store.Tx) error {
		return tx.InsertToken(t.Context(), tok, f.ev(domain.EventTokenIssued, domain.EntityToken, tok.ID, nil, baseTime))
	})
}

func findAlert(opened []domain.Alert, kind domain.AlertKind, addressee domain.ID) (domain.Alert, bool) {
	for _, a := range opened {
		if a.Kind == kind && a.Addressee == addressee {
			return a, true
		}
	}
	return domain.Alert{}, false
}

// TestL3AbsentAlertsOwnerWhenWorkWaits shows the l3_absent detector (SPEC §5.1, §7.6, §7.8 K7):
// an L3 last seen audit.L3AbsentAfter or more ago, with an open P1 Ask addressed to its owner,
// raises l3_absent to the owning human. With no open items, nothing is raised.
func TestL3AbsentAlertsOwnerWhenWorkWaits(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(6 * time.Hour)

	f.insertDossier(domain.Dossier{ID: "d-l3-absent", State: domain.DossierRunning, WaitingOn: domain.WaitHuman})
	f.issueL3Token(t, "l3-human-1", human.ID)

	if err := f.db.RecordL3Heartbeat(t.Context(), human.ID, now.Add(-3*time.Hour)); err != nil {
		t.Fatalf("record l3 heartbeat: %v", err)
	}

	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), nil, nil, now)
		return err
	})
	if _, found := findAlert(res.Opened, domain.AlertL3Absent, human.ID); found {
		t.Fatalf("l3_absent raised with no open work waiting: %+v", res.Opened)
	}

	ask := domain.Ask{
		ID: "ask-1", Kind: domain.AskFieldAcceptance, Addressee: human.ID, DossierIDs: []domain.ID{"d-l3-absent"},
		Question: "Does this meet acceptance?", Options: []string{"yes", "no"}, Deadline: now.Add(24 * time.Hour),
		TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: now.Add(-time.Hour),
	}
	f.update(func(tx store.Tx) error {
		return tx.InsertAsk(t.Context(), ask, f.ev(domain.EventAskOpened, domain.EntityAsk, ask.ID, ptr(domain.ID("d-l3-absent")), ask.OpenedAt))
	})

	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), nil, nil, now)
		return err
	})
	alert, ok := findAlert(res.Opened, domain.AlertL3Absent, human.ID)
	if !ok {
		t.Fatalf("l3_absent not raised with an open P1 Ask waiting; opened=%+v", res.Opened)
	}
	if alert.Tier != domain.InboxP0 {
		t.Fatalf("l3_absent tier = %s, want P0 (pushed to the human)", alert.Tier)
	}
	if !slices.Contains(alert.DossierIDs, domain.ID("d-l3-absent")) {
		t.Fatalf("l3_absent alert missing the waiting dossier: %+v", alert)
	}
}

// TestL3AbsentQuietWhileHostedL3SessionLive shows the l3_absent detector (SPEC §5.1, §7.8): a
// hosted L3 session authenticates with the member's human token, not a distinct L3 principal
// token, so it never advances l3_heartbeats. A live hosted_l3_heartbeats row (seen recently, no
// unavailable reason, session started) must still count as the member's L3 being present, so no
// l3_absent alert fires even though l3_heartbeats itself stays empty and a P1 Ask is open.
func TestL3AbsentQuietWhileHostedL3SessionLive(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(6 * time.Hour)

	f.insertDossier(domain.Dossier{ID: "d-hosted-live", State: domain.DossierRunning, WaitingOn: domain.WaitHuman})
	f.issueL3Token(t, "l3-human-1", human.ID)

	f.update(func(tx store.Tx) error {
		writer, ok := tx.(interface {
			RecordHostedL3Heartbeat(context.Context, domain.HostedL3Heartbeat) error
		})
		if !ok {
			t.Fatal("hosted liveness must be writable inside the ledger transaction")
		}
		return writer.RecordHostedL3Heartbeat(t.Context(), domain.HostedL3Heartbeat{
			MemberID: human.ID, NodeID: "node-1", Epoch: 1, SessionID: "sess-1",
			StartedAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute),
		})
	})

	ask := domain.Ask{
		ID: "ask-hosted", Kind: domain.AskFieldAcceptance, Addressee: human.ID, DossierIDs: []domain.ID{"d-hosted-live"},
		Question: "Does this meet acceptance?", Options: []string{"yes", "no"}, Deadline: now.Add(24 * time.Hour),
		TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: now.Add(-time.Hour),
	}
	f.update(func(tx store.Tx) error {
		return tx.InsertAsk(t.Context(), ask, f.ev(domain.EventAskOpened, domain.EntityAsk, ask.ID, ptr(domain.ID("d-hosted-live")), ask.OpenedAt))
	})

	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), nil, nil, now)
		return err
	})
	if alert, found := findAlert(res.Opened, domain.AlertL3Absent, human.ID); found {
		t.Fatalf("l3_absent raised while the hosted L3 session is live: %+v", alert)
	}
}

// TestL3AbsentClearsWhenL3Returns shows a fresh L3 heartbeat (within L3AbsentAfter) resolves an
// open l3_absent alert even with the same Ask still open (SPEC §5.1).
func TestL3AbsentClearsWhenL3Returns(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(6 * time.Hour)

	f.insertDossier(domain.Dossier{ID: "d-l3-returns", State: domain.DossierRunning, WaitingOn: domain.WaitHuman})
	f.issueL3Token(t, "l3-human-1", human.ID)
	if err := f.db.RecordL3Heartbeat(t.Context(), human.ID, now.Add(-3*time.Hour)); err != nil {
		t.Fatalf("record l3 heartbeat: %v", err)
	}
	ask := domain.Ask{
		ID: "ask-2", Kind: domain.AskFieldAcceptance, Addressee: human.ID, DossierIDs: []domain.ID{"d-l3-returns"},
		Question: "Does this meet acceptance?", Options: []string{"yes", "no"}, Deadline: now.Add(24 * time.Hour),
		TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: now.Add(-time.Hour),
	}
	f.update(func(tx store.Tx) error {
		return tx.InsertAsk(t.Context(), ask, f.ev(domain.EventAskOpened, domain.EntityAsk, ask.ID, ptr(domain.ID("d-l3-returns")), ask.OpenedAt))
	})
	f.update(func(tx store.Tx) error {
		_, err := f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), nil, nil, now)
		return err
	})

	// The L3 checks back in well within the window.
	if err := f.db.RecordL3Heartbeat(t.Context(), human.ID, now.Add(-time.Minute)); err != nil {
		t.Fatalf("record l3 heartbeat: %v", err)
	}
	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), nil, nil, now)
		return err
	})
	if !slices.ContainsFunc(res.Resolved, func(a domain.Alert) bool { return a.Kind == domain.AlertL3Absent }) {
		t.Fatalf("expected l3_absent to auto-resolve once the L3 returned; resolved=%+v", res.Resolved)
	}
}

// TestL3AbsentNeedsAnL3SeenOrWaitedFor: an L3 that was never seen is absent only once the oldest
// waiting Ask is as old as the message says; one that was seen before is absent at once.
func TestL3AbsentNeedsAnL3SeenOrWaitedFor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		waited     time.Duration
		seenBefore bool
		want       bool
	}{
		{"never seen, young ledger", 14 * time.Minute, false, false},
		{"never seen, waited for", audit.L3AbsentAfter, false, true},
		{"hosted session seen before", 14 * time.Minute, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuditFixture(t)
			now := baseTime.Add(6 * time.Hour)
			f.insertDossier(domain.Dossier{ID: "d-new", State: domain.DossierRunning, WaitingOn: domain.WaitHuman})
			f.issueL3Token(t, "l3-human-1", human.ID)
			ask := domain.Ask{
				ID: "ask-new", Kind: domain.AskFieldAcceptance, Addressee: human.ID, DossierIDs: []domain.ID{"d-new"},
				Question: "Does this meet acceptance?", Options: []string{"yes", "no"}, Deadline: now.Add(24 * time.Hour),
				TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: now.Add(-tc.waited),
			}
			var res audit.DetectorResult
			f.update(func(tx store.Tx) error {
				if tc.seenBefore {
					if err := tx.(interface {
						RecordHostedL3Heartbeat(context.Context, domain.HostedL3Heartbeat) error
					}).RecordHostedL3Heartbeat(t.Context(), domain.HostedL3Heartbeat{
						MemberID: human.ID, NodeID: "node-1", Epoch: 1, SessionID: "sess-1",
						StartedAt: now.Add(-5 * time.Hour), LastSeenAt: now.Add(-3 * time.Hour),
					}); err != nil {
						return err
					}
				}
				if err := tx.InsertAsk(t.Context(), ask, f.ev(domain.EventAskOpened, domain.EntityAsk, ask.ID, ptr(domain.ID("d-new")), ask.OpenedAt)); err != nil {
					return err
				}
				var err error
				res, err = f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), nil, nil, now)
				return err
			})
			if _, found := findAlert(res.Opened, domain.AlertL3Absent, human.ID); found != tc.want {
				t.Fatalf("l3_absent raised = %v, want %v: %+v", found, tc.want, res.Opened)
			}
		})
	}
}
