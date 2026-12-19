-- 0001_baseline.sql: the complete ledger schema (SPEC §11.1), squashed from the
-- original sequence of incremental migrations (0001_init through 0035, retired
-- once every ledger in the field had migrated past them). Historical detail lives
-- in git history, not here. Migrations resume at 0002 for the next real change.

CREATE TABLE alert_dossiers (
    alert_id TEXT NOT NULL REFERENCES alerts(id),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    PRIMARY KEY (alert_id, dossier_id)
) STRICT;

CREATE TABLE "alerts" (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN (
        'credential_invalid', 'budget_warning', 'budget_stop',
        'failover', 'deadman', 'dispatch_stall', 'ready_unrunnable',
        'idle_wait', 'loop', 'delivered_unconfirmed', 'zombie', 'run_silent', 'l3_absent',
        'node_lost', 'node_flapping', 'node_duplicate', 'hosted_l3_failed'
    )),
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

CREATE TABLE artifact_links (
    id TEXT PRIMARY KEY,
    artifact_sha256 TEXT NOT NULL REFERENCES artifacts(sha256),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    intent_rev INTEGER NOT NULL CHECK (intent_rev > 0),
    run_id TEXT REFERENCES runs(id),
    observation_id TEXT UNIQUE REFERENCES observations(id),
    linked_at INTEGER NOT NULL,
    CHECK ((run_id IS NULL) <> (observation_id IS NULL))
) STRICT;

CREATE TABLE artifacts (
    sha256 TEXT PRIMARY KEY CHECK (length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    type TEXT NOT NULL CHECK (type IN (
        'plan', 'design', 'patch', 'commit', 'test_receipt', 'deploy_receipt',
        'acceptance_receipt', 'review', 'log', 'contract', 'other'
    )),
    schema_ver INTEGER NOT NULL CHECK (schema_ver > 0),
    cas_ref TEXT NOT NULL,
    size INTEGER NOT NULL CHECK (size >= 0),
    retention_class TEXT NOT NULL,
    secret_scan TEXT NOT NULL CHECK (secret_scan IN ('clean', 'redacted'))
) STRICT;

CREATE TABLE ask_dossiers (
    ask_id TEXT NOT NULL REFERENCES asks(id),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    PRIMARY KEY (ask_id, dossier_id)
) STRICT;

CREATE TABLE asks (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('authorization', 'irreversible_risk', 'product_tradeoff', 'field_acceptance')),
    addressee TEXT NOT NULL,
    root_cause_key TEXT,
    question TEXT NOT NULL,
    options_json TEXT NOT NULL CHECK (json_valid(options_json) AND json_type(options_json) = 'array'),
    deadline INTEGER NOT NULL CHECK (deadline >= opened_at),
    timeout_default TEXT NOT NULL CHECK (timeout_default IN ('park', 'route_to_deputy', 'keep_waiting', 'take_fallback')),
    tier TEXT NOT NULL CHECK (tier IN ('P0', 'P1', 'FYI')),
    state TEXT NOT NULL CHECK (state IN ('open', 'answered', 'timed_out', 'withdrawn')),
    answer_verdict_id TEXT REFERENCES verdicts(id),
    answer_option TEXT,
    opened_at INTEGER NOT NULL,
    closed_at INTEGER CHECK (closed_at >= opened_at), uniquely_human TEXT,
    CHECK ((state = 'open') = (closed_at IS NULL)),
    CHECK ((state = 'answered') = (answer_verdict_id IS NOT NULL OR answer_option IS NOT NULL))
) STRICT;

CREATE TABLE "audit_events" (
    event_id TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    entity_kind TEXT NOT NULL,
    entity_id TEXT NOT NULL,
    dossier_id TEXT,
    dossier_rev INTEGER CHECK (dossier_rev > 0),
    actor_id TEXT NOT NULL,
    actor_kind TEXT NOT NULL CHECK (actor_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    at INTEGER NOT NULL,
    detail_json TEXT NOT NULL CHECK (json_valid(detail_json) AND json_type(detail_json) = 'object'),
    CHECK (dossier_rev IS NULL OR dossier_id IS NOT NULL)
) STRICT;

CREATE TABLE audit_findings (
    id TEXT PRIMARY KEY,
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    category TEXT NOT NULL CHECK (category IN ('intent_deviation', 'over_building', 'misprioritization')),
    severity TEXT NOT NULL CHECK (severity IN ('P0', 'P1', 'P2')),
    evidence_refs_json TEXT NOT NULL CHECK (
        json_valid(evidence_refs_json) AND json_type(evidence_refs_json) = 'array' AND json_array_length(evidence_refs_json) > 0
    ),
    evidence_hash TEXT NOT NULL CHECK (length(evidence_hash) = 64 AND evidence_hash NOT GLOB '*[^0-9a-f]*'),
    dedupe_key TEXT NOT NULL CHECK (length(dedupe_key) > 0),
    recommended_action TEXT NOT NULL CHECK (length(trim(recommended_action)) > 0),
    scope TEXT NOT NULL,
    addressee TEXT NOT NULL CHECK (length(addressee) > 0),
    shard_key TEXT NOT NULL,
    auditor_run_id TEXT NOT NULL REFERENCES runs(id),
    policy_pack_ver TEXT NOT NULL CHECK (length(policy_pack_ver) > 0),
    state TEXT NOT NULL CHECK (state IN ('open', 'acknowledged', 'acted', 'dismissed', 'expired')),
    held_from_digest INTEGER NOT NULL DEFAULT 0 CHECK (held_from_digest IN (0, 1)),
    decision_by_id TEXT,
    decision_by_kind TEXT CHECK (decision_by_kind IN ('human', 'l3', 'kernel')),
    dismissal_source TEXT CHECK (dismissal_source IN ('l3_provisional', 'human_verbatim')),
    source_msg_id TEXT,
    quote TEXT,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL CHECK (expires_at > created_at),
    decided_at INTEGER CHECK (decided_at >= created_at),
    CHECK ((decision_by_id IS NULL) = (decision_by_kind IS NULL)),
    CHECK ((state IN ('open', 'acknowledged')) = (decided_at IS NULL)),
    CHECK (dismissal_source IS NULL OR state = 'dismissed'),
    CHECK (dismissal_source <> 'human_verbatim' OR decision_by_kind = 'human' OR (source_msg_id IS NOT NULL AND quote IS NOT NULL))
) STRICT;

CREATE TABLE authorization_grants (
    id TEXT PRIMARY KEY,
    human_id TEXT NOT NULL CHECK (length(human_id) > 0),
    grantee_id TEXT NOT NULL CHECK (length(grantee_id) > 0),
    scope TEXT NOT NULL CHECK (length(trim(scope)) > 0),
    repos_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(repos_json) AND json_type(repos_json) = 'array'),
    created_at INTEGER NOT NULL,
    expires_at INTEGER CHECK (expires_at IS NULL OR expires_at > created_at),
    revoked_at INTEGER CHECK (revoked_at IS NULL OR revoked_at >= created_at)
) STRICT;

