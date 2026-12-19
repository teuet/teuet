-- 0001_baseline.sql: the complete Postgres ledger schema (SPEC §11.1), squashed from
-- the original sequence of incremental migrations (0001_ledger through 0029, retired
-- once every ledger in the field had migrated past them). Historical detail lives in
-- git history, not here. Migrations resume at 0002 for the next real change.

CREATE FUNCTION teuet_match_outbox_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM audit_events
        WHERE event_id = NEW.event_id AND at = NEW.event_at
          AND dossier_id IS NOT DISTINCT FROM NEW.rev_dossier_id
          AND dossier_rev IS NOT DISTINCT FROM NEW.rev_dossier_rev
    ) THEN
        RAISE EXCEPTION 'outbox revision must match its audit event' USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION teuet_notify_outbox() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('teuet_outbox', NEW.cursor::text);
    RETURN NEW;
END;
$$;

CREATE FUNCTION teuet_reject_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION '% rows are append-only', TG_TABLE_NAME;
END;
$$;

CREATE TABLE alert_dossiers (
    alert_id text NOT NULL,
    dossier_id text NOT NULL
);

CREATE TABLE alerts (
    id text NOT NULL,
    kind text NOT NULL,
    root_cause_key text NOT NULL,
    addressee text NOT NULL,
    tier text NOT NULL,
    message text NOT NULL,
    pool_id text,
    state text NOT NULL,
    opened_at bigint NOT NULL,
    resolved_at bigint,
    CONSTRAINT alerts_addressee_check CHECK ((length(addressee) > 0)),
    CONSTRAINT alerts_check CHECK ((resolved_at >= opened_at)),
    CONSTRAINT alerts_check1 CHECK (((state = 'open'::text) = (resolved_at IS NULL))),
    CONSTRAINT alerts_kind_check CHECK ((kind = ANY (ARRAY['credential_invalid'::text, 'budget_warning'::text, 'budget_stop'::text, 'failover'::text, 'deadman'::text, 'dispatch_stall'::text, 'ready_unrunnable'::text, 'idle_wait'::text, 'loop'::text, 'delivered_unconfirmed'::text, 'zombie'::text, 'run_silent'::text, 'l3_absent'::text, 'node_lost'::text, 'node_flapping'::text, 'node_duplicate'::text, 'hosted_l3_failed'::text]))),
    CONSTRAINT alerts_root_cause_key_check CHECK ((length(root_cause_key) > 0)),
    CONSTRAINT alerts_state_check CHECK ((state = ANY (ARRAY['open'::text, 'resolved'::text]))),
    CONSTRAINT alerts_tier_check CHECK ((tier = ANY (ARRAY['P0'::text, 'P1'::text, 'FYI'::text])))
);

CREATE TABLE artifact_links (
    id text NOT NULL,
    artifact_sha256 text NOT NULL,
    dossier_id text NOT NULL,
    intent_rev bigint NOT NULL,
    run_id text,
    observation_id text,
    linked_at bigint NOT NULL,
    CONSTRAINT artifact_links_check CHECK (((run_id IS NULL) <> (observation_id IS NULL))),
    CONSTRAINT artifact_links_intent_rev_check CHECK ((intent_rev > 0))
);

CREATE TABLE artifacts (
    sha256 text NOT NULL,
    type text NOT NULL,
    schema_ver integer NOT NULL,
    cas_ref text NOT NULL,
    size bigint NOT NULL,
    retention_class text NOT NULL,
    secret_scan text NOT NULL,
    CONSTRAINT artifacts_schema_ver_check CHECK ((schema_ver > 0)),
    CONSTRAINT artifacts_secret_scan_check CHECK ((secret_scan = ANY (ARRAY['clean'::text, 'redacted'::text]))),
    CONSTRAINT artifacts_sha256_check CHECK (((length(sha256) = 64) AND (sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT artifacts_size_check CHECK ((size >= 0)),
    CONSTRAINT artifacts_type_check CHECK ((type = ANY (ARRAY['plan'::text, 'design'::text, 'patch'::text, 'commit'::text, 'test_receipt'::text, 'deploy_receipt'::text, 'acceptance_receipt'::text, 'review'::text, 'log'::text, 'contract'::text, 'other'::text])))
);

CREATE TABLE ask_dossiers (
    ask_id text NOT NULL,
    dossier_id text NOT NULL
);

CREATE TABLE asks (
    id text NOT NULL,
    kind text NOT NULL,
    addressee text NOT NULL,
    root_cause_key text,
    question text NOT NULL,
    options_json text NOT NULL,
    deadline bigint NOT NULL,
    timeout_default text NOT NULL,
    tier text NOT NULL,
    state text NOT NULL,
    answer_verdict_id text,
    answer_option text,
    opened_at bigint NOT NULL,
    closed_at bigint,
    uniquely_human text,
    CONSTRAINT asks_check CHECK ((deadline >= opened_at)),
    CONSTRAINT asks_check1 CHECK ((closed_at >= opened_at)),
    CONSTRAINT asks_check2 CHECK (((state = 'open'::text) = (closed_at IS NULL))),
    CONSTRAINT asks_check3 CHECK (((state = 'answered'::text) = ((answer_verdict_id IS NOT NULL) OR (answer_option IS NOT NULL)))),
    CONSTRAINT asks_kind_check CHECK ((kind = ANY (ARRAY['authorization'::text, 'irreversible_risk'::text, 'product_tradeoff'::text, 'field_acceptance'::text]))),
    CONSTRAINT asks_options_json_check CHECK ((jsonb_typeof((options_json)::jsonb) = 'array'::text)),
    CONSTRAINT asks_state_check CHECK ((state = ANY (ARRAY['open'::text, 'answered'::text, 'timed_out'::text, 'withdrawn'::text]))),
    CONSTRAINT asks_tier_check CHECK ((tier = ANY (ARRAY['P0'::text, 'P1'::text, 'FYI'::text]))),
    CONSTRAINT asks_timeout_default_check CHECK ((timeout_default = ANY (ARRAY['park'::text, 'route_to_deputy'::text, 'keep_waiting'::text, 'take_fallback'::text])))
);

CREATE TABLE audit_events (
    event_id text NOT NULL,
    kind text NOT NULL,
    entity_kind text NOT NULL,
    entity_id text NOT NULL,
    dossier_id text,
    dossier_rev bigint,
    actor_id text NOT NULL,
    actor_kind text NOT NULL,
    at bigint NOT NULL,
    detail_json text NOT NULL,
    CONSTRAINT audit_events_actor_kind_check CHECK ((actor_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'node'::text, 'kernel'::text]))),
    CONSTRAINT audit_events_check CHECK (((dossier_rev IS NULL) OR (dossier_id IS NOT NULL))),
    CONSTRAINT audit_events_detail_json_check CHECK ((jsonb_typeof((detail_json)::jsonb) = 'object'::text)),
    CONSTRAINT audit_events_dossier_rev_check CHECK ((dossier_rev > 0))
)
PARTITION BY RANGE (at);

CREATE TABLE audit_events_default (
    event_id text NOT NULL,
    kind text NOT NULL,
    entity_kind text NOT NULL,
    entity_id text NOT NULL,
    dossier_id text,
    dossier_rev bigint,
    actor_id text NOT NULL,
    actor_kind text NOT NULL,
    at bigint NOT NULL,
    detail_json text NOT NULL,
    CONSTRAINT audit_events_actor_kind_check CHECK ((actor_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'node'::text, 'kernel'::text]))),
    CONSTRAINT audit_events_check CHECK (((dossier_rev IS NULL) OR (dossier_id IS NOT NULL))),
    CONSTRAINT audit_events_detail_json_check CHECK ((jsonb_typeof((detail_json)::jsonb) = 'object'::text)),
    CONSTRAINT audit_events_dossier_rev_check CHECK ((dossier_rev > 0))
);

