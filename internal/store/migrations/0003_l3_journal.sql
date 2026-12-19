-- L3 context rotation (SPEC §8.3, requirements 1-4): a versioned journal artifact per member
-- (status vs goals, ordered todos, decisions/owner directions, lessons, stored as opaque
-- text/JSON) plus the hosted-L3 heartbeat facts a rotation decision and the Fleet view need:
-- when the session last rotated, and its latest reported context-left reading or why none is
-- available.
CREATE TABLE l3_journals (
    member_id TEXT NOT NULL CHECK (length(member_id) > 0),
    version INTEGER NOT NULL CHECK (version > 0),
    content TEXT NOT NULL,
    ready INTEGER NOT NULL CHECK (ready IN (0, 1)),
    created_at INTEGER NOT NULL,
    created_by TEXT NOT NULL CHECK (length(created_by) > 0),
    created_by_kind TEXT NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    PRIMARY KEY (member_id, version)
) STRICT;

ALTER TABLE hosted_l3_heartbeats ADD COLUMN last_rotated_at INTEGER;
ALTER TABLE hosted_l3_heartbeats ADD COLUMN context_left_pct REAL;
ALTER TABLE hosted_l3_heartbeats ADD COLUMN context_unavailable_reason TEXT NOT NULL DEFAULT '';
