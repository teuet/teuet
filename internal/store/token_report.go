package store

import (
	"context"
	"math"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// Keep ranking and grouping on the ledger side. Both backends store audit detail as JSON text.
func (r *ledgerReader) tokenFacts() string {
	path := func(column, fields string) string {
		if r.tx.dialect == postgresDialect {
			return "(" + column + "::jsonb #>> '{" + strings.ReplaceAll(fields, ".", ",") + "}')"
		}
		fields = strings.NewReplacer(".0", "[0]").Replace(fields)
		return "json_extract(" + column + ", '$." + fields + "')"
	}
	audit, sequence, changes, change := "audit_events", "audit_events.rowid", "json_each(a.detail_json, '$.changes')", "ch.value"
	if r.tx.dialect == postgresDialect {
		audit, sequence = "(SELECT audit_events.*, cursor"+r.tx.auditJoin()+") AS audit_events", "cursor"
		changes, change = "jsonb_array_elements(a.detail_json::jsonb->'changes')", "ch.value"
	}
	return strings.NewReplacer(
		"@audit", audit, "@sequence", sequence, "@changes", changes,
		"@reason", path("a.detail_json", "reason_code"), "@source", path("a.detail_json", "related_ids.0"),
		"@hash", path("a.detail_json", "artifact_hashes.0"), "@field", path(change, "field"),
		"@rev", path(change, "after.intent_rev"),
	).Replace(`WITH
 events AS (
  SELECT audit_events.*, @sequence AS seq FROM @audit
  WHERE kind IN ('dossier.state_changed','run.queued','run.failover','hosted_l3.token_usage')
 ),
 deliveries AS (
  SELECT a.dossier_id, CAST(@rev AS BIGINT) AS intent_rev, a.at, a.seq, @hash AS hash,
   CASE WHEN @reason = 'run_receipt' THEN @source END AS run_id
  FROM events a CROSS JOIN @changes ch
  WHERE a.kind = 'dossier.state_changed' AND @field = 'delivery'
    AND @reason IN ('run_receipt','observed_commit','external_commit')
 ),
 ranked_deliveries AS (
  SELECT deliveries.*, LEAD(at) OVER (PARTITION BY dossier_id, intent_rev ORDER BY seq) AS next_at
  FROM deliveries
 ),
 first_deliveries AS (
  SELECT dossier_id,intent_rev, MIN(seq) AS seq, MIN(at) AS at
  FROM deliveries GROUP BY dossier_id,intent_rev
 ),
 rejected_deliveries AS (
  SELECT DISTINCT d.run_id FROM ranked_deliveries d
  JOIN verdicts v ON v.dossier_id=d.dossier_id AND v.intent_rev=d.intent_rev AND v.artifact_sha256=d.hash
  WHERE d.run_id IS NOT NULL AND v.decision='reject' AND v.denied_at IS NULL
    AND v.created_at >= d.at AND (d.next_at IS NULL OR v.created_at < d.next_at) AND v.created_at < ?
 ),
 run_times AS (
  SELECT entity_id,
   MIN(CASE WHEN kind IN ('run.queued','run.failover') THEN seq END) AS queued_seq
  FROM events WHERE kind IN ('run.queued','run.failover') GROUP BY entity_id
 ),
 facts AS (
  SELECT r.*,
   CASE WHEN r.leased_at IS NOT NULL AND r.ended_at IS NOT NULL
        THEN CASE WHEN r.ended_at > r.leased_at THEN (r.ended_at - r.leased_at)/1000000.0 ELSE 0.0 END END AS working_seconds,
   CASE WHEN r.leased_at IS NOT NULL
        THEN CASE WHEN r.leased_at > r.queued_at THEN (r.leased_at - r.queued_at)/1000000.0 ELSE 0.0 END
        WHEN r.ended_at IS NOT NULL
        THEN CASE WHEN r.ended_at > r.queued_at THEN (r.ended_at - r.queued_at)/1000000.0 ELSE 0.0 END END AS waiting_seconds,
   CASE r.role
    WHEN 'worker' THEN CASE WHEN r.provenance='rework' OR
      COALESCE(t.queued_seq > d.seq, r.queued_at > d.at, FALSE) THEN 'rework' ELSE 'first_writing' END
    WHEN 'reviewer' THEN 'review'
    WHEN 'verifier' THEN CASE WHEN r.model IS NOT NULL THEN 'checks' ELSE 'other' END
    WHEN 'auditor' THEN 'audit'
    WHEN 'coordinator' THEN 'coordination' ELSE 'other' END AS stage,
   CASE WHEN r.outcome IN ('failed','cancelled','lease_lost') THEN r.outcome
        WHEN rejected.run_id IS NOT NULL THEN 'rejected' END AS waste
  FROM runs r LEFT JOIN run_times t ON t.entity_id=r.id
  LEFT JOIN first_deliveries d ON d.dossier_id=r.dossier_id AND d.intent_rev=r.intent_rev
  LEFT JOIN rejected_deliveries rejected ON rejected.run_id=r.id
 )`)
}

func (r *ledgerReader) TokenReport(ctx context.Context, w domain.TimeRange, cohortOnly bool) (view domain.TokenReport, err error) {
	from, to := int64(math.MinInt64), int64(math.MaxInt64)
	if !w.From.IsZero() {
		from = auditBound(w.From)
	}
	if !w.To.IsZero() {
		to = auditBound(w.To)
	}
	facts := r.tokenFacts()
	confirmed := facts + `, cohort AS (
  SELECT f.dossier_id,f.stage, SUM(f.tokens) AS tokens
  FROM facts f JOIN dossiers d ON d.id=f.dossier_id
  WHERE d.confirmed_at >= ? AND d.confirmed_at < ? AND f.ended_at < ?
  GROUP BY f.dossier_id,f.stage
 ), totals AS (
  SELECT SUM(tokens) AS tokens FROM cohort GROUP BY dossier_id HAVING COUNT(tokens)>0
 ), ranked AS (
  SELECT tokens, ROW_NUMBER() OVER (ORDER BY tokens DESC) AS rank, COUNT(*) OVER () AS n FROM totals
 )`
	view.Confirmed, err = readOne(ctx, r.tx, func(s scanner) (domain.ConfirmedTokenCost, error) {
		var c domain.ConfirmedTokenCost
		err := s.Scan(&c.Count, &c.Mean, &c.Median, &c.TopTenthMean)
		return c, err
	}, confirmed+`SELECT COUNT(*), AVG(tokens),
  AVG(CASE WHEN rank IN ((n+1)/2,(n+2)/2) THEN tokens END),
  AVG(CASE WHEN rank <= (n+9)/10 THEN tokens END) FROM ranked`, to, from, to, to)
	if err != nil {
		return view, err
	}
	if cohortOnly {
		view.Stages, err = readList(ctx, r.tx, scanTokenGroup, confirmed+
			"SELECT stage, 0, SUM(tokens), NULL, NULL, NULL, '', NULL, NULL FROM cohort GROUP BY stage", to, from, to, to)
		return view, err
	}
	hosted := func(object, field string) string {
		if r.tx.dialect == postgresDialect {
			return "(detail_json::jsonb #>> '{" + object + "," + field + "}')"
		}
		return "json_extract(detail_json, '$." + object + "." + field + "')"
	}
	hostedNumber := func(field string) string { return "CAST(" + hosted("token_increase", field) + " AS BIGINT)" }
	window := facts + `, usage AS (
  SELECT stage,waste,cause,id,tokens,input_tokens,cache_read_tokens,output_tokens,CAST(NULL AS TEXT) AS unavailable,working_seconds,waiting_seconds
  FROM facts WHERE COALESCE(ended_at,queued_at) >= ? AND COALESCE(ended_at,queued_at) < ?
  UNION ALL SELECT 'supervisor', NULL, NULL, entity_id || ':' || ` + hosted("token_increase", "session") + ", " +
		hostedNumber("tokens") + ", " + hostedNumber("input") + ", " + hostedNumber("cache_read") + ", " + hostedNumber("output") + ", " +
		hosted("hosted_token_usage", "unavailable") + ", NULL, NULL FROM events WHERE kind='hosted_l3.token_usage' AND at >= ? AND at < ?)"
	groups, err := readList(ctx, r.tx, scanTokenGroup, window+`
 SELECT stage, COUNT(DISTINCT id), SUM(tokens),
  CASE WHEN COUNT(input_tokens) FILTER (WHERE tokens IS NOT NULL)=COUNT(tokens) THEN SUM(input_tokens) FILTER (WHERE tokens IS NOT NULL) END,
  CASE WHEN COUNT(cache_read_tokens) FILTER (WHERE tokens IS NOT NULL)=COUNT(tokens) THEN SUM(cache_read_tokens) FILTER (WHERE tokens IS NOT NULL) END,
  CASE WHEN COUNT(output_tokens) FILTER (WHERE tokens IS NOT NULL)=COUNT(tokens) THEN SUM(output_tokens) FILTER (WHERE tokens IS NOT NULL) END,
  CASE WHEN COUNT(tokens)=0 THEN COALESCE(MIN(unavailable),'') ELSE '' END,
  SUM(working_seconds), SUM(waiting_seconds)
 FROM usage GROUP BY stage
 UNION ALL SELECT waste,COUNT(*),SUM(tokens),NULL,NULL,NULL,'',NULL,NULL FROM usage WHERE waste IS NOT NULL GROUP BY waste
 UNION ALL SELECT 'cause:' || cause,COUNT(*),SUM(tokens),NULL,NULL,NULL,'',NULL,NULL FROM usage
  WHERE cause IN ('rejected','conflict','failed_check','goal_changed','interrupted') GROUP BY cause`, to, from, to, from, to)
	if err != nil {
		return view, err
	}
	byName := map[string]domain.TokenGroup{}
	for _, group := range groups {
		byName[group.Name] = group
	}
	var total int64
	stages := []string{"first_writing", "rework", "review", "checks", "audit", "coordination", "supervisor", "other"}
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
	for _, name := range []string{"failed", "cancelled", "lease_lost", "rejected"} {
		view.Waste = append(view.Waste, tokenGroup(byName, name))
	}
	view.Expensive, err = readList(ctx, r.tx, scanExpensiveRun, facts+`
 SELECT id,COALESCE(dossier_id,''),stage,COALESCE(model,''),tokens,input_tokens,cache_read_tokens,output_tokens,turns,tokens_before_first_write,
  working_seconds, waiting_seconds
 FROM facts WHERE ended_at >= ? AND ended_at < ? AND tokens IS NOT NULL
 ORDER BY tokens DESC,id LIMIT 10`, to, from, to)
	return view, err
}

func tokenGroup(groups map[string]domain.TokenGroup, name string) domain.TokenGroup {
	g, ok := groups[name]
	g.Name = name
	if !ok {
		g.Tokens, g.Input, g.CacheRead, g.Output = new(int64), new(int64), new(int64), new(int64)
	} else if g.Unavailable == "" {
		g.Unavailable = tokenUnavailable(g.TokenTally)
	}
	return g
}

func scanTokenGroup(s scanner) (domain.TokenGroup, error) {
	var g domain.TokenGroup
	err := s.Scan(&g.Name, &g.Runs, &g.Tokens, &g.Input, &g.CacheRead, &g.Output, &g.Unavailable, &g.WorkingSeconds, &g.WaitingSeconds)
	return g, err
}

func scanExpensiveRun(s scanner) (domain.ExpensiveRun, error) {
	var run domain.ExpensiveRun
	err := s.Scan(&run.ID, &run.Item, &run.Stage, &run.Model, &run.Tokens, &run.Input, &run.CacheRead, &run.Output, &run.Turns, &run.BeforeFirstWrite, &run.WorkingSeconds, &run.WaitingSeconds)
	run.Unavailable = tokenUnavailable(run.TokenTally)
	if run.Tokens != nil && run.BeforeFirstWrite != nil {
		before := min(*run.BeforeFirstWrite, *run.Tokens)
		run.BeforeFirstWrite = new(before)
		run.AfterFirstWrite = new(*run.Tokens - before)
	}
	if run.Input != nil && run.Turns != nil && *run.Turns > 0 {
		run.InputPerTurn = new(float64(*run.Input) / float64(*run.Turns))
	}
	return run, err
}

func tokenUnavailable(t domain.TokenTally) string {
	if t.Input == nil || t.CacheRead == nil || t.Output == nil {
		return "token_parts_not_reported"
	}
	return ""
}
