-- The complete Postgres ledger schema as of the SQLite migration of the same version. It mirrors
-- internal/store/migrations in tables, columns and rules. A later migration has the same name in both
-- directories.

-- The queries are written for SQLite. These are the SQLite functions they use.
CREATE FUNCTION json_extract(document text, path text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT
    RETURN jsonb_path_query_first(document::jsonb, path::jsonpath) #>> '{}';

CREATE FUNCTION json_each(document text, path text) RETURNS TABLE (value text)
    LANGUAGE sql IMMUTABLE STRICT
    BEGIN ATOMIC SELECT jsonb_path_query(document::jsonb, (path || '[*]')::jsonpath)::text; END;

CREATE FUNCTION max(a bigint, b bigint) RETURNS bigint
    LANGUAGE sql IMMUTABLE STRICT
    RETURN greatest(a, b);

CREATE FUNCTION json_text_array(items text[]) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT
    RETURN array_to_json(items)::text;

CREATE AGGREGATE json_group_array(text) (
    SFUNC = array_append, STYPE = text[], INITCOND = '{}', FINALFUNC = json_text_array
);

CREATE TABLE nodes (
    id TEXT COLLATE "C" PRIMARY KEY,
    rev BIGINT NOT NULL CHECK (rev > 0),
    owner TEXT COLLATE "C" NOT NULL CHECK (length(owner) > 0),
    token_hash TEXT COLLATE "C" NOT NULL UNIQUE CHECK (length(token_hash) = 64 AND token_hash ~ '^[0-9a-f]*$'),
    accept_from_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(accept_from_json::jsonb) = 'array'),
    repos_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(repos_json::jsonb) = 'array'),
    runtimes_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(runtimes_json::jsonb) = 'array'),
    capabilities_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(capabilities_json::jsonb) = 'array'),
    quota_sharing TEXT COLLATE "C" NOT NULL DEFAULT 'own_only' CHECK (quota_sharing IN ('own_only', 'team_pool')),
    registered_at BIGINT NOT NULL,
    lost_at BIGINT CHECK (lost_at >= registered_at)
);

CREATE TABLE pools (
    id TEXT COLLATE "C" PRIMARY KEY,
    node_id TEXT COLLATE "C" NOT NULL REFERENCES nodes(id),
    runtime TEXT COLLATE "C" NOT NULL CHECK (length(runtime) > 0),
    models_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(models_json::jsonb) = 'array'),
    allowed_repos_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(allowed_repos_json::jsonb) = 'array'),
    circuit TEXT COLLATE "C" NOT NULL CHECK (circuit IN ('closed', 'open')),
    incident_id TEXT COLLATE "C",
    retry_at BIGINT,
    remaining_units_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(remaining_units_json::jsonb) = 'object'),
    remaining_fraction_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(remaining_fraction_json::jsonb) = 'object'),
    last_probe_at BIGINT,
    probe_ok BOOLEAN,
    updated_at BIGINT NOT NULL,
    unavailable TEXT COLLATE "C" NOT NULL DEFAULT '',
    model_capabilities_json TEXT COLLATE "C" NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(model_capabilities_json::jsonb) = 'array'),
    instruction_surface_digest TEXT COLLATE "C",
    declarations_at BIGINT,
    approved_declarations_json TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    vendor TEXT COLLATE "C" NOT NULL DEFAULT '',
    CHECK ((last_probe_at IS NULL) = (probe_ok IS NULL))
);

CREATE TABLE alerts (
    id TEXT COLLATE "C" PRIMARY KEY,
    kind TEXT COLLATE "C" NOT NULL CHECK (length(kind) > 0),
    root_cause_key TEXT COLLATE "C" NOT NULL CHECK (length(root_cause_key) > 0),
    addressee TEXT COLLATE "C" NOT NULL CHECK (length(addressee) > 0),
    tier TEXT COLLATE "C" NOT NULL CHECK (tier IN ('P0', 'P1', 'FYI')),
    message TEXT COLLATE "C" NOT NULL,
    pool_id TEXT COLLATE "C" REFERENCES pools(id),
    state TEXT COLLATE "C" NOT NULL CHECK (state IN ('open', 'resolved')),
    opened_at BIGINT NOT NULL,
    resolved_at BIGINT CHECK (resolved_at >= opened_at),
    CHECK ((state = 'open') = (resolved_at IS NULL))
);

CREATE TABLE objectives (
    id TEXT COLLATE "C" PRIMARY KEY,
    title TEXT COLLATE "C" NOT NULL,
    priority BIGINT NOT NULL CHECK (priority >= 0),
    created_by TEXT COLLATE "C" NOT NULL,
    created_at BIGINT NOT NULL,
    created_by_kind TEXT COLLATE "C" NOT NULL DEFAULT 'human' CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    emergency BOOLEAN NOT NULL DEFAULT FALSE,
    ordinal BIGINT NOT NULL DEFAULT 0,
    handle TEXT COLLATE "C" NOT NULL DEFAULT '',
    alias TEXT COLLATE "C",
    closed BOOLEAN NOT NULL DEFAULT FALSE,
    owner TEXT COLLATE "C",
    due_on TEXT COLLATE "C"
);

CREATE TABLE key_results (
    id TEXT COLLATE "C" PRIMARY KEY,
    objective_id TEXT COLLATE "C" NOT NULL REFERENCES objectives(id),
    title TEXT COLLATE "C" NOT NULL,
    paused BOOLEAN NOT NULL,
    created_by TEXT COLLATE "C" NOT NULL,
    created_at BIGINT NOT NULL,
    created_by_kind TEXT COLLATE "C" NOT NULL DEFAULT 'human' CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    ordinal BIGINT NOT NULL DEFAULT 0,
    handle TEXT COLLATE "C" NOT NULL DEFAULT '',
    alias TEXT COLLATE "C",
    closed BOOLEAN NOT NULL DEFAULT FALSE,
    closed_at BIGINT,
    owner TEXT COLLATE "C",
    due_on TEXT COLLATE "C",
    target_value TEXT COLLATE "C",
    current_value TEXT COLLATE "C",
    recheck TEXT COLLATE "C"
);

CREATE TABLE artifacts (
    sha256 TEXT COLLATE "C" PRIMARY KEY CHECK (length(sha256) = 64 AND sha256 ~ '^[0-9a-f]*$'),
    type TEXT COLLATE "C" NOT NULL CHECK (type IN ('plan', 'design', 'patch', 'commit', 'test_receipt', 'bundle', 'acceptance_receipt', 'review', 'log', 'contract', 'other')),
    schema_ver BIGINT NOT NULL CHECK (schema_ver > 0),
    cas_ref TEXT COLLATE "C" NOT NULL,
    size BIGINT NOT NULL CHECK (size >= 0),
    retention_class TEXT COLLATE "C" NOT NULL,
    secret_scan TEXT COLLATE "C" NOT NULL CHECK (secret_scan IN ('clean', 'redacted'))
);

