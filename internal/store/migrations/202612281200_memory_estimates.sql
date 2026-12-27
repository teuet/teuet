ALTER TABLE runs ADD COLUMN memory_repo TEXT;
UPDATE runs SET memory_repo = (
    SELECT json_extract(repo_targets_json, '$[0].repo_id') FROM dossiers
    WHERE id = runs.dossier_id AND json_extract(repo_targets_json, '$[1].repo_id') IS NULL
) WHERE lease_epoch > 0 AND dossier_id IS NOT NULL;
UPDATE runs SET memory_repo = substr(trigger_kind, 13, instr(substr(trigger_kind, 13), ':') - 1)
WHERE lease_epoch > 0 AND role = 'verifier' AND substr(trigger_kind, 1, 12) = 'batch_suite:';
CREATE INDEX runs_memory_node_role ON runs(node_id, role, ended_at DESC, id DESC)
WHERE ended_at IS NOT NULL AND json_extract(resources, '$.process.peak_bytes') IS NOT NULL
    AND COALESCE(json_extract(resources, '$.process.peak_unavailable'), '') = '';
CREATE INDEX runs_memory_repo_role ON runs(node_id, memory_repo, role, ended_at DESC, id DESC)
WHERE memory_repo IS NOT NULL AND ended_at IS NOT NULL AND json_extract(resources, '$.process.peak_bytes') IS NOT NULL
    AND COALESCE(json_extract(resources, '$.process.peak_unavailable'), '') = '';