CREATE TABLE blind_samples (
    id TEXT PRIMARY KEY,
    week_key TEXT NOT NULL CHECK (length(week_key) > 0),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    state TEXT NOT NULL CHECK (state IN ('open', 'reviewed_clean', 'missed_drift')),
    missed_category TEXT CHECK (missed_category IN ('intent_deviation', 'over_building', 'misprioritization')),
    notes TEXT NOT NULL DEFAULT '',
    evidence_refs_json TEXT NOT NULL CHECK (json_valid(evidence_refs_json) AND json_type(evidence_refs_json) = 'array'),
    reviewer_id TEXT,
    reviewer_kind TEXT CHECK (reviewer_kind IN ('human', 'run')),
    selected_at INTEGER NOT NULL,
    reviewed_at INTEGER CHECK (reviewed_at >= selected_at),
    UNIQUE (week_key, dossier_id),
    CHECK ((reviewer_id IS NULL) = (reviewer_kind IS NULL)),
    CHECK ((state = 'open') = (reviewed_at IS NULL)),
    CHECK ((state = 'missed_drift') = (missed_category IS NOT NULL))
) STRICT;

CREATE TABLE budget_policies (
    scope TEXT PRIMARY KEY CHECK (length(scope) > 0),
    daily_cap_usd REAL NOT NULL CHECK (daily_cap_usd > 0),
    default_run_cap REAL CHECK (default_run_cap >= 0),
    default_dossier_cap REAL CHECK (default_dossier_cap >= 0),
    updated_by TEXT NOT NULL CHECK (length(updated_by) > 0),
    updated_by_kind TEXT NOT NULL CHECK (updated_by_kind IN ('human')),
    updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE "digests" (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('daily', 'p1_batch', 'relayed_daily')),
    addressee TEXT NOT NULL CHECK (length(addressee) > 0),
    period_key TEXT NOT NULL CHECK (length(period_key) > 0),
    item_count INTEGER NOT NULL CHECK (item_count >= 0),
    delivered INTEGER NOT NULL CHECK (delivered IN (0, 1)),
    unavailable TEXT,
    sent_at INTEGER NOT NULL,
    UNIQUE (kind, addressee, period_key)
) STRICT;

CREATE TABLE dossier_dependencies (
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    depends_on_id TEXT NOT NULL,
    PRIMARY KEY (dossier_id, depends_on_id),
    CHECK (dossier_id <> depends_on_id)
) STRICT;