CREATE TABLE dossiers (
    id TEXT COLLATE "C" PRIMARY KEY,
    kr_id TEXT COLLATE "C" NOT NULL REFERENCES key_results(id),
    owner TEXT COLLATE "C" NOT NULL,
    rev BIGINT NOT NULL CHECK (rev > 0),
    intent_rev BIGINT NOT NULL CHECK (intent_rev > 0),
    intent_goal TEXT COLLATE "C" NOT NULL,
    acceptance_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(acceptance_json::jsonb) = 'array'),
    intent_sha256 TEXT COLLATE "C" NOT NULL CHECK (length(intent_sha256) = 64 AND intent_sha256 ~ '^[0-9a-f]*$'),
    weight TEXT COLLATE "C" NOT NULL CHECK (weight IN ('light', 'standard')),
    complexity_tier TEXT COLLATE "C" CHECK (complexity_tier IN ('S', 'M', 'L')),
    repo_targets_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(repo_targets_json::jsonb) = 'array'),
    state TEXT COLLATE "C" NOT NULL CHECK (state IN ('open', 'running', 'delivered', 'confirmed', 'parked', 'cancelled')),
    waiting_on TEXT COLLATE "C" NOT NULL CHECK (waiting_on IN ('none', 'deps', 'node', 'quota', 'budget', 'l2', 'l3', 'human', 'time', 'external')),
    attempts_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(attempts_json::jsonb) = 'array'),
    rework_count BIGINT NOT NULL CHECK (rework_count >= 0),
    policy_pack_ver TEXT COLLATE "C" NOT NULL,
    tokens_cap BIGINT CHECK (tokens_cap >= 0),
    cost_cap DOUBLE PRECISION CHECK (cost_cap >= 0),
    wall_cap BIGINT CHECK (wall_cap >= 0),
    park_kind TEXT COLLATE "C" CHECK (park_kind IN ('steer', 'ask_timeout', 'inactivity', 'budget', 'environment', 'external')),
    park_text TEXT COLLATE "C",
    reactivate_when BIGINT,
    approach TEXT COLLATE "C" NOT NULL,
    priority BIGINT CHECK (priority >= 0),
    delivery_sha256 TEXT COLLATE "C" REFERENCES artifacts(sha256),
    delivery_intent_rev BIGINT CHECK (delivery_intent_rev > 0),
    delivered_at BIGINT,
    confirmed_at BIGINT,
    confirm_basis TEXT COLLATE "C" CHECK (confirm_basis IN ('probe', 'human', 'spot_check')),
    created_by TEXT COLLATE "C" NOT NULL,
    created_by_kind TEXT COLLATE "C" NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    created_at BIGINT NOT NULL,
    last_event_at BIGINT NOT NULL CHECK (last_event_at >= created_at),
    min_model_tier TEXT COLLATE "C" CHECK (min_model_tier IN ('low', 'mid', 'high', 'strong')),
    required_capabilities_json TEXT COLLATE "C" CHECK (required_capabilities_json IS NULL OR (jsonb_typeof(required_capabilities_json::jsonb) = 'array')),
    task_type TEXT COLLATE "C",
    tags_json TEXT COLLATE "C" NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(tags_json::jsonb) = 'array'),
    ordinal BIGINT NOT NULL DEFAULT 0,
    handle TEXT COLLATE "C" NOT NULL DEFAULT '',
    alias TEXT COLLATE "C",
    intent_title TEXT COLLATE "C" NOT NULL DEFAULT '',
    folded_into TEXT COLLATE "C",
    due_on TEXT COLLATE "C",
    order_json TEXT COLLATE "C",
    first_json TEXT COLLATE "C",
    CHECK ((park_kind IS NULL) = (park_text IS NULL)),
    CHECK ((state = 'parked') = (park_kind IS NOT NULL)),
    CHECK (reactivate_when IS NULL OR park_kind IS NOT NULL),
    CHECK ((delivery_sha256 IS NULL) = (delivery_intent_rev IS NULL)),
    CHECK ((delivery_sha256 IS NULL) = (delivered_at IS NULL)),
    CHECK (state NOT IN ('delivered', 'confirmed') OR delivery_sha256 IS NOT NULL),
    CHECK ((confirmed_at IS NULL) = (confirm_basis IS NULL)),
    CHECK ((state = 'confirmed') = (confirmed_at IS NOT NULL))
);

CREATE TABLE alert_dossiers (
    alert_id TEXT COLLATE "C" NOT NULL REFERENCES alerts(id),
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    PRIMARY KEY (alert_id, dossier_id)
);

