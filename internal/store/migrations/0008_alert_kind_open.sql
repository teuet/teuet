-- The alert kinds are defined in internal/domain; the schema keeps only a non-empty check.
CREATE TABLE alerts_next (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (length(kind) > 0),
    root_cause_key TEXT NOT NULL CHECK (length(root_cause_key) > 0),
    addressee TEXT NOT NULL CHECK (length(addressee) > 0),
    tier TEXT NOT NULL CHECK (tier IN ('P0', 'P1', 'FYI')),
    message TEXT NOT NULL,
    pool_id TEXT REFERENCES pools(id),
    state TEXT NOT NULL CHECK (state IN ('open', 'resolved')),
    opened_at INTEGER NOT NULL,
    resolved_at INTEGER CHECK (resolved_at >= opened_at),
    CHECK ((state = 'open') = (resolved_at IS NULL))
) STRICT;

INSERT INTO alerts_next SELECT * FROM alerts;
DROP TABLE alerts;
ALTER TABLE alerts_next RENAME TO alerts;

CREATE INDEX alerts_open_group ON alerts(state, addressee, root_cause_key);

CREATE UNIQUE INDEX alerts_open_root_cause ON alerts(kind, root_cause_key) WHERE state = 'open';
