package store

import (
	"cmp"
	"context"
	"math"
	"slices"

	"github.com/teuet/teuet/internal/domain"
)

// Keep ranking and grouping on the ledger side.
const tokenFacts = `WITH
 deliveries AS (
  SELECT a.dossier_id, CAST(json_extract(ch.value, '$.after.intent_rev') AS BIGINT) AS intent_rev, a.at, a.rowid AS seq, json_extract(a.detail_json, '$.artifact_hashes[0]') AS hash,
   CASE WHEN json_extract(a.detail_json, '$.reason_code') = 'run_receipt' THEN json_extract(a.detail_json, '$.related_ids[0]') END AS run_id
  FROM audit_events a CROSS JOIN json_each(a.detail_json, '$.changes') ch
  WHERE a.kind = 'dossier.state_changed' AND json_extract(ch.value, '$.field') = 'delivery'
    AND json_extract(a.detail_json, '$.reason_code') IN ('run_receipt','observed_commit','external_commit')
 ),
 first_deliveries AS (
  SELECT dossier_id,intent_rev, MIN(seq) AS seq, MIN(at) AS at
  FROM deliveries GROUP BY dossier_id,intent_rev
 ),
`

const rejectedDeliveries = ` ranked_deliveries AS (
  SELECT deliveries.*, LEAD(at) OVER (PARTITION BY dossier_id, intent_rev ORDER BY seq) AS next_at
  FROM deliveries
 ),
 rejected_deliveries AS (
  SELECT d.run_id FROM ranked_deliveries d
  JOIN verdicts v ON v.dossier_id=d.dossier_id AND v.intent_rev=d.intent_rev AND v.artifact_sha256=d.hash
  WHERE d.run_id IS NOT NULL AND v.decision='reject' AND v.denied_at IS NULL
    AND v.created_at >= d.at AND (d.next_at IS NULL OR v.created_at <= d.next_at) AND v.created_at < ?
 ),
`

const tokenRuns = ` run_times AS (
  SELECT entity_id, MIN(rowid) AS queued_seq
  FROM audit_events WHERE kind IN ('run.queued','run.failover') GROUP BY entity_id
 ),
 facts AS (
  SELECT r.id, r.dossier_id, r.model, r.outcome, r.queued_at, r.ended_at, r.cause, r.tokens, r.input_tokens, r.cache_write_tokens, r.cache_read_tokens, r.output_tokens, r.runtime, r.turns, r.tokens_before_first_write, r.step_usage,
   CASE WHEN r.leased_at IS NOT NULL AND r.ended_at IS NOT NULL
        THEN CASE WHEN r.ended_at > r.leased_at THEN (r.ended_at - r.leased_at)/1000000.0 ELSE 0.0 END END AS working_seconds,
   CASE WHEN r.leased_at IS NOT NULL
        THEN CASE WHEN r.leased_at > r.queued_at THEN (r.leased_at - r.queued_at)/1000000.0 ELSE 0.0 END
        WHEN r.ended_at IS NOT NULL
        THEN CASE WHEN r.ended_at > r.queued_at THEN (r.ended_at - r.queued_at)/1000000.0 ELSE 0.0 END END AS waiting_seconds,
   CASE r.role
    WHEN 'worker' THEN CASE WHEN r.provenance='rework' OR
      COALESCE(t.queued_seq > d.seq, r.queued_at > d.at, FALSE) THEN 'rework' ELSE 'first_writing' END
    WHEN 'reviewer' THEN CASE WHEN r.trigger_kind='random_sample' THEN 'recheck' ELSE 'review' END
    WHEN 'verifier' THEN CASE WHEN r.model IS NOT NULL THEN 'checks' ELSE 'other' END
    WHEN 'auditor' THEN 'audit'
    WHEN 'coordinator' THEN 'coordination' ELSE 'other' END AS stage
  FROM runs r LEFT JOIN run_times t ON t.entity_id=r.id
  LEFT JOIN first_deliveries d ON d.dossier_id=r.dossier_id AND d.intent_rev=r.intent_rev
 )`

