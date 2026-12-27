package coord

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestContextPackKeepsRepeatedReworkTextOnce(t *testing.T) {
	h := newHarness(t)
	d := testDossier("d-rework", "kr-rework")
	prior := strings.Repeat("earlier finding ", 200)
	current := strings.Repeat("latest finding ", 200)
	d.Approach = current
	d.Attempts = []domain.Attempt{
		{AttemptNo: 1, Approach: prior}, {AttemptNo: 2, Approach: prior},
	}
	h.save(d)
	h.do(func(tx *ledgerTx) error {
		for _, reason := range []string{prior, current, "a distinct reason"} {
			changes, err := decisionChanges(nil, domain.CoordinatorDecision{Decision: domain.CoordPatch, Brief: reason})
			if err != nil {
				return err
			}
			if err := tx.AppendEvent(h.ctx(), domain.AuditRow{
				EventID: h.ids.NewID(), Kind: domain.EventL2Decision, DossierID: &d.ID,
				EntityKind: domain.EntityDossier, EntityID: d.ID, At: epoch,
				Actor:  domain.Principal{ID: "run-earlier", Kind: domain.PrincipalRun},
				Detail: domain.EventDetail{ReasonCode: "patch", Changes: changes},
			}); err != nil {
				return err
			}
		}
		return nil
	})
	h.note(d.ID, domain.WakeCoordination, "take another look", epoch)
	closed := h.close("KR:kr-rework", epoch.Add(CoalesceWindow))
	item := closed.Packs[0].Triggered[0]
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if before, latest := strings.Count(string(raw), prior), strings.Count(string(raw), current); before != 1 || latest != 1 {
		t.Fatalf("finding copies in brief: earlier=%d, latest=%d, want one each", before, latest)
	}
	if len(item.LastActions) != 3 || !strings.Contains(string(raw), "a distinct reason") ||
		!strings.Contains(string(raw), "See attempt 1 approach.") || !strings.Contains(string(raw), "See current approach.") {
		t.Fatal("brief lost an action, distinct reason, or reference to shared text")
	}
}
