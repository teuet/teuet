ALTER TABLE runs RENAME COLUMN started_at TO queued_at;
ALTER TABLE runs ADD COLUMN leased_at INTEGER;

UPDATE runs
SET leased_at = (
    SELECT MIN(at) FROM audit_events
    WHERE kind = 'run.leased' AND entity_id = runs.id
)
WHERE leased_at IS NULL;

ALTER TABLE probe_results ADD COLUMN duration_ms INTEGER;
ALTER TABLE probe_results ADD COLUMN package_durations_json TEXT;
