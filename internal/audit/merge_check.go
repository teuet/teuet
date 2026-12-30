package audit

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// MergeCheckAfter is the time from the first lease of the delivery's check (SPEC §5.1).
const MergeCheckAfter = 30 * time.Minute

const mergeCheckRoot = "merge_check_slow:"

type mergeCheck struct {
	first, lastEnded, current domain.Run
}

func (s *detectorSweep) mergeCheckAlerts(ctx context.Context, tx store.Reader) ([]domain.Alert, map[domain.ID]bool, error) {
	at := s.at
	byItem := map[domain.ID][]domain.Run{}
	for _, run := range s.runs {
		if run.Kind == domain.KindItem && run.DossierID != nil && (run.Role == domain.RunMerge || run.Role == domain.RunVerifier) {
			byItem[*run.DossierID] = append(byItem[*run.DossierID], run)
		}
	}
	checks := map[domain.ID]mergeCheck{}
	silent := map[domain.ID]bool{}
	active := map[domain.ID]bool{}
	due := false
	for _, d := range s.dossiers {
		if d.State != domain.DossierDelivered || d.Delivery == nil || !d.HasMerge() {
			continue
		}
		wait := s.waits[d.ID]
		switch wait.WaitingOn {
		case "", domain.WaitNone, domain.WaitNode, domain.WaitQuota:
		default:
			continue
		}
		if wait.Detail != nil && dispatch.RoutingRuleBlock(wait.Detail.Token) {
			continue
		}
		checked := dispatch.NeedsVerifier(d)
		eligible := func(r domain.Run) bool {
			return r.IntentRev == d.Intent.Rev && (r.LeasedAt != nil || !r.QueuedAt.Before(d.Delivery.DeliveredAt)) &&
				(r.Role == domain.RunMerge || checked)
		}
		if !slices.ContainsFunc(byItem[d.ID], func(r domain.Run) bool { return eligible(r) && r.EndedAt == nil }) ||
			!slices.ContainsFunc(byItem[d.ID], func(r domain.Run) bool { return eligible(r) && r.LeasedAt != nil }) {
			continue
		}
		review, err := dispatch.DeliveryReview(ctx, tx, d)
		if err != nil {
			return nil, nil, err
		}
		var mergeQueued time.Time
		for _, r := range byItem[d.ID] {
			if eligible(r) && r.Role == domain.RunMerge && (r.LeasedAt == nil || review.Matches[r.ID]) &&
				(mergeQueued.IsZero() || r.QueuedAt.Before(mergeQueued)) {
				mergeQueued = r.QueuedAt
			}
		}
		check := mergeCheck{}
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
			for _, id := range alert.DossierIDs {
				if check, ok := checks[id]; ok && slices.Contains(keys, string(check.first.ID)) {
					tier := s.checkTier(check.current)
					if alert.Tier != tier {
						alert.Tier = tier
						alert.Message = check.message(id, s.waits[id], at)
					}
					if tier == domain.InboxP1 {
						break
					}
				}
			}
			alerts = append(alerts, alert)
		}
	}
	for _, d := range s.dossiers {
		check, ok := checks[d.ID]
		if !ok || sent[check.first.ID] || at.Sub(*check.first.LeasedAt) <= MergeCheckAfter {
			continue
		}
		alerts = append(alerts, domain.Alert{
			Kind: domain.AlertMergeCheckSlow, RootCauseKey: mergeCheckRoot + string(check.first.ID),
			Addressee: d.Owner, Tier: s.checkTier(check.current), DossierIDs: []domain.ID{d.ID},
			Message: check.message(d.ID, s.waits[d.ID], at),
		})
	}
	return alerts, silent, nil
}

func (check mergeCheck) message(id domain.ID, wait domain.DossierWait, at time.Time) string {
	return fmt.Sprintf("Check for %s since %s. %s", id,
		check.first.LeasedAt.Format(time.RFC3339), mergeCheckStatus(check, wait, at))
}

func mergeCheckStatus(check mergeCheck, wait domain.DossierWait, at time.Time) string {
	run := check.current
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
