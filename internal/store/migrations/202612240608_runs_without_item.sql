-- Which runs need no item and what triggers a run is defined in internal/domain; the schema no longer
-- repeats it. A reviewer run that judges a rule has no item.
CREATE TABLE runs_next (
    id TEXT PRIMARY KEY,
    dossier_id TEXT REFERENCES dossiers(id),
    role TEXT NOT NULL CHECK (role IN ('worker', 'reviewer', 'coordinator', 'auditor', 'proposer', 'verifier', 'merge')),
    runtime TEXT NOT NULL,
    model TEXT,
    model_tier TEXT,
    node_id TEXT NOT NULL,
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch >= 0),
    lease_expires_at INTEGER,
    session_id TEXT,
    pool_id TEXT,
    shard_key TEXT,
    worktree_path TEXT,
    reviewer_independence TEXT CHECK (reviewer_independence IN ('cross_vendor', 'session_only')),
    router_state_ver TEXT NOT NULL,
    policy_pack_ver TEXT NOT NULL,
    intent_rev INTEGER NOT NULL CHECK (intent_rev >= 0),
    tokens INTEGER CHECK (tokens >= 0),
    reserved_cost REAL NOT NULL CHECK (reserved_cost >= 0),
    cost REAL CHECK (cost >= 0),
    cost_basis TEXT CHECK (cost_basis IN ('measured', 'estimated')),
    queued_at INTEGER NOT NULL,
    ended_at INTEGER CHECK (ended_at >= queued_at),
    outcome TEXT CHECK (outcome IN ('succeeded', 'failed', 'cancelled', 'lease_lost', 'outcome_unknown')),
    failover_from TEXT REFERENCES runs(id),
    provenance TEXT CHECK (provenance IN ('audit', 'steer', 'rework', 'scheduled')),
    shadow_proposal_id TEXT REFERENCES proposals(id),
    shadow_of_run_id TEXT REFERENCES runs(id),
    trigger_kind TEXT,
    lease_nonce_hash TEXT NOT NULL DEFAULT '',
    effort TEXT NOT NULL DEFAULT '',
    last_event_at INTEGER,
    resume_node_id TEXT,
    resume_run_id TEXT,
    resume_brief_delta TEXT,
    instruction_surface_digest TEXT,
    pinned_instruction_surface_digest TEXT,
    input_tokens INTEGER,
    cache_read_tokens INTEGER,
    output_tokens INTEGER,
    turns INTEGER,
    cause TEXT,
    tokens_before_first_write INTEGER,
    tokens_unavailable TEXT,
    session_usage_json TEXT,
    known_version INTEGER NOT NULL DEFAULT 0,
    leased_at INTEGER,
    CHECK (lease_epoch > 0 OR node_id = ''),
    CHECK (lease_epoch = 0 OR length(node_id) > 0 OR outcome IS NOT NULL),
    CHECK (lease_expires_at IS NULL OR lease_epoch > 0),
    CHECK ((outcome IS NULL) = (ended_at IS NULL)),
    CHECK ((cost IS NULL) = (cost_basis IS NULL)),
    CHECK (role NOT IN ('verifier', 'merge') OR model IS NULL),
    CHECK (dossier_id IS NULL OR intent_rev > 0)
) STRICT;

INSERT INTO runs_next (
    id, dossier_id, role, runtime, model, model_tier, node_id, lease_epoch, lease_expires_at,
    session_id, pool_id, shard_key, worktree_path, reviewer_independence, router_state_ver,
    policy_pack_ver, intent_rev, tokens, reserved_cost, cost, cost_basis, queued_at, ended_at,
    outcome, failover_from, provenance, shadow_proposal_id, shadow_of_run_id, trigger_kind,
    lease_nonce_hash, effort, last_event_at, resume_node_id, resume_run_id, resume_brief_delta,
    instruction_surface_digest, pinned_instruction_surface_digest, input_tokens, cache_read_tokens,
    output_tokens, turns, cause, tokens_before_first_write, tokens_unavailable, session_usage_json,
    known_version, leased_at
)
SELECT
    id, dossier_id, role, runtime, model, model_tier, node_id, lease_epoch, lease_expires_at,
    session_id, pool_id, shard_key, worktree_path, reviewer_independence, router_state_ver,
    policy_pack_ver, intent_rev, tokens, reserved_cost, cost, cost_basis, queued_at, ended_at,
    outcome, failover_from, provenance, shadow_proposal_id, shadow_of_run_id, trigger_kind,
    lease_nonce_hash, effort, last_event_at, resume_node_id, resume_run_id, resume_brief_delta,
    instruction_surface_digest, pinned_instruction_surface_digest, input_tokens, cache_read_tokens,
    output_tokens, turns, cause, tokens_before_first_write, tokens_unavailable, session_usage_json,
    known_version, leased_at
FROM runs;
DROP TABLE runs;
ALTER TABLE runs_next RENAME TO runs;

CREATE INDEX runs_active ON runs(id) WHERE ended_at IS NULL;

CREATE INDEX runs_dossier ON runs(dossier_id);

CREATE INDEX runs_lease_expiry ON runs(lease_expires_at) WHERE ended_at IS NULL AND lease_expires_at IS NOT NULL;

CREATE INDEX runs_queued ON runs(queued_at, id) WHERE ended_at IS NULL AND lease_epoch = 0;