CREATE TABLE audit_findings (
    id text NOT NULL,
    dossier_id text NOT NULL,
    category text NOT NULL,
    severity text NOT NULL,
    evidence_refs_json text NOT NULL,
    evidence_hash text NOT NULL,
    dedupe_key text NOT NULL,
    recommended_action text NOT NULL,
    scope text NOT NULL,
    addressee text NOT NULL,
    shard_key text NOT NULL,
    auditor_run_id text NOT NULL,
    policy_pack_ver text NOT NULL,
    state text NOT NULL,
    held_from_digest boolean DEFAULT false NOT NULL,
    decision_by_id text,
    decision_by_kind text,
    dismissal_source text,
    source_msg_id text,
    quote text,
    created_at bigint NOT NULL,
    expires_at bigint NOT NULL,
    decided_at bigint,
    CONSTRAINT audit_findings_addressee_check CHECK ((length(addressee) > 0)),
    CONSTRAINT audit_findings_category_check CHECK ((category = ANY (ARRAY['intent_deviation'::text, 'over_building'::text, 'misprioritization'::text]))),
    CONSTRAINT audit_findings_check CHECK ((expires_at > created_at)),
    CONSTRAINT audit_findings_check1 CHECK ((decided_at >= created_at)),
    CONSTRAINT audit_findings_check2 CHECK (((decision_by_id IS NULL) = (decision_by_kind IS NULL))),
    CONSTRAINT audit_findings_check3 CHECK (((state = ANY (ARRAY['open'::text, 'acknowledged'::text])) = (decided_at IS NULL))),
    CONSTRAINT audit_findings_check4 CHECK (((dismissal_source IS NULL) OR (state = 'dismissed'::text))),
    CONSTRAINT audit_findings_check5 CHECK (((dismissal_source <> 'human_verbatim'::text) OR (decision_by_kind = 'human'::text) OR ((source_msg_id IS NOT NULL) AND (quote IS NOT NULL)))),
    CONSTRAINT audit_findings_decision_by_kind_check CHECK ((decision_by_kind = ANY (ARRAY['human'::text, 'l3'::text, 'kernel'::text]))),
    CONSTRAINT audit_findings_dedupe_key_check CHECK ((length(dedupe_key) > 0)),
    CONSTRAINT audit_findings_dismissal_source_check CHECK ((dismissal_source = ANY (ARRAY['l3_provisional'::text, 'human_verbatim'::text]))),
    CONSTRAINT audit_findings_evidence_hash_check CHECK (((length(evidence_hash) = 64) AND (evidence_hash ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT audit_findings_evidence_refs_json_check CHECK (((jsonb_typeof((evidence_refs_json)::jsonb) = 'array'::text) AND (jsonb_array_length((evidence_refs_json)::jsonb) > 0))),
    CONSTRAINT audit_findings_policy_pack_ver_check CHECK ((length(policy_pack_ver) > 0)),
    CONSTRAINT audit_findings_recommended_action_check CHECK ((length(TRIM(BOTH FROM recommended_action)) > 0)),
    CONSTRAINT audit_findings_severity_check CHECK ((severity = ANY (ARRAY['P0'::text, 'P1'::text, 'P2'::text]))),
    CONSTRAINT audit_findings_state_check CHECK ((state = ANY (ARRAY['open'::text, 'acknowledged'::text, 'acted'::text, 'dismissed'::text, 'expired'::text])))
);

CREATE TABLE authorization_grants (
    id text NOT NULL,
    human_id text NOT NULL,
    grantee_id text NOT NULL,
    scope text NOT NULL,
    repos_json text DEFAULT '[]'::text NOT NULL,
    created_at bigint NOT NULL,
    expires_at bigint,
    revoked_at bigint,
    CONSTRAINT authorization_grants_check CHECK (((expires_at IS NULL) OR (expires_at > created_at))),
    CONSTRAINT authorization_grants_check1 CHECK (((revoked_at IS NULL) OR (revoked_at >= created_at))),
    CONSTRAINT authorization_grants_grantee_id_check CHECK ((length(grantee_id) > 0)),
    CONSTRAINT authorization_grants_human_id_check CHECK ((length(human_id) > 0)),
    CONSTRAINT authorization_grants_repos_json_check CHECK ((jsonb_typeof((repos_json)::jsonb) = 'array'::text)),
    CONSTRAINT authorization_grants_scope_check CHECK ((length(TRIM(BOTH FROM scope)) > 0))
);

CREATE TABLE blind_samples (
    id text NOT NULL,
    week_key text NOT NULL,
    dossier_id text NOT NULL,
    state text NOT NULL,
    missed_category text,
    notes text DEFAULT ''::text NOT NULL,
    evidence_refs_json text NOT NULL,
    reviewer_id text,
    reviewer_kind text,
    selected_at bigint NOT NULL,
    reviewed_at bigint,
    CONSTRAINT blind_samples_check CHECK ((reviewed_at >= selected_at)),
    CONSTRAINT blind_samples_check1 CHECK (((reviewer_id IS NULL) = (reviewer_kind IS NULL))),
    CONSTRAINT blind_samples_check2 CHECK (((state = 'open'::text) = (reviewed_at IS NULL))),
    CONSTRAINT blind_samples_check3 CHECK (((state = 'missed_drift'::text) = (missed_category IS NOT NULL))),
    CONSTRAINT blind_samples_evidence_refs_json_check CHECK ((jsonb_typeof((evidence_refs_json)::jsonb) = 'array'::text)),
    CONSTRAINT blind_samples_missed_category_check CHECK ((missed_category = ANY (ARRAY['intent_deviation'::text, 'over_building'::text, 'misprioritization'::text]))),
    CONSTRAINT blind_samples_reviewer_kind_check CHECK ((reviewer_kind = ANY (ARRAY['human'::text, 'run'::text]))),
    CONSTRAINT blind_samples_state_check CHECK ((state = ANY (ARRAY['open'::text, 'reviewed_clean'::text, 'missed_drift'::text]))),
    CONSTRAINT blind_samples_week_key_check CHECK ((length(week_key) > 0))
);

CREATE TABLE budget_policies (
    scope text NOT NULL,
    daily_cap_usd double precision NOT NULL,
    default_run_cap double precision,
    default_dossier_cap double precision,
    updated_by text NOT NULL,
    updated_by_kind text NOT NULL,
    updated_at bigint NOT NULL,
    CONSTRAINT budget_policies_daily_cap_usd_check CHECK ((daily_cap_usd > (0)::double precision)),
    CONSTRAINT budget_policies_default_dossier_cap_check CHECK ((default_dossier_cap >= (0)::double precision)),
    CONSTRAINT budget_policies_default_run_cap_check CHECK ((default_run_cap >= (0)::double precision)),
    CONSTRAINT budget_policies_scope_check CHECK ((length(scope) > 0)),
    CONSTRAINT budget_policies_updated_by_check CHECK ((length(updated_by) > 0)),
    CONSTRAINT budget_policies_updated_by_kind_check CHECK ((updated_by_kind = 'human'::text))
);

CREATE TABLE digests (
    id text NOT NULL,
    kind text NOT NULL,
    addressee text NOT NULL,
    period_key text NOT NULL,
    item_count integer NOT NULL,
    delivered boolean DEFAULT false NOT NULL,
    unavailable text,
    sent_at bigint NOT NULL,
    CONSTRAINT digests_addressee_check CHECK ((length(addressee) > 0)),
    CONSTRAINT digests_item_count_check CHECK ((item_count >= 0)),
    CONSTRAINT digests_kind_check CHECK ((kind = ANY (ARRAY['daily'::text, 'p1_batch'::text, 'relayed_daily'::text]))),
    CONSTRAINT digests_period_key_check CHECK ((length(period_key) > 0))
);

CREATE TABLE dossier_dependencies (
    dossier_id text NOT NULL,
    depends_on_id text NOT NULL,
    CONSTRAINT dossier_dependencies_check CHECK ((dossier_id <> depends_on_id))
);

CREATE TABLE dossiers (
    id text NOT NULL,
    kr_id text NOT NULL,
    owner text NOT NULL,
    rev bigint NOT NULL,
    intent_rev bigint NOT NULL,
    intent_goal text NOT NULL,
    acceptance_json text NOT NULL,
    intent_sha256 text NOT NULL,
    weight text NOT NULL,
    complexity_tier text,
    task_type text,
    tags_json text DEFAULT '[]'::text NOT NULL,
    repo_targets_json text NOT NULL,
    state text NOT NULL,
    waiting_on text NOT NULL,
    attempts_json text NOT NULL,
    rework_count integer NOT NULL,
    policy_pack_ver text NOT NULL,
    tokens_cap bigint,
    cost_cap double precision,
    wall_cap bigint,
    min_model_tier text,
    required_capabilities_json text,
    park_kind text,
    park_text text,
    reactivate_when bigint,
    approach text NOT NULL,
    priority integer,
    delivery_sha256 text,
    delivery_intent_rev bigint,
    delivered_at bigint,
    confirmed_at bigint,
    confirm_basis text,
    created_by text NOT NULL,
    created_by_kind text NOT NULL,
    created_at bigint NOT NULL,
    last_event_at bigint NOT NULL,
    ordinal integer DEFAULT 0 NOT NULL,
    handle text DEFAULT ''::text NOT NULL,
    alias text,
    intent_title text DEFAULT ''::text NOT NULL,
    folded_into text,
    CONSTRAINT dossiers_acceptance_json_check CHECK ((jsonb_typeof((acceptance_json)::jsonb) = 'array'::text)),
    CONSTRAINT dossiers_attempts_json_check CHECK ((jsonb_typeof((attempts_json)::jsonb) = 'array'::text)),
    CONSTRAINT dossiers_check CHECK ((last_event_at >= created_at)),
    CONSTRAINT dossiers_check1 CHECK (((park_kind IS NULL) = (park_text IS NULL))),
    CONSTRAINT dossiers_check2 CHECK (((state = 'parked'::text) = (park_kind IS NOT NULL))),
    CONSTRAINT dossiers_check3 CHECK (((reactivate_when IS NULL) OR (park_kind IS NOT NULL))),
    CONSTRAINT dossiers_check4 CHECK (((delivery_sha256 IS NULL) = (delivery_intent_rev IS NULL))),
    CONSTRAINT dossiers_check5 CHECK (((delivery_sha256 IS NULL) = (delivered_at IS NULL))),
    CONSTRAINT dossiers_check6 CHECK (((state <> ALL (ARRAY['delivered'::text, 'confirmed'::text])) OR (delivery_sha256 IS NOT NULL))),
    CONSTRAINT dossiers_check7 CHECK (((confirmed_at IS NULL) = (confirm_basis IS NULL))),
    CONSTRAINT dossiers_check8 CHECK (((state = 'confirmed'::text) = (confirmed_at IS NOT NULL))),
    CONSTRAINT dossiers_complexity_tier_check CHECK ((complexity_tier = ANY (ARRAY['S'::text, 'M'::text, 'L'::text]))),
    CONSTRAINT dossiers_confirm_basis_check CHECK ((confirm_basis = ANY (ARRAY['probe'::text, 'human'::text, 'spot_check'::text]))),
    CONSTRAINT dossiers_cost_cap_check CHECK ((cost_cap >= (0)::double precision)),
    CONSTRAINT dossiers_created_by_kind_check CHECK ((created_by_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'node'::text, 'kernel'::text]))),
    CONSTRAINT dossiers_delivery_intent_rev_check CHECK ((delivery_intent_rev > 0)),
    CONSTRAINT dossiers_intent_rev_check CHECK ((intent_rev > 0)),
    CONSTRAINT dossiers_intent_sha256_check CHECK (((length(intent_sha256) = 64) AND (intent_sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT dossiers_min_model_tier_check CHECK ((min_model_tier = ANY (ARRAY['low'::text, 'mid'::text, 'high'::text, 'strong'::text]))),
    CONSTRAINT dossiers_park_kind_check CHECK ((park_kind = ANY (ARRAY['steer'::text, 'ask_timeout'::text, 'inactivity'::text, 'budget'::text]))),
    CONSTRAINT dossiers_priority_check CHECK ((priority >= 0)),
    CONSTRAINT dossiers_repo_targets_json_check CHECK ((jsonb_typeof((repo_targets_json)::jsonb) = 'array'::text)),
    CONSTRAINT dossiers_required_capabilities_json_check CHECK (((required_capabilities_json IS NULL) OR (jsonb_typeof((required_capabilities_json)::jsonb) = 'array'::text))),
    CONSTRAINT dossiers_rev_check CHECK ((rev > 0)),
    CONSTRAINT dossiers_rework_count_check CHECK ((rework_count >= 0)),
    CONSTRAINT dossiers_state_check CHECK ((state = ANY (ARRAY['open'::text, 'running'::text, 'delivered'::text, 'confirmed'::text, 'parked'::text, 'cancelled'::text]))),
    CONSTRAINT dossiers_tags_json_check CHECK ((jsonb_typeof((tags_json)::jsonb) = 'array'::text)),
    CONSTRAINT dossiers_tokens_cap_check CHECK ((tokens_cap >= 0)),
    CONSTRAINT dossiers_waiting_on_check CHECK ((waiting_on = ANY (ARRAY['none'::text, 'deps'::text, 'node'::text, 'quota'::text, 'budget'::text, 'l2'::text, 'l3'::text, 'human'::text]))),
    CONSTRAINT dossiers_wall_cap_check CHECK ((wall_cap >= 0)),
    CONSTRAINT dossiers_weight_check CHECK ((weight = ANY (ARRAY['light'::text, 'standard'::text])))
);

CREATE TABLE eval_cases (
    id text NOT NULL,
    dossier_id text NOT NULL,
    source text NOT NULL,
    category text NOT NULL,
    expected_finding boolean NOT NULL,
    evidence_refs_json text NOT NULL,
    description text NOT NULL,
    pattern_tags_json text NOT NULL,
    recorded_at bigint NOT NULL,
    curated_by text NOT NULL,
    curated_by_kind text NOT NULL,
    created_at bigint NOT NULL,
    CONSTRAINT eval_cases_category_check CHECK ((category = ANY (ARRAY['intent_deviation'::text, 'over_building'::text, 'misprioritization'::text, 'execution_defect'::text]))),
    CONSTRAINT eval_cases_curated_by_check CHECK ((length(curated_by) > 0)),
    CONSTRAINT eval_cases_curated_by_kind_check CHECK ((curated_by_kind = 'human'::text)),
    CONSTRAINT eval_cases_description_check CHECK ((length(TRIM(BOTH FROM description)) > 0)),
    CONSTRAINT eval_cases_evidence_refs_json_check CHECK ((jsonb_typeof((evidence_refs_json)::jsonb) = 'array'::text)),
    CONSTRAINT eval_cases_pattern_tags_json_check CHECK ((jsonb_typeof((pattern_tags_json)::jsonb) = 'array'::text)),
    CONSTRAINT eval_cases_source_check CHECK ((source = ANY (ARRAY['correction'::text, 'escaped_defect'::text, 'blind_sample'::text])))
);

CREATE TABLE experiment_assignments (
    experiment_id text NOT NULL,
    dossier_id text NOT NULL,
    cluster_key text NOT NULL,
    stratum text NOT NULL,
    arm text NOT NULL,
    assigned_policy_ver text NOT NULL,
    pool_id text,
    assigned_at bigint NOT NULL,
    pin_deviations integer DEFAULT 0 NOT NULL,
    CONSTRAINT experiment_assignments_arm_check CHECK ((arm = ANY (ARRAY['control'::text, 'treatment'::text]))),
    CONSTRAINT experiment_assignments_assigned_policy_ver_check CHECK ((length(assigned_policy_ver) > 0)),
    CONSTRAINT experiment_assignments_cluster_key_check CHECK ((length(cluster_key) > 0)),
    CONSTRAINT experiment_assignments_pin_deviations_check CHECK ((pin_deviations >= 0))
);

CREATE TABLE experiments (
    id text NOT NULL,
    proposal_id text NOT NULL,
    layer text NOT NULL,
    state text NOT NULL,
    control_ver text NOT NULL,
    treatment_ver text NOT NULL,
    frozen_metric_def_ver integer NOT NULL,
    frozen_opposing_ver text NOT NULL,
    canary_share double precision NOT NULL,
    min_meaningful_effect double precision NOT NULL,
    observation_window_ns bigint NOT NULL,
    stop_loss_line double precision NOT NULL,
    defect_margin_pp double precision NOT NULL,
    correction_margin_rel double precision NOT NULL,
    alpha double precision NOT NULL,
    started_at bigint NOT NULL,
    window_ends_at bigint NOT NULL,
    ended_at bigint,
    stop_reason text DEFAULT ''::text NOT NULL,
    CONSTRAINT experiments_alpha_check CHECK (((alpha > (0)::double precision) AND (alpha < (0.5)::double precision))),
    CONSTRAINT experiments_canary_share_check CHECK (((canary_share > (0)::double precision) AND (canary_share <= (0.5)::double precision))),
    CONSTRAINT experiments_check CHECK ((window_ends_at > started_at)),
    CONSTRAINT experiments_check1 CHECK ((ended_at >= started_at)),
    CONSTRAINT experiments_check2 CHECK (((state = 'active'::text) = (ended_at IS NULL))),
    CONSTRAINT experiments_control_ver_check CHECK ((length(control_ver) > 0)),
    CONSTRAINT experiments_correction_margin_rel_check CHECK ((correction_margin_rel > (0)::double precision)),
    CONSTRAINT experiments_defect_margin_pp_check CHECK ((defect_margin_pp > (0)::double precision)),
    CONSTRAINT experiments_frozen_metric_def_ver_check CHECK ((frozen_metric_def_ver > 0)),
    CONSTRAINT experiments_layer_check CHECK ((layer = ANY (ARRAY['routing'::text, 'policy'::text, 'audit'::text]))),
    CONSTRAINT experiments_min_meaningful_effect_check CHECK ((min_meaningful_effect > (0)::double precision)),
    CONSTRAINT experiments_observation_window_ns_check CHECK ((observation_window_ns > 0)),
    CONSTRAINT experiments_state_check CHECK ((state = ANY (ARRAY['active'::text, 'passed'::text, 'failed'::text, 'stopped'::text, 'cancelled'::text]))),
    CONSTRAINT experiments_stop_loss_line_check CHECK ((stop_loss_line > (0)::double precision)),
    CONSTRAINT experiments_treatment_ver_check CHECK ((length(treatment_ver) > 0))
);

CREATE TABLE former_handles (
    handle text NOT NULL,
    kind text NOT NULL,
    entity_id text NOT NULL,
    parent_id text NOT NULL,
    ordinal integer NOT NULL
);

CREATE TABLE genome_versions (
    track text NOT NULL,
    ver bigint NOT NULL,
    label text NOT NULL,
    sha256 text NOT NULL,
    parent_ver bigint,
    created_by text NOT NULL,
    created_by_kind text NOT NULL,
    proposal_id text,
    layer text,
    active boolean DEFAULT false NOT NULL,
    rolled_back_from bigint,
    diff_json text NOT NULL,
    payload_json text NOT NULL,
    created_at bigint NOT NULL,
    CONSTRAINT genome_versions_created_by_check CHECK ((length(created_by) > 0)),
    CONSTRAINT genome_versions_created_by_kind_check CHECK ((created_by_kind = ANY (ARRAY['human'::text, 'l3'::text, 'kernel'::text]))),
    CONSTRAINT genome_versions_diff_json_check CHECK (((diff_json)::jsonb IS NOT NULL)),
    CONSTRAINT genome_versions_label_check CHECK ((length(label) > 0)),
    CONSTRAINT genome_versions_layer_check CHECK ((layer = ANY (ARRAY['routing'::text, 'policy'::text, 'audit'::text]))),
    CONSTRAINT genome_versions_parent_ver_check CHECK (((parent_ver IS NULL) OR (parent_ver > 0))),
    CONSTRAINT genome_versions_payload_json_check CHECK ((jsonb_typeof((payload_json)::jsonb) = 'object'::text)),
    CONSTRAINT genome_versions_rolled_back_from_check CHECK (((rolled_back_from IS NULL) OR (rolled_back_from > 0))),
    CONSTRAINT genome_versions_sha256_check CHECK (((length(sha256) = 64) AND (sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT genome_versions_track_check CHECK ((track = ANY (ARRAY['router_state'::text, 'policy_pack'::text]))),
    CONSTRAINT genome_versions_ver_check CHECK ((ver > 0))
);

CREATE UNLOGGED TABLE hosted_l3_heartbeats (
    member_id text NOT NULL,
    node_id text NOT NULL,
    epoch bigint NOT NULL,
    session_id text DEFAULT ''::text NOT NULL,
    started_at bigint,
    last_seen_at bigint NOT NULL,
    restart_count integer DEFAULT 0 NOT NULL,
    next_restart_at bigint,
    unavailable text DEFAULT ''::text NOT NULL,
    attention_kind text DEFAULT ''::text NOT NULL,
    attention_since bigint,
    CONSTRAINT hosted_l3_heartbeats_attention_kind_check CHECK ((attention_kind = ANY (ARRAY[''::text, 'awaiting_approval'::text, 'awaiting_input'::text]))),
    CONSTRAINT hosted_l3_heartbeats_epoch_check CHECK ((epoch > 0)),
    CONSTRAINT hosted_l3_heartbeats_member_id_check CHECK ((length(member_id) > 0)),
    CONSTRAINT hosted_l3_heartbeats_node_id_check CHECK ((length(node_id) > 0)),
    CONSTRAINT hosted_l3_heartbeats_restart_count_check CHECK ((restart_count >= 0))
);

CREATE TABLE hosted_l3_leases (
    member_id text NOT NULL,
    node_id text NOT NULL,
    epoch bigint NOT NULL,
    expires_at bigint NOT NULL,
    updated_at bigint NOT NULL,
    CONSTRAINT hosted_l3_leases_epoch_check CHECK ((epoch > 0)),
    CONSTRAINT hosted_l3_leases_member_id_check CHECK ((length(member_id) > 0)),
    CONSTRAINT hosted_l3_leases_node_id_check CHECK ((length(node_id) > 0))
);

CREATE TABLE key_results (
    id text NOT NULL,
    objective_id text NOT NULL,
    title text NOT NULL,
    paused boolean DEFAULT false NOT NULL,
    created_by text NOT NULL,
    created_by_kind text DEFAULT 'human'::text NOT NULL,
    created_at bigint NOT NULL,
    ordinal integer DEFAULT 0 NOT NULL,
    handle text DEFAULT ''::text NOT NULL,
    alias text,
    closed boolean DEFAULT false NOT NULL,
    closed_at bigint,
    CONSTRAINT key_results_created_by_kind_check CHECK ((created_by_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'node'::text, 'kernel'::text])))
);

CREATE UNLOGGED TABLE l3_heartbeats (
    principal_id text NOT NULL,
    owner text NOT NULL,
    last_seen_at bigint NOT NULL,
    CONSTRAINT l3_heartbeats_owner_check CHECK ((length(owner) > 0))
);

CREATE UNLOGGED TABLE node_heartbeats (
    node_id text NOT NULL,
    last_seen_at bigint NOT NULL,
    build text DEFAULT ''::text NOT NULL,
    build_changed_at bigint,
    instance text DEFAULT ''::text NOT NULL,
    draining boolean DEFAULT false NOT NULL,
    instance_changed_at bigint DEFAULT 0 NOT NULL,
    superseded_instance text DEFAULT ''::text NOT NULL
);

CREATE TABLE nodes (
    id text NOT NULL,
    rev bigint NOT NULL,
    owner text NOT NULL,
    token_hash text NOT NULL,
    accept_from_json text NOT NULL,
    repos_json text NOT NULL,
    runtimes_json text NOT NULL,
    capabilities_json text NOT NULL,
    quota_sharing text DEFAULT 'own_only'::text NOT NULL,
    registered_at bigint NOT NULL,
    lost_at bigint,
    CONSTRAINT nodes_accept_from_json_check CHECK ((jsonb_typeof((accept_from_json)::jsonb) = 'array'::text)),
    CONSTRAINT nodes_capabilities_json_check CHECK ((jsonb_typeof((capabilities_json)::jsonb) = 'array'::text)),
    CONSTRAINT nodes_check CHECK ((lost_at >= registered_at)),
    CONSTRAINT nodes_owner_check CHECK ((length(owner) > 0)),
    CONSTRAINT nodes_quota_sharing_check CHECK ((quota_sharing = ANY (ARRAY['own_only'::text, 'team_pool'::text]))),
    CONSTRAINT nodes_repos_json_check CHECK ((jsonb_typeof((repos_json)::jsonb) = 'array'::text)),
    CONSTRAINT nodes_rev_check CHECK ((rev > 0)),
    CONSTRAINT nodes_runtimes_json_check CHECK ((jsonb_typeof((runtimes_json)::jsonb) = 'array'::text)),
    CONSTRAINT nodes_token_hash_check CHECK (((length(token_hash) = 64) AND (token_hash ~ '^[0-9a-f]{64}$'::text)))
);

CREATE TABLE objectives (
    id text NOT NULL,
    title text NOT NULL,
    priority integer NOT NULL,
    created_by text NOT NULL,
    created_by_kind text DEFAULT 'human'::text NOT NULL,
    created_at bigint NOT NULL,
    emergency boolean DEFAULT false NOT NULL,
    ordinal integer DEFAULT 0 NOT NULL,
    handle text DEFAULT ''::text NOT NULL,
    alias text,
    closed boolean DEFAULT false NOT NULL,
    CONSTRAINT objectives_created_by_kind_check CHECK ((created_by_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'node'::text, 'kernel'::text]))),
    CONSTRAINT objectives_priority_check CHECK ((priority >= 0))
);

CREATE TABLE observations (
    id text NOT NULL,
    repo_id text NOT NULL,
    ref text,
    git_oid text NOT NULL,
    artifact_sha256 text NOT NULL,
    auto_linked_dossier_id text,
    observed_at bigint NOT NULL,
    baseline boolean DEFAULT false NOT NULL,
    CONSTRAINT observations_git_oid_check CHECK ((git_oid ~ '^[0-9a-f]{40}$|^[0-9a-f]{64}$'::text))
);

CREATE TABLE outbox (
    cursor bigint NOT NULL,
    event_id text NOT NULL,
    event_at bigint NOT NULL,
    rev_dossier_id text,
    rev_dossier_rev bigint,
    CONSTRAINT outbox_check CHECK (((rev_dossier_rev IS NULL) OR (rev_dossier_id IS NOT NULL))),
    CONSTRAINT outbox_rev_dossier_rev_check CHECK ((rev_dossier_rev > 0))
);

CREATE SEQUENCE outbox_cursor_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE outbox_cursor_seq OWNED BY outbox.cursor;

CREATE TABLE path_claims (
    id text NOT NULL,
    repo_id text NOT NULL,
    dossier_id text NOT NULL,
    run_id text NOT NULL,
    paths_json text NOT NULL,
    claimed_at bigint NOT NULL,
    released_at bigint,
    CONSTRAINT path_claims_check CHECK ((released_at >= claimed_at)),
    CONSTRAINT path_claims_paths_json_check CHECK ((jsonb_typeof((paths_json)::jsonb) = 'array'::text))
);

CREATE TABLE pools (
    id text NOT NULL,
    node_id text NOT NULL,
    runtime text NOT NULL,
    models_json text NOT NULL,
    allowed_repos_json text NOT NULL,
    circuit text NOT NULL,
    incident_id text,
    retry_at bigint,
    remaining_units_json text NOT NULL,
    remaining_fraction_json text NOT NULL,
    last_probe_at bigint,
    probe_ok boolean,
    updated_at bigint NOT NULL,
    unavailable text DEFAULT ''::text NOT NULL,
    model_capabilities_json text DEFAULT '[]'::text NOT NULL,
    CONSTRAINT pools_allowed_repos_json_check CHECK ((jsonb_typeof((allowed_repos_json)::jsonb) = 'array'::text)),
    CONSTRAINT pools_check CHECK (((last_probe_at IS NULL) = (probe_ok IS NULL))),
    CONSTRAINT pools_circuit_check CHECK ((circuit = ANY (ARRAY['closed'::text, 'open'::text]))),
    CONSTRAINT pools_model_capabilities_json_check CHECK ((jsonb_typeof((model_capabilities_json)::jsonb) = 'array'::text)),
    CONSTRAINT pools_models_json_check CHECK ((jsonb_typeof((models_json)::jsonb) = 'array'::text)),
    CONSTRAINT pools_remaining_fraction_json_check CHECK ((jsonb_typeof((remaining_fraction_json)::jsonb) = 'object'::text)),
    CONSTRAINT pools_remaining_units_json_check CHECK ((jsonb_typeof((remaining_units_json)::jsonb) = 'object'::text)),
    CONSTRAINT pools_runtime_check CHECK ((length(runtime) > 0))
);

CREATE TABLE probe_results (
    id text NOT NULL,
    dossier_id text NOT NULL,
    intent_rev bigint NOT NULL,
    delivery_sha256 text NOT NULL,
    check_id text NOT NULL,
    run_id text NOT NULL,
    evidence_sha256 text NOT NULL,
    result text NOT NULL,
    recorded_at bigint NOT NULL,
    CONSTRAINT probe_results_intent_rev_check CHECK ((intent_rev > 0)),
    CONSTRAINT probe_results_result_check CHECK ((result = ANY (ARRAY['pass'::text, 'fail'::text, 'inconclusive'::text])))
);

CREATE TABLE proposals (
    id text NOT NULL,
    track text NOT NULL,
    layer text NOT NULL,
    ladder_rung integer NOT NULL,
    skip_justification text DEFAULT ''::text NOT NULL,
    title text NOT NULL,
    diff_json text NOT NULL,
    named_failures_json text NOT NULL,
    replace_rule_id text,
    deletes_rule_id text,
    proposer_run_id text,
    created_by text NOT NULL,
    created_by_kind text NOT NULL,
    base_genome_ver bigint NOT NULL,
    promoted_genome_ver bigint,
    replay_report_json text,
    shadow_report_json text,
    canary_report_json text,
    state text NOT NULL,
    decision_reason text DEFAULT ''::text NOT NULL,
    created_at bigint NOT NULL,
    expires_at bigint NOT NULL,
    updated_at bigint NOT NULL,
    CONSTRAINT proposals_base_genome_ver_check CHECK ((base_genome_ver >= 0)),
    CONSTRAINT proposals_canary_report_json_check CHECK (((canary_report_json IS NULL) OR (jsonb_typeof((canary_report_json)::jsonb) = 'object'::text))),
    CONSTRAINT proposals_check CHECK ((expires_at > created_at)),
    CONSTRAINT proposals_check1 CHECK ((updated_at >= created_at)),
    CONSTRAINT proposals_check2 CHECK (((ladder_rung = 1) OR (length(TRIM(BOTH FROM skip_justification)) > 0))),
    CONSTRAINT proposals_created_by_check CHECK ((length(created_by) > 0)),
    CONSTRAINT proposals_created_by_kind_check CHECK ((created_by_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'kernel'::text]))),
    CONSTRAINT proposals_diff_json_check CHECK ((jsonb_typeof((diff_json)::jsonb) = 'object'::text)),
    CONSTRAINT proposals_ladder_rung_check CHECK (((ladder_rung >= 1) AND (ladder_rung <= 4))),
    CONSTRAINT proposals_layer_check CHECK ((layer = ANY (ARRAY['routing'::text, 'policy'::text, 'audit'::text]))),
    CONSTRAINT proposals_named_failures_json_check CHECK ((jsonb_typeof((named_failures_json)::jsonb) = 'array'::text)),
    CONSTRAINT proposals_promoted_genome_ver_check CHECK ((promoted_genome_ver > 0)),
    CONSTRAINT proposals_replay_report_json_check CHECK (((replay_report_json IS NULL) OR (jsonb_typeof((replay_report_json)::jsonb) = 'object'::text))),
    CONSTRAINT proposals_shadow_report_json_check CHECK (((shadow_report_json IS NULL) OR (jsonb_typeof((shadow_report_json)::jsonb) = 'object'::text))),
    CONSTRAINT proposals_state_check CHECK ((state = ANY (ARRAY['draft'::text, 'replaying'::text, 'shadowing'::text, 'canary'::text, 'awaiting_approval'::text, 'promoted'::text, 'rejected'::text, 'expired'::text, 'rolled_back'::text]))),
    CONSTRAINT proposals_title_check CHECK ((length(TRIM(BOTH FROM title)) > 0)),
    CONSTRAINT proposals_track_check CHECK ((track = ANY (ARRAY['router_state'::text, 'policy_pack'::text])))
);

CREATE TABLE repositories (
    id text NOT NULL,
    root text NOT NULL,
    rev bigint NOT NULL,
    ref_tips_json text NOT NULL,
    bindings_json text NOT NULL,
    registered_at bigint NOT NULL,
    last_scan_at bigint,
    retro_since bigint,
    CONSTRAINT repositories_bindings_json_check CHECK ((jsonb_typeof((bindings_json)::jsonb) = 'array'::text)),
    CONSTRAINT repositories_check CHECK ((last_scan_at >= registered_at)),
    CONSTRAINT repositories_ref_tips_json_check CHECK ((jsonb_typeof((ref_tips_json)::jsonb) = 'array'::text)),
    CONSTRAINT repositories_rev_check CHECK ((rev > 0))
);

CREATE TABLE runs (
    id text NOT NULL,
    dossier_id text,
    role text NOT NULL,
    runtime text NOT NULL,
    model text,
    model_tier text,
    node_id text NOT NULL,
    lease_epoch bigint NOT NULL,
    lease_expires_at bigint,
    session_id text,
    pool_id text,
    shard_key text,
    worktree_path text,
    reviewer_independence text,
    router_state_ver text NOT NULL,
    policy_pack_ver text NOT NULL,
    intent_rev bigint NOT NULL,
    tokens bigint,
    reserved_cost double precision NOT NULL,
    cost double precision,
    cost_basis text,
    started_at bigint NOT NULL,
    ended_at bigint,
    outcome text,
    failover_from text,
    provenance text,
    shadow_proposal_id text,
    shadow_of_run_id text,
    trigger_kind text,
    lease_nonce_hash text DEFAULT ''::text NOT NULL,
    effort text DEFAULT ''::text NOT NULL,
    last_event_at bigint,
    resume_node_id text,
    resume_run_id text,
    resume_brief_delta text,
    CONSTRAINT runs_check CHECK ((ended_at >= started_at)),
    CONSTRAINT runs_check1 CHECK (((lease_epoch > 0) OR (node_id = ''::text))),
    CONSTRAINT runs_check2 CHECK (((lease_epoch = 0) OR (length(node_id) > 0) OR (outcome IS NOT NULL))),
    CONSTRAINT runs_check3 CHECK (((lease_expires_at IS NULL) OR (lease_epoch > 0))),
    CONSTRAINT runs_check4 CHECK (((outcome IS NULL) = (ended_at IS NULL))),
    CONSTRAINT runs_check5 CHECK (((cost IS NULL) = (cost_basis IS NULL))),
    CONSTRAINT runs_check6 CHECK (((role <> ALL (ARRAY['verifier'::text, 'merge'::text])) OR (model IS NULL))),
    CONSTRAINT runs_check7 CHECK (((dossier_id IS NOT NULL) OR (role = ANY (ARRAY['coordinator'::text, 'auditor'::text, 'proposer'::text, 'merge'::text])))),
    CONSTRAINT runs_check8 CHECK (((dossier_id IS NULL) OR (intent_rev > 0))),
    CONSTRAINT runs_cost_basis_check CHECK ((cost_basis = ANY (ARRAY['measured'::text, 'estimated'::text]))),
    CONSTRAINT runs_cost_check CHECK ((cost >= (0)::double precision)),
    CONSTRAINT runs_intent_rev_check CHECK ((intent_rev >= 0)),
    CONSTRAINT runs_lease_epoch_check CHECK ((lease_epoch >= 0)),
    CONSTRAINT runs_outcome_check CHECK ((outcome = ANY (ARRAY['succeeded'::text, 'failed'::text, 'cancelled'::text, 'lease_lost'::text, 'outcome_unknown'::text]))),
    CONSTRAINT runs_provenance_check CHECK ((provenance = ANY (ARRAY['audit'::text, 'steer'::text, 'rework'::text, 'scheduled'::text]))),
    CONSTRAINT runs_reserved_cost_check CHECK ((reserved_cost >= (0)::double precision)),
    CONSTRAINT runs_reviewer_independence_check CHECK ((reviewer_independence = ANY (ARRAY['cross_vendor'::text, 'session_only'::text]))),
    CONSTRAINT runs_role_check CHECK ((role = ANY (ARRAY['worker'::text, 'reviewer'::text, 'coordinator'::text, 'auditor'::text, 'proposer'::text, 'verifier'::text, 'merge'::text]))),
    CONSTRAINT runs_tokens_check CHECK ((tokens >= 0)),
    CONSTRAINT runs_trigger_kind_check CHECK (((trigger_kind IS NULL) OR (trigger_kind = ANY (ARRAY['second_rework'::text, 'budget_50'::text, 'delivered'::text, 'random_sample'::text, 'signal_cluster'::text, 'shadow'::text]))))
);

CREATE TABLE shadow_observations (
    id text NOT NULL,
    proposal_id text NOT NULL,
    dossier_id text NOT NULL,
    baseline_run_id text NOT NULL,
    shadow_run_id text NOT NULL,
    baseline_first_pass boolean NOT NULL,
    shadow_first_pass boolean NOT NULL,
    baseline_cost double precision,
    shadow_cost double precision,
    baseline_blocking_p0_p1 integer DEFAULT 0 NOT NULL,
    shadow_blocking_p0_p1 integer DEFAULT 0 NOT NULL,
    recorded_at bigint NOT NULL,
    CONSTRAINT shadow_observations_baseline_blocking_p0_p1_check CHECK ((baseline_blocking_p0_p1 >= 0)),
    CONSTRAINT shadow_observations_baseline_cost_check CHECK ((baseline_cost >= (0)::double precision)),
    CONSTRAINT shadow_observations_shadow_blocking_p0_p1_check CHECK ((shadow_blocking_p0_p1 >= 0)),
    CONSTRAINT shadow_observations_shadow_cost_check CHECK ((shadow_cost >= (0)::double precision))
);

CREATE TABLE shard_locks (
    shard_key text NOT NULL,
    epoch bigint NOT NULL,
    holder_run_id text,
    lease_expires_at bigint,
    buckets integer DEFAULT 1 NOT NULL,
    under_merge_since bigint,
    updated_at bigint NOT NULL,
    CONSTRAINT shard_locks_buckets_check CHECK ((buckets >= 1)),
    CONSTRAINT shard_locks_check CHECK (((holder_run_id IS NULL) = (lease_expires_at IS NULL))),
    CONSTRAINT shard_locks_epoch_check CHECK ((epoch >= 0)),
    CONSTRAINT shard_locks_shard_key_check CHECK ((length(shard_key) > 0))
);

CREATE TABLE side_effects (
    op_id text NOT NULL,
    dossier_id text NOT NULL,
    run_id text NOT NULL,
    lease_epoch bigint NOT NULL,
    intent_rev bigint NOT NULL,
    action text NOT NULL,
    target text NOT NULL,
    irreversible boolean DEFAULT false NOT NULL,
    state text NOT NULL,
    result_ref text,
    reason text,
    requested_at bigint NOT NULL,
    updated_at bigint NOT NULL,
    lease_nonce_hash text DEFAULT ''::text NOT NULL,
    node_id text DEFAULT ''::text NOT NULL,
    held_predicate text,
    CONSTRAINT side_effects_action_check CHECK ((action = ANY (ARRAY['push'::text, 'merge'::text, 'deploy'::text, 'publish'::text, 'delete'::text, 'message'::text]))),
    CONSTRAINT side_effects_check CHECK ((updated_at >= requested_at)),
    CONSTRAINT side_effects_intent_rev_check CHECK ((intent_rev > 0)),
    CONSTRAINT side_effects_lease_epoch_check CHECK ((lease_epoch > 0)),
    CONSTRAINT side_effects_op_id_check CHECK (((length(op_id) = 64) AND (op_id ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT side_effects_state_check CHECK ((state = ANY (ARRAY['requested'::text, 'fence_rejected'::text, 'committed'::text, 'outcome_unknown'::text]))),
    CONSTRAINT side_effects_target_check CHECK ((length(target) > 0))
);

CREATE TABLE steer_conflicts (
    id text NOT NULL,
    dossier_id text NOT NULL,
    owner text NOT NULL,
    previous_steer_id text NOT NULL,
    challenging_steer_id text NOT NULL,
    effective_steer_id text NOT NULL,
    resolution_steer_id text,
    resolution_verdict_id text,
    opened_at bigint NOT NULL,
    resolved_at bigint,
    CONSTRAINT steer_conflicts_check CHECK ((resolved_at >= opened_at)),
    CONSTRAINT steer_conflicts_check1 CHECK ((previous_steer_id <> challenging_steer_id)),
    CONSTRAINT steer_conflicts_check2 CHECK (((resolution_steer_id IS NULL) OR (resolution_verdict_id IS NULL))),
    CONSTRAINT steer_conflicts_check3 CHECK (((resolved_at IS NOT NULL) OR ((resolution_steer_id IS NULL) AND (resolution_verdict_id IS NULL))))
);

CREATE TABLE steers (
    id text NOT NULL,
    dossier_id text NOT NULL,
    author_id text NOT NULL,
    author_kind text NOT NULL,
    on_behalf_of text,
    source_msg_id text,
    kind text NOT NULL,
    scope text NOT NULL,
    base_rev bigint,
    applied_rev bigint,
    overrides_json text NOT NULL,
    payload_json text NOT NULL,
    unsolicited boolean DEFAULT false NOT NULL,
    ask_id text,
    disposition text NOT NULL,
    created_at bigint NOT NULL,
    live boolean DEFAULT false NOT NULL,
    target_run_id text,
    delivered_at bigint,
    reply text,
    replied_at bigint,
    CONSTRAINT steers_author_kind_check CHECK ((author_kind = ANY (ARRAY['human'::text, 'l3'::text]))),
    CONSTRAINT steers_base_rev_check CHECK ((base_rev > 0)),
    CONSTRAINT steers_check CHECK ((applied_rev > base_rev)),
    CONSTRAINT steers_check1 CHECK (((scope = 'info'::text) = (kind = 'append_only'::text))),
    CONSTRAINT steers_check2 CHECK (((kind = 'state_mutating'::text) = (base_rev IS NOT NULL))),
    CONSTRAINT steers_check3 CHECK ((((kind = 'state_mutating'::text) AND (disposition = 'applied'::text)) = (applied_rev IS NOT NULL))),
    CONSTRAINT steers_disposition_check CHECK ((disposition = ANY (ARRAY['applied'::text, 'dissent'::text]))),
    CONSTRAINT steers_kind_check CHECK ((kind = ANY (ARRAY['append_only'::text, 'state_mutating'::text]))),
    CONSTRAINT steers_overrides_json_check CHECK ((jsonb_typeof((overrides_json)::jsonb) = 'array'::text)),
    CONSTRAINT steers_payload_json_check CHECK ((jsonb_typeof((payload_json)::jsonb) = 'object'::text)),
    CONSTRAINT steers_scope_check CHECK ((scope = ANY (ARRAY['info'::text, 'goal_acceptance'::text, 'approach'::text, 'priority'::text, 'park'::text, 'cancel'::text, 'reactivate'::text])))
);

CREATE TABLE team_members (
    id text NOT NULL,
    timezone text DEFAULT 'UTC'::text NOT NULL,
    deputy_id text,
    headless_l3 boolean DEFAULT false NOT NULL,
    notification_prefs_json text DEFAULT '{}'::text NOT NULL,
    authorization_prefs_json text DEFAULT '{}'::text NOT NULL,
    joined_at bigint NOT NULL,
    updated_at bigint NOT NULL,
    CONSTRAINT team_members_authorization_prefs_json_check CHECK ((jsonb_typeof((authorization_prefs_json)::jsonb) = 'object'::text)),
    CONSTRAINT team_members_check CHECK ((updated_at >= joined_at)),
    CONSTRAINT team_members_check1 CHECK (((deputy_id IS NULL) OR (deputy_id <> id))),
    CONSTRAINT team_members_id_check CHECK ((length(id) > 0)),
    CONSTRAINT team_members_notification_prefs_json_check CHECK ((jsonb_typeof((notification_prefs_json)::jsonb) = 'object'::text)),
    CONSTRAINT team_members_timezone_check CHECK ((length(timezone) > 0))
);

CREATE TABLE tokens (
    id text NOT NULL,
    principal_id text NOT NULL,
    principal_kind text NOT NULL,
    owner text NOT NULL,
    token_hash text NOT NULL,
    scope_json text NOT NULL,
    label text DEFAULT ''::text NOT NULL,
    created_by text NOT NULL,
    created_by_kind text NOT NULL,
    created_at bigint NOT NULL,
    expires_at bigint,
    revoked_at bigint,
    CONSTRAINT tokens_check CHECK (((expires_at IS NULL) OR (expires_at > created_at))),
    CONSTRAINT tokens_check1 CHECK (((revoked_at IS NULL) OR (revoked_at >= created_at))),
    CONSTRAINT tokens_created_by_check CHECK ((length(created_by) > 0)),
    CONSTRAINT tokens_created_by_kind_check CHECK ((created_by_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'node'::text, 'kernel'::text]))),
    CONSTRAINT tokens_owner_check CHECK ((length(owner) > 0)),
    CONSTRAINT tokens_principal_id_check CHECK ((length(principal_id) > 0)),
    CONSTRAINT tokens_principal_kind_check CHECK ((principal_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'node'::text, 'viewer'::text]))),
    CONSTRAINT tokens_scope_json_check CHECK ((jsonb_typeof((scope_json)::jsonb) = 'object'::text)),
    CONSTRAINT tokens_token_hash_check CHECK (((length(token_hash) = 64) AND (token_hash ~ '^[0-9a-f]{64}$'::text)))
);

