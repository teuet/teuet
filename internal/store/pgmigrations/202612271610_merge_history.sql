-- Store obsolete merge coordination evidence in the item's existing history.
-- Keep event identities and outbox cursors so prior links still resolve.
ALTER TABLE audit_events DISABLE TRIGGER audit_events_append_only;

-- External publishers still verify their landed result.
CREATE TEMP TABLE publisher_items AS
SELECT DISTINCT dossier_id FROM side_effects
WHERE action = 'merge' AND state = 'committed' AND target NOT LIKE '%refs/heads/%';

CREATE TEMP TABLE published_check_runs AS
SELECT DISTINCT e.entity_id AS id
FROM audit_events e
WHERE e.kind IN ('run.leased', 'merge.held_batch_checked')
  AND EXISTS (
    SELECT 1 FROM jsonb_array_elements(COALESCE(NULLIF(e.detail_json::jsonb->'changes', 'null'::jsonb), '[]'::jsonb)) WITH ORDINALITY AS c(value, ord)
    WHERE c.value->>'field' = 'batch_published_commit'
       OR (c.value->>'field' = 'verifier_published_oid'
           AND NOT EXISTS (SELECT 1 FROM publisher_items p WHERE p.dossier_id = e.dossier_id))
  );

-- A passing receipt can stand as ordinary evidence when there is no delivery check.
-- Keep all other receipts as readable evidence without making them current checks.
CREATE TEMP TABLE archived_merge_probes AS
WITH candidates AS (
    SELECT p.id, p.result,
           row_number() OVER (PARTITION BY p.dossier_id, p.intent_rev, p.delivery_sha256, p.check_id
                              ORDER BY p.recorded_at DESC, p.id DESC) AS recency,
           EXISTS (
               SELECT 1 FROM probe_results q
               WHERE q.dossier_id = p.dossier_id AND q.intent_rev = p.intent_rev
                 AND q.delivery_sha256 = p.delivery_sha256 AND q.check_id = p.check_id
                 AND NOT EXISTS (SELECT 1 FROM published_check_runs r WHERE r.id = q.run_id)
           ) AS has_delivery_check
    FROM probe_results p JOIN published_check_runs r ON r.id = p.run_id
)
SELECT id FROM candidates WHERE has_delivery_check OR recency > 1 OR result <> 'pass';

UPDATE probe_results
SET check_id = 'Check after publication: ' || check_id
WHERE id IN (SELECT id FROM archived_merge_probes);

UPDATE audit_events AS e
SET kind = 'dossier.activity_recorded',
    detail_json = jsonb_set(e.detail_json::jsonb, '{reason_code}', to_jsonb(('Check after publication' || COALESCE(' (' || NULLIF(e.detail_json::jsonb->>'reason_code', '') || ')', ''))::text))::text
WHERE kind = 'probe.result' AND entity_id IN (SELECT id FROM archived_merge_probes);

DROP TABLE archived_merge_probes;
DROP TABLE published_check_runs;

-- Expire the old branch and stack leases. The normal lost-lease sweep reconciles
-- their effects, releases claims and schedules whatever each item needs next.
UPDATE runs
SET lease_expires_at = COALESCE(leased_at, queued_at)
WHERE ended_at IS NULL AND lease_expires_at IS NOT NULL AND EXISTS (
    SELECT 1 FROM audit_events e
    WHERE e.entity_id = runs.id AND e.kind = 'run.leased' AND EXISTS (
        SELECT 1 FROM jsonb_array_elements(COALESCE(NULLIF(e.detail_json::jsonb->'changes', 'null'::jsonb), '[]'::jsonb)) WITH ORDINALITY AS c(value, ord)
        WHERE c.value->>'field' IN ('held_merge_batch', 'held_merge_target', 'check_round_target')
           OR (c.value->>'field' = 'verifier_published_oid'
               AND NOT EXISTS (SELECT 1 FROM publisher_items p WHERE p.dossier_id = e.dossier_id))
    )
);

UPDATE audit_events AS e
SET detail_json = jsonb_set(e.detail_json::jsonb, '{changes}', (SELECT jsonb_agg(CASE
                WHEN c.value->>'field' IN ('held_merge_batch', 'held_merge_prior_hold', 'held_merge_target', 'held_merge_failure_evidence',
                'check_round_target', 'batch_published_commit', 'probe_merge',
                'replay_basis', 'check_replay', 'target_commit', 'tested_tree')
                    OR (c.value->>'field' = 'verifier_published_oid'
                        AND NOT EXISTS (SELECT 1 FROM publisher_items p WHERE p.dossier_id = e.dossier_id))
                THEN jsonb_build_object('field', 'detail', 'before', NULL, 'after', 'Merge evidence (' || (c.value->>'field') || '): ' || c.value::text) ELSE c.value END ORDER BY c.ord)
           FROM jsonb_array_elements(COALESCE(NULLIF(e.detail_json::jsonb->'changes', 'null'::jsonb), '[]'::jsonb)) WITH ORDINALITY AS c(value, ord)))::text
