package evolution

import (
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func calibrationActivity(events []domain.AuditRow, dossiers []domain.Dossier, asks []domain.Ask, w domain.TimeRange) (
	inactivity calibrationSamples, waits map[domain.WaitingOn][]float64, stalls, shardPeaks []float64,
) {
	type activity struct {
		at        time.Time
		state     domain.DossierState
		waiting   domain.WaitingOn
		longest   time.Duration
		longestAt time.Time
	}
	byID := make(map[domain.ID]activity, len(dossiers))
	shards := make(map[domain.ID]domain.ID, len(dossiers))
	initialWait := make(map[domain.ID]domain.WaitingOn, len(dossiers))
	for _, d := range dossiers {
		shards[d.ID] = d.KRID
		initialWait[d.ID] = d.WaitingOn
	}
	for _, event := range slices.Backward(events) {
		if event.DossierID == nil || event.DossierRev == nil {
			continue
		}
		for _, change := range event.Detail.Changes {
			if change.Field == "waiting_on" {
				wait := initialWait[*event.DossierID]
				if json.Unmarshal(change.Before, &wait) == nil {
					initialWait[*event.DossierID] = wait
				}
			}
		}
	}
	asksByDossier := make(map[domain.ID][]domain.Ask)
	for _, ask := range asks {
		for _, id := range ask.DossierIDs {
			asksByDossier[id] = append(asksByDossier[id], ask)
		}
	}
	waits = make(map[domain.WaitingOn][]float64)
	active := make(map[domain.ID]int)
	var peaks map[domain.ID]int
	queued := make(map[domain.ID]time.Time)
	for _, event := range events {
		inWindow := metrics.InWindow(event.At, w)
		if inWindow && peaks == nil {
			peaks = maps.Clone(active)
		}
		switch event.Kind {
		case domain.EventRunQueued, domain.EventRunFailover:
			queued[event.EntityID] = event.At
		case domain.EventRunLeased:
			if at, ok := queued[event.EntityID]; ok && inWindow {
				stalls = append(stalls, event.At.Sub(at).Hours())
			}
			delete(queued, event.EntityID)
		}
		if event.DossierID == nil || (event.DossierRev == nil && event.Kind != domain.EventDossierTouched) {
			continue
		}
		id := *event.DossierID
		before := byID[id]
		after := before
		if event.Kind == domain.EventDossierCreated {
			after.state, after.waiting = domain.DossierOpen, initialWait[id]
		}
		for _, change := range event.Detail.Changes {
			switch change.Field {
			case "state":
				_ = json.Unmarshal(change.After, &after.state)
			case "waiting_on":
				_ = json.Unmarshal(change.After, &after.waiting)
			}
		}
		after.at = event.At
		gap := event.At.Sub(before.at)
		if inWindow && !before.at.IsZero() && gap > 0 && calibrationActive(before.state) {
			switch before.waiting {
			case domain.WaitL2, domain.WaitL3, domain.WaitNode:
				waits[before.waiting] = append(waits[before.waiting], gap.Hours())
			}
			if before.waiting != domain.WaitHuman && before.waiting != domain.WaitDeps &&
				after.state != domain.DossierParked && after.state != domain.DossierCancelled &&
				!slices.ContainsFunc(asksByDossier[id], func(ask domain.Ask) bool {
					return ask.OpenedAt.Before(event.At) && (ask.ClosedAt == nil || ask.ClosedAt.After(before.at))
				}) && gap > after.longest {
				after.longest, after.longestAt = gap, event.At
			}
		}
		byID[id] = after

		shard := shards[id]
		if shard == "" {
			continue
		}
		switch wasActive, isActive := calibrationActive(before.state), calibrationActive(after.state); {
		case !wasActive && isActive:
			active[shard]++
		case wasActive && !isActive:
			active[shard]--
		}
		if inWindow {
			peaks[shard] = max(peaks[shard], active[shard])
		}
	}
	for _, d := range dossiers {
		if a := byID[d.ID]; a.longest > 0 {
			inactivity.add(float64(a.longest)/float64(calibrationDay), a.longestAt)
		}
	}
	if peaks == nil {
		peaks = active
	}
	for _, peak := range peaks {
		if peak > 0 {
			shardPeaks = append(shardPeaks, float64(peak))
		}
	}
	return inactivity, waits, stalls, shardPeaks
}

func calibrationActive(state domain.DossierState) bool {
	return state == domain.DossierOpen || state == domain.DossierRunning || state == domain.DossierDelivered
}

func calibrationFollowup(events []domain.AuditRow, dossiers []domain.Dossier, w domain.TimeRange) (claims, defects []float64) {
	detections := make(map[domain.ID]time.Time)
	firstDefect := make(map[domain.ID]time.Time)
	confirmed := make(map[domain.ID]time.Time)
	for _, d := range dossiers {
		if d.ConfirmedAt != nil {
			confirmed[d.ID] = *d.ConfirmedAt
		}
	}
	for _, event := range events {
		switch event.Kind {
		case domain.EventUnclaimedDetected:
			detections[event.EntityID] = event.At
		case domain.EventUnclaimedClaimed:
			if at, ok := detections[event.EntityID]; ok && metrics.InWindow(event.At, w) {
				claims = append(claims, float64(event.At.Sub(at))/float64(calibrationDay))
			}
		case domain.EventDefectReported:
			if event.DossierID == nil {
				continue
			}
			id := *event.DossierID
			if at, ok := confirmed[id]; ok && !event.At.Before(at) && firstDefect[id].IsZero() {
				firstDefect[id] = event.At
				if metrics.InWindow(event.At, w) {
					defects = append(defects, float64(event.At.Sub(at))/float64(calibrationDay))
				}
			}
		}
	}
	return claims, defects
}

func calibrationCoordination(triggers []domain.WakeTrigger, runs []domain.Run, w domain.TimeRange) (coalesced, revisionWakes, shardWakes []float64) {
	type revision struct {
		dossier domain.ID
		rev     domain.Revision
	}
	type span struct {
		first, last time.Time
		count       int
	}
	byRevision := make(map[revision]map[domain.ID]bool)
	byRun := make(map[domain.ID]span)
	for _, trigger := range triggers {
		if trigger.ConsumedByRunID == nil || trigger.ConsumedAt == nil || !metrics.InWindow(*trigger.ConsumedAt, w) {
			continue
		}
		runID := *trigger.ConsumedByRunID
		key := revision{trigger.DossierID, trigger.IntentRev}
		if byRevision[key] == nil {
			byRevision[key] = make(map[domain.ID]bool)
		}
		byRevision[key][runID] = true
		if !trigger.CreatedAt.IsZero() && !trigger.CreatedAt.After(*trigger.ConsumedAt) {
			s := byRun[runID]
			if s.count == 0 || trigger.CreatedAt.Before(s.first) {
				s.first = trigger.CreatedAt
			}
			if trigger.CreatedAt.After(s.last) {
				s.last = trigger.CreatedAt
			}
			s.count++
			byRun[runID] = s
		}
	}
	for _, s := range byRun {
		if s.count > 1 {
			coalesced = append(coalesced, s.last.Sub(s.first).Seconds())
		}
	}
	for _, wakes := range byRevision {
		revisionWakes = append(revisionWakes, float64(len(wakes)))
	}
	type hour struct {
		shard string
		start time.Time
	}
	wakesByHour := make(map[hour]int)
	for _, run := range runs {
		if run.Role != domain.RunCoordinator || run.ShardKey == "" {
			continue
		}
		start := run.StartedAt.UTC().Truncate(time.Hour)
		if !start.Before(w.From) && !start.Add(time.Hour).After(w.To) {
			wakesByHour[hour{run.ShardKey, start}]++
		}
	}
	for _, wakes := range wakesByHour {
		shardWakes = append(shardWakes, float64(wakes))
	}
	return coalesced, revisionWakes, shardWakes
}

func calibrationExecution(dossiers []domain.Dossier, runs []domain.Run, w domain.TimeRange) (
	reworks calibrationSamples, reviews, delivery []float64, costs map[domain.ComplexityTier][]float64,
) {
	byID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		byID[d.ID] = d
	}
	costs = make(map[domain.ComplexityTier][]float64)
	reviewsByDossier := make(map[domain.ID][]time.Time)
	latestWorker := make(map[domain.ID]time.Time)
	for _, run := range runs {
		if run.DossierID == nil || run.ShadowProposalID != nil || run.EndedAt == nil || !run.EndedAt.Before(w.To) {
			continue
		}
		d := byID[*run.DossierID]
		if run.IntentRev == d.Intent.Rev && run.Outcome != nil && *run.Outcome == domain.RunSucceeded &&
			d.ConfirmedAt != nil && !run.EndedAt.After(*d.ConfirmedAt) {
			switch run.Role {
			case domain.RunReviewer:
				reviewsByDossier[d.ID] = append(reviewsByDossier[d.ID], run.StartedAt)
			case domain.RunWorker:
				if run.EndedAt.After(latestWorker[d.ID]) {
					latestWorker[d.ID] = *run.EndedAt
				}
			}
		}
		if (run.Role == domain.RunWorker || run.Role == domain.RunReviewer) && d.ComplexityTier != nil &&
			metrics.InWindow(*run.EndedAt, w) && run.Cost != nil && run.CostBasis != nil &&
			*run.CostBasis == domain.BasisMeasured && validCost(run.Cost) {
			tier := *d.ComplexityTier
			costs[tier] = append(costs[tier], *run.Cost)
		}
	}
	for _, d := range dossiers {
		if d.State != domain.DossierConfirmed || d.ConfirmedAt == nil || !metrics.InWindow(*d.ConfirmedAt, w) {
			continue
		}
		reworks.add(float64(d.ReworkCount), *d.ConfirmedAt)
		if last := latestWorker[d.ID]; d.Weight == domain.WeightStandard && !last.IsZero() {
			count := 0
			for _, started := range reviewsByDossier[d.ID] {
				if !started.Before(last) {
					count++
				}
			}
			reviews = append(reviews, float64(count))
		}
		if d.Delivery != nil && !d.Delivery.DeliveredAt.IsZero() && !d.ConfirmedAt.Before(d.Delivery.DeliveredAt) {
			delivery = append(delivery, d.ConfirmedAt.Sub(d.Delivery.DeliveredAt).Hours())
		}
	}
	return reworks, reviews, delivery, costs
}