CREATE TABLE unclaimed_work (
    id text NOT NULL,
    observation_id text NOT NULL,
    state text NOT NULL,
    expires_at bigint NOT NULL,
    claimed_dossier_id text,
    resolved_at bigint,
    claim_actor_id text,
    claim_actor_kind text,
    claim_idempotency_key text,
    claim_request_sha256 text,
    CONSTRAINT unclaimed_work_check CHECK (((state = 'claimed'::text) = (claimed_dossier_id IS NOT NULL))),
    CONSTRAINT unclaimed_work_check1 CHECK (((state = 'open'::text) = (resolved_at IS NULL))),
    CONSTRAINT unclaimed_work_claim_actor_kind_check CHECK ((claim_actor_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'node'::text, 'kernel'::text]))),
    CONSTRAINT unclaimed_work_claim_idempotency_key_check CHECK ((length(claim_idempotency_key) > 0)),
    CONSTRAINT unclaimed_work_claim_request_sha256_check CHECK (((length(claim_request_sha256) = 64) AND (claim_request_sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT unclaimed_work_state_check CHECK ((state = ANY (ARRAY['open'::text, 'claimed'::text, 'expired'::text])))
);

CREATE TABLE verdicts (
    id text NOT NULL,
    artifact_sha256 text NOT NULL,
    dossier_id text NOT NULL,
    intent_rev bigint NOT NULL,
    decision text NOT NULL,
    severity text,
    reason text NOT NULL,
    production_scenario text,
    provenance text NOT NULL,
    principal_id text NOT NULL,
    principal_kind text NOT NULL,
    on_behalf_of text,
    source_msg_id text,
    quote text,
    grant_ref text,
    spot_checked boolean DEFAULT false NOT NULL,
    denied_at bigint,
    unsolicited boolean DEFAULT false NOT NULL,
    idempotency_key text NOT NULL,
    created_at bigint NOT NULL,
    CONSTRAINT verdicts_check CHECK (((provenance <> 'human'::text) OR (principal_kind = 'human'::text))),
    CONSTRAINT verdicts_check1 CHECK (((provenance <> 'agent'::text) OR (principal_kind = 'run'::text))),
    CONSTRAINT verdicts_check2 CHECK (((provenance <> 'l3-delegated'::text) OR ((principal_kind = 'l3'::text) AND (grant_ref IS NOT NULL)))),
    CONSTRAINT verdicts_check3 CHECK (((provenance <> 'human-relayed'::text) OR ((principal_kind = 'l3'::text) AND (on_behalf_of IS NOT NULL) AND (source_msg_id IS NOT NULL) AND (quote IS NOT NULL)))),
    CONSTRAINT verdicts_decision_check CHECK ((decision = ANY (ARRAY['approve'::text, 'reject'::text, 'modify'::text]))),
    CONSTRAINT verdicts_idempotency_key_check CHECK ((length(idempotency_key) > 0)),
    CONSTRAINT verdicts_intent_rev_check CHECK ((intent_rev > 0)),
    CONSTRAINT verdicts_principal_kind_check CHECK ((principal_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text]))),
    CONSTRAINT verdicts_provenance_check CHECK ((provenance = ANY (ARRAY['human'::text, 'human-relayed'::text, 'l3-delegated'::text, 'agent'::text]))),
    CONSTRAINT verdicts_severity_check CHECK ((severity = ANY (ARRAY['P0'::text, 'P1'::text, 'P2'::text, 'P3'::text])))
);