WHERE EXISTS (
    SELECT 1 FROM jsonb_array_elements(COALESCE(NULLIF(e.detail_json::jsonb->'changes', 'null'::jsonb), '[]'::jsonb)) WITH ORDINALITY AS c(value, ord)
    WHERE c.value->>'field' IN ('held_merge_batch', 'held_merge_prior_hold', 'held_merge_target', 'held_merge_failure_evidence',
                'check_round_target', 'batch_published_commit', 'probe_merge',
                'replay_basis', 'check_replay', 'target_commit', 'tested_tree')
                    OR (c.value->>'field' = 'verifier_published_oid'
                        AND NOT EXISTS (SELECT 1 FROM publisher_items p WHERE p.dossier_id = e.dossier_id))
);

UPDATE audit_events AS e
SET kind = 'dossier.activity_recorded',
    detail_json = jsonb_set(e.detail_json::jsonb, '{reason_code}', to_jsonb((CASE kind
        WHEN 'merge.held_batch_checked' THEN 'Checked a group of deliveries together'
        ELSE 'Resolved a check failure after publication'
    END || COALESCE(': ' || NULLIF(e.detail_json::jsonb->>'reason_code', ''), ''))::text))::text
WHERE kind = 'merge.held_batch_checked'
   OR (kind = 'probe.post_merge_regression_disposed'
       AND NOT EXISTS (SELECT 1 FROM publisher_items p WHERE p.dossier_id = e.dossier_id));

UPDATE audit_events AS e
SET kind = 'dossier.activity_recorded',
    detail_json = jsonb_set(e.detail_json::jsonb, '{reason_code}', to_jsonb((CASE e.detail_json::jsonb->>'reason_code' WHEN 'close_check' THEN 'Requested a check after publication'
        ELSE 'Closed a check after publication' END)::text))::text
WHERE kind = 'l2.decision' AND e.detail_json::jsonb->>'reason_code' IN ('close_check', 'check_closed')
  AND NOT EXISTS (SELECT 1 FROM publisher_items p WHERE p.dossier_id = e.dossier_id);

UPDATE audit_events AS e
SET detail_json = jsonb_set(e.detail_json::jsonb, '{reason_code}', to_jsonb(('Combined merge check failed' || substr(e.detail_json::jsonb->>'reason_code', length('combined_failure') + 1))::text))::text
WHERE kind = 'side_effect.fence_rejected'
  AND (e.detail_json::jsonb->>'reason_code' = 'combined_failure' OR e.detail_json::jsonb->>'reason_code' LIKE 'combined_failure %');

UPDATE audit_events AS e
SET detail_json = jsonb_set(e.detail_json::jsonb, '{reason_code}', to_jsonb(('stale_base')::text))::text
WHERE kind = 'side_effect.fence_rejected' AND e.detail_json::jsonb->>'reason_code' = 'speculative_merge_rejected';

UPDATE side_effects
SET reason = CASE WHEN reason = 'speculative_merge_rejected' THEN 'stale_base'
                  ELSE 'Combined merge check failed' || substr(reason, length('combined_failure') + 1)
             END
WHERE action = 'merge' AND state = 'fence_rejected'
  AND (reason IN ('speculative_merge_rejected', 'combined_failure') OR reason LIKE 'combined_failure %');

-- Preserve the question, options and answer as an ordinary item question.
UPDATE asks
SET root_cause_key = 'Check after publication: ' || substr(root_cause_key, length('post_merge_regression:') + 1)
WHERE substr(root_cause_key, 1, length('post_merge_regression:')) = 'post_merge_regression:'
  AND NOT EXISTS (
      SELECT 1 FROM ask_dossiers a JOIN publisher_items p ON p.dossier_id = a.dossier_id
      WHERE a.ask_id = asks.id
  );

UPDATE wake_triggers
SET cause = 'coordination', detail = 'Check after publication: ' || detail
WHERE cause = 'post_merge_failure'
  AND NOT EXISTS (SELECT 1 FROM publisher_items p WHERE p.dossier_id = wake_triggers.dossier_id);

UPDATE runs SET cause = 'coordination'
WHERE cause = 'post_merge_failure'
  AND NOT EXISTS (SELECT 1 FROM publisher_items p WHERE p.dossier_id = runs.dossier_id);

DROP TABLE publisher_items;

ALTER TABLE audit_events ENABLE TRIGGER audit_events_append_only;