func (r *ledgerReader) TokenReport(ctx context.Context, w, resources domain.TimeRange) (view domain.TokenReport, err error) {
	from, to := int64(math.MinInt64), int64(math.MaxInt64)
	if !w.From.IsZero() {
		from = auditBound(w.From)
	}
	if !w.To.IsZero() {
		to = auditBound(w.To)
	}
	confirmed := `WITH totals AS (
  SELECT COALESCE(NULLIF(LOWER(TRIM(d.task_type)), ''), '` + domain.NoTaskType + `') AS task_type, SUM(r.tokens) AS tokens
  FROM runs r JOIN dossiers d ON d.id=r.dossier_id
  WHERE d.confirmed_at >= ? AND d.confirmed_at < ? AND r.ended_at < ? AND r.tokens IS NOT NULL
  GROUP BY d.id,d.task_type
 ), ranked AS (
  SELECT tokens, ROW_NUMBER() OVER (ORDER BY tokens DESC) AS rank, COUNT(*) OVER () AS n FROM totals
 ), ranked_by_type AS (
  SELECT task_type, tokens,
   ROW_NUMBER() OVER (PARTITION BY task_type ORDER BY tokens DESC) AS rank,
   COUNT(*) OVER (PARTITION BY task_type) AS n
  FROM totals
 )`
	type confirmedRow struct {
		taskType     string
		count        int
		mean         *float64
		median       *float64
		topTenthMean *float64
	}
	confirmedRows, err := readList(ctx, r.tx, func(s scanner) (confirmedRow, error) {
		var row confirmedRow
		err := s.Scan(&row.taskType, &row.count, &row.mean, &row.median, &row.topTenthMean)
		return row, err
	}, confirmed+`SELECT '', COUNT(*), AVG(tokens),
  AVG(CASE WHEN rank IN ((n+1)/2,(n+2)/2) THEN tokens END),
  AVG(CASE WHEN rank <= (n+9)/10 THEN tokens END) FROM ranked
 UNION ALL
 SELECT task_type, COUNT(*), AVG(tokens),
  AVG(CASE WHEN rank IN ((n+1)/2,(n+2)/2) THEN tokens END),
  NULL FROM ranked_by_type GROUP BY task_type`, from, to, to)
	if err != nil {
		return view, err
	}
	for _, row := range confirmedRows {
		if row.taskType == "" {
			view.Confirmed.Count = row.count
			view.Confirmed.Mean = row.mean
			view.Confirmed.Median = row.median
			view.Confirmed.TopTenthMean = row.topTenthMean
		} else {
			view.Confirmed.ByTaskType = append(view.Confirmed.ByTaskType, domain.ConfirmedTaskTypeTokens{
				TaskType: row.taskType,
				Count:    row.count,
				Mean:     row.mean,
				Median:   row.median,
			})
		}
	}
	slices.SortFunc(view.Confirmed.ByTaskType, func(a, b domain.ConfirmedTaskTypeTokens) int {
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
	window := tokenFacts + rejectedDeliveries + tokenRuns + `, usage AS (
  SELECT stage, CASE WHEN outcome IN ('failed','cancelled','lease_lost') THEN outcome
   WHEN id IN (SELECT run_id FROM rejected_deliveries) THEN 'rejected' END AS waste, cause,id,tokens,input_tokens,cache_write_tokens,cache_read_tokens,output_tokens,CAST(NULL AS TEXT) AS unavailable
  FROM facts WHERE COALESCE(ended_at,queued_at) >= ? AND COALESCE(ended_at,queued_at) < ?
  UNION ALL SELECT 'supervisor', NULL, CASE WHEN json_extract(detail_json, '$.token_increase.item') IS NULL THEN 'not_assigned' END,
   entity_id || ':' || json_extract(detail_json, '$.token_increase.session'),
   CAST(json_extract(detail_json, '$.token_increase.tokens') AS BIGINT), CAST(json_extract(detail_json, '$.token_increase.input') AS BIGINT),
   CAST(json_extract(detail_json, '$.token_increase.cache_write') AS BIGINT),
   CAST(json_extract(detail_json, '$.token_increase.cache_read') AS BIGINT), CAST(json_extract(detail_json, '$.token_increase.output') AS BIGINT),
   json_extract(detail_json, '$.hosted_token_usage.unavailable')
  FROM audit_events WHERE kind='hosted_l3.token_usage' AND at >= ? AND at < ?
   AND (json_extract(detail_json, '$.token_increase.tokens') IS NOT NULL
     OR json_extract(detail_json, '$.hosted_token_usage.unavailable') IS NOT NULL))`
	groups, err := readList(ctx, r.tx, scanTokenGroup, window+`
 SELECT stage, COUNT(DISTINCT id), SUM(tokens),
  CASE WHEN COUNT(input_tokens) FILTER (WHERE tokens IS NOT NULL)<COUNT(tokens) THEN NULL
   WHEN COUNT(cache_write_tokens) FILTER (WHERE tokens IS NOT NULL)=COUNT(tokens) THEN SUM(input_tokens) FILTER (WHERE tokens IS NOT NULL)
   ELSE SUM(input_tokens+COALESCE(cache_write_tokens,0)) FILTER (WHERE tokens IS NOT NULL) END,
  CASE WHEN COUNT(cache_write_tokens) FILTER (WHERE tokens IS NOT NULL)=COUNT(tokens) THEN SUM(cache_write_tokens) FILTER (WHERE tokens IS NOT NULL) END,
  CASE WHEN COUNT(cache_read_tokens) FILTER (WHERE tokens IS NOT NULL)=COUNT(tokens) THEN SUM(cache_read_tokens) FILTER (WHERE tokens IS NOT NULL) END,
  CASE WHEN COUNT(output_tokens) FILTER (WHERE tokens IS NOT NULL)=COUNT(tokens) THEN SUM(output_tokens) FILTER (WHERE tokens IS NOT NULL) END,
  CASE WHEN COUNT(tokens)=0 THEN COALESCE(MIN(unavailable),'') ELSE '' END
 FROM usage GROUP BY stage
 UNION ALL SELECT waste,COUNT(*),SUM(tokens),NULL,NULL,NULL,NULL,'' FROM usage WHERE waste IS NOT NULL GROUP BY waste
 UNION ALL SELECT 'cause:' || cause,COUNT(*),SUM(tokens),NULL,NULL,NULL,NULL,'' FROM usage
  WHERE cause IN ('rejected','conflict','failed_check','goal_changed','interrupted','not_assigned') GROUP BY cause`, to, from, to, from, to)
	if err != nil {
		return view, err
	}
	byName := map[string]domain.TokenGroup{}
	for _, group := range groups {
		byName[group.Name] = group
	}
	var total int64
	stages := []string{"first_writing", "rework", "review", "checks", "audit", "recheck", "coordination", "supervisor", "other"}
	for _, name := range stages {
		if n := byName[name].Tokens; n != nil {
			view.Total = &total
			total += *n
		}
	}
	for _, name := range stages {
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
	view.SupervisorNotAssigned = byName["cause:not_assigned"].Tokens
	for _, name := range []string{"failed", "cancelled", "lease_lost", "rejected"} {
		view.Waste = append(view.Waste, tokenGroup(byName, name))
	}
	// Historical Codex receipts counted CLI turns. Step statistics identify measured model calls.
	view.Expensive, err = readList(ctx, r.tx, scanExpensiveRun, tokenFacts+tokenRuns+`
 SELECT id,COALESCE(dossier_id,''),stage,COALESCE(model,''),tokens,input_tokens,cache_write_tokens,cache_read_tokens,output_tokens,
  CASE WHEN runtime='codex' AND step_usage IS NULL THEN NULL ELSE turns END,tokens_before_first_write,step_usage,
  working_seconds, waiting_seconds
 FROM facts WHERE ended_at >= ? AND ended_at < ? AND tokens IS NOT NULL
 ORDER BY tokens DESC,id LIMIT 10`, from, to)
	if err == nil {
		view.Resources, err = r.ResourceReport(ctx, resources)
	}
	return view, err
}

func tokenGroup(groups map[string]domain.TokenGroup, name string) domain.TokenGroup {
	g, ok := groups[name]
	g.Name = name
	if !ok {
		g.Tokens, g.Input, g.CacheWrite, g.CacheRead, g.Output = new(int64), new(int64), new(int64), new(int64), new(int64)
	} else if g.Unavailable == "" {
		g.Unavailable = tokenUnavailable(g.TokenTally)
	}
	return g
}

func scanTokenGroup(s scanner) (domain.TokenGroup, error) {
	var g domain.TokenGroup
	err := s.Scan(&g.Name, &g.Runs, &g.Tokens, &g.Input, &g.CacheWrite, &g.CacheRead, &g.Output, &g.Unavailable)
	return g, err
}

func scanExpensiveRun(s scanner) (domain.ExpensiveRun, error) {
	var run domain.ExpensiveRun
	err := s.Scan(&run.ID, &run.Item, &run.Stage, &run.Model, &run.Tokens, &run.Input, &run.CacheWrite, &run.CacheRead, &run.Output, &run.Turns, &run.BeforeFirstWrite, jsonColumn{value: &run.StepUsage, nullable: true}, &run.WorkingSeconds, &run.WaitingSeconds)
	run.Unavailable = tokenUnavailable(run.TokenTally)
	if run.Tokens != nil && run.BeforeFirstWrite != nil {
		before := min(*run.BeforeFirstWrite, *run.Tokens)
		run.BeforeFirstWrite = new(before)
		run.AfterFirstWrite = new(*run.Tokens - before)
	}
	if input := run.Uncached(); input != nil && run.Turns != nil && *run.Turns > 0 {
		run.InputPerTurn = new(float64(*input) / float64(*run.Turns))
	}
	return run, err
}

func tokenUnavailable(t domain.TokenTally) string {
	if t.Input == nil || t.CacheWrite == nil || t.CacheRead == nil || t.Output == nil {
		return "token_parts_not_reported"
	}
	return ""
}
