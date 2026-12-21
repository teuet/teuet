-- Manual sessions, paused members and pending hosts have no node.
ALTER TABLE hosted_l3_leases RENAME TO old_hosted_l3_leases;
CREATE TABLE hosted_l3_leases (
    member_id TEXT PRIMARY KEY CHECK (length(member_id) > 0),
    node_id TEXT NOT NULL,
    epoch INTEGER NOT NULL CHECK (epoch > 0),
    expires_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    mode TEXT NOT NULL CHECK (mode IN ('hosted', 'manual', 'paused')),
    runtime TEXT NOT NULL,
    instance TEXT NOT NULL,
    proof_hash TEXT NOT NULL
) STRICT;
INSERT INTO hosted_l3_leases
    SELECT member_id, node_id, epoch, expires_at, updated_at, 'hosted', '', '', ''
    FROM old_hosted_l3_leases;
DROP TABLE old_hosted_l3_leases;

ALTER TABLE node_heartbeats ADD COLUMN host_instance TEXT NOT NULL DEFAULT '';
ALTER TABLE node_heartbeats ADD COLUMN host_seen_at INTEGER;

-- Older hosts shared the worker instance slot. Keep its history until a
-- worker reports, even when the node also has a hosting lease.
ALTER TABLE node_heartbeats ADD COLUMN legacy_host INTEGER NOT NULL DEFAULT 0 CHECK (legacy_host IN (0, 1));
UPDATE node_heartbeats SET legacy_host = TRUE
    WHERE instance <> '' AND node_id IN (SELECT node_id FROM hosted_l3_leases);