CREATE TABLE runs (
    id TEXT COLLATE "C" PRIMARY KEY,
    dossier_id TEXT COLLATE "C" REFERENCES dossiers(id),
    role TEXT COLLATE "C" NOT NULL CHECK (role IN ('worker', 'reviewer', 'coordinator', 'auditor', 'proposer', 'verifier', 'merge')),
    runtime TEXT COLLATE "C" NOT NULL,
    model TEXT COLLATE "C",
    model_tier TEXT COLLATE "C",
    node_id TEXT COLLATE "C" NOT NULL,
    lease_epoch BIGINT NOT NULL CHECK (lease_epoch >= 0),
    lease_expires_at BIGINT,
    session_id TEXT COLLATE "C",
    pool_id TEXT COLLATE "C",
    shard_key TEXT COLLATE "C",
    worktree_path TEXT COLLATE "C",
    reviewer_independence TEXT COLLATE "C" CHECK (reviewer_independence IN ('cross_vendor', 'session_only')),
    router_state_ver TEXT COLLATE "C" NOT NULL,
    policy_pack_ver TEXT COLLATE "C" NOT NULL,
    intent_rev BIGINT NOT NULL CHECK (intent_rev >= 0),
    tokens BIGINT CHECK (tokens >= 0),
    reserved_cost DOUBLE PRECISION NOT NULL CHECK (reserved_cost >= 0),
    cost DOUBLE PRECISION CHECK (cost >= 0),
    cost_basis TEXT COLLATE "C" CHECK (cost_basis IN ('measured', 'estimated')),
    queued_at BIGINT NOT NULL,
    ended_at BIGINT CHECK (ended_at >= queued_at),
    outcome TEXT COLLATE "C" CHECK (outcome IN ('succeeded', 'failed', 'cancelled', 'lease_lost', 'outcome_unknown')),
    failover_from TEXT COLLATE "C" REFERENCES runs(id),
    provenance TEXT COLLATE "C" CHECK (provenance IN ('audit', 'steer', 'rework', 'scheduled')),
    shadow_proposal_id TEXT COLLATE "C",
    shadow_of_run_id TEXT COLLATE "C" REFERENCES runs(id),
    trigger_kind TEXT COLLATE "C",
    lease_nonce_hash TEXT COLLATE "C" NOT NULL DEFAULT '',
    effort TEXT COLLATE "C" NOT NULL DEFAULT '',
    last_event_at BIGINT,
    resume_node_id TEXT COLLATE "C",
    resume_run_id TEXT COLLATE "C",
    resume_brief_delta TEXT COLLATE "C",
    instruction_surface_digest TEXT COLLATE "C",
    pinned_instruction_surface_digest TEXT COLLATE "C",
    input_tokens BIGINT,
    cache_read_tokens BIGINT,
    output_tokens BIGINT,
    turns BIGINT,
    cause TEXT COLLATE "C",
    tokens_before_first_write BIGINT,
    tokens_unavailable TEXT COLLATE "C",
    session_usage_json TEXT COLLATE "C",
    known_version BIGINT NOT NULL DEFAULT 0,
    leased_at BIGINT,
    CHECK (lease_epoch > 0 OR node_id = ''),
    CHECK (lease_epoch = 0 OR length(node_id) > 0 OR outcome IS NOT NULL),
    CHECK (lease_expires_at IS NULL OR lease_epoch > 0),
    CHECK ((outcome IS NULL) = (ended_at IS NULL)),
    CHECK ((cost IS NULL) = (cost_basis IS NULL)),
    CHECK (role NOT IN ('verifier', 'merge') OR model IS NULL),
    CHECK (dossier_id IS NULL OR intent_rev > 0)
);

CREATE TABLE repositories (
    id TEXT COLLATE "C" PRIMARY KEY,
    root TEXT COLLATE "C" NOT NULL UNIQUE,
    rev BIGINT NOT NULL CHECK (rev > 0),
    ref_tips_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(ref_tips_json::jsonb) = 'array'),
    bindings_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(bindings_json::jsonb) = 'array'),
    registered_at BIGINT NOT NULL,
    last_scan_at BIGINT CHECK (last_scan_at >= registered_at),
    retro_since BIGINT,
    targets_json TEXT COLLATE "C" NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(targets_json::jsonb) = 'array')
);

CREATE TABLE observations (
    id TEXT COLLATE "C" PRIMARY KEY,
    repo_id TEXT COLLATE "C" NOT NULL REFERENCES repositories(id),
    git_oid TEXT COLLATE "C" NOT NULL CHECK (length(git_oid) IN (40, 64) AND git_oid ~ '^[0-9a-f]*$'),
    artifact_sha256 TEXT COLLATE "C" NOT NULL REFERENCES artifacts(sha256),
    auto_linked_dossier_id TEXT COLLATE "C" REFERENCES dossiers(id),
    observed_at BIGINT NOT NULL,
    ref TEXT COLLATE "C",
    baseline BOOLEAN NOT NULL DEFAULT FALSE,
    UNIQUE (repo_id, git_oid)
);

CREATE TABLE artifact_links (
    id TEXT COLLATE "C" PRIMARY KEY,
    artifact_sha256 TEXT COLLATE "C" NOT NULL REFERENCES artifacts(sha256),
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    intent_rev BIGINT NOT NULL CHECK (intent_rev > 0),
    run_id TEXT COLLATE "C" REFERENCES runs(id),
    observation_id TEXT COLLATE "C" UNIQUE REFERENCES observations(id),
    linked_at BIGINT NOT NULL,
    CHECK ((run_id IS NULL) <> (observation_id IS NULL))
);

CREATE TABLE verdicts (
    id TEXT COLLATE "C" PRIMARY KEY,
    artifact_sha256 TEXT COLLATE "C" NOT NULL REFERENCES artifacts(sha256),
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    intent_rev BIGINT NOT NULL CHECK (intent_rev > 0),
    decision TEXT COLLATE "C" NOT NULL CHECK (decision IN ('approve', 'reject', 'modify')),
    severity TEXT COLLATE "C" CHECK (severity IN ('P0', 'P1', 'P2', 'P3')),
    reason TEXT COLLATE "C" NOT NULL,
    production_scenario TEXT COLLATE "C",
    provenance TEXT COLLATE "C" NOT NULL CHECK (provenance IN ('human', 'human-relayed', 'l3-delegated', 'agent')),
    principal_id TEXT COLLATE "C" NOT NULL,
    principal_kind TEXT COLLATE "C" NOT NULL CHECK (principal_kind IN ('human', 'l3', 'run')),
    on_behalf_of TEXT COLLATE "C",
    source_msg_id TEXT COLLATE "C",
    quote TEXT COLLATE "C",
    grant_ref TEXT COLLATE "C",
    spot_checked BOOLEAN NOT NULL,
    denied_at BIGINT,
    unsolicited BOOLEAN NOT NULL,
    idempotency_key TEXT COLLATE "C" NOT NULL CHECK (length(idempotency_key) > 0),
    created_at BIGINT NOT NULL,
    findings_json TEXT COLLATE "C" CHECK (jsonb_typeof(findings_json::jsonb) = 'array'),
    repair_json TEXT COLLATE "C" CHECK (jsonb_typeof(repair_json::jsonb) = 'object'),
    UNIQUE (principal_id, idempotency_key),
    CHECK (provenance <> 'human' OR principal_kind = 'human'),
    CHECK (provenance <> 'agent' OR principal_kind = 'run'),
    CHECK (provenance <> 'l3-delegated' OR (principal_kind = 'l3' AND grant_ref IS NOT NULL)),
    CHECK (provenance <> 'human-relayed' OR (principal_kind = 'l3' AND on_behalf_of IS NOT NULL AND source_msg_id IS NOT NULL AND quote IS NOT NULL))
);

