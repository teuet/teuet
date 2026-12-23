ALTER TABLE runs RENAME COLUMN started_at TO queued_at;
ALTER TABLE runs ADD COLUMN leased_at INTEGER;

UPDATE runs
SET leased_at = leased.first_at
FROM (
    SELECT entity_id, MIN(at) AS first_at FROM audit_events
    WHERE kind = 'run.leased' GROUP BY entity_id
) AS leased
WHERE leased.entity_id = runs.id AND runs.leased_at IS NULL;

ALTER TABLE probe_results ADD COLUMN duration_ms INTEGER;
ALTER TABLE probe_results ADD COLUMN package_durations_json TEXT;
