package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// MergeCheckAfter is the time from the first lease of the delivery's pre-merge check (SPEC §5.1).
const MergeCheckAfter = 30 * time.Minute

const mergeCheckRoot = "merge_check_slow:"

type mergeCheck struct {
	owner                     domain.ID
	first, lastEnded, current domain.Run
}

func mergeCheckAlerts(ctx context.Context, tx store.Reader, dossiers []domain.Dossier, runs []domain.Run,
	waits map[domain.ID]domain.DossierWait, at time.Time,
) ([]domain.Alert, map[domain.ID]bool, error) {
	byItem := map[domain.ID][]domain.Run{}
	for _, run := range runs {
		if run.Kind == domain.KindItem && run.DossierID != nil && (run.Role == domain.RunMerge || run.Role == domain.RunVerifier) {
			byItem[*run.DossierID] = append(byItem[*run.DossierID], run)
		}
	}
	checks := map[domain.ID]mergeCheck{}
	silent := map[domain.ID]bool{}
	active := map[domain.ID]bool{}
	due := false
	for _, d := range dossiers {
		if d.State != domain.DossierDelivered || d.Delivery == nil || !d.HasMerge() {
			continue
		}
		wait := waits[d.ID]
		switch wait.WaitingOn {
		case "", domain.WaitNone, domain.WaitNode, domain.WaitQuota:
		default:
			continue
		}
		if wait.Detail.HeldRound() || wait.Detail != nil && dispatch.RoutingRuleBlock(wait.Detail.Token) {
			continue
		}
		beforeMerge := dispatch.VerifierBeforeMerge(d)
		eligible := func(r domain.Run) bool {
			return r.IntentRev == d.Intent.Rev && (r.LeasedAt != nil || !r.QueuedAt.Before(d.Delivery.DeliveredAt)) &&
				(r.Role == domain.RunMerge || beforeMerge) &&
				(wait.Detail == nil || wait.Detail.HeldPredicate == "" ||
					strings.Contains(wait.Detail.HeldPredicate, domain.DefectMergeHold))
		}
		if !slices.ContainsFunc(byItem[d.ID], func(r domain.Run) bool { return eligible(r) && r.EndedAt == nil }) ||
			!slices.ContainsFunc(byItem[d.ID], func(r domain.Run) bool { return eligible(r) && r.LeasedAt != nil }) {
			continue
		}
		review, err := dispatch.DeliveryReview(ctx, tx, d)
		if err != nil {
			return nil, nil, err
		}
		published, err := dispatch.DeliveryPublished(ctx, tx, d, review)
		if err != nil {
			return nil, nil, err
		}
		if published {
			continue
		}
		var mergeQueued time.Time
		for _, r := range byItem[d.ID] {
			if eligible(r) && r.Role == domain.RunMerge && (r.LeasedAt == nil || review.Matches[r.ID]) &&
				(mergeQueued.IsZero() || r.QueuedAt.Before(mergeQueued)) {
				mergeQueued = r.QueuedAt
			}
		}
		check := mergeCheck{owner: d.Owner}
		for _, r := range byItem[d.ID] {
			if !eligible(r) || r.LeasedAt != nil && !review.Matches[r.ID] ||
				!mergeQueued.IsZero() && r.Role == domain.RunVerifier && r.EndedAt != nil && !r.EndedAt.After(mergeQueued) {
				continue
			}
			if r.LeasedAt != nil {
				if check.first.ID == "" || r.LeasedAt.Before(*check.first.LeasedAt) {
					check.first = r
				}
				if r.EndedAt != nil && (check.lastEnded.EndedAt == nil || r.EndedAt.After(*check.lastEnded.EndedAt)) {
					check.lastEnded = r
				}
			}
			if r.EndedAt == nil {
				silent[r.ID] = true
				if check.current.ID == "" || r.LeasedAt != nil && !liveRunLease(check.current, at) {
					check.current = r
				}
			}
		}
		if !review.Cleared || check.first.ID == "" || check.current.ID == "" {
			continue
		}
		checks[d.ID], active[check.first.ID] = check, true
		due = due || at.Sub(*check.first.LeasedAt) > MergeCheckAfter
	}
	if len(active) == 0 {
		return nil, silent, nil
	}

	// The first check lease identifies this delivery through retries. Keep the open
	// alert as long as any delivery it covered is still checking, and remember
	// resolved alerts so a hold lifted on the same delivery cannot wake it again.
	var state *domain.AlertState
	if !due {
		open := domain.AlertOpen
		state = &open
	}
	history, err := tx.Alerts(ctx, state)
	if err != nil {
		return nil, nil, err
	}
	sent := map[domain.ID]bool{}
	var alerts []domain.Alert
	for _, alert := range history {
		if alert.Kind != domain.AlertMergeCheckSlow {
			continue
		}
		keys := strings.Split(strings.TrimPrefix(alert.RootCauseKey, mergeCheckRoot), ", ")
		for _, key := range keys {
			sent[domain.ID(key)] = true
		}
		if alert.State == domain.AlertOpen && slices.ContainsFunc(keys, func(key string) bool { return active[domain.ID(key)] }) {
			alerts = append(alerts, alert)
		}
	}
	for _, d := range dossiers {
		check, ok := checks[d.ID]
		if !ok || sent[check.first.ID] || at.Sub(*check.first.LeasedAt) <= MergeCheckAfter {
			continue
		}

		members, lead, err := mergeCheckBatch(ctx, tx, check.current, checks)
		if err != nil {
			return nil, nil, err
		}
		owned := []domain.ID{}
		keys := []domain.ID{}
		since := *check.first.LeasedAt
		for _, id := range members {
			peer, ok := checks[id]
			if !ok {
				continue
			}
			if peer.owner != d.Owner || sent[peer.first.ID] {
				continue
			}
			owned = append(owned, id)
			keys = append(keys, peer.first.ID)
			sent[peer.first.ID] = true
			if peer.first.LeasedAt.Before(since) {
				since = *peer.first.LeasedAt
			}
		}
		slices.Sort(keys)
		alerts = append(alerts, domain.Alert{
			Kind: domain.AlertMergeCheckSlow, RootCauseKey: mergeCheckRoot + domain.JoinIDs(keys),
			Addressee: d.Owner, Tier: domain.InboxP1, DossierIDs: owned,
			Message: fmt.Sprintf("Pre-merge check for %s since %s. %s", domain.JoinIDs(members),
				since.Format(time.RFC3339), mergeCheckStatus(check, lead, waits[d.ID], at)),
		})
	}
	return alerts, silent, nil
}

