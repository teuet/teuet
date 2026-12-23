-- Findings no longer expire, and L2 is woken for those of closed items.
DROP INDEX audit_findings_expiry;
ALTER TABLE audit_findings DROP COLUMN expires_at;

CREATE TABLE wake_triggers_next (
    id TEXT PRIMARY KEY,
    shard_key TEXT NOT NULL CHECK (length(shard_key) > 0),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    intent_rev INTEGER NOT NULL CHECK (intent_rev > 0),
    cause TEXT NOT NULL CHECK (cause IN (
        'acceptance_failure', 'inconclusive', 'coordination', 'review_block', 'l3_request',
        'worker_stopped', 'run_silent', 'merge_conflict', 'post_merge_failure', 'upstream_changed',
        'closed_findings'
    )),
    detail TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    consumed_by_run_id TEXT REFERENCES runs(id),
    consumed_at INTEGER CHECK (consumed_at >= created_at),
    CHECK ((consumed_by_run_id IS NULL) = (consumed_at IS NULL))
) STRICT;

INSERT INTO wake_triggers_next SELECT * FROM wake_triggers;
DROP TABLE wake_triggers;
ALTER TABLE wake_triggers_next RENAME TO wake_triggers;

CREATE INDEX wake_triggers_dossier ON wake_triggers(dossier_id, intent_rev);

CREATE INDEX wake_triggers_pending ON wake_triggers(shard_key, created_at) WHERE consumed_by_run_id IS NULL;
