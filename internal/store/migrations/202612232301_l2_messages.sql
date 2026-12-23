-- L2, a run, can add a line to a running worker.
CREATE TABLE steers_next (
    id TEXT PRIMARY KEY,
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    author_id TEXT NOT NULL,
    author_kind TEXT NOT NULL CHECK (author_kind IN ('human', 'l3', 'run')),
    on_behalf_of TEXT,
    source_msg_id TEXT,
    kind TEXT NOT NULL CHECK (kind IN ('append_only', 'state_mutating')),
    scope TEXT NOT NULL CHECK (scope IN ('info', 'goal_acceptance', 'approach', 'priority', 'park', 'cancel', 'reactivate')),
    base_rev INTEGER CHECK (base_rev > 0),
    applied_rev INTEGER CHECK (applied_rev > base_rev),
    overrides_json TEXT NOT NULL CHECK (json_valid(overrides_json) AND json_type(overrides_json) = 'array'),
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json) AND json_type(payload_json) = 'object'),
    unsolicited INTEGER NOT NULL CHECK (unsolicited IN (0, 1)),
    ask_id TEXT REFERENCES asks(id),
    disposition TEXT NOT NULL CHECK (disposition IN ('applied', 'dissent')),
    created_at INTEGER NOT NULL, live INTEGER NOT NULL DEFAULT 0 CHECK (live IN (0, 1)), target_run_id TEXT, delivered_at INTEGER, reply TEXT, replied_at INTEGER,
    CHECK ((scope = 'info') = (kind = 'append_only')),
    CHECK ((kind = 'state_mutating') = (base_rev IS NOT NULL)),
    CHECK ((kind = 'state_mutating' AND disposition = 'applied') = (applied_rev IS NOT NULL))
) STRICT;
INSERT INTO steers_next SELECT * FROM steers;
DROP TABLE steers;
ALTER TABLE steers_next RENAME TO steers;

CREATE INDEX steers_dossier_time ON steers(dossier_id, created_at, id);

CREATE INDEX steers_live_pending ON steers(dossier_id, live) WHERE live = 1 AND delivered_at IS NULL;