CREATE TABLE asks (
    id TEXT COLLATE "C" PRIMARY KEY,
    kind TEXT COLLATE "C" NOT NULL CHECK (kind IN ('authorization', 'irreversible_risk', 'product_tradeoff', 'field_acceptance')),
    addressee TEXT COLLATE "C" NOT NULL,
    root_cause_key TEXT COLLATE "C",
    question TEXT COLLATE "C" NOT NULL,
    options_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(options_json::jsonb) = 'array'),
    deadline BIGINT NOT NULL CHECK (deadline >= opened_at),
    timeout_default TEXT COLLATE "C" NOT NULL CHECK (timeout_default IN ('park', 'route_to_deputy', 'keep_waiting', 'take_fallback')),
    tier TEXT COLLATE "C" NOT NULL CHECK (tier IN ('P0', 'P1', 'FYI')),
    state TEXT COLLATE "C" NOT NULL CHECK (state IN ('open', 'answered', 'timed_out', 'withdrawn')),
    answer_verdict_id TEXT COLLATE "C" REFERENCES verdicts(id),
    answer_option TEXT COLLATE "C",
    opened_at BIGINT NOT NULL,
    closed_at BIGINT CHECK (closed_at >= opened_at),
    uniquely_human TEXT COLLATE "C",
    CHECK ((state = 'open') = (closed_at IS NULL)),
    CHECK ((state = 'answered') = (answer_verdict_id IS NOT NULL OR answer_option IS NOT NULL))
);

CREATE TABLE ask_dossiers (
    ask_id TEXT COLLATE "C" NOT NULL REFERENCES asks(id),
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    PRIMARY KEY (ask_id, dossier_id)
);

-- rowid is the commit order, which SQLite keeps by itself.
CREATE TABLE audit_events (
    rowid BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    event_id TEXT COLLATE "C" PRIMARY KEY,
    kind TEXT COLLATE "C" NOT NULL,
    entity_kind TEXT COLLATE "C" NOT NULL,
    entity_id TEXT COLLATE "C" NOT NULL,
    dossier_id TEXT COLLATE "C",
    dossier_rev BIGINT CHECK (dossier_rev > 0),
    actor_id TEXT COLLATE "C" NOT NULL,
    actor_kind TEXT COLLATE "C" NOT NULL CHECK (actor_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    at BIGINT NOT NULL,
    detail_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(detail_json::jsonb) = 'object'),
    CHECK (dossier_rev IS NULL OR dossier_id IS NOT NULL)
);

CREATE TABLE audit_findings (
    id TEXT COLLATE "C" PRIMARY KEY,
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    category TEXT COLLATE "C" NOT NULL CHECK (category IN ('intent_deviation', 'over_building', 'misprioritization')),
    severity TEXT COLLATE "C" NOT NULL CHECK (severity IN ('P0', 'P1', 'P2')),
    evidence_refs_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(evidence_refs_json::jsonb) = 'array' AND jsonb_array_length(evidence_refs_json::jsonb) > 0),
    evidence_hash TEXT COLLATE "C" NOT NULL CHECK (length(evidence_hash) = 64 AND evidence_hash ~ '^[0-9a-f]*$'),
    dedupe_key TEXT COLLATE "C" NOT NULL CHECK (length(dedupe_key) > 0),
    recommended_action TEXT COLLATE "C" NOT NULL CHECK (length(trim(recommended_action)) > 0),
    scope TEXT COLLATE "C" NOT NULL,
    addressee TEXT COLLATE "C" NOT NULL CHECK (length(addressee) > 0),
    shard_key TEXT COLLATE "C" NOT NULL,
    auditor_run_id TEXT COLLATE "C" NOT NULL REFERENCES runs(id),
    policy_pack_ver TEXT COLLATE "C" NOT NULL CHECK (length(policy_pack_ver) > 0),
    state TEXT COLLATE "C" NOT NULL CHECK (state IN ('open', 'acknowledged', 'acted', 'dismissed', 'expired')),
    held_from_digest BOOLEAN NOT NULL DEFAULT FALSE,
    decision_by_id TEXT COLLATE "C",
    decision_by_kind TEXT COLLATE "C" CHECK (decision_by_kind IN ('human', 'l3', 'kernel')),
    dismissal_source TEXT COLLATE "C" CHECK (dismissal_source IN ('l3_provisional', 'human_verbatim')),
    source_msg_id TEXT COLLATE "C",
    quote TEXT COLLATE "C",
    created_at BIGINT NOT NULL,
    decided_at BIGINT CHECK (decided_at >= created_at),
    CHECK ((decision_by_id IS NULL) = (decision_by_kind IS NULL)),
    CHECK ((state IN ('open', 'acknowledged')) = (decided_at IS NULL)),
    CHECK (dismissal_source IS NULL OR state = 'dismissed'),
    CHECK (dismissal_source <> 'human_verbatim' OR decision_by_kind = 'human' OR (source_msg_id IS NOT NULL AND quote IS NOT NULL))
);

CREATE TABLE authorization_grants (
    id TEXT COLLATE "C" PRIMARY KEY,
    human_id TEXT COLLATE "C" NOT NULL CHECK (length(human_id) > 0),
    grantee_id TEXT COLLATE "C" NOT NULL CHECK (length(grantee_id) > 0),
    scope TEXT COLLATE "C" NOT NULL CHECK (length(trim(scope)) > 0),
    repos_json TEXT COLLATE "C" NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(repos_json::jsonb) = 'array'),
    created_at BIGINT NOT NULL,
    expires_at BIGINT CHECK (expires_at IS NULL OR expires_at > created_at),
    revoked_at BIGINT CHECK (revoked_at IS NULL OR revoked_at >= created_at)
);

CREATE TABLE blind_samples (
    id TEXT COLLATE "C" PRIMARY KEY,
    week_key TEXT COLLATE "C" NOT NULL CHECK (length(week_key) > 0),
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    state TEXT COLLATE "C" NOT NULL CHECK (state IN ('open', 'reviewed_clean', 'missed_drift', 'wrongly_judged')),
    missed_category TEXT COLLATE "C" CHECK (missed_category IN ('intent_deviation', 'over_building', 'misprioritization')),
    notes TEXT COLLATE "C" NOT NULL DEFAULT '',
    evidence_refs_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(evidence_refs_json::jsonb) = 'array'),
    reviewer_id TEXT COLLATE "C",
    reviewer_kind TEXT COLLATE "C" CHECK (reviewer_kind IN ('human', 'run')),
    selected_at BIGINT NOT NULL,
    reviewed_at BIGINT CHECK (reviewed_at >= selected_at),
    UNIQUE (week_key, dossier_id),
    CHECK ((reviewer_id IS NULL) = (reviewer_kind IS NULL)),
    CHECK ((state = 'open') = (reviewed_at IS NULL)),
    CHECK ((state IN ('missed_drift', 'wrongly_judged')) = (missed_category IS NOT NULL))
);

CREATE TABLE budget_policies (
    scope TEXT COLLATE "C" PRIMARY KEY CHECK (length(scope) > 0),
    daily_cap_usd DOUBLE PRECISION NOT NULL CHECK (daily_cap_usd > 0),
    default_run_cap DOUBLE PRECISION CHECK (default_run_cap >= 0),
    default_dossier_cap DOUBLE PRECISION CHECK (default_dossier_cap >= 0),
    updated_by TEXT COLLATE "C" NOT NULL CHECK (length(updated_by) > 0),
    updated_by_kind TEXT COLLATE "C" NOT NULL CHECK (updated_by_kind IN ('human')),
    updated_at BIGINT NOT NULL
);

