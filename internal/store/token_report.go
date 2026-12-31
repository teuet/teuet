package store

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TokenReport(w domain.TimeRange, dossiers []domain.Dossier, runs []domain.Run, rows []domain.AuditRow, verdicts map[domain.ID]domain.Verdict) domain.TokenReport {
	view := domain.TokenReport{Expensive: []domain.ExpensiveRun{}}
	view.Confirmed = confirmedTokens(w, dossiers, runs)
	stages, rejected := tokenStages(w, runs, rows, verdicts)
	byName := make(map[string]*domain.TokenGroup)
	// A group adds every reported total. Its parts add the runs that have them, and cache
	// writes the runs that report them; the writes of the others stay inside their input.
	add := func(name string, tokens *int64, parts domain.TokenParts, estimated bool, unavailable string) {
		group := byName[name]
		if group == nil {
			group = &domain.TokenGroup{Name: name}
			group.Coverage, group.CacheWriteCoverage = &domain.Coverage{}, &domain.Coverage{}
			byName[name] = group
		}
		group.Runs++
		group.Coverage.Of++
		if tokens == nil {
			if group.Tokens == nil && (group.Unavailable == "" || unavailable < group.Unavailable) {
				group.Unavailable = unavailable
			}
			return
		}
		if group.Tokens == nil {
			group.Tokens, group.Unavailable = new(int64), ""
		}
		*group.Tokens += *tokens
		if tokenUnavailable(parts) != "" {
			return
		}
		group.Coverage.Counted++
		group.CacheWriteCoverage.Of++
		if estimated {
			group.Coverage.Estimated++
		}
		for _, part := range []struct {
			sum **int64
			n   *int64
		}{
			{&group.Input, parts.Input}, {&group.CacheRead, parts.CacheRead}, {&group.Output, parts.Output}, {&group.CacheWrite, parts.CacheWrite},
		} {
			if part.n != nil {
				*part.sum = new(*cmp.Or(*part.sum, new(int64)) + *part.n)
			}
		}
		if parts.CacheWrite != nil {
			group.CacheWriteCoverage.Counted++
		}
	}
	var expensive []*domain.Run
	for i := range runs {
		run := &runs[i]
		at := run.QueuedAt
		if run.EndedAt != nil {
			at = *run.EndedAt
		}
		if !tokenInWindow(at, w) {
			continue
		}
		add(stages[run.ID], run.Tokens, run.TokenParts, run.PartsEstimated, "")
		if run.EndedAt != nil && run.Tokens != nil {
			expensive = append(expensive, run)
		}
		if run.Outcome != nil && (*run.Outcome == domain.RunFailed || *run.Outcome == domain.RunCancelled || *run.Outcome == domain.RunLeaseLost) {
			add(string(*run.Outcome), run.Tokens, run.TokenParts, run.PartsEstimated, "")
		} else if rejected[run.ID] {
			add("rejected", run.Tokens, run.TokenParts, run.PartsEstimated, "")
		}
		if run.Cause != "" && run.Cause != domain.RunCauseFirst {
			add("cause:"+string(run.Cause), run.Tokens, run.TokenParts, run.PartsEstimated, "")
		}
	}
	sessions := make(map[string]bool)
	for _, row := range rows {
		if row.Kind != domain.EventHostedTokenUsage || !tokenInWindow(row.At, w) {
			continue
		}
		u := row.Detail.TokenIncrease
		if u == nil {
			u = &domain.HostedTokenUsage{}
		}
		var unavailable string
		if h := row.Detail.HostedTokenUsage; h != nil {
			unavailable = h.Unavailable
		}
		if u.Tokens == nil && unavailable == "" {
			continue
		}
		add("supervisor", u.Tokens, u.TokenParts, false, unavailable)
		if u.Session != "" {
			sessions[string(row.EntityID)+":"+u.Session] = true
		}
		if u.Item == "" {
			add("cause:not_assigned", u.Tokens, u.TokenParts, false, "")
		}
	}
	if group := byName["supervisor"]; group != nil {
		group.Runs = len(sessions)
	}
	slices.SortFunc(expensive, func(a, b *domain.Run) int {
		return cmp.Or(cmp.Compare(*b.Tokens, *a.Tokens), cmp.Compare(a.ID, b.ID))
	})
	for _, r := range expensive[:min(10, len(expensive))] {
		view.Expensive = append(view.Expensive, expensiveRun(*r, stages[r.ID]))
	}
	var total int64
	names := []string{"first_writing", "rework", "review", "checks", "audit", "recheck", "coordination", "supervisor", "other"}
	for _, name := range names {
		if group := byName[name]; group != nil && group.Tokens != nil {
			view.Total = &total
			total += *group.Tokens
		}
	}
	for _, name := range names {
		group := tokenGroup(byName, name)
		if total > 0 && group.Tokens != nil {
			group.Share = new(float64(*group.Tokens) / float64(total))
		}
		view.Stages = append(view.Stages, group)
	}
	for _, name := range []string{"rejected", "conflict", "failed_check", "goal_changed", "interrupted"} {
		group := tokenGroup(byName, "cause:"+name)
		group.Name = name
		if total > 0 && group.Tokens != nil {
			group.Share = new(float64(*group.Tokens) / float64(total))
		}
		view.FurtherRounds = append(view.FurtherRounds, group)
	}
	if group := byName["cause:not_assigned"]; group != nil {
		view.SupervisorNotAssigned = group.Tokens
	}
	for _, name := range []string{"failed", "cancelled", "lease_lost", "rejected"} {
		view.Waste = append(view.Waste, tokenGroup(byName, name))
	}
	return view
}

