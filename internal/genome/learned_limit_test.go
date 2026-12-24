package genome

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A worker's brief leaves out the oldest learned rules over the limit, and says so to whoever asks
// whether it carried one. Rules of a person, changes under comparison and other readers lose nothing.
func TestLearnedRulesOfAWorkerAreLimited(t *testing.T) {
	at := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	text := strings.Repeat("x", learnedCap/2)
	var item domain.ID = "item"
	for !ChangeApplies(domain.RuleComparing, "compared", item) {
		item += "x"
	}
	bc := BriefContext{
		GlobalRules: []domain.GlobalRule{
			{ID: "person", Text: text, AddedAt: at, Relay: &domain.MessageRelay{OnBehalfOf: "alice"}},
			{ID: "compared", Text: "short", AddedAt: at, State: domain.RuleComparing},
			{ID: "old", Text: text, AddedAt: at.Add(time.Hour)},
			{ID: "new", Text: "short", AddedAt: at.Add(3 * time.Hour)},
		},
		AntiPatterns: []domain.AntiPattern{{ID: "avoid", Text: text, AddedAt: at.Add(2 * time.Hour)}},
	}
	for role, omitted := range map[domain.RunRole][]domain.ID{domain.RunWorker: {"old", "avoid"}, domain.ReaderSupervisor: nil} {
		bc.Role = role
		got := bc.ForItem(item)
		if got.Omitted != len(omitted) {
			t.Errorf("%s: %d left out, want %d", role, got.Omitted, len(omitted))
		}
		for _, id := range []domain.ID{"person", "compared", "new"} {
			if !got.Carries(id) {
				t.Errorf("%s: %s is missing", role, id)
			}
		}
		for _, id := range omitted {
			if got.Carries(id) {
				t.Errorf("%s: %s is still there", role, id)
			}
		}
	}
}
