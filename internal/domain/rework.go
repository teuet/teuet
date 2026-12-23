package domain

// ReworkAttempts is the rework budget an item has used under its current goal revision
// (SPEC §4.5): the recorded attempts of the current intent revision that count against
// the budget. A goal revision starts a fresh count.
func ReworkAttempts(d Dossier) int {
	n := 0
	for _, a := range d.Attempts {
		if a.IntentRev == d.Intent.Rev && a.CountsAgainstBudget {
			n++
		}
	}
	return n
}

// DeliveryTally is how often an item was delivered and its goal revised, derived from the
// item's recorded events (SPEC §5.1).
type DeliveryTally struct {
	Deliveries    int // all deliveries, without mechanical rebases of an approved delivery
	GoalRevisions int // recorded goal revisions
	InRevision    int // deliveries since the latest goal revision
	Reopened      int // reopenings after confirmation
}

// TallyDeliveries counts the deliveries and goal revisions in one item's events, oldest
// first. A delivery is a state change to delivered by a run receipt or an observed commit.
// The delivery that follows a merge-conflict rework of an approved delivery is a mechanical
// rebase of it and does not count.
func TallyDeliveries(rows []AuditRow) DeliveryTally {
	var t DeliveryTally
	rebase := false
	for _, row := range rows {
		switch {
		case row.Kind == EventIntentRevised:
			t.GoalRevisions++
			t.InRevision = 0
		case row.Kind == EventDossierReopened:
			t.GoalRevisions++
			t.Reopened++
			t.InRevision = 0
		case row.Kind == EventReworkDecided && row.Detail.ReasonCode == "merge_conflict":
			rebase = len(row.Detail.ArtifactHashes) > 0
		case row.Kind == EventDossierStateChanged && len(row.Detail.ArtifactHashes) > 0 &&
			(row.Detail.ReasonCode == "run_receipt" || row.Detail.ReasonCode == "observed_commit"):
			if rebase {
				rebase = false
				continue
			}
			t.Deliveries++
			t.InRevision++
		}
	}
	return t
}