CREATE TABLE dossiers (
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
    waiting_on TEXT NOT NULL CHECK (waiting_on IN ('none', 'deps', 'node', 'quota', 'budget', 'l2', 'l3', 'human')),
    attempts_json TEXT NOT NULL CHECK (json_valid(attempts_json) AND json_type(attempts_json) = 'array'),
    rework_count INTEGER NOT NULL CHECK (rework_count >= 0),
    policy_pack_ver TEXT NOT NULL,
    tokens_cap INTEGER CHECK (tokens_cap >= 0),
    cost_cap REAL CHECK (cost_cap >= 0),
    wall_cap INTEGER CHECK (wall_cap >= 0),
    park_kind TEXT CHECK (park_kind IN ('steer', 'ask_timeout', 'inactivity', 'budget')),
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

CREATE TABLE eval_cases (
    id TEXT PRIMARY KEY,
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    source TEXT NOT NULL CHECK (source IN ('correction', 'escaped_defect', 'blind_sample')),
    category TEXT NOT NULL CHECK (category IN ('intent_deviation', 'over_building', 'misprioritization', 'execution_defect')),
    expected_finding INTEGER NOT NULL CHECK (expected_finding IN (0, 1)),
    evidence_refs_json TEXT NOT NULL CHECK (json_valid(evidence_refs_json) AND json_type(evidence_refs_json) = 'array'),
    description TEXT NOT NULL CHECK (length(trim(description)) > 0),
    pattern_tags_json TEXT NOT NULL CHECK (json_valid(pattern_tags_json) AND json_type(pattern_tags_json) = 'array'),
    recorded_at INTEGER NOT NULL,
    curated_by TEXT NOT NULL CHECK (length(curated_by) > 0),
    curated_by_kind TEXT NOT NULL CHECK (curated_by_kind IN ('human')),
    created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE experiment_assignments (
    experiment_id TEXT NOT NULL REFERENCES experiments(id),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    cluster_key TEXT NOT NULL CHECK (length(cluster_key) > 0),
    stratum TEXT NOT NULL,
    arm TEXT NOT NULL CHECK (arm IN ('control', 'treatment')),
    assigned_policy_ver TEXT NOT NULL CHECK (length(assigned_policy_ver) > 0),
    pool_id TEXT REFERENCES pools(id),
    assigned_at INTEGER NOT NULL,
    pin_deviations INTEGER NOT NULL DEFAULT 0 CHECK (pin_deviations >= 0),
    PRIMARY KEY (experiment_id, dossier_id)
) STRICT;

CREATE TABLE experiments (
    id TEXT PRIMARY KEY,
    proposal_id TEXT NOT NULL REFERENCES proposals(id),
    layer TEXT NOT NULL CHECK (layer IN ('routing', 'policy', 'audit')),
    state TEXT NOT NULL CHECK (state IN ('active', 'passed', 'failed', 'stopped', 'cancelled')),
    control_ver TEXT NOT NULL CHECK (length(control_ver) > 0),
    treatment_ver TEXT NOT NULL CHECK (length(treatment_ver) > 0),
    frozen_metric_def_ver INTEGER NOT NULL CHECK (frozen_metric_def_ver > 0),
    frozen_opposing_ver TEXT NOT NULL,
    canary_share REAL NOT NULL CHECK (canary_share > 0 AND canary_share <= 0.5),
    min_meaningful_effect REAL NOT NULL CHECK (min_meaningful_effect > 0),
    observation_window_ns INTEGER NOT NULL CHECK (observation_window_ns > 0),
    stop_loss_line REAL NOT NULL CHECK (stop_loss_line > 0),
    defect_margin_pp REAL NOT NULL CHECK (defect_margin_pp > 0),
    correction_margin_rel REAL NOT NULL CHECK (correction_margin_rel > 0),
    alpha REAL NOT NULL CHECK (alpha > 0 AND alpha < 0.5),
    started_at INTEGER NOT NULL,
    window_ends_at INTEGER NOT NULL CHECK (window_ends_at > started_at),
    ended_at INTEGER CHECK (ended_at >= started_at),
    stop_reason TEXT NOT NULL DEFAULT '',
    CHECK ((state = 'active') = (ended_at IS NULL))
) STRICT;

CREATE TABLE former_handles (
    handle TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    entity_id TEXT NOT NULL,
    parent_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL
);

CREATE TABLE genome_versions (
    track TEXT NOT NULL CHECK (track IN ('router_state', 'policy_pack')),
    ver INTEGER NOT NULL CHECK (ver > 0),
    label TEXT NOT NULL UNIQUE CHECK (length(label) > 0),
    sha256 TEXT NOT NULL CHECK (length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    parent_ver INTEGER CHECK (parent_ver IS NULL OR parent_ver > 0),
    created_by TEXT NOT NULL CHECK (length(created_by) > 0),
    created_by_kind TEXT NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'kernel')),
    proposal_id TEXT,
    layer TEXT CHECK (layer IN ('routing', 'policy', 'audit')),
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    rolled_back_from INTEGER CHECK (rolled_back_from IS NULL OR rolled_back_from > 0),
    diff_json TEXT NOT NULL CHECK (json_valid(diff_json)),
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json) AND json_type(payload_json) = 'object'),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (track, ver)
) STRICT;

CREATE TABLE hosted_l3_heartbeats (
    member_id TEXT PRIMARY KEY CHECK (length(member_id) > 0),
    node_id TEXT NOT NULL CHECK (length(node_id) > 0),
    epoch INTEGER NOT NULL CHECK (epoch > 0),
    session_id TEXT NOT NULL DEFAULT '',
    started_at INTEGER,
    last_seen_at INTEGER NOT NULL,
    restart_count INTEGER NOT NULL DEFAULT 0 CHECK (restart_count >= 0),
    next_restart_at INTEGER,
    unavailable TEXT NOT NULL DEFAULT ''
, attention_kind TEXT NOT NULL DEFAULT ''
        CHECK (attention_kind IN ('', 'awaiting_approval', 'awaiting_input')), attention_since INTEGER) STRICT;