func calibrationLineage(versions []domain.GenomeVersion, w domain.TimeRange) (cooldown, rules []float64, err error) {
	promotions := make(map[int64]time.Time)
	lastMatch := make(map[domain.ID]time.Time)
	longest := make(map[domain.ID]time.Duration)
	for _, version := range versions {
		if !version.CreatedAt.Before(w.To) {
			continue
		}
		if version.RolledBackFrom != nil {
			at, found := promotions[*version.RolledBackFrom]
			if found && metrics.InWindow(version.CreatedAt, w) && version.CreatedAt.After(at) {
				cooldown = append(cooldown, float64(version.CreatedAt.Sub(at))/float64(calibrationDay))
			}
			delete(promotions, *version.RolledBackFrom)
		} else if version.Layer != nil && version.ParentVer != nil {
			promotions[version.Version] = version.CreatedAt
		}
		policy, err := decodePolicy(version)
		if err != nil {
			return cooldown, rules, err
		}
		for _, rule := range policy.GlobalRules {
			if rule.LastMatchedAt == nil || !rule.LastMatchedAt.Before(w.To) {
				continue
			}
			prev := lastMatch[rule.ID]
			if prev.IsZero() {
				prev = rule.AddedAt
			}
			if rule.LastMatchedAt.After(prev) {
				lastMatch[rule.ID] = *rule.LastMatchedAt
				if !prev.IsZero() && metrics.InWindow(*rule.LastMatchedAt, w) {
					longest[rule.ID] = max(longest[rule.ID], rule.LastMatchedAt.Sub(prev))
				}
			}
		}
	}
	for _, gap := range longest {
		rules = append(rules, float64(gap)/float64(calibrationDay))
	}
	return cooldown, rules, nil
}

