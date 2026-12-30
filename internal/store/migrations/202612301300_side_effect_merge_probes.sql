CREATE INDEX side_effects_merge_probes ON side_effects(op_id) WHERE
(action = 'merge' AND (
    state = 'outcome_unknown'
    OR (state = 'committed' AND COALESCE(result_ref, '') = '' AND replace(target, 'refs/heads/', '') <> target)
    OR (replace(target, 'refs/heads/', '') = target AND (
        state = 'submitted'
        OR (state = 'fence_rejected' AND COALESCE(result_ref, '') <> ''
            AND substr(COALESCE(reason, '') || ':', 1, length('external_closed:')) <> 'external_closed:'
            AND substr(COALESCE(reason, '') || ':', 1, length('external_withdrawn:')) <> 'external_withdrawn:'
            AND substr(COALESCE(reason, '') || ':', 1, length('external_content_mismatch:')) <> 'external_content_mismatch:')
    ))
)) IS TRUE;