CREATE TABLE digests (
    id TEXT COLLATE "C" PRIMARY KEY,
    kind TEXT COLLATE "C" NOT NULL CHECK (kind IN ('daily', 'p1_batch', 'relayed_daily')),
    addressee TEXT COLLATE "C" NOT NULL CHECK (length(addressee) > 0),
    period_key TEXT COLLATE "C" NOT NULL CHECK (length(period_key) > 0),
    item_count BIGINT NOT NULL CHECK (item_count >= 0),
    delivered BOOLEAN NOT NULL,
    unavailable TEXT COLLATE "C",
    sent_at BIGINT NOT NULL,
    UNIQUE (kind, addressee, period_key)
);

CREATE TABLE dossier_dependencies (
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    depends_on_id TEXT COLLATE "C" NOT NULL,
    kind TEXT COLLATE "C" CHECK (kind IN ('start', 'merge')),
    PRIMARY KEY (dossier_id, depends_on_id),
    CHECK (dossier_id <> depends_on_id)
);

CREATE TABLE eval_cases (
    id TEXT COLLATE "C" PRIMARY KEY,
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    source TEXT COLLATE "C" NOT NULL CHECK (source IN ('correction', 'escaped_defect', 'blind_sample')),
    category TEXT COLLATE "C" NOT NULL CHECK (category IN ('intent_deviation', 'over_building', 'misprioritization', 'execution_defect')),
    expected_finding BOOLEAN NOT NULL,
    evidence_refs_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(evidence_refs_json::jsonb) = 'array'),
    description TEXT COLLATE "C" NOT NULL CHECK (length(trim(description)) > 0),
    pattern_tags_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(pattern_tags_json::jsonb) = 'array'),
    recorded_at BIGINT NOT NULL,
    curated_by TEXT COLLATE "C" NOT NULL CHECK (length(curated_by) > 0),
    curated_by_kind TEXT COLLATE "C" NOT NULL CHECK (curated_by_kind IN ('human')),
    created_at BIGINT NOT NULL
);

CREATE TABLE former_handles (
    handle TEXT COLLATE "C" PRIMARY KEY,
    kind TEXT COLLATE "C" NOT NULL,
    entity_id TEXT COLLATE "C" NOT NULL,
    parent_id TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL
);

CREATE TABLE genome_versions (
    track TEXT COLLATE "C" NOT NULL CHECK (track IN ('router_state', 'policy_pack')),
    ver BIGINT NOT NULL CHECK (ver > 0),
    label TEXT COLLATE "C" NOT NULL UNIQUE CHECK (length(label) > 0),
    sha256 TEXT COLLATE "C" NOT NULL CHECK (length(sha256) = 64 AND sha256 ~ '^[0-9a-f]*$'),
    parent_ver BIGINT CHECK (parent_ver IS NULL OR parent_ver > 0),
    created_by TEXT COLLATE "C" NOT NULL CHECK (length(created_by) > 0),
    created_by_kind TEXT COLLATE "C" NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'kernel')),
    proposal_id TEXT COLLATE "C",
    layer TEXT COLLATE "C" CHECK (layer IN ('routing', 'policy', 'audit')),
    active BOOLEAN NOT NULL,
    rolled_back_from BIGINT CHECK (rolled_back_from IS NULL OR rolled_back_from > 0),
    diff_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(diff_json::jsonb) IS NOT NULL),
    payload_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(payload_json::jsonb) = 'object'),
    created_at BIGINT NOT NULL,
    PRIMARY KEY (track, ver)
);

CREATE TABLE hosted_l3_heartbeats (
    member_id TEXT COLLATE "C" PRIMARY KEY CHECK (length(member_id) > 0),
    node_id TEXT COLLATE "C" NOT NULL CHECK (length(node_id) > 0),
    epoch BIGINT NOT NULL CHECK (epoch > 0),
    session_id TEXT COLLATE "C" NOT NULL DEFAULT '',
    started_at BIGINT,
    last_seen_at BIGINT NOT NULL,
    restart_count BIGINT NOT NULL DEFAULT 0 CHECK (restart_count >= 0),
    next_restart_at BIGINT,
    unavailable TEXT COLLATE "C" NOT NULL DEFAULT '',
    attention_kind TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (attention_kind IN ('', 'awaiting_approval', 'awaiting_input')),
    attention_since BIGINT,
    last_rotated_at BIGINT,
    context_left_pct DOUBLE PRECISION,
    context_unavailable_reason TEXT COLLATE "C" NOT NULL DEFAULT '',
    usage_json TEXT COLLATE "C",
    problem TEXT COLLATE "C" NOT NULL DEFAULT ''
);

CREATE TABLE hosted_l3_leases (
    member_id TEXT COLLATE "C" PRIMARY KEY CHECK (length(member_id) > 0),
    node_id TEXT COLLATE "C" NOT NULL,
    epoch BIGINT NOT NULL CHECK (epoch > 0),
    expires_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    mode TEXT COLLATE "C" NOT NULL CHECK (mode IN ('hosted', 'manual', 'paused')),
    runtime TEXT COLLATE "C" NOT NULL,
    instance TEXT COLLATE "C" NOT NULL,
    proof_hash TEXT COLLATE "C" NOT NULL
);

CREATE TABLE l3_heartbeats (
    principal_id TEXT COLLATE "C" PRIMARY KEY,
    owner TEXT COLLATE "C" NOT NULL CHECK (length(owner) > 0),
    last_seen_at BIGINT NOT NULL
);

CREATE TABLE l3_journals (
    member_id TEXT COLLATE "C" NOT NULL CHECK (length(member_id) > 0),
    version BIGINT NOT NULL CHECK (version > 0),
    content TEXT COLLATE "C" NOT NULL,
    ready BOOLEAN NOT NULL,
    created_at BIGINT NOT NULL,
    created_by TEXT COLLATE "C" NOT NULL CHECK (length(created_by) > 0),
    created_by_kind TEXT COLLATE "C" NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    PRIMARY KEY (member_id, version)
);

