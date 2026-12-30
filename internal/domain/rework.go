package domain

import (
	"slices"
	"strings"
)

// PostMergeReworkCode marks the goal revision that repaired a merged delivery whose check failed. It
// is only in ledgers from before 0.11.
const PostMergeReworkCode = "post_merge_rework"

// mergeConflictHypothesis prefixes the attempts that older ledgers hold for merge conflicts.
const mergeConflictHypothesis = "The delivery conflicts with main again: "

// ReworkAttempts is the rework budget an item has used under its current goal revision
// (SPEC §4.5): the recorded attempts of the current intent revision that count against
// the budget. A goal revision starts a fresh count.
func ReworkAttempts(d Dossier) int {
	n := 0
	for _, a := range d.Attempts {
		if a.IntentRev != d.Intent.Rev || !a.CountsAgainstBudget {
			continue
		}
		if a.DecidedBy.Kind == PrincipalKernel && strings.HasPrefix(a.LearnedHypothesis, mergeConflictHypothesis) {
			continue
		}
		n++
	}
	return n
}

// Returns is how many deliveries followed one that was sent back, by the reason.
type Returns struct {
	Checks     int // a check of the earlier delivery failed
	Rejections int // a review or a person rejected it
}

// Total is the number of returns for any reason.
func (r Returns) Total() int { return r.Checks + r.Rejections }

func (r Returns) plus(o Returns) Returns {
	return Returns{Checks: r.Checks + o.Checks, Rejections: r.Rejections + o.Rejections}
}

// DeliveryTally is how often an item was delivered, sent back and its goal revised, derived from
// the item's recorded events (SPEC §5.1).
type DeliveryTally struct {
	Deliveries      int     // all deliveries, without mechanical rebases of an approved delivery
	GoalRevisions   int     // recorded goal revisions
	Reopened        int     // reopenings after confirmation
	Returned        Returns // deliveries after a failed check or a rejection of the one before
	RevisionReturns Returns // those since the latest goal revision
}

// TallyDeliveries counts the deliveries and goal revisions in one item's events, oldest
// first. A delivery is a state change to delivered by a run receipt or an observed commit.
// The delivery that follows a merge-conflict rework of an approved delivery is a mechanical
// rebase of it and does not count.
// A delivery also counts as a return when the one before was sent back by a failed check or a
// rejection that still stands; a merge conflict, an interruption or a reopening is no return.
func TallyDeliveries(rows []AuditRow) DeliveryTally {
	var t DeliveryTally
	var back, revisionBack Returns // why the latest delivery was sent back
	rebase := false
	for _, row := range rows {
		reason := row.Detail.ReasonCode
		switch {
		case row.Kind == EventIntentRevised:
			t.GoalRevisions++
			t.RevisionReturns, revisionBack = Returns{}, Returns{}
			if reason == PostMergeReworkCode {
				back = Returns{Checks: 1}
			}
		case row.Kind == EventDossierReopened:
			t.GoalRevisions++
			t.Reopened++
			t.RevisionReturns, back, revisionBack = Returns{}, Returns{}, Returns{}
		case row.Kind == EventReworkDecided && reason == "merge_conflict":
			rebase = len(row.Detail.ArtifactHashes) > 0
		case row.Kind == EventDossierStateChanged && reason == "acceptance_failed":
			back = Returns{Rejections: 1}
			// Only a failed check adds its evidence to the hash of the delivery.
			if len(row.Detail.ArtifactHashes) > 1 {
				back = Returns{Checks: 1}
			}
			revisionBack = back
		case row.Kind == EventDossierStateChanged && len(row.Detail.ArtifactHashes) > 0 &&
			(reason == "run_receipt" || reason == "observed_commit"):
			t.Returned, t.RevisionReturns = t.Returned.plus(back), t.RevisionReturns.plus(revisionBack)
			back, revisionBack = Returns{}, Returns{}
			if rebase {
				rebase = false
				continue
			}
			t.Deliveries++
		case row.Kind == EventDossierStateChanged && slices.ContainsFunc(row.Detail.Changes, func(ch FieldChange) bool {
			return ch.Field == "state" && string(ch.After) == `"`+string(DossierDelivered)+`"`
		}):
			back, revisionBack = Returns{}, Returns{} // the same delivery stands again
		}
	}
	return t
}