CREATE TABLE wake_triggers (
    id text NOT NULL,
    shard_key text NOT NULL,
    dossier_id text NOT NULL,
    intent_rev bigint NOT NULL,
    cause text NOT NULL,
    detail text NOT NULL,
    created_at bigint NOT NULL,
    consumed_by_run_id text,
    consumed_at bigint,
    CONSTRAINT wake_triggers_cause_check CHECK ((cause = ANY (ARRAY['acceptance_failure'::text, 'inconclusive'::text, 'coordination'::text, 'review_block'::text, 'l3_request'::text]))),
    CONSTRAINT wake_triggers_check CHECK ((consumed_at >= created_at)),
    CONSTRAINT wake_triggers_check1 CHECK (((consumed_by_run_id IS NULL) = (consumed_at IS NULL))),
    CONSTRAINT wake_triggers_intent_rev_check CHECK ((intent_rev > 0)),
    CONSTRAINT wake_triggers_shard_key_check CHECK ((length(shard_key) > 0))
);

ALTER TABLE ONLY audit_events ATTACH PARTITION audit_events_default DEFAULT;

ALTER TABLE ONLY outbox ALTER COLUMN cursor SET DEFAULT nextval('outbox_cursor_seq'::regclass);

ALTER TABLE ONLY alert_dossiers
    ADD CONSTRAINT alert_dossiers_pkey PRIMARY KEY (alert_id, dossier_id);