func mergeCheckBatch(ctx context.Context, tx store.Reader, run domain.Run, checks map[domain.ID]mergeCheck) ([]domain.ID, domain.Run, error) {
	members := []domain.ID{*run.DossierID}
	if run.Role != domain.RunMerge || run.LeasedAt == nil {
		return members, run, nil
	}
	rows, err := tx.Audit(ctx, store.AuditFilter{EntityID: &run.ID, Kinds: []domain.EventKind{domain.EventRunLeased}})
	if err != nil || len(rows) == 0 {
		return members, run, err
	}
	for _, change := range rows[len(rows)-1].Detail.Changes {
		if change.Field != domain.HeldMergeBatchField {
			continue
		}
		var batch merge.Batch
		if err := json.Unmarshal(change.After, &batch); err != nil {
			return nil, run, err
		}
		for i, candidate := range batch.Candidates {
			members = append(members, candidate.DossierID)
			if lead := checks[candidate.DossierID].current; i == 0 && lead.ID == candidate.LeaseRunID {
				run = lead
			}
		}
	}
	return domain.OrderedIDs(members), run, nil
}

func mergeCheckStatus(check mergeCheck, run domain.Run, wait domain.DossierWait, at time.Time) string {
	if liveRunLease(run, at) {
		var lines []string
		for _, progress := range run.Checks {
			since := progress.Since
			if run.LeasedAt != nil && since.Before(*run.LeasedAt) {
				since = *run.LeasedAt
			}
			line := fmt.Sprintf("Check %s has been running for %s.", progress.ID, max(0, at.Sub(since)).Truncate(time.Second))
			if progress.LastLine != "" {
				line += " Last output: " + progress.LastLine
			}
			lines = append(lines, line)
		}
		if len(lines) > 0 {
			return strings.Join(lines, " ")
		}
	}
	switch {
	case wait.Detail.HeldStack():
		return fmt.Sprintf("Waiting for item %s in the check together.", wait.Detail.Ref)
	case wait.Detail.MergeBusy():
		return fmt.Sprintf("Waiting for the target branch, in use by item %s.", wait.Detail.Ref)
	case run.LeasedAt != nil && !liveRunLease(run, at):
		return fmt.Sprintf("Waiting for node %s, which has not answered.", run.NodeID)
	case check.lastEnded.Outcome != nil && *check.lastEnded.Outcome == domain.RunLeaseLost && run.LeasedAt == nil:
		return fmt.Sprintf("Waiting for node %s, which has not answered.", check.lastEnded.NodeID)
	case run.Role == domain.RunMerge && run.LeasedAt != nil:
		return "Waiting for the target branch."
	default:
		return "Waiting for a free check place."
	}
}