CREATE TABLE hosted_l3_leases (
    member_id TEXT PRIMARY KEY CHECK (length(member_id) > 0),
    node_id TEXT NOT NULL CHECK (length(node_id) > 0),
    epoch INTEGER NOT NULL CHECK (epoch > 0),
    expires_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE key_results (
    id TEXT PRIMARY KEY,
    objective_id TEXT NOT NULL REFERENCES objectives(id),
    title TEXT NOT NULL,
    paused INTEGER NOT NULL CHECK (paused IN (0, 1)),
    created_by TEXT NOT NULL,
    created_at INTEGER NOT NULL
, created_by_kind TEXT NOT NULL DEFAULT 'human'
    CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')), ordinal INTEGER NOT NULL DEFAULT 0, handle TEXT NOT NULL DEFAULT '', alias TEXT, closed INTEGER NOT NULL DEFAULT 0 CHECK (closed IN (0, 1)), closed_at INTEGER) STRICT;

CREATE TABLE l3_heartbeats (
    principal_id TEXT PRIMARY KEY,
    owner TEXT NOT NULL CHECK (length(owner) > 0),
    last_seen_at INTEGER NOT NULL
) STRICT;

CREATE TABLE node_heartbeats (
    node_id TEXT PRIMARY KEY REFERENCES nodes(id),
    last_seen_at INTEGER NOT NULL
, build TEXT NOT NULL DEFAULT '', build_changed_at INTEGER, instance TEXT NOT NULL DEFAULT '', draining INTEGER NOT NULL DEFAULT 0 CHECK (draining IN (0, 1)), instance_changed_at INTEGER NOT NULL DEFAULT 0, superseded_instance TEXT NOT NULL DEFAULT '') STRICT;

CREATE TABLE nodes (
    id TEXT PRIMARY KEY,
    rev INTEGER NOT NULL CHECK (rev > 0),
    owner TEXT NOT NULL CHECK (length(owner) > 0),
    token_hash TEXT NOT NULL UNIQUE CHECK (length(token_hash) = 64 AND token_hash NOT GLOB '*[^0-9a-f]*'),
    accept_from_json TEXT NOT NULL CHECK (json_valid(accept_from_json) AND json_type(accept_from_json) = 'array'),
    repos_json TEXT NOT NULL CHECK (json_valid(repos_json) AND json_type(repos_json) = 'array'),
    runtimes_json TEXT NOT NULL CHECK (json_valid(runtimes_json) AND json_type(runtimes_json) = 'array'),
    capabilities_json TEXT NOT NULL CHECK (json_valid(capabilities_json) AND json_type(capabilities_json) = 'array'),
    quota_sharing TEXT NOT NULL DEFAULT 'own_only' CHECK (quota_sharing IN ('own_only', 'team_pool')),
    registered_at INTEGER NOT NULL,
    lost_at INTEGER CHECK (lost_at >= registered_at)
) STRICT;

CREATE TABLE objectives (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    priority INTEGER NOT NULL CHECK (priority >= 0),
    created_by TEXT NOT NULL,
    created_at INTEGER NOT NULL
, created_by_kind TEXT NOT NULL DEFAULT 'human'
    CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')), emergency INTEGER NOT NULL DEFAULT 0 CHECK (emergency IN (0, 1)), ordinal INTEGER NOT NULL DEFAULT 0, handle TEXT NOT NULL DEFAULT '', alias TEXT, closed INTEGER NOT NULL DEFAULT 0 CHECK (closed IN (0, 1))) STRICT;

CREATE TABLE observations (
    id TEXT PRIMARY KEY,
    repo_id TEXT NOT NULL REFERENCES repositories(id),
    git_oid TEXT NOT NULL CHECK (length(git_oid) IN (40, 64) AND git_oid NOT GLOB '*[^0-9a-f]*'),
    artifact_sha256 TEXT NOT NULL REFERENCES artifacts(sha256),
    auto_linked_dossier_id TEXT REFERENCES dossiers(id),
    observed_at INTEGER NOT NULL, ref TEXT, baseline INTEGER NOT NULL DEFAULT 0 CHECK (baseline IN (0, 1)),
    UNIQUE (repo_id, git_oid)
) STRICT;

CREATE TABLE outbox (
    cursor INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id TEXT NOT NULL UNIQUE REFERENCES audit_events(event_id)
) STRICT;

CREATE TABLE path_claims (
    id TEXT PRIMARY KEY,
    repo_id TEXT NOT NULL REFERENCES repositories(id),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    run_id TEXT NOT NULL REFERENCES runs(id),
    paths_json TEXT NOT NULL CHECK (json_valid(paths_json) AND json_type(paths_json) = 'array'),
    claimed_at INTEGER NOT NULL,
    released_at INTEGER CHECK (released_at >= claimed_at)
) STRICT;

CREATE TABLE pools (
    id TEXT PRIMARY KEY,
    node_id TEXT NOT NULL REFERENCES nodes(id),
    runtime TEXT NOT NULL CHECK (length(runtime) > 0),
    models_json TEXT NOT NULL CHECK (json_valid(models_json) AND json_type(models_json) = 'array'),
    allowed_repos_json TEXT NOT NULL CHECK (json_valid(allowed_repos_json) AND json_type(allowed_repos_json) = 'array'),
    circuit TEXT NOT NULL CHECK (circuit IN ('closed', 'open')),
    incident_id TEXT,
    retry_at INTEGER,
    remaining_units_json TEXT NOT NULL CHECK (json_valid(remaining_units_json) AND json_type(remaining_units_json) = 'object'),
    remaining_fraction_json TEXT NOT NULL CHECK (json_valid(remaining_fraction_json) AND json_type(remaining_fraction_json) = 'object'),
    last_probe_at INTEGER,
    probe_ok INTEGER CHECK (probe_ok IN (0, 1)),
    updated_at INTEGER NOT NULL, unavailable TEXT NOT NULL DEFAULT '', model_capabilities_json TEXT NOT NULL DEFAULT '[]'
    CHECK (json_valid(model_capabilities_json) AND json_type(model_capabilities_json) = 'array'),
    CHECK ((last_probe_at IS NULL) = (probe_ok IS NULL))
) STRICT;

CREATE TABLE probe_results (
    id TEXT PRIMARY KEY,
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    intent_rev INTEGER NOT NULL CHECK (intent_rev > 0),
    delivery_sha256 TEXT NOT NULL REFERENCES artifacts(sha256),
    check_id TEXT NOT NULL,
    run_id TEXT NOT NULL REFERENCES runs(id),
    evidence_sha256 TEXT NOT NULL REFERENCES artifacts(sha256),
    result TEXT NOT NULL CHECK (result IN ('pass', 'fail', 'inconclusive')),
    recorded_at INTEGER NOT NULL,
    UNIQUE (run_id, delivery_sha256, check_id)
) STRICT;

CREATE TABLE proposals (
    id TEXT PRIMARY KEY,
    track TEXT NOT NULL CHECK (track IN ('router_state', 'policy_pack')),
    layer TEXT NOT NULL CHECK (layer IN ('routing', 'policy', 'audit')),
    ladder_rung INTEGER NOT NULL CHECK (ladder_rung BETWEEN 1 AND 4),
    skip_justification TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL CHECK (length(trim(title)) > 0),
    diff_json TEXT NOT NULL CHECK (json_valid(diff_json) AND json_type(diff_json) = 'object'),
    named_failures_json TEXT NOT NULL CHECK (json_valid(named_failures_json) AND json_type(named_failures_json) = 'array'),
    replace_rule_id TEXT,
    deletes_rule_id TEXT,
    proposer_run_id TEXT REFERENCES runs(id),
    created_by TEXT NOT NULL CHECK (length(created_by) > 0),
    created_by_kind TEXT NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'run', 'kernel')),
    base_genome_ver INTEGER NOT NULL CHECK (base_genome_ver >= 0),
    promoted_genome_ver INTEGER CHECK (promoted_genome_ver > 0),
    replay_report_json TEXT CHECK (replay_report_json IS NULL OR (json_valid(replay_report_json) AND json_type(replay_report_json) = 'object')),
    shadow_report_json TEXT CHECK (shadow_report_json IS NULL OR (json_valid(shadow_report_json) AND json_type(shadow_report_json) = 'object')),
    canary_report_json TEXT CHECK (canary_report_json IS NULL OR (json_valid(canary_report_json) AND json_type(canary_report_json) = 'object')),
    state TEXT NOT NULL CHECK (state IN (
        'draft', 'replaying', 'shadowing', 'canary', 'awaiting_approval',
        'promoted', 'rejected', 'expired', 'rolled_back'
    )),
    decision_reason TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL CHECK (expires_at > created_at),
    updated_at INTEGER NOT NULL CHECK (updated_at >= created_at),
    CHECK (ladder_rung = 1 OR length(trim(skip_justification)) > 0)
) STRICT;

CREATE TABLE repositories (
    id TEXT PRIMARY KEY,
    root TEXT NOT NULL UNIQUE,
    rev INTEGER NOT NULL CHECK (rev > 0),
    ref_tips_json TEXT NOT NULL CHECK (json_valid(ref_tips_json) AND json_type(ref_tips_json) = 'array'),
    bindings_json TEXT NOT NULL CHECK (json_valid(bindings_json) AND json_type(bindings_json) = 'array'),
    registered_at INTEGER NOT NULL,
    last_scan_at INTEGER CHECK (last_scan_at >= registered_at)
, retro_since INTEGER) STRICT;

CREATE TABLE "runs" (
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
    started_at INTEGER NOT NULL,
    ended_at INTEGER CHECK (ended_at >= started_at),
    outcome TEXT CHECK (outcome IN ('succeeded', 'failed', 'cancelled', 'lease_lost', 'outcome_unknown')),
    failover_from TEXT REFERENCES "runs"(id),
    provenance TEXT CHECK (provenance IN ('audit', 'steer', 'rework', 'scheduled')), shadow_proposal_id TEXT REFERENCES proposals(id), shadow_of_run_id TEXT REFERENCES runs(id), trigger_kind TEXT CHECK (
    trigger_kind IS NULL OR trigger_kind IN (
        'second_rework', 'budget_50', 'delivered', 'random_sample', 'signal_cluster', 'shadow'
    )
), lease_nonce_hash TEXT NOT NULL DEFAULT '', effort TEXT NOT NULL DEFAULT '', last_event_at INTEGER, resume_node_id TEXT, resume_run_id TEXT, resume_brief_delta TEXT,
    CHECK (lease_epoch > 0 OR node_id = ''),
    CHECK (lease_epoch = 0 OR length(node_id) > 0 OR outcome IS NOT NULL),
    CHECK (lease_expires_at IS NULL OR lease_epoch > 0),
    CHECK ((outcome IS NULL) = (ended_at IS NULL)),
    CHECK ((cost IS NULL) = (cost_basis IS NULL)),
    CHECK (role NOT IN ('verifier', 'merge') OR model IS NULL),
    CHECK (dossier_id IS NOT NULL OR role IN ('coordinator', 'auditor', 'proposer', 'merge')),
    CHECK (dossier_id IS NULL OR intent_rev > 0)
) STRICT;

CREATE TABLE shadow_observations (
    id TEXT PRIMARY KEY,
    proposal_id TEXT NOT NULL REFERENCES proposals(id),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    baseline_run_id TEXT NOT NULL REFERENCES runs(id),
    shadow_run_id TEXT NOT NULL REFERENCES runs(id),
    baseline_first_pass INTEGER NOT NULL CHECK (baseline_first_pass IN (0, 1)),
    shadow_first_pass INTEGER NOT NULL CHECK (shadow_first_pass IN (0, 1)),
    baseline_cost REAL CHECK (baseline_cost >= 0),
    shadow_cost REAL CHECK (shadow_cost >= 0),
    baseline_blocking_p0_p1 INTEGER NOT NULL DEFAULT 0 CHECK (baseline_blocking_p0_p1 >= 0),
    shadow_blocking_p0_p1 INTEGER NOT NULL DEFAULT 0 CHECK (shadow_blocking_p0_p1 >= 0),
    recorded_at INTEGER NOT NULL,
    UNIQUE (proposal_id, dossier_id, baseline_run_id)
) STRICT;

CREATE TABLE shard_locks (
    shard_key TEXT PRIMARY KEY CHECK (length(shard_key) > 0),
    epoch INTEGER NOT NULL CHECK (epoch >= 0),
    holder_run_id TEXT REFERENCES runs(id),
    lease_expires_at INTEGER,
    buckets INTEGER NOT NULL DEFAULT 1 CHECK (buckets >= 1),
    under_merge_since INTEGER,
    updated_at INTEGER NOT NULL,
    CHECK ((holder_run_id IS NULL) = (lease_expires_at IS NULL))
) STRICT;

CREATE TABLE side_effects (
    op_id TEXT PRIMARY KEY CHECK (length(op_id) = 64 AND op_id NOT GLOB '*[^0-9a-f]*'),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    run_id TEXT NOT NULL REFERENCES runs(id),
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch > 0),
    intent_rev INTEGER NOT NULL CHECK (intent_rev > 0),
    action TEXT NOT NULL CHECK (action IN ('push', 'merge', 'deploy', 'publish', 'delete', 'message')),
    target TEXT NOT NULL CHECK (length(target) > 0),
    irreversible INTEGER NOT NULL CHECK (irreversible IN (0, 1)),
    state TEXT NOT NULL CHECK (state IN ('requested', 'fence_rejected', 'committed', 'outcome_unknown')),
    result_ref TEXT,
    reason TEXT,
    requested_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL CHECK (updated_at >= requested_at), lease_nonce_hash TEXT NOT NULL DEFAULT '', node_id TEXT NOT NULL DEFAULT '', held_predicate TEXT,
    UNIQUE (dossier_id, intent_rev, action, target)
) STRICT;