ALTER TABLE ONLY alerts
    ADD CONSTRAINT alerts_pkey PRIMARY KEY (id);

ALTER TABLE ONLY artifact_links
    ADD CONSTRAINT artifact_links_observation_id_key UNIQUE (observation_id);

ALTER TABLE ONLY artifact_links
    ADD CONSTRAINT artifact_links_pkey PRIMARY KEY (id);

ALTER TABLE ONLY artifacts
    ADD CONSTRAINT artifacts_pkey PRIMARY KEY (sha256);

ALTER TABLE ONLY ask_dossiers
    ADD CONSTRAINT ask_dossiers_pkey PRIMARY KEY (ask_id, dossier_id);

ALTER TABLE ONLY asks
    ADD CONSTRAINT asks_pkey PRIMARY KEY (id);

ALTER TABLE ONLY audit_events
    ADD CONSTRAINT audit_events_pkey PRIMARY KEY (event_id, at);

ALTER TABLE ONLY audit_events_default
    ADD CONSTRAINT audit_events_default_pkey PRIMARY KEY (event_id, at);

ALTER TABLE ONLY audit_findings
    ADD CONSTRAINT audit_findings_pkey PRIMARY KEY (id);

ALTER TABLE ONLY authorization_grants
    ADD CONSTRAINT authorization_grants_pkey PRIMARY KEY (id);