func tokenInWindow(t time.Time, w domain.TimeRange) bool {
	return (w.From.IsZero() || !t.Before(w.From)) && (w.To.IsZero() || t.Before(w.To))
}

func confirmedTokens(w domain.TimeRange, dossiers []domain.Dossier, runs []domain.Run) domain.ConfirmedTokenCost {
	totals := map[domain.ID]int64{}
	finished := map[domain.ID]domain.Coverage{}
	for _, r := range runs {
		if r.DossierID == nil || r.EndedAt == nil || !(w.To.IsZero() || r.EndedAt.Before(w.To)) {
			continue
		}
		c := finished[*r.DossierID]
		c.Of++
		if r.Tokens != nil {
			totals[*r.DossierID] += *r.Tokens
			c.Counted++
		}
		finished[*r.DossierID] = c
	}
	var all []int64
	var coverage domain.Coverage
	types := map[string][]int64{}
	for _, d := range dossiers {
		n, ok := totals[d.ID]
		if !ok || d.ConfirmedAt == nil || !tokenInWindow(*d.ConfirmedAt, w) {
			continue
		}
		kind := cmp.Or(strings.ToLower(strings.Trim(d.TaskType, " ")), domain.NoTaskType)
		types[kind] = append(types[kind], n)
		all = append(all, n)
		coverage.Counted += finished[d.ID].Counted
		coverage.Of += finished[d.ID].Of
	}
	result := domain.ConfirmedTokenCost{Count: len(all), Coverage: coverage.Mark()}
	if len(all) == 0 {
		return result
	}
	stats := func(ns []int64) (*float64, *float64) {
		slices.Sort(ns)
		var total float64
		for _, n := range ns {
			total += float64(n)
		}
		return new(total / float64(len(ns))), new((float64(ns[(len(ns)-1)/2]) + float64(ns[len(ns)/2])) / 2)
	}
	result.Mean, result.Median = stats(all)
	result.TopTenthMean, _ = stats(all[len(all)-(len(all)+9)/10:])
	for kind, ns := range types {
		mean, median := stats(ns)
		result.ByTaskType = append(result.ByTaskType, domain.ConfirmedTaskTypeTokens{TaskType: kind, Count: len(ns), Mean: mean, Median: median})
	}
	slices.SortFunc(result.ByTaskType, func(a, b domain.ConfirmedTaskTypeTokens) int {
		if a.TaskType == b.TaskType {
			return 0
		}
		if a.TaskType == domain.NoTaskType {
			return 1
		}
		if b.TaskType == domain.NoTaskType {
			return -1
		}
		return cmp.Compare(a.TaskType, b.TaskType)
	})
	return result
}

type deliveryKey struct {
	item domain.ID
	rev  domain.Revision
}
type deliveryTime struct {
	seq int
	at  time.Time
}