CREATE TABLE steer_conflicts (
    id TEXT PRIMARY KEY,
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    owner TEXT NOT NULL,
    previous_steer_id TEXT NOT NULL REFERENCES steers(id),
    challenging_steer_id TEXT NOT NULL REFERENCES steers(id),
    effective_steer_id TEXT NOT NULL REFERENCES steers(id),
    resolution_steer_id TEXT REFERENCES steers(id),
    resolution_verdict_id TEXT REFERENCES verdicts(id),
    opened_at INTEGER NOT NULL,
    resolved_at INTEGER CHECK (resolved_at >= opened_at),
    CHECK (previous_steer_id <> challenging_steer_id),
    CHECK (resolution_steer_id IS NULL OR resolution_verdict_id IS NULL),
    CHECK (resolved_at IS NOT NULL OR (resolution_steer_id IS NULL AND resolution_verdict_id IS NULL))
) STRICT;

CREATE TABLE steers (
    id TEXT PRIMARY KEY,
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    author_id TEXT NOT NULL,
    author_kind TEXT NOT NULL CHECK (author_kind IN ('human', 'l3')),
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

CREATE TABLE team_members (
    id TEXT PRIMARY KEY CHECK (length(id) > 0),
    timezone TEXT NOT NULL DEFAULT 'UTC' CHECK (length(timezone) > 0),
    deputy_id TEXT,
    headless_l3 INTEGER NOT NULL DEFAULT 0 CHECK (headless_l3 IN (0, 1)),
    notification_prefs_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(notification_prefs_json) AND json_type(notification_prefs_json) = 'object'),
    authorization_prefs_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(authorization_prefs_json) AND json_type(authorization_prefs_json) = 'object'),
    joined_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL CHECK (updated_at >= joined_at),
    CHECK (deputy_id IS NULL OR deputy_id <> id)
) STRICT;

