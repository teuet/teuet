package kernel

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// waitCursor is the current outbox head, so a test can ask WaitInbox to watch only events it
// causes itself, not whatever fixture setup already wrote.
func waitCursor(t *testing.T, f *fixture) int64 {
	t.Helper()
	rows := unwrap(f.svc.Outbox(f.t.Context(), 0, 10000))(t)
	if len(rows) == 0 {
		return 0
	}
	return rows[len(rows)-1].Cursor
}

func TestL3WaitReturnsOnAskAddressedToCaller(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	cursor := waitCursor(t, f)

	ask := unwrap(f.svc.OpenAsk(ctx, owner, askRequest(d)))(t)

	result, err := f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor})
	check(t, err)
	if result.TimedOut {
		t.Fatalf("WaitInbox timed out, want the Ask addressed to %s", owner.ID)
	}
	if !slices.ContainsFunc(result.Asks, func(a domain.Ask) bool { return a.ID == ask.ID }) {
		t.Fatalf("WaitInbox asks = %+v, want %s", result.Asks, ask.ID)
	}
	if result.Cursor <= cursor {
		t.Fatalf("WaitInbox cursor = %d, want > %d", result.Cursor, cursor)
	}
}

func TestL3WaitIgnoresOtherPrincipalsItems(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	cursor := waitCursor(t, f)

	other := domain.ID("someone-else")
	unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
		Kind: domain.AskFieldAcceptance, Addressee: other, DossierIDs: []domain.ID{d.ID},
		Question: "Does the fixture meet the criteria?", Options: []string{"yes", "no"},
	}))(t)

	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	result, err := f.svc.WaitInbox(waitCtx, owner, WaitInboxRequest{Cursor: cursor})
	check(t, err)
	if !result.TimedOut {
		t.Fatalf("WaitInbox = %+v, want TimedOut: the Ask is addressed to %s, not %s", result, other, owner.ID)
	}
	if len(result.Asks) != 0 {
		t.Fatalf("WaitInbox asks = %+v, want none", result.Asks)
	}
}

func TestL3WaitDossierStateFilter(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	cursor := waitCursor(t, f)

	delivered := f.deliver(d)
	equal(t, "dossier state", delivered.State, domain.DossierDelivered)

	result, err := f.svc.WaitInbox(ctx, owner, WaitInboxRequest{Cursor: cursor, DossierID: d.ID})
	check(t, err)
	if result.TimedOut {
		t.Fatalf("WaitInbox timed out, want dossier %s to have become delivered", d.ID)
	}
	if result.Dossier == nil || result.Dossier.ID != d.ID || result.Dossier.State != domain.DossierDelivered {
		t.Fatalf("WaitInbox dossier = %+v, want %s delivered", result.Dossier, d.ID)
	}
}