ALTER TABLE ONLY blind_samples
    ADD CONSTRAINT blind_samples_pkey PRIMARY KEY (id);

ALTER TABLE ONLY blind_samples
    ADD CONSTRAINT blind_samples_week_key_dossier_id_key UNIQUE (week_key, dossier_id);

ALTER TABLE ONLY budget_policies
    ADD CONSTRAINT budget_policies_pkey PRIMARY KEY (scope);

ALTER TABLE ONLY digests
    ADD CONSTRAINT digests_kind_addressee_period_key_key UNIQUE (kind, addressee, period_key);

ALTER TABLE ONLY digests
    ADD CONSTRAINT digests_pkey PRIMARY KEY (id);

ALTER TABLE ONLY dossier_dependencies
    ADD CONSTRAINT dossier_dependencies_pkey PRIMARY KEY (dossier_id, depends_on_id);

ALTER TABLE ONLY dossiers
    ADD CONSTRAINT dossiers_pkey PRIMARY KEY (id);

ALTER TABLE ONLY eval_cases
    ADD CONSTRAINT eval_cases_pkey PRIMARY KEY (id);

ALTER TABLE ONLY experiment_assignments
    ADD CONSTRAINT experiment_assignments_pkey PRIMARY KEY (experiment_id, dossier_id);

ALTER TABLE ONLY experiments
    ADD CONSTRAINT experiments_pkey PRIMARY KEY (id);

ALTER TABLE ONLY former_handles
    ADD CONSTRAINT former_handles_pkey PRIMARY KEY (handle);

ALTER TABLE ONLY genome_versions
    ADD CONSTRAINT genome_versions_label_key UNIQUE (label);

ALTER TABLE ONLY genome_versions
    ADD CONSTRAINT genome_versions_pkey PRIMARY KEY (track, ver);

ALTER TABLE ONLY hosted_l3_heartbeats
    ADD CONSTRAINT hosted_l3_heartbeats_pkey PRIMARY KEY (member_id);

ALTER TABLE ONLY hosted_l3_leases
    ADD CONSTRAINT hosted_l3_leases_pkey PRIMARY KEY (member_id);

ALTER TABLE ONLY key_results
    ADD CONSTRAINT key_results_pkey PRIMARY KEY (id);

ALTER TABLE ONLY l3_heartbeats
    ADD CONSTRAINT l3_heartbeats_pkey PRIMARY KEY (principal_id);

ALTER TABLE ONLY node_heartbeats
    ADD CONSTRAINT node_heartbeats_pkey PRIMARY KEY (node_id);

ALTER TABLE ONLY nodes
    ADD CONSTRAINT nodes_pkey PRIMARY KEY (id);

ALTER TABLE ONLY nodes
    ADD CONSTRAINT nodes_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY objectives
    ADD CONSTRAINT objectives_pkey PRIMARY KEY (id);

ALTER TABLE ONLY observations
    ADD CONSTRAINT observations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY observations
    ADD CONSTRAINT observations_repo_id_git_oid_key UNIQUE (repo_id, git_oid);

ALTER TABLE ONLY outbox
    ADD CONSTRAINT outbox_event_id_key UNIQUE (event_id);

ALTER TABLE ONLY outbox
    ADD CONSTRAINT outbox_event_pair UNIQUE (event_id, event_at);

ALTER TABLE ONLY outbox
    ADD CONSTRAINT outbox_pkey PRIMARY KEY (cursor);

ALTER TABLE ONLY path_claims
    ADD CONSTRAINT path_claims_pkey PRIMARY KEY (id);

ALTER TABLE ONLY pools
    ADD CONSTRAINT pools_pkey PRIMARY KEY (id);

ALTER TABLE ONLY probe_results
    ADD CONSTRAINT probe_results_pkey PRIMARY KEY (id);