CREATE TABLE "tokens" (
    id TEXT PRIMARY KEY,
    principal_id TEXT NOT NULL CHECK (length(principal_id) > 0),
    principal_kind TEXT NOT NULL CHECK (principal_kind IN ('human', 'l3', 'run', 'node', 'viewer')),
    owner TEXT NOT NULL CHECK (length(owner) > 0),
    token_hash TEXT NOT NULL UNIQUE CHECK (length(token_hash) = 64 AND token_hash NOT GLOB '*[^0-9a-f]*'),
    scope_json TEXT NOT NULL CHECK (json_valid(scope_json) AND json_type(scope_json) = 'object'),
    label TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL CHECK (length(created_by) > 0),
    created_by_kind TEXT NOT NULL CHECK (created_by_kind IN ('human', 'l3', 'run', 'node', 'kernel')),
    created_at INTEGER NOT NULL,
    expires_at INTEGER CHECK (expires_at IS NULL OR expires_at > created_at),
    revoked_at INTEGER CHECK (revoked_at IS NULL OR revoked_at >= created_at)
) STRICT;

CREATE TABLE unclaimed_work (
    id TEXT PRIMARY KEY,
    observation_id TEXT NOT NULL UNIQUE REFERENCES observations(id),
    state TEXT NOT NULL CHECK (state IN ('open', 'claimed', 'expired')),
    expires_at INTEGER NOT NULL,
    claimed_dossier_id TEXT REFERENCES dossiers(id),
    resolved_at INTEGER, claim_actor_id TEXT, claim_actor_kind TEXT
    CHECK (claim_actor_kind IN ('human', 'l3', 'run', 'node', 'kernel')), claim_idempotency_key TEXT
    CHECK (length(claim_idempotency_key) > 0), claim_request_sha256 TEXT
    CHECK (length(claim_request_sha256) = 64 AND claim_request_sha256 NOT GLOB '*[^0-9a-f]*'),
    CHECK ((state = 'claimed') = (claimed_dossier_id IS NOT NULL)),
    CHECK ((state = 'open') = (resolved_at IS NULL))
) STRICT;

