CREATE TABLE dossiers_next (
    id TEXT PRIMARY KEY,
    kr_id TEXT NOT NULL REFERENCES key_results(id),
    owner TEXT NOT NULL,
    rev INTEGER NOT NULL CHECK (rev > 0),
    intent_rev INTEGER NOT NULL CHECK (intent_rev > 0),
    intent_goal TEXT NOT NULL,
    acceptance_json TEXT NOT NULL CHECK (json_valid(acceptance_json) AND json_type(acceptance_json) = 'array'),
    intent_sha256 TEXT NOT NULL CHECK (length(intent_sha256) = 64 AND intent_sha256 NOT GLOB '*[^0-9a-f]*'),
    weight TEXT NOT NULL CHECK (weight IN ('light', 'standard')),
    complexity_tier TEXT CHECK (complexity_tier IN ('S', 'M', 'L')),
    repo_targets_json TEXT NOT NULL CHECK (json_valid(repo_targets_json) AND json_type(repo_targets_json) = 'array'),
    state TEXT NOT NULL CHECK (state IN ('open', 'running', 'delivered', 'confirmed', 'parked', 'cancelled')),
    waiting_on TEXT NOT NULL CHECK (waiting_on IN ('none', 'deps', 'node', 'quota', 'budget', 'l2', 'l3', 'human', 'time', 'external')),
    attempts_json TEXT NOT NULL CHECK (json_valid(attempts_json) AND json_type(attempts_json) = 'array'),
    rework_count INTEGER NOT NULL CHECK (rework_count >= 0),
    policy_pack_ver TEXT NOT NULL,
    tokens_cap INTEGER CHECK (tokens_cap >= 0),
    cost_cap REAL CHECK (cost_cap >= 0),
    wall_cap INTEGER CHECK (wall_cap >= 0),
    park_kind TEXT CHECK (park_kind IN ('steer', 'ask_timeout', 'inactivity', 'budget', 'environment', 'external')),
    park_text TEXT,
    reactivate_when INTEGER,
    approach TEXT NOT NULL,
    priority INTEGER CHECK (priority >= 0),
    delivery_sha256 TEXT REFERENCES artifacts(sha256),
    delivery_intent_rev INTEGER CHECK (delivery_intent_rev > 0),
    delivered_at INTEGER,
    confirmed_at INTEGER,
    confirm_basis TEXT CHECK (confirm_basis IN ('probe', 'human', 'spot_check')),
    created_by TEXT NOT NULL,
    created_by_kind TEXT NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    created_at INTEGER NOT NULL,
    last_event_at INTEGER NOT NULL CHECK (last_event_at >= created_at), min_model_tier TEXT
    CHECK (min_model_tier IN ('low', 'mid', 'high', 'strong')), required_capabilities_json TEXT
    CHECK (required_capabilities_json IS NULL OR (json_valid(required_capabilities_json) AND json_type(required_capabilities_json) = 'array')), task_type TEXT, tags_json TEXT NOT NULL DEFAULT '[]'
    CHECK (json_valid(tags_json) AND json_type(tags_json) = 'array'), ordinal INTEGER NOT NULL DEFAULT 0, handle TEXT NOT NULL DEFAULT '', alias TEXT, intent_title TEXT NOT NULL DEFAULT '', folded_into TEXT,
    CHECK ((park_kind IS NULL) = (park_text IS NULL)),
    CHECK ((state = 'parked') = (park_kind IS NOT NULL)),
    CHECK (reactivate_when IS NULL OR park_kind IS NOT NULL),
    CHECK ((delivery_sha256 IS NULL) = (delivery_intent_rev IS NULL)),
    CHECK ((delivery_sha256 IS NULL) = (delivered_at IS NULL)),
    CHECK (state NOT IN ('delivered', 'confirmed') OR delivery_sha256 IS NOT NULL),
    CHECK ((confirmed_at IS NULL) = (confirm_basis IS NULL)),
    CHECK ((state = 'confirmed') = (confirmed_at IS NOT NULL))
) STRICT;

INSERT INTO dossiers_next SELECT * FROM dossiers;
DROP TABLE dossiers;
ALTER TABLE dossiers_next RENAME TO dossiers;

CREATE INDEX dossiers_active ON dossiers(id) WHERE state NOT IN ('confirmed', 'cancelled');

CREATE UNIQUE INDEX dossiers_alias ON dossiers(alias) WHERE alias IS NOT NULL;

CREATE INDEX dossiers_kr ON dossiers(kr_id);

CREATE INDEX dossiers_waiting ON dossiers(state, waiting_on, last_event_at);