ALTER TABLE ONLY probe_results
    ADD CONSTRAINT probe_results_run_id_delivery_sha256_check_id_key UNIQUE (run_id, delivery_sha256, check_id);

ALTER TABLE ONLY proposals
    ADD CONSTRAINT proposals_pkey PRIMARY KEY (id);

ALTER TABLE ONLY repositories
    ADD CONSTRAINT repositories_pkey PRIMARY KEY (id);

ALTER TABLE ONLY repositories
    ADD CONSTRAINT repositories_root_key UNIQUE (root);

ALTER TABLE ONLY runs
    ADD CONSTRAINT runs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY shadow_observations
    ADD CONSTRAINT shadow_observations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY shadow_observations
    ADD CONSTRAINT shadow_observations_proposal_id_dossier_id_baseline_run_id_key UNIQUE (proposal_id, dossier_id, baseline_run_id);

ALTER TABLE ONLY shard_locks
    ADD CONSTRAINT shard_locks_pkey PRIMARY KEY (shard_key);

ALTER TABLE ONLY side_effects
    ADD CONSTRAINT side_effects_dossier_id_intent_rev_action_target_key UNIQUE (dossier_id, intent_rev, action, target);

ALTER TABLE ONLY side_effects
    ADD CONSTRAINT side_effects_pkey PRIMARY KEY (op_id);

ALTER TABLE ONLY steer_conflicts
    ADD CONSTRAINT steer_conflicts_pkey PRIMARY KEY (id);

ALTER TABLE ONLY steers
    ADD CONSTRAINT steers_pkey PRIMARY KEY (id);

ALTER TABLE ONLY team_members
    ADD CONSTRAINT team_members_pkey PRIMARY KEY (id);

ALTER TABLE ONLY tokens
    ADD CONSTRAINT tokens_pkey PRIMARY KEY (id);

ALTER TABLE ONLY tokens
    ADD CONSTRAINT tokens_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY unclaimed_work
    ADD CONSTRAINT unclaimed_work_observation_id_key UNIQUE (observation_id);

ALTER TABLE ONLY unclaimed_work
    ADD CONSTRAINT unclaimed_work_pkey PRIMARY KEY (id);

ALTER TABLE ONLY verdicts
    ADD CONSTRAINT verdicts_pkey PRIMARY KEY (id);

ALTER TABLE ONLY verdicts
    ADD CONSTRAINT verdicts_principal_id_idempotency_key_key UNIQUE (principal_id, idempotency_key);

ALTER TABLE ONLY wake_triggers
    ADD CONSTRAINT wake_triggers_pkey PRIMARY KEY (id);

CREATE INDEX alert_dossiers_reverse ON alert_dossiers USING btree (dossier_id);

CREATE INDEX alerts_open_group ON alerts USING btree (state, addressee, root_cause_key);

CREATE UNIQUE INDEX alerts_open_root_cause ON alerts USING btree (kind, root_cause_key) WHERE (state = 'open'::text);

CREATE INDEX artifact_links_dossier ON artifact_links USING btree (dossier_id, intent_rev);

CREATE UNIQUE INDEX artifact_links_run ON artifact_links USING btree (run_id, artifact_sha256) WHERE (run_id IS NOT NULL);

CREATE INDEX ask_dossiers_reverse ON ask_dossiers USING btree (dossier_id);

CREATE INDEX asks_deadline ON asks USING btree (state, deadline);

CREATE INDEX asks_group ON asks USING btree (addressee, root_cause_key) WHERE (state = 'open'::text);

CREATE INDEX audit_events_action_token ON ONLY audit_events USING btree (actor_id, ((((detail_json)::jsonb -> 'action'::text) ->> 'token'::text))) WHERE ((((detail_json)::jsonb -> 'action'::text) ->> 'token'::text) IS NOT NULL);

CREATE INDEX audit_events_default_actor_id_expr_idx ON audit_events_default USING btree (actor_id, ((((detail_json)::jsonb -> 'action'::text) ->> 'token'::text))) WHERE ((((detail_json)::jsonb -> 'action'::text) ->> 'token'::text) IS NOT NULL);

CREATE INDEX audit_events_window ON ONLY audit_events USING btree (at, kind);

CREATE INDEX audit_events_default_at_kind_idx ON audit_events_default USING btree (at, kind);

CREATE INDEX audit_events_dossier ON ONLY audit_events USING btree (dossier_id, dossier_rev) WHERE (dossier_rev IS NOT NULL);

CREATE INDEX audit_events_default_dossier_id_dossier_rev_idx ON audit_events_default USING btree (dossier_id, dossier_rev) WHERE (dossier_rev IS NOT NULL);

CREATE INDEX audit_events_dossier_kind ON ONLY audit_events USING btree (dossier_id, kind);

CREATE INDEX audit_events_default_dossier_id_kind_idx ON audit_events_default USING btree (dossier_id, kind);

CREATE INDEX audit_events_kind ON ONLY audit_events USING btree (kind);

CREATE INDEX audit_events_default_kind_idx ON audit_events_default USING btree (kind);

CREATE UNIQUE INDEX audit_findings_active_dedupe ON audit_findings USING btree (dedupe_key) WHERE (state = ANY (ARRAY['open'::text, 'acknowledged'::text]));

CREATE INDEX audit_findings_addressee ON audit_findings USING btree (addressee, created_at);

CREATE INDEX audit_findings_cooldown ON audit_findings USING btree (dossier_id, category, created_at);

CREATE INDEX audit_findings_dossier ON audit_findings USING btree (dossier_id, created_at);

CREATE INDEX audit_findings_expiry ON audit_findings USING btree (state, expires_at);

CREATE INDEX audit_findings_shard ON audit_findings USING btree (shard_key, created_at);

CREATE INDEX authorization_grants_grantee ON authorization_grants USING btree (grantee_id, human_id);

CREATE INDEX blind_samples_dossier ON blind_samples USING btree (dossier_id);

CREATE INDEX blind_samples_week ON blind_samples USING btree (week_key, state);

CREATE INDEX digests_kind_sent ON digests USING btree (kind, sent_at);

CREATE INDEX dossier_dependencies_reverse ON dossier_dependencies USING btree (depends_on_id);

CREATE INDEX dossiers_active ON dossiers USING btree (id) WHERE (state <> ALL (ARRAY['confirmed'::text, 'cancelled'::text]));

CREATE UNIQUE INDEX dossiers_alias ON dossiers USING btree (alias) WHERE (alias IS NOT NULL);

CREATE INDEX dossiers_kr ON dossiers USING btree (kr_id);

CREATE INDEX dossiers_waiting ON dossiers USING btree (state, waiting_on, last_event_at);

CREATE INDEX eval_cases_dossier ON eval_cases USING btree (dossier_id);

CREATE INDEX eval_cases_recorded ON eval_cases USING btree (recorded_at, id);

CREATE INDEX experiment_assignments_dossier ON experiment_assignments USING btree (dossier_id);

CREATE UNIQUE INDEX experiments_active_layer ON experiments USING btree (layer) WHERE (state = 'active'::text);

CREATE INDEX experiments_proposal ON experiments USING btree (proposal_id);

CREATE INDEX former_handles_parent ON former_handles USING btree (kind, parent_id);

CREATE UNIQUE INDEX genome_versions_active ON genome_versions USING btree (track) WHERE active;

CREATE INDEX genome_versions_created ON genome_versions USING btree (track, created_at);

CREATE UNIQUE INDEX key_results_alias ON key_results USING btree (alias) WHERE (alias IS NOT NULL);

CREATE INDEX l3_heartbeats_owner ON l3_heartbeats USING btree (owner);

CREATE UNIQUE INDEX objectives_alias ON objectives USING btree (alias) WHERE (alias IS NOT NULL);

CREATE INDEX observations_window ON observations USING btree (observed_at, repo_id);

CREATE UNIQUE INDEX outbox_dossier_revision ON outbox USING btree (rev_dossier_id, rev_dossier_rev) WHERE (rev_dossier_rev IS NOT NULL);

CREATE INDEX path_claims_active_repo ON path_claims USING btree (repo_id) WHERE (released_at IS NULL);

CREATE INDEX path_claims_run ON path_claims USING btree (run_id) WHERE (released_at IS NULL);

CREATE INDEX pools_circuit ON pools USING btree (circuit, retry_at);

CREATE INDEX pools_node_runtime ON pools USING btree (node_id, runtime);

CREATE INDEX probe_results_delivery ON probe_results USING btree (dossier_id, intent_rev, delivery_sha256);

CREATE INDEX proposals_created ON proposals USING btree (created_at);

CREATE INDEX proposals_state ON proposals USING btree (state, expires_at);

CREATE INDEX runs_active ON runs USING btree (id) WHERE (ended_at IS NULL);

CREATE INDEX runs_dossier ON runs USING btree (dossier_id);

CREATE INDEX runs_lease_expiry ON runs USING btree (lease_expires_at) WHERE ((ended_at IS NULL) AND (lease_expires_at IS NOT NULL));

CREATE INDEX runs_queued ON runs USING btree (started_at, id) WHERE ((ended_at IS NULL) AND (lease_epoch = 0));

CREATE INDEX shadow_observations_proposal ON shadow_observations USING btree (proposal_id, recorded_at);

CREATE INDEX side_effects_dossier ON side_effects USING btree (dossier_id, state);

CREATE INDEX side_effects_run ON side_effects USING btree (run_id);

CREATE INDEX steer_conflicts_dossier ON steer_conflicts USING btree (dossier_id, resolved_at);

CREATE INDEX steers_dossier_time ON steers USING btree (dossier_id, created_at, id);

CREATE INDEX steers_live_pending ON steers USING btree (dossier_id, live) WHERE (live AND (delivered_at IS NULL));

CREATE INDEX tokens_owner ON tokens USING btree (owner);

CREATE INDEX tokens_principal ON tokens USING btree (principal_id, principal_kind);

CREATE INDEX unclaimed_expiry ON unclaimed_work USING btree (state, expires_at);

CREATE UNIQUE INDEX unclaimed_work_claim_key ON unclaimed_work USING btree (claim_actor_id, claim_idempotency_key) WHERE (claim_idempotency_key IS NOT NULL);

CREATE INDEX verdicts_dossier ON verdicts USING btree (dossier_id, intent_rev, artifact_sha256);

CREATE INDEX wake_triggers_dossier ON wake_triggers USING btree (dossier_id, intent_rev);

CREATE INDEX wake_triggers_pending ON wake_triggers USING btree (shard_key, created_at) WHERE (consumed_by_run_id IS NULL);

ALTER INDEX audit_events_action_token ATTACH PARTITION audit_events_default_actor_id_expr_idx;

ALTER INDEX audit_events_window ATTACH PARTITION audit_events_default_at_kind_idx;

ALTER INDEX audit_events_dossier ATTACH PARTITION audit_events_default_dossier_id_dossier_rev_idx;

