package kernel

import (
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// previousScopedTimeout reads the latest result on the delivery. A pass or
// an ordinary failure ends the streak.
func (c command) previousScopedTimeout(d domain.Dossier) (*domain.ScopedTimeout, error) {
	results, err := dispatch.LatestCommandResults(c.ctx, c.tx, d, nil)
	if p := results[domain.ScopedCheckID]; p.Result == domain.VerificationInconclusive {
		return p.ScopedTimeout, err
	}
	return nil, err
}

func (c command) previousCombinedTimeout(d domain.Dossier, se domain.SideEffect) (*domain.ScopedTimeout, error) {
	matches, err := dispatch.DeliveryRuns(c.ctx, c.tx, d)
	if err != nil || !matches[se.RunID] {
		return nil, err
	}
	id := domain.ID(se.OpID)
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{EntityID: &id, Kinds: []domain.EventKind{
		domain.EventSideEffectFenceRejected, domain.EventSideEffectCommitted,
	}})
	if err != nil {
		return nil, err
	}
	for _, row := range slices.Backward(rows) {
		if len(row.Detail.RelatedIDs) == 0 || row.Detail.RelatedIDs[0] == se.RunID {
			continue
		}
		if previous := merge.ParseCombinedTimeout(row.Detail.ReasonCode); previous != nil && matches[row.Detail.RelatedIDs[0]] {
			return &previous.Timeout, nil
		}
		break
	}
	return nil, nil
}

func sharedTimedOutTests(previous, current *domain.ScopedTimeout) []string {
	if previous == nil {
		return nil
	}
	var shared []string
	for _, test := range current.Tests {
		if slices.Contains(previous.Tests, test) {
			shared = append(shared, test)
		}
	}
	return shared
}

func (c command) tellScopedTimeout(d domain.Dossier, previous, current *domain.ScopedTimeout, shared []string, leg string) error {
	if previous == nil {
		return nil
	}
	names := func(tests []string) string {
		if len(tests) == 0 {
			return "no test named"
		}
		return strings.Join(tests, ", ")
	}
	message := "Scoped Go tests reached their time limit twice in the " + leg +
		". Tests still running at the first limit: " + names(previous.Tests) +
		". Tests still running at the second limit: " + names(current.Tests) + "."
	if len(shared) > 0 {
		message += " Likely hung tests: " + names(shared) + "."
	}
	key := domain.ReasonScopedTimeout + ":" + string(d.ID) + ":" + leg
	return c.tell(key, d.Owner, redact(message), d.ID)
}