CREATE TABLE node_heartbeats (
    node_id TEXT COLLATE "C" PRIMARY KEY REFERENCES nodes(id),
    last_seen_at BIGINT NOT NULL,
    build TEXT COLLATE "C" NOT NULL DEFAULT '',
    build_changed_at BIGINT,
    instance TEXT COLLATE "C" NOT NULL DEFAULT '',
    draining BOOLEAN NOT NULL DEFAULT FALSE,
    instance_changed_at BIGINT NOT NULL DEFAULT 0,
    superseded_instance TEXT COLLATE "C" NOT NULL DEFAULT '',
    version TEXT COLLATE "C" NOT NULL DEFAULT '',
    upgrade_policy TEXT COLLATE "C" NOT NULL DEFAULT '',
    host_instance TEXT COLLATE "C" NOT NULL DEFAULT '',
    host_seen_at BIGINT,
    legacy_host BOOLEAN NOT NULL DEFAULT FALSE,
    superseded_since BIGINT,
    capacity TEXT COLLATE "C"
);

CREATE TABLE outbox (
    cursor BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    event_id TEXT COLLATE "C" NOT NULL UNIQUE REFERENCES audit_events(event_id)
);

CREATE TABLE path_claims (
    id TEXT COLLATE "C" PRIMARY KEY,
    repo_id TEXT COLLATE "C" NOT NULL REFERENCES repositories(id),
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    run_id TEXT COLLATE "C" NOT NULL REFERENCES runs(id),
    paths_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(paths_json::jsonb) = 'array'),
    claimed_at BIGINT NOT NULL,
    released_at BIGINT CHECK (released_at >= claimed_at)
);

CREATE TABLE probe_results (
    id TEXT COLLATE "C" PRIMARY KEY,
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    intent_rev BIGINT NOT NULL CHECK (intent_rev > 0),
    delivery_sha256 TEXT COLLATE "C" NOT NULL REFERENCES artifacts(sha256),
    check_id TEXT COLLATE "C" NOT NULL,
    run_id TEXT COLLATE "C" NOT NULL REFERENCES runs(id),
    evidence_sha256 TEXT COLLATE "C" NOT NULL REFERENCES artifacts(sha256),
    result TEXT COLLATE "C" NOT NULL CHECK (result IN ('pass', 'fail', 'inconclusive')),
    recorded_at BIGINT NOT NULL,
    duration_ms BIGINT,
    package_durations_json TEXT COLLATE "C",
    UNIQUE (run_id, delivery_sha256, check_id)
);

CREATE TABLE proposals (
    id TEXT COLLATE "C" PRIMARY KEY,
    track TEXT COLLATE "C" NOT NULL CHECK (track IN ('router_state', 'policy_pack')),
    layer TEXT COLLATE "C" NOT NULL CHECK (layer IN ('routing', 'policy', 'audit')),
    ladder_rung BIGINT NOT NULL CHECK (ladder_rung BETWEEN 1 AND 4),
    skip_justification TEXT COLLATE "C" NOT NULL DEFAULT '',
    title TEXT COLLATE "C" NOT NULL CHECK (length(trim(title)) > 0),
    diff_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(diff_json::jsonb) = 'object'),
    named_failures_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(named_failures_json::jsonb) = 'array'),
    replace_rule_id TEXT COLLATE "C",
    deletes_rule_id TEXT COLLATE "C",
    proposer_run_id TEXT COLLATE "C" REFERENCES runs(id),
    created_by TEXT COLLATE "C" NOT NULL CHECK (length(created_by) > 0),
    created_by_kind TEXT COLLATE "C" NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'run', 'kernel')),
    base_genome_ver BIGINT NOT NULL CHECK (base_genome_ver >= 0),
    promoted_genome_ver BIGINT CHECK (promoted_genome_ver > 0),
    replay_report_json TEXT COLLATE "C" CHECK (replay_report_json IS NULL OR (jsonb_typeof(replay_report_json::jsonb) = 'object')),
    shadow_report_json TEXT COLLATE "C" CHECK (shadow_report_json IS NULL OR (jsonb_typeof(shadow_report_json::jsonb) = 'object')),
    canary_report_json TEXT COLLATE "C" CHECK (canary_report_json IS NULL OR (jsonb_typeof(canary_report_json::jsonb) = 'object')),
    state TEXT COLLATE "C" NOT NULL CHECK (state IN ('draft', 'replaying', 'shadowing', 'canary', 'awaiting_approval', 'promoted', 'rejected', 'expired', 'rolled_back')),
    decision_reason TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL CHECK (expires_at > created_at),
    updated_at BIGINT NOT NULL CHECK (updated_at >= created_at),
    source_citation TEXT COLLATE "C" NOT NULL DEFAULT '',
    source_date BIGINT,
    CHECK (ladder_rung = 1 OR length(trim(skip_justification)) > 0)
);

CREATE TABLE run_limits (
    scope TEXT COLLATE "C" PRIMARY KEY,
    max_workers BIGINT NOT NULL CHECK (max_workers >= 0),
    set_json TEXT COLLATE "C" NOT NULL
);

CREATE TABLE shadow_observations (
    id TEXT COLLATE "C" PRIMARY KEY,
    proposal_id TEXT COLLATE "C" NOT NULL REFERENCES proposals(id),
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    baseline_run_id TEXT COLLATE "C" NOT NULL REFERENCES runs(id),
    shadow_run_id TEXT COLLATE "C" NOT NULL REFERENCES runs(id),
    baseline_first_pass BOOLEAN NOT NULL,
    shadow_first_pass BOOLEAN NOT NULL,
    baseline_cost DOUBLE PRECISION CHECK (baseline_cost >= 0),
    shadow_cost DOUBLE PRECISION CHECK (shadow_cost >= 0),
    baseline_blocking_p0_p1 BIGINT NOT NULL DEFAULT 0 CHECK (baseline_blocking_p0_p1 >= 0),
    shadow_blocking_p0_p1 BIGINT NOT NULL DEFAULT 0 CHECK (shadow_blocking_p0_p1 >= 0),
    recorded_at BIGINT NOT NULL,
    instruction_pin_deviation TEXT COLLATE "C",
    UNIQUE (proposal_id, dossier_id, baseline_run_id)
);

CREATE TABLE shard_locks (
    shard_key TEXT COLLATE "C" PRIMARY KEY CHECK (length(shard_key) > 0),
    epoch BIGINT NOT NULL CHECK (epoch >= 0),
    holder_run_id TEXT COLLATE "C" REFERENCES runs(id),
    lease_expires_at BIGINT,
    buckets BIGINT NOT NULL DEFAULT 1 CHECK (buckets >= 1),
    under_merge_since BIGINT,
    updated_at BIGINT NOT NULL,
    CHECK ((holder_run_id IS NULL) = (lease_expires_at IS NULL))
);