ALTER INDEX audit_events_dossier_kind ATTACH PARTITION audit_events_default_dossier_id_kind_idx;

ALTER INDEX audit_events_kind ATTACH PARTITION audit_events_default_kind_idx;

ALTER INDEX audit_events_pkey ATTACH PARTITION audit_events_default_pkey;

CREATE TRIGGER audit_events_no_delete BEFORE DELETE ON audit_events FOR EACH ROW EXECUTE FUNCTION teuet_reject_mutation();

CREATE TRIGGER audit_events_no_update BEFORE UPDATE ON audit_events FOR EACH ROW EXECUTE FUNCTION teuet_reject_mutation();

CREATE TRIGGER outbox_no_delete BEFORE DELETE ON outbox FOR EACH ROW EXECUTE FUNCTION teuet_reject_mutation();

CREATE TRIGGER outbox_no_update BEFORE UPDATE ON outbox FOR EACH ROW EXECUTE FUNCTION teuet_reject_mutation();

CREATE TRIGGER outbox_notify_insert AFTER INSERT ON outbox FOR EACH ROW EXECUTE FUNCTION teuet_notify_outbox();

CREATE CONSTRAINT TRIGGER outbox_revision_match AFTER INSERT ON outbox DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION teuet_match_outbox_revision();

ALTER TABLE ONLY alert_dossiers
    ADD CONSTRAINT alert_dossiers_alert_id_fkey FOREIGN KEY (alert_id) REFERENCES alerts(id);

ALTER TABLE ONLY alert_dossiers
    ADD CONSTRAINT alert_dossiers_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY alerts
    ADD CONSTRAINT alerts_pool_id_fkey FOREIGN KEY (pool_id) REFERENCES pools(id);

ALTER TABLE ONLY artifact_links
    ADD CONSTRAINT artifact_links_artifact_sha256_fkey FOREIGN KEY (artifact_sha256) REFERENCES artifacts(sha256);

ALTER TABLE ONLY artifact_links
    ADD CONSTRAINT artifact_links_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY artifact_links
    ADD CONSTRAINT artifact_links_observation_id_fkey FOREIGN KEY (observation_id) REFERENCES observations(id);

ALTER TABLE ONLY artifact_links
    ADD CONSTRAINT artifact_links_run_id_fkey FOREIGN KEY (run_id) REFERENCES runs(id);

ALTER TABLE ONLY ask_dossiers
    ADD CONSTRAINT ask_dossiers_ask_id_fkey FOREIGN KEY (ask_id) REFERENCES asks(id);

ALTER TABLE ONLY ask_dossiers
    ADD CONSTRAINT ask_dossiers_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY asks
    ADD CONSTRAINT asks_answer_verdict_id_fkey FOREIGN KEY (answer_verdict_id) REFERENCES verdicts(id);

ALTER TABLE audit_events
    ADD CONSTRAINT audit_events_outbox_pair_fk FOREIGN KEY (event_id, at) REFERENCES outbox(event_id, event_at) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE ONLY audit_findings
    ADD CONSTRAINT audit_findings_auditor_run_id_fkey FOREIGN KEY (auditor_run_id) REFERENCES runs(id);

ALTER TABLE ONLY audit_findings
    ADD CONSTRAINT audit_findings_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY blind_samples
    ADD CONSTRAINT blind_samples_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY dossier_dependencies
    ADD CONSTRAINT dossier_dependencies_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY dossiers
    ADD CONSTRAINT dossiers_delivery_sha256_fkey FOREIGN KEY (delivery_sha256) REFERENCES artifacts(sha256);

ALTER TABLE ONLY dossiers
    ADD CONSTRAINT dossiers_kr_id_fkey FOREIGN KEY (kr_id) REFERENCES key_results(id);

ALTER TABLE ONLY eval_cases
    ADD CONSTRAINT eval_cases_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY experiment_assignments
    ADD CONSTRAINT experiment_assignments_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY experiment_assignments
    ADD CONSTRAINT experiment_assignments_experiment_id_fkey FOREIGN KEY (experiment_id) REFERENCES experiments(id);

ALTER TABLE ONLY experiment_assignments
    ADD CONSTRAINT experiment_assignments_pool_id_fkey FOREIGN KEY (pool_id) REFERENCES pools(id);

ALTER TABLE ONLY experiments
    ADD CONSTRAINT experiments_proposal_id_fkey FOREIGN KEY (proposal_id) REFERENCES proposals(id);

ALTER TABLE ONLY key_results
    ADD CONSTRAINT key_results_objective_id_fkey FOREIGN KEY (objective_id) REFERENCES objectives(id);

ALTER TABLE ONLY node_heartbeats
    ADD CONSTRAINT node_heartbeats_node_id_fkey FOREIGN KEY (node_id) REFERENCES nodes(id);

ALTER TABLE ONLY observations
    ADD CONSTRAINT observations_artifact_sha256_fkey FOREIGN KEY (artifact_sha256) REFERENCES artifacts(sha256);

ALTER TABLE ONLY observations
    ADD CONSTRAINT observations_auto_linked_dossier_id_fkey FOREIGN KEY (auto_linked_dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY observations
    ADD CONSTRAINT observations_repo_id_fkey FOREIGN KEY (repo_id) REFERENCES repositories(id);

ALTER TABLE ONLY outbox
    ADD CONSTRAINT outbox_audit_fk FOREIGN KEY (event_id, event_at) REFERENCES audit_events(event_id, at) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE ONLY path_claims
    ADD CONSTRAINT path_claims_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY path_claims
    ADD CONSTRAINT path_claims_repo_id_fkey FOREIGN KEY (repo_id) REFERENCES repositories(id);

ALTER TABLE ONLY path_claims
    ADD CONSTRAINT path_claims_run_id_fkey FOREIGN KEY (run_id) REFERENCES runs(id);

ALTER TABLE ONLY pools
    ADD CONSTRAINT pools_node_id_fkey FOREIGN KEY (node_id) REFERENCES nodes(id);

ALTER TABLE ONLY probe_results
    ADD CONSTRAINT probe_results_delivery_sha256_fkey FOREIGN KEY (delivery_sha256) REFERENCES artifacts(sha256);

ALTER TABLE ONLY probe_results
    ADD CONSTRAINT probe_results_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY probe_results
    ADD CONSTRAINT probe_results_evidence_sha256_fkey FOREIGN KEY (evidence_sha256) REFERENCES artifacts(sha256);

ALTER TABLE ONLY probe_results
    ADD CONSTRAINT probe_results_run_id_fkey FOREIGN KEY (run_id) REFERENCES runs(id);

ALTER TABLE ONLY proposals
    ADD CONSTRAINT proposals_proposer_run_id_fkey FOREIGN KEY (proposer_run_id) REFERENCES runs(id);

ALTER TABLE ONLY runs
    ADD CONSTRAINT runs_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY runs
    ADD CONSTRAINT runs_failover_from_fkey FOREIGN KEY (failover_from) REFERENCES runs(id);

ALTER TABLE ONLY runs
    ADD CONSTRAINT runs_shadow_of_run_id_fkey FOREIGN KEY (shadow_of_run_id) REFERENCES runs(id);

ALTER TABLE ONLY runs
    ADD CONSTRAINT runs_shadow_proposal_fk FOREIGN KEY (shadow_proposal_id) REFERENCES proposals(id);

ALTER TABLE ONLY shadow_observations
    ADD CONSTRAINT shadow_observations_baseline_run_id_fkey FOREIGN KEY (baseline_run_id) REFERENCES runs(id);

ALTER TABLE ONLY shadow_observations
    ADD CONSTRAINT shadow_observations_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY shadow_observations
    ADD CONSTRAINT shadow_observations_proposal_id_fkey FOREIGN KEY (proposal_id) REFERENCES proposals(id);

ALTER TABLE ONLY shadow_observations
    ADD CONSTRAINT shadow_observations_shadow_run_id_fkey FOREIGN KEY (shadow_run_id) REFERENCES runs(id);

ALTER TABLE ONLY shard_locks
    ADD CONSTRAINT shard_locks_holder_run_id_fkey FOREIGN KEY (holder_run_id) REFERENCES runs(id);

ALTER TABLE ONLY side_effects
    ADD CONSTRAINT side_effects_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY side_effects
    ADD CONSTRAINT side_effects_run_id_fkey FOREIGN KEY (run_id) REFERENCES runs(id);

ALTER TABLE ONLY steer_conflicts
    ADD CONSTRAINT steer_conflicts_challenging_steer_id_fkey FOREIGN KEY (challenging_steer_id) REFERENCES steers(id);

ALTER TABLE ONLY steer_conflicts
    ADD CONSTRAINT steer_conflicts_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY steer_conflicts
    ADD CONSTRAINT steer_conflicts_effective_steer_id_fkey FOREIGN KEY (effective_steer_id) REFERENCES steers(id);

ALTER TABLE ONLY steer_conflicts
    ADD CONSTRAINT steer_conflicts_previous_steer_id_fkey FOREIGN KEY (previous_steer_id) REFERENCES steers(id);

ALTER TABLE ONLY steer_conflicts
    ADD CONSTRAINT steer_conflicts_resolution_steer_id_fkey FOREIGN KEY (resolution_steer_id) REFERENCES steers(id);

ALTER TABLE ONLY steer_conflicts
    ADD CONSTRAINT steer_conflicts_resolution_verdict_id_fkey FOREIGN KEY (resolution_verdict_id) REFERENCES verdicts(id);

ALTER TABLE ONLY steers
    ADD CONSTRAINT steers_ask_id_fkey FOREIGN KEY (ask_id) REFERENCES asks(id);

ALTER TABLE ONLY steers
    ADD CONSTRAINT steers_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY unclaimed_work
    ADD CONSTRAINT unclaimed_work_claimed_dossier_id_fkey FOREIGN KEY (claimed_dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY unclaimed_work
    ADD CONSTRAINT unclaimed_work_observation_id_fkey FOREIGN KEY (observation_id) REFERENCES observations(id);

ALTER TABLE ONLY verdicts
    ADD CONSTRAINT verdicts_artifact_sha256_fkey FOREIGN KEY (artifact_sha256) REFERENCES artifacts(sha256);

ALTER TABLE ONLY verdicts
    ADD CONSTRAINT verdicts_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);

ALTER TABLE ONLY wake_triggers
    ADD CONSTRAINT wake_triggers_consumed_by_run_id_fkey FOREIGN KEY (consumed_by_run_id) REFERENCES runs(id);

ALTER TABLE ONLY wake_triggers
    ADD CONSTRAINT wake_triggers_dossier_id_fkey FOREIGN KEY (dossier_id) REFERENCES dossiers(id);
