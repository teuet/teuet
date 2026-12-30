package store

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestPendingAsks reads a question that timed out with those that may have settled it, and no others.
func TestPendingAsks(t *testing.T) {
	onBothStores(t, func(t *testing.T, open func() *ledgerDB) {
		db := open()
		insertDossiers(t, db, makeDossier("one"), makeDossier("two"))
		closed := testTime.Add(time.Hour)
		must(t, db.Update(t.Context(), func(tx Tx) error {
			for _, a := range []struct {
				id, item domain.ID
				cause    string
				state    domain.AskState
			}{
				{"a-late", "one", "", domain.AskTimedOut},
				{"b-same-item", "one", "", domain.AskWithdrawn},
				{"c-other-item", "two", "", domain.AskWithdrawn},
				{"d-other-cause", "one", "cause", domain.AskWithdrawn},
				{"e-late-cause", "two", "shared", domain.AskTimedOut},
				{"f-same-cause", "two", "shared", domain.AskWithdrawn},
				{"g-open", "two", "", domain.AskOpen},
			} {
				ask := domain.Ask{ID: a.id, Kind: domain.AskProductTradeoff, Addressee: testActor.ID, DossierIDs: []domain.ID{a.item},
					RootCauseKey: a.cause, Question: "Which one?", Options: []string{"this", "that"}, OpenedAt: testTime, Deadline: closed,
					TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1, State: a.state}
				if a.state != domain.AskOpen {
					ask.ClosedAt = &closed
				}
				must(t, tx.InsertAsk(t.Context(), ask, event("opened-"+a.id, domain.EventAskOpened, domain.EntityAsk, a.id)))
			}
			return nil
		}))
		var got []domain.ID
		for _, a := range readValue(t, db, func(r Reader) ([]domain.Ask, error) { return r.PendingAsks(t.Context()) }) {
			got = append(got, a.ID)
		}
		equal(t, got, []domain.ID{"a-late", "b-same-item", "e-late-cause", "f-same-cause", "g-open"})
	})
}
