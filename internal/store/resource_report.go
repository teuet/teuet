package store

import (
	"context"
	"math"

	"github.com/teuet/teuet/internal/domain"
)

const resourceReportSQL = `WITH bounds AS (
  SELECT CAST(? AS BIGINT) AS lo, CAST(? AS BIGINT) AS hi, CAST(? AS BOOLEAN) AS include_live
), measured AS (
  SELECT r.role, ` + resourceTask + ` AS task_type,
    CAST(json_extract(r.resources, '$.process.cpu_seconds') AS DOUBLE PRECISION) AS cpu,
    CAST(json_extract(r.resources, '$.process.peak_bytes') AS DOUBLE PRECISION) AS memory
  FROM runs r LEFT JOIN dossiers d ON d.id=r.dossier_id CROSS JOIN bounds b
  WHERE r.ended_at >= b.lo AND r.ended_at < b.hi
), counts AS (
  SELECT role, task_type, COUNT(*) AS runs FROM measured GROUP BY role, task_type
), ranked AS (
  SELECT role, task_type, cpu, memory,
    ROW_NUMBER() OVER (PARTITION BY role, task_type ORDER BY cpu NULLS LAST) AS cpu_rank,
    COUNT(cpu) OVER (PARTITION BY role, task_type) AS cpu_count,
    ROW_NUMBER() OVER (PARTITION BY role, task_type ORDER BY memory NULLS LAST) AS memory_rank,
    COUNT(memory) OVER (PARTITION BY role, task_type) AS memory_count
  FROM measured WHERE cpu IS NOT NULL OR memory IS NOT NULL
), stats AS (
  SELECT role, task_type,
    COUNT(cpu) AS cpu_n, AVG(CASE WHEN cpu_rank IN ((cpu_count+1)/2,(cpu_count+2)/2) THEN cpu END) AS cpu_med, MAX(cpu) AS cpu_high,
    COUNT(memory) AS memory_n, AVG(CASE WHEN memory_rank IN ((memory_count+1)/2,(memory_count+2)/2) THEN memory END) AS memory_med, MAX(memory) AS memory_high
  FROM ranked GROUP BY role, task_type
), usage AS (
  SELECT counts.*, stats.cpu_n, stats.cpu_med, stats.cpu_high, stats.memory_n, stats.memory_med, stats.memory_high
  FROM counts LEFT JOIN stats ON counts.role=stats.role AND counts.task_type=stats.task_type
), spans AS (
  SELECT a.entity_id AS run_id, json_extract(a.detail_json, '$.wait_span.cause') AS cause,
    CAST(json_extract(a.detail_json, '$.wait_span.start') AS BIGINT) AS start_at, a.at AS end_at
  FROM audit_events a CROSS JOIN bounds b
  WHERE a.kind IN ('run.wait_observed','run.queued','run.leased','run.revoked') AND a.at > b.lo AND CAST(json_extract(a.detail_json, '$.wait_span.start') AS BIGINT) < b.hi
  UNION ALL
  SELECT r.id, COALESCE(json_extract(r.resources, '$.cause'), 'unobserved'),
    COALESCE(CAST(json_extract(r.resources, '$.since_us') AS BIGINT), r.queued_at), b.hi
  FROM runs r CROSS JOIN bounds b
  WHERE b.include_live AND r.ended_at IS NULL AND r.lease_epoch = 0 AND r.queued_at < b.hi
), clipped AS (
  SELECT r.role, ` + resourceTask + ` AS task_type, s.cause,
    ((CASE WHEN s.end_at > b.hi THEN b.hi ELSE s.end_at END) -
     (CASE WHEN s.start_at < b.lo THEN b.lo ELSE s.start_at END)) / 60000000.0 AS minutes
  FROM spans s JOIN runs r ON r.id=s.run_id LEFT JOIN dossiers d ON d.id=r.dossier_id CROSS JOIN bounds b
  WHERE s.start_at < b.hi AND s.end_at > s.start_at
  UNION ALL
  SELECT CASE WHEN d.state IN ('open','running') THEN 'worker' ELSE 'pending' END, ` + resourceTask + `, 'quota',
    (b.hi - (CASE WHEN q.start_at < b.lo THEN b.lo ELSE q.start_at END)) / 60000000.0
  FROM dossiers d CROSS JOIN bounds b
  JOIN (
    SELECT a.dossier_id, MAX(a.at) AS start_at FROM audit_events a JOIN dossiers active ON active.id=a.dossier_id
    WHERE active.waiting_on='quota' AND active.state IN ('open','running','delivered') AND a.kind='dossier.waiting_changed'
    GROUP BY a.dossier_id
  ) q ON q.dossier_id=d.id
  WHERE b.include_live AND q.start_at < b.hi
), waits AS (
  SELECT role, task_type,
    SUM(CASE WHEN cause='memory' THEN minutes END) AS mem_wait,
    SUM(CASE WHEN cause='pressure' THEN minutes END) AS pressure_wait,
    SUM(CASE WHEN cause='configured limit' THEN minutes END) AS limit_wait,
    SUM(CASE WHEN cause='check place' THEN minutes END) AS check_wait,
    SUM(CASE WHEN cause='pool' THEN minutes END) AS pool_wait,
    SUM(CASE WHEN cause='quota' THEN minutes END) AS quota_wait,
    SUM(CASE WHEN cause='named resource' OR cause LIKE 'resource "%' THEN minutes END) AS named_wait,
    SUM(CASE WHEN cause='earlier run' THEN minutes END) AS earlier_wait,
    SUM(CASE WHEN cause='queue turn' THEN minutes END) AS turn_wait,
    SUM(CASE WHEN cause='capacity' THEN minutes END) AS capacity_wait,
    SUM(CASE WHEN cause='item hold' THEN minutes END) AS hold_wait,
    SUM(CASE WHEN cause='unobserved' THEN minutes END) AS unknown_wait
  FROM clipped GROUP BY role, task_type
), cohorts AS (
  SELECT role, task_type FROM usage UNION SELECT role, task_type FROM waits
), picked AS (
  SELECT c.role, c.task_type, COALESCE(u.runs,0) AS runs,
    COALESCE(u.cpu_n,0) AS cpu_n, u.cpu_med, u.cpu_high,
    COALESCE(u.memory_n,0) AS memory_n, u.memory_med, u.memory_high,
    w.mem_wait, w.pressure_wait, w.limit_wait, w.check_wait, w.pool_wait, w.quota_wait, w.named_wait, w.earlier_wait, w.turn_wait, w.capacity_wait, w.hold_wait, w.unknown_wait,
    COUNT(*) OVER () AS groups
  FROM cohorts c LEFT JOIN usage u ON u.role=c.role AND u.task_type=c.task_type
  LEFT JOIN waits w ON w.role=c.role AND w.task_type=c.task_type
  ORDER BY runs DESC, c.role, c.task_type LIMIT 40
)
SELECT * FROM picked
UNION ALL
SELECT '', '', 0, 0, NULL, NULL, 0, NULL, NULL,
  SUM(mem_wait), SUM(pressure_wait), SUM(limit_wait), SUM(check_wait), SUM(pool_wait), SUM(quota_wait), SUM(named_wait), SUM(earlier_wait), SUM(turn_wait), SUM(capacity_wait), SUM(hold_wait), SUM(unknown_wait), 0 FROM waits
ORDER BY runs DESC, role, task_type`