CREATE TABLE verdicts (
    id TEXT PRIMARY KEY,
    artifact_sha256 TEXT NOT NULL REFERENCES artifacts(sha256),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    intent_rev INTEGER NOT NULL CHECK (intent_rev > 0),
    decision TEXT NOT NULL CHECK (decision IN ('approve', 'reject', 'modify')),
    severity TEXT CHECK (severity IN ('P0', 'P1', 'P2', 'P3')),
    reason TEXT NOT NULL,
    production_scenario TEXT,
    provenance TEXT NOT NULL CHECK (provenance IN ('human', 'human-relayed', 'l3-delegated', 'agent')),
    principal_id TEXT NOT NULL,
    principal_kind TEXT NOT NULL CHECK (principal_kind IN ('human', 'l3', 'run')),
    on_behalf_of TEXT,
    source_msg_id TEXT,
    quote TEXT,
    grant_ref TEXT,
    spot_checked INTEGER NOT NULL CHECK (spot_checked IN (0, 1)),
    denied_at INTEGER,
    unsolicited INTEGER NOT NULL CHECK (unsolicited IN (0, 1)),
    idempotency_key TEXT NOT NULL CHECK (length(idempotency_key) > 0),
    created_at INTEGER NOT NULL,
    UNIQUE (principal_id, idempotency_key),
    CHECK (provenance <> 'human' OR principal_kind = 'human'),
    CHECK (provenance <> 'agent' OR principal_kind = 'run'),
    CHECK (provenance <> 'l3-delegated' OR (principal_kind = 'l3' AND grant_ref IS NOT NULL)),
    CHECK (provenance <> 'human-relayed' OR (
        principal_kind = 'l3' AND on_behalf_of IS NOT NULL AND source_msg_id IS NOT NULL AND quote IS NOT NULL
    ))
) STRICT;

CREATE TABLE wake_triggers (
    id TEXT PRIMARY KEY,
    shard_key TEXT NOT NULL CHECK (length(shard_key) > 0),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    intent_rev INTEGER NOT NULL CHECK (intent_rev > 0),
    cause TEXT NOT NULL CHECK (cause IN (
        'acceptance_failure', 'inconclusive', 'coordination', 'review_block', 'l3_request'
    )),
    detail TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    consumed_by_run_id TEXT REFERENCES runs(id),
    consumed_at INTEGER CHECK (consumed_at >= created_at),
    CHECK ((consumed_by_run_id IS NULL) = (consumed_at IS NULL))
) STRICT;

CREATE INDEX alert_dossiers_reverse ON alert_dossiers(dossier_id);

CREATE INDEX alerts_open_group ON alerts(state, addressee, root_cause_key);

CREATE UNIQUE INDEX alerts_open_root_cause ON alerts(kind, root_cause_key) WHERE state = 'open';

CREATE INDEX artifact_links_dossier ON artifact_links(dossier_id, intent_rev);

CREATE UNIQUE INDEX artifact_links_run ON artifact_links(run_id, artifact_sha256) WHERE run_id IS NOT NULL;

CREATE INDEX ask_dossiers_reverse ON ask_dossiers(dossier_id);

CREATE INDEX asks_deadline ON asks(state, deadline);

CREATE INDEX asks_group ON asks(addressee, root_cause_key) WHERE state = 'open';

CREATE INDEX audit_action_token ON audit_events(actor_id, json_extract(detail_json, '$.action.token'))
    WHERE json_extract(detail_json, '$.action.token') IS NOT NULL;

CREATE INDEX audit_dossier_kind ON audit_events(dossier_id, kind);

CREATE UNIQUE INDEX audit_dossier_revision ON audit_events(dossier_id, dossier_rev) WHERE dossier_rev IS NOT NULL;

CREATE TRIGGER audit_events_no_delete BEFORE DELETE ON audit_events BEGIN
    SELECT RAISE(ABORT, 'audit events are append-only');