CREATE TABLE side_effects (
    op_id TEXT COLLATE "C" PRIMARY KEY CHECK (length(op_id) = 64 AND op_id ~ '^[0-9a-f]*$'),
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    run_id TEXT COLLATE "C" NOT NULL REFERENCES runs(id),
    lease_epoch BIGINT NOT NULL CHECK (lease_epoch > 0),
    intent_rev BIGINT NOT NULL CHECK (intent_rev > 0),
    action TEXT COLLATE "C" NOT NULL CHECK (action IN ('push', 'merge', 'deploy', 'publish', 'delete', 'message')),
    target TEXT COLLATE "C" NOT NULL CHECK (length(target) > 0),
    irreversible BOOLEAN NOT NULL,
    state TEXT COLLATE "C" NOT NULL CHECK (length(state) > 0),
    result_ref TEXT COLLATE "C",
    reason TEXT COLLATE "C",
    requested_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL CHECK (updated_at >= requested_at),
    lease_nonce_hash TEXT COLLATE "C" NOT NULL DEFAULT '',
    node_id TEXT COLLATE "C" NOT NULL DEFAULT '',
    held_predicate TEXT COLLATE "C",
    UNIQUE (dossier_id, intent_rev, action, target)
);

CREATE TABLE steers (
    id TEXT COLLATE "C" PRIMARY KEY,
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    author_id TEXT COLLATE "C" NOT NULL,
    author_kind TEXT COLLATE "C" NOT NULL CHECK (author_kind IN ('human', 'l3', 'run')),
    on_behalf_of TEXT COLLATE "C",
    source_msg_id TEXT COLLATE "C",
    kind TEXT COLLATE "C" NOT NULL CHECK (kind IN ('append_only', 'state_mutating')),
    scope TEXT COLLATE "C" NOT NULL CHECK (scope IN ('info', 'goal_acceptance', 'approach', 'priority', 'park', 'cancel', 'reactivate')),
    base_rev BIGINT CHECK (base_rev > 0),
    applied_rev BIGINT CHECK (applied_rev > base_rev),
    overrides_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(overrides_json::jsonb) = 'array'),
    payload_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(payload_json::jsonb) = 'object'),
    unsolicited BOOLEAN NOT NULL,
    ask_id TEXT COLLATE "C" REFERENCES asks(id),
    disposition TEXT COLLATE "C" NOT NULL CHECK (disposition IN ('applied', 'dissent')),
    created_at BIGINT NOT NULL,
    live BOOLEAN NOT NULL DEFAULT FALSE,
    target_run_id TEXT COLLATE "C",
    delivered_at BIGINT,
    reply TEXT COLLATE "C",
    replied_at BIGINT,
    CHECK ((scope = 'info') = (kind = 'append_only')),
    CHECK ((kind = 'state_mutating') = (base_rev IS NOT NULL)),
    CHECK ((kind = 'state_mutating' AND disposition = 'applied') = (applied_rev IS NOT NULL))
);

CREATE TABLE team_members (
    id TEXT COLLATE "C" PRIMARY KEY CHECK (length(id) > 0),
    timezone TEXT COLLATE "C" NOT NULL DEFAULT 'UTC' CHECK (length(timezone) > 0),
    deputy_id TEXT COLLATE "C",
    headless_l3 BOOLEAN NOT NULL DEFAULT FALSE,
    notification_prefs_json TEXT COLLATE "C" NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(notification_prefs_json::jsonb) = 'object'),
    authorization_prefs_json TEXT COLLATE "C" NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(authorization_prefs_json::jsonb) = 'object'),
    joined_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL CHECK (updated_at >= joined_at),
    CHECK (deputy_id IS NULL OR deputy_id <> id)
);

CREATE TABLE tokens (
    id TEXT COLLATE "C" PRIMARY KEY,
    principal_id TEXT COLLATE "C" NOT NULL CHECK (length(principal_id) > 0),
    principal_kind TEXT COLLATE "C" NOT NULL CHECK (principal_kind IN ('human', 'l3', 'run', 'node', 'viewer')),
    owner TEXT COLLATE "C" NOT NULL CHECK (length(owner) > 0),
    token_hash TEXT COLLATE "C" NOT NULL UNIQUE CHECK (length(token_hash) = 64 AND token_hash ~ '^[0-9a-f]*$'),
    scope_json TEXT COLLATE "C" NOT NULL CHECK (jsonb_typeof(scope_json::jsonb) = 'object'),
    label TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_by TEXT COLLATE "C" NOT NULL CHECK (length(created_by) > 0),
    created_by_kind TEXT COLLATE "C" NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    created_at BIGINT NOT NULL,
    expires_at BIGINT CHECK (expires_at IS NULL OR expires_at > created_at),
    revoked_at BIGINT CHECK (revoked_at IS NULL OR revoked_at >= created_at)
);

CREATE TABLE unclaimed_work (
    id TEXT COLLATE "C" PRIMARY KEY,
    observation_id TEXT COLLATE "C" NOT NULL UNIQUE REFERENCES observations(id),
    state TEXT COLLATE "C" NOT NULL CHECK (state IN ('open', 'claimed', 'expired')),
    expires_at BIGINT NOT NULL,
    claimed_dossier_id TEXT COLLATE "C" REFERENCES dossiers(id),
    resolved_at BIGINT,
    claim_actor_id TEXT COLLATE "C",
    claim_actor_kind TEXT COLLATE "C" CHECK (claim_actor_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    claim_idempotency_key TEXT COLLATE "C" CHECK (length(claim_idempotency_key) > 0),
    claim_request_sha256 TEXT COLLATE "C" CHECK (length(claim_request_sha256) = 64 AND claim_request_sha256 ~ '^[0-9a-f]*$'),
    CHECK ((state = 'claimed') = (claimed_dossier_id IS NOT NULL)),
    CHECK ((state = 'open') = (resolved_at IS NULL))
);

CREATE TABLE wake_triggers (
    id TEXT COLLATE "C" PRIMARY KEY,
    shard_key TEXT COLLATE "C" NOT NULL CHECK (length(shard_key) > 0),
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id),
    intent_rev BIGINT NOT NULL CHECK (intent_rev > 0),
    cause TEXT COLLATE "C" NOT NULL CHECK (cause IN ('acceptance_failure', 'inconclusive', 'coordination', 'review_block', 'l3_request', 'worker_stopped', 'run_silent', 'merge_conflict', 'post_merge_failure', 'upstream_changed', 'closed_findings')),
    detail TEXT COLLATE "C" NOT NULL,
    created_at BIGINT NOT NULL,
    consumed_by_run_id TEXT COLLATE "C" REFERENCES runs(id),
    consumed_at BIGINT CHECK (consumed_at >= created_at),
    CHECK ((consumed_by_run_id IS NULL) = (consumed_at IS NULL))
);