// Scan backwards to find the next delivery in commit order. Rework uses
// queue order when available and the earliest delivery time otherwise.
func tokenStages(w domain.TimeRange, runs []domain.Run, rows []domain.AuditRow, verdicts map[domain.ID]domain.Verdict) (map[domain.ID]string, map[domain.ID]bool) {
	type rejectionKey struct {
		deliveryKey
		hash domain.Hash
	}
	rejects := map[rejectionKey][]time.Time{}
	for _, v := range verdicts {
		if v.Decision == domain.DecisionReject && v.DeniedAt == nil && (w.To.IsZero() || v.CreatedAt.Before(w.To)) {
			key := rejectionKey{deliveryKey{v.DossierID, v.IntentRev}, v.ArtifactSHA256}
			rejects[key] = append(rejects[key], v.CreatedAt)
		}
	}
	for _, dates := range rejects {
		slices.SortFunc(dates, time.Time.Compare)
	}
	queued := map[domain.ID]int{}
	first := map[deliveryKey]deliveryTime{}
	next := map[deliveryKey]time.Time{}
	rejected := map[domain.ID]bool{}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		if row.Kind == domain.EventRunQueued || row.Kind == domain.EventRunFailover {
			queued[row.EntityID] = i + 1
		}
		if row.Kind != domain.EventDossierStateChanged || row.DossierID == nil {
			continue
		}
		reason := row.Detail.ReasonCode
		if reason != "run_receipt" && reason != "observed_commit" && reason != "external_commit" {
			continue
		}
		for _, ch := range row.Detail.Changes {
			if ch.Field != "delivery" {
				continue
			}
			var delivery domain.Delivery
			if json.Unmarshal(ch.After, &delivery) != nil {
				continue
			}
			key := deliveryKey{*row.DossierID, delivery.IntentRev}
			at := row.At
			if prev, ok := first[key]; ok && prev.at.Before(at) {
				at = prev.at
			}
			first[key] = deliveryTime{i + 1, at}
			until := next[key]
			next[key] = row.At
			if reason != "run_receipt" || len(row.Detail.RelatedIDs) == 0 || len(row.Detail.ArtifactHashes) == 0 {
				continue
			}
			dates := rejects[rejectionKey{key, row.Detail.ArtifactHashes[0]}]
			pos, _ := slices.BinarySearchFunc(dates, row.At, time.Time.Compare)
			if pos < len(dates) && (until.IsZero() || !dates[pos].After(until)) {
				rejected[row.Detail.RelatedIDs[0]] = true
			}
		}
	}
	stages := make(map[domain.ID]string, len(runs))
	for _, r := range runs {
		stage := "other"
		switch r.Role {
		case domain.RunWorker:
			stage = "first_writing"
			var d deliveryTime
			if r.DossierID != nil {
				d = first[deliveryKey{*r.DossierID, r.IntentRev}]
			}
			if r.Provenance != nil && *r.Provenance == domain.RunFromRework || d.seq != 0 && (queued[r.ID] > d.seq || queued[r.ID] == 0 && r.QueuedAt.After(d.at)) {
				stage = "rework"
			}
		case domain.RunReviewer:
			stage = "review"
			if r.TriggerKind == string(domain.TriggerRandomSample) {
				stage = "recheck"
			}
		case domain.RunVerifier:
			if r.Model != nil {
				stage = "checks"
			}
		case domain.RunAuditor:
			stage = "audit"
		case domain.RunCoordinator:
			stage = "coordination"
		}
		stages[r.ID] = stage
	}
	return stages, rejected
}

// tokenGroup is unavailable only when none of its runs has a breakdown.
func tokenGroup(groups map[string]*domain.TokenGroup, name string) domain.TokenGroup {
	if groups[name] == nil {
		g := domain.TokenGroup{Name: name}
		g.Tokens, g.Input, g.CacheWrite, g.CacheRead, g.Output = new(int64), new(int64), new(int64), new(int64), new(int64)
		return g
	}
	g := *groups[name]
	if g.Unavailable == "" && g.Coverage.Counted == 0 {
		g.Unavailable = tokenUnavailable(g.TokenParts)
	}
	g.Coverage, g.CacheWriteCoverage = g.Coverage.Mark(), g.CacheWriteCoverage.Mark()
	return g
}

func expensiveRun(r domain.Run, stage string) domain.ExpensiveRun {
	run := domain.ExpensiveRun{ID: r.ID, Stage: stage, TokenTally: domain.TokenTally{Tokens: r.Tokens, TokenParts: r.TokenParts}, BeforeFirstWrite: r.TokensBeforeFirstWrite, StepUsage: r.StepUsage}
	if r.DossierID != nil {
		run.Item = *r.DossierID
	}
	if r.Model != nil {
		run.Model = *r.Model
	}
	if r.Runtime == "codex" && r.StepUsage == (domain.StepUsage{}) {
		run.Turns = nil
	}
	waitEnd := r.EndedAt
	if r.LeasedAt != nil {
		waitEnd = r.LeasedAt
		run.WorkingSeconds = new(float64(max(0, r.EndedAt.UnixMicro()-r.LeasedAt.UnixMicro())) / 1e6)
	}
	run.WaitingSeconds = new(float64(max(0, waitEnd.UnixMicro()-r.QueuedAt.UnixMicro())) / 1e6)
	run.Unavailable = tokenUnavailable(run.TokenParts)
	if r.PartsEstimated {
		run.Coverage = &domain.Coverage{Counted: 1, Estimated: 1, Of: 1}
	}
	if run.Tokens != nil && run.BeforeFirstWrite != nil {
		before := min(*run.BeforeFirstWrite, *run.Tokens)
		run.BeforeFirstWrite = new(before)
		run.AfterFirstWrite = new(*run.Tokens - before)
	}
	if input := run.Uncached(); input != nil && run.Turns != nil && *run.Turns > 0 {
		run.InputPerTurn = new(float64(*input) / float64(*run.Turns))
	}
	return run
}

// Cache writes are no part of this: a runtime that does not report them counts them as input.
func tokenUnavailable(t domain.TokenParts) string {
	if t.Input == nil || t.CacheRead == nil || t.Output == nil {
		return "token_parts_not_reported"
	}
	return ""
}