const resourceTask = `COALESCE(NULLIF(LOWER(TRIM(d.task_type)), ''), 'no_task_type')`

func (r *ledgerReader) ResourceReport(ctx context.Context, window domain.TimeRange) (*domain.ResourceReport, error) {
	from, to := int64(math.MinInt64), int64(math.MaxInt64)
	if !window.From.IsZero() {
		from = auditBound(window.From)
	}
	if !window.To.IsZero() {
		to = auditBound(window.To)
	}
	result := &domain.ResourceReport{Window: window, Groups: []domain.ResourceGroup{}}
	rows, err := r.tx.QueryContext(ctx, resourceReportSQL, from, to, !window.To.IsZero())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	causes := [...]string{domain.WaitMemory, domain.WaitPressure, domain.WaitLimit, domain.WaitCheckPlace, domain.WaitPool, domain.WaitPoolQuota, domain.WaitNamed, domain.WaitEarlierRun, domain.WaitQueueTurn, domain.WaitCapacity, domain.WaitItemHold, domain.WaitUnobserved}
	for rows.Next() {
		var g domain.ResourceGroup
		var minutes [len(causes)]*float64
		var groups int
		fields := []any{&g.Role, &g.TaskType, &g.Runs,
			&g.CPUSeconds.Samples, &g.CPUSeconds.Median, &g.CPUSeconds.High, &g.PeakBytes.Samples, &g.PeakBytes.Median, &g.PeakBytes.High,
		}
		for i := range minutes {
			fields = append(fields, &minutes[i])
		}
		if err := rows.Scan(append(fields, &groups)...); err != nil {
			return nil, err
		}
		g.WaitMinutes = map[string]float64{}
		for i, cause := range causes {
			if minutes[i] != nil {
				g.WaitMinutes[cause] = *minutes[i]
			}
		}
		if g.Role == "" {
			result.WaitMinutes = g.WaitMinutes
			if len(g.WaitMinutes) == 0 {
				result.WaitUnavailable = "no wait intervals recorded in this period"
			}
			continue
		}
		if g.CPUSeconds.Samples == 0 {
			g.CPUSeconds.Unavailable = "no process CPU measurements"
		}
		if g.PeakBytes.Samples == 0 {
			g.PeakBytes.Unavailable = "no process memory measurements"
		}
		result.Groups = append(result.Groups, g)
		result.Omitted = max(0, groups-40)
	}
	return result, rows.Err()
}

func (r *ledgerReader) MemoryPeaks(ctx context.Context, node, repo domain.ID, role domain.RunRole) ([]uint64, error) {
	query := `SELECT CAST(json_extract(resources, '$.process.peak_bytes') AS TEXT)
		FROM runs WHERE node_id = ? AND role = ? AND ended_at IS NOT NULL
		AND json_extract(resources, '$.process.peak_bytes') IS NOT NULL
		AND COALESCE(json_extract(resources, '$.process.peak_unavailable'), '') = ''`
	args := []any{node, role}
	if repo != "" {
		query += " AND memory_repo = ?"
		args = append(args, repo)
	}
	return readList(ctx, r.tx, func(row scanner) (uint64, error) {
		var peak uint64
		err := row.Scan(&peak)
		return peak, err
	}, query+" ORDER BY ended_at DESC, id DESC LIMIT 16", args...)
}