ALTER TABLE runs ADD FOREIGN KEY (shadow_proposal_id) REFERENCES proposals(id);

CREATE INDEX alert_dossiers_reverse ON alert_dossiers(dossier_id);
CREATE INDEX artifact_links_dossier ON artifact_links(dossier_id, intent_rev);
CREATE UNIQUE INDEX artifact_links_run ON artifact_links(run_id, artifact_sha256) WHERE run_id IS NOT NULL;
CREATE INDEX ask_dossiers_reverse ON ask_dossiers(dossier_id);
CREATE INDEX asks_deadline ON asks(state, deadline);
CREATE INDEX asks_group ON asks(addressee, root_cause_key) WHERE state = 'open';
CREATE INDEX audit_action_token ON audit_events(actor_id, json_extract(detail_json, '$.action.token')) WHERE json_extract(detail_json, '$.action.token') IS NOT NULL;
CREATE INDEX audit_dossier_kind ON audit_events(dossier_id, kind);
CREATE UNIQUE INDEX audit_dossier_revision ON audit_events(dossier_id, dossier_rev) WHERE dossier_rev IS NOT NULL;
CREATE UNIQUE INDEX audit_findings_active_dedupe ON audit_findings(dedupe_key) WHERE state IN ('open', 'acknowledged');
CREATE INDEX audit_findings_addressee ON audit_findings(addressee, created_at);
CREATE INDEX audit_findings_cooldown ON audit_findings(dossier_id, category, created_at);
CREATE INDEX audit_findings_dossier ON audit_findings(dossier_id, created_at);
CREATE INDEX audit_findings_shard ON audit_findings(shard_key, created_at);
CREATE INDEX audit_kind ON audit_events(kind);
CREATE INDEX audit_window ON audit_events(at, kind);
CREATE INDEX authorization_grants_grantee ON authorization_grants(grantee_id, human_id);
CREATE INDEX digests_kind_sent ON digests(kind, sent_at);
CREATE INDEX dossier_dependencies_reverse ON dossier_dependencies(depends_on_id);
CREATE INDEX eval_cases_dossier ON eval_cases(dossier_id);
CREATE INDEX eval_cases_recorded ON eval_cases(recorded_at, id);
CREATE INDEX former_handles_parent ON former_handles(kind, parent_id);
CREATE UNIQUE INDEX genome_versions_active ON genome_versions(track) WHERE active;
CREATE INDEX genome_versions_created ON genome_versions(track, created_at);
CREATE UNIQUE INDEX key_results_alias ON key_results(alias) WHERE alias IS NOT NULL;
CREATE INDEX l3_heartbeats_owner ON l3_heartbeats(owner);
CREATE UNIQUE INDEX objectives_alias ON objectives(alias) WHERE alias IS NOT NULL;
CREATE INDEX observations_window ON observations(observed_at, repo_id);
CREATE INDEX path_claims_active_repo ON path_claims(repo_id) WHERE released_at IS NULL;
CREATE INDEX path_claims_run ON path_claims(run_id) WHERE released_at IS NULL;
CREATE INDEX pools_circuit ON pools(circuit, retry_at);
CREATE INDEX pools_node_runtime ON pools(node_id, runtime);
CREATE INDEX probe_results_delivery ON probe_results(dossier_id, intent_rev, delivery_sha256);
CREATE INDEX proposals_created ON proposals(created_at);
CREATE INDEX proposals_state ON proposals(state, expires_at);
CREATE INDEX shadow_observations_proposal ON shadow_observations(proposal_id, recorded_at);
CREATE INDEX tokens_owner ON tokens(owner);
CREATE INDEX tokens_principal ON tokens(principal_id, principal_kind);
CREATE INDEX unclaimed_expiry ON unclaimed_work(state, expires_at);
CREATE UNIQUE INDEX unclaimed_work_claim_key ON unclaimed_work(claim_actor_id, claim_idempotency_key) WHERE claim_idempotency_key IS NOT NULL;
CREATE INDEX verdicts_dossier ON verdicts(dossier_id, intent_rev, artifact_sha256);
CREATE INDEX dossiers_active ON dossiers(id) WHERE state NOT IN ('confirmed', 'cancelled');
CREATE UNIQUE INDEX dossiers_alias ON dossiers(alias) WHERE alias IS NOT NULL;
CREATE INDEX dossiers_kr ON dossiers(kr_id);
CREATE INDEX dossiers_waiting ON dossiers(state, waiting_on, last_event_at);
CREATE INDEX alerts_open_group ON alerts(state, addressee, root_cause_key);
CREATE UNIQUE INDEX alerts_open_root_cause ON alerts(kind, root_cause_key) WHERE state = 'open';
CREATE INDEX side_effects_dossier ON side_effects(dossier_id, state);
CREATE INDEX side_effects_run ON side_effects(run_id);
CREATE INDEX steers_dossier_time ON steers(dossier_id, created_at, id);
CREATE INDEX steers_live_pending ON steers(dossier_id, live) WHERE live AND delivered_at IS NULL;
CREATE INDEX blind_samples_dossier ON blind_samples(dossier_id);
CREATE INDEX blind_samples_week ON blind_samples(week_key, state);
CREATE INDEX runs_active ON runs(id) WHERE ended_at IS NULL;
CREATE INDEX runs_dossier ON runs(dossier_id);
CREATE INDEX runs_lease_expiry ON runs(lease_expires_at) WHERE ended_at IS NULL AND lease_expires_at IS NOT NULL;
CREATE INDEX runs_queued ON runs(queued_at, id) WHERE ended_at IS NULL AND lease_epoch = 0;
CREATE INDEX wake_triggers_dossier ON wake_triggers(dossier_id, intent_rev);
CREATE INDEX wake_triggers_pending ON wake_triggers(shard_key, created_at) WHERE consumed_by_run_id IS NULL;

CREATE FUNCTION reject_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% rows are append-only', TG_TABLE_NAME;
END;
$$;

CREATE TRIGGER audit_events_append_only BEFORE UPDATE OR DELETE ON audit_events
    FOR EACH ROW EXECUTE FUNCTION reject_mutation();
CREATE TRIGGER outbox_no_update BEFORE UPDATE ON outbox
    FOR EACH ROW EXECUTE FUNCTION reject_mutation();

-- Every server that listens wakes its event streams.
CREATE FUNCTION notify_outbox() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NOTIFY teuet_outbox;
    RETURN NULL;
END;
$$;

CREATE TRIGGER outbox_notify AFTER INSERT ON outbox
    FOR EACH STATEMENT EXECUTE FUNCTION notify_outbox();