// calibrationCapEvidence follows auto-parks, rework escalations, and cancellations
// in event order, then checks the final dossier outcomes.
func calibrationCapEvidence(events []domain.AuditRow, dossiers []domain.Dossier, runs []domain.Run, reworkCap int, w domain.TimeRange) (parkRelaxed, reworkRelaxed, reworkFutile calibrationCases) {
	type story struct {
		parkedAt, relaxedAt, escalatedAt time.Time
		rework                           int
		humanAfterEscalation             bool
		cancelledAt                      time.Time
	}
	stories := make(map[domain.ID]story)
	for _, event := range events {
		if event.DossierID == nil {
			continue
		}
		id := *event.DossierID
		st := stories[id]
		inWindow := metrics.InWindow(event.At, w)
		for _, change := range event.Detail.Changes {
			switch change.Field {
			case "rework_count":
				var n int
				if json.Unmarshal(change.After, &n) == nil {
					st.rework = n
				}
			case "state":
				before, after := calibrationState(change.Before), calibrationState(change.After)
				if before == domain.DossierParked && after != domain.DossierParked && after != domain.DossierCancelled && after != "" &&
					event.Actor.Kind == domain.PrincipalHuman && !st.parkedAt.IsZero() && event.At.After(st.parkedAt) && inWindow {
					st.relaxedAt = event.At
				}
				if after == domain.DossierCancelled && inWindow {
					st.cancelledAt = event.At
				}
			}
		}
		if event.Kind == domain.EventDossierAutoParked && inWindow {
			st.parkedAt = event.At
			st.relaxedAt = time.Time{}
		}
		if event.Kind == domain.EventL3Escalated && st.rework >= reworkCap && inWindow {
			st.escalatedAt = event.At
			st.humanAfterEscalation = false
		}
		if !st.escalatedAt.IsZero() && event.At.After(st.escalatedAt) && inWindow && humanContinued(event) {
			st.humanAfterEscalation = true
		}
		stories[id] = st
	}
	measuredCost := dossiersWithMeasuredCost(runs)
	for _, d := range dossiers {
		st := stories[d.ID]
		confirmed := d.State == domain.DossierConfirmed && d.ConfirmedAt != nil && metrics.InWindow(*d.ConfirmedAt, w)
		if confirmed && !st.relaxedAt.IsZero() && !d.ConfirmedAt.Before(st.relaxedAt) {
			parkRelaxed.add(d.ID, *d.ConfirmedAt)
		}
		if confirmed && st.humanAfterEscalation && d.ConfirmedAt.After(st.escalatedAt) {
			reworkRelaxed.add(d.ID, *d.ConfirmedAt)
		}
		if d.State == domain.DossierCancelled && d.ReworkCount > 0 && !st.cancelledAt.IsZero() && measuredCost[d.ID] {
			reworkFutile.add(d.ID, st.cancelledAt)
		}
	}
	return parkRelaxed, reworkRelaxed, reworkFutile
}

func calibrationState(raw json.RawMessage) domain.DossierState {
	var state domain.DossierState
	if json.Unmarshal(raw, &state) != nil {
		return ""
	}
	return state
}

func humanContinued(event domain.AuditRow) bool {
	if event.Actor.Kind != domain.PrincipalHuman {
		return false
	}
	switch event.Kind {
	case domain.EventDossierSteered, domain.EventSteerApplied:
	default:
		return false
	}
	switch domain.SteerScope(event.Detail.ReasonCode) {
	case domain.SteerApproach, domain.SteerGoalAcceptance, domain.SteerReactivate:
		return true
	default:
		return false
	}
}

func dossiersWithMeasuredCost(runs []domain.Run) map[domain.ID]bool {
	measured := make(map[domain.ID]bool)
	for _, run := range runs {
		if run.DossierID == nil || run.ShadowProposalID != nil {
			continue
		}
		if run.Role != domain.RunWorker && run.Role != domain.RunReviewer {
			continue
		}
		if run.Cost != nil && run.CostBasis != nil && *run.CostBasis == domain.BasisMeasured && *run.Cost > 0 {
			measured[*run.DossierID] = true
		}
	}
	return measured
}