END;

CREATE TRIGGER audit_events_no_update BEFORE UPDATE ON audit_events BEGIN
    SELECT RAISE(ABORT, 'audit events are append-only');
END;

CREATE UNIQUE INDEX audit_findings_active_dedupe ON audit_findings(dedupe_key) WHERE state IN ('open', 'acknowledged');

CREATE INDEX audit_findings_addressee ON audit_findings(addressee, created_at);

CREATE INDEX audit_findings_cooldown ON audit_findings(dossier_id, category, created_at);

CREATE INDEX audit_findings_dossier ON audit_findings(dossier_id, created_at);

CREATE INDEX audit_findings_expiry ON audit_findings(state, expires_at);

CREATE INDEX audit_findings_shard ON audit_findings(shard_key, created_at);

CREATE INDEX audit_kind ON audit_events(kind);

CREATE INDEX audit_window ON audit_events(at, kind);

CREATE INDEX authorization_grants_grantee ON authorization_grants(grantee_id, human_id);

CREATE INDEX blind_samples_dossier ON blind_samples(dossier_id);

CREATE INDEX blind_samples_week ON blind_samples(week_key, state);

CREATE INDEX digests_kind_sent ON digests(kind, sent_at);

CREATE INDEX dossier_dependencies_reverse ON dossier_dependencies(depends_on_id);

CREATE INDEX dossiers_active ON dossiers(id) WHERE state NOT IN ('confirmed', 'cancelled');

CREATE UNIQUE INDEX dossiers_alias ON dossiers(alias) WHERE alias IS NOT NULL;

CREATE INDEX dossiers_kr ON dossiers(kr_id);

CREATE INDEX dossiers_waiting ON dossiers(state, waiting_on, last_event_at);

CREATE INDEX eval_cases_dossier ON eval_cases(dossier_id);

CREATE INDEX eval_cases_recorded ON eval_cases(recorded_at, id);

CREATE INDEX experiment_assignments_dossier ON experiment_assignments(dossier_id);

CREATE UNIQUE INDEX experiments_active_layer ON experiments(layer) WHERE state = 'active';

CREATE INDEX experiments_proposal ON experiments(proposal_id);

CREATE INDEX former_handles_parent ON former_handles(kind, parent_id);

CREATE UNIQUE INDEX genome_versions_active ON genome_versions(track) WHERE active = 1;

CREATE INDEX genome_versions_created ON genome_versions(track, created_at);

CREATE UNIQUE INDEX key_results_alias ON key_results(alias) WHERE alias IS NOT NULL;

CREATE INDEX l3_heartbeats_owner ON l3_heartbeats(owner);

CREATE UNIQUE INDEX objectives_alias ON objectives(alias) WHERE alias IS NOT NULL;

CREATE INDEX observations_window ON observations(observed_at, repo_id);

CREATE TRIGGER outbox_no_update BEFORE UPDATE ON outbox BEGIN
    SELECT RAISE(ABORT, 'outbox rows are append-only');
END;

CREATE INDEX path_claims_active_repo ON path_claims(repo_id) WHERE released_at IS NULL;

CREATE INDEX path_claims_run ON path_claims(run_id) WHERE released_at IS NULL;

CREATE INDEX pools_circuit ON pools(circuit, retry_at);

CREATE INDEX pools_node_runtime ON pools(node_id, runtime);

CREATE INDEX probe_results_delivery ON probe_results(dossier_id, intent_rev, delivery_sha256);

CREATE INDEX proposals_created ON proposals(created_at);

CREATE INDEX proposals_state ON proposals(state, expires_at);

CREATE INDEX runs_active ON runs(id) WHERE ended_at IS NULL;

CREATE INDEX runs_dossier ON runs(dossier_id);

CREATE INDEX runs_lease_expiry ON runs(lease_expires_at) WHERE ended_at IS NULL AND lease_expires_at IS NOT NULL;

CREATE INDEX runs_queued ON runs(started_at, id) WHERE ended_at IS NULL AND lease_epoch = 0;

CREATE INDEX shadow_observations_proposal ON shadow_observations(proposal_id, recorded_at);

CREATE INDEX side_effects_dossier ON side_effects(dossier_id, state);

CREATE INDEX side_effects_run ON side_effects(run_id);

CREATE INDEX steer_conflicts_dossier ON steer_conflicts(dossier_id, resolved_at);

CREATE INDEX steers_dossier_time ON steers(dossier_id, created_at, id);

CREATE INDEX steers_live_pending ON steers(dossier_id, live) WHERE live = 1 AND delivered_at IS NULL;

CREATE INDEX tokens_owner ON tokens(owner);

CREATE INDEX tokens_principal ON tokens(principal_id, principal_kind);

CREATE INDEX unclaimed_expiry ON unclaimed_work(state, expires_at);

CREATE UNIQUE INDEX unclaimed_work_claim_key
    ON unclaimed_work(claim_actor_id, claim_idempotency_key)
    WHERE claim_idempotency_key IS NOT NULL;

CREATE INDEX verdicts_dossier ON verdicts(dossier_id, intent_rev, artifact_sha256);

CREATE INDEX wake_triggers_dossier ON wake_triggers(dossier_id, intent_rev);

CREATE INDEX wake_triggers_pending ON wake_triggers(shard_key, created_at) WHERE consumed_by_run_id IS NULL;
