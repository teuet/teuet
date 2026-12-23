package kernel

import (
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestMergedDeliveryReworksWithoutNewCheck: rejecting or steering a merged delivery without
// adding a new required check sends it directly back to running (no fix_forward_no_new_test hold).
func TestMergedDeliveryReworksWithoutNewCheck(t *testing.T) {
	reject := func(ff *fleetFixture, id domain.ID) { unwrap(ff.decide(ff.dossier(id), "reject"))(ff.t) }
	steerGoal := func(ff *fleetFixture, id domain.ID) {
		d := ff.dossier(id)
		intent := domain.IntentDraft{Goal: d.Intent.Goal + " (reworded)", Acceptance: slices.Clone(d.Intent.Acceptance)}
		ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &intent})
	}
	for _, tc := range []struct {
		name string
		step func(*fleetFixture, domain.ID)
	}{
		{"reject", reject},
		{"goal steer with the same checks", steerGoal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, _ := postMergeFixture(t)
			tc.step(ff, d.ID)
			after := ff.dossier(d.ID)
			equal(t, "state returns to running", after.State, domain.DossierRunning)
			equal(t, "not held on L3", after.WaitingOn, domain.WaitNone)
			asks := unwrap(ff.db.tx.Asks(t.Context(), &d.ID))(t)
			equal(t, "no hold Ask opened", len(asks), 0)
		})
	}
}
