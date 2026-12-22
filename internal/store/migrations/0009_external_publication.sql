-- The side-effect states are defined in internal/domain; the schema keeps only a non-empty check.
CREATE TABLE side_effects_next (
    op_id TEXT PRIMARY KEY CHECK (length(op_id) = 64 AND op_id NOT GLOB '*[^0-9a-f]*'),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    run_id TEXT NOT NULL REFERENCES runs(id),
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch > 0),
    intent_rev INTEGER NOT NULL CHECK (intent_rev > 0),
    action TEXT NOT NULL CHECK (action IN ('push', 'merge', 'deploy', 'publish', 'delete', 'message')),
    target TEXT NOT NULL CHECK (length(target) > 0),
    irreversible INTEGER NOT NULL CHECK (irreversible IN (0, 1)),
    state TEXT NOT NULL CHECK (length(state) > 0),
    result_ref TEXT,
    reason TEXT,
    requested_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL CHECK (updated_at >= requested_at),
    lease_nonce_hash TEXT NOT NULL DEFAULT '',
    node_id TEXT NOT NULL DEFAULT '',
    held_predicate TEXT,
    UNIQUE (dossier_id, intent_rev, action, target)
) STRICT;

INSERT INTO side_effects_next SELECT * FROM side_effects;
DROP TABLE side_effects;
ALTER TABLE side_effects_next RENAME TO side_effects;

CREATE INDEX side_effects_dossier ON side_effects(dossier_id, state);

CREATE INDEX side_effects_run ON side_effects(run_id);

ALTER TABLE repositories ADD COLUMN publish_to TEXT;
