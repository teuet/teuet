ALTER TABLE hosted_l3_leases
    DROP CONSTRAINT hosted_l3_leases_node_id_check,
    ADD COLUMN mode TEXT NOT NULL DEFAULT 'hosted' CHECK (mode IN ('hosted', 'manual', 'paused')),
    ADD COLUMN runtime TEXT NOT NULL DEFAULT '',
    ADD COLUMN instance TEXT NOT NULL DEFAULT '',
    ADD COLUMN proof_hash TEXT NOT NULL DEFAULT '';

ALTER TABLE node_heartbeats ADD COLUMN host_instance TEXT NOT NULL DEFAULT '';
ALTER TABLE node_heartbeats ADD COLUMN host_seen_at BIGINT;

-- Older hosts shared the worker instance slot. Keep its history until a
-- worker reports, even when the node also has a hosting lease.
ALTER TABLE node_heartbeats ADD COLUMN legacy_host BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE node_heartbeats SET legacy_host = TRUE
    WHERE instance <> '' AND node_id IN (SELECT node_id FROM hosted_l3_leases);
