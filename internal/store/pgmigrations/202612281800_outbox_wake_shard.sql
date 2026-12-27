ALTER TABLE outbox ADD COLUMN wake_shard TEXT COLLATE "C";

DROP TRIGGER outbox_no_update ON outbox;

UPDATE outbox SET wake_shard = runs.shard_key
FROM audit_events JOIN runs ON runs.id = audit_events.entity_id
WHERE audit_events.event_id = outbox.event_id AND audit_events.kind = 'l2.woken';

CREATE TRIGGER outbox_no_update BEFORE UPDATE ON outbox
    FOR EACH ROW EXECUTE FUNCTION reject_mutation();

CREATE INDEX outbox_wake_shard_cursor ON outbox(wake_shard, cursor DESC)
WHERE wake_shard IS NOT NULL;
