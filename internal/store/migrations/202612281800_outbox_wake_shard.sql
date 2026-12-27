ALTER TABLE outbox ADD COLUMN wake_shard TEXT;

DROP TRIGGER outbox_no_update;

UPDATE outbox SET wake_shard = runs.shard_key
FROM audit_events JOIN runs ON runs.id = audit_events.entity_id
WHERE audit_events.event_id = outbox.event_id AND audit_events.kind = 'l2.woken';

CREATE TRIGGER outbox_no_update BEFORE UPDATE ON outbox BEGIN
    SELECT RAISE(ABORT, 'outbox rows are append-only');
END;

CREATE INDEX outbox_wake_shard_cursor ON outbox(wake_shard, cursor DESC)
WHERE wake_shard IS NOT NULL;
