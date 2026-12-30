CREATE INDEX runs_pool_route ON runs(pool_id, runtime, queued_at DESC, id DESC)
WHERE node_id <> '' AND model <> '';

CREATE INDEX runs_profile_samples ON runs(runtime, model, effort, dossier_id, queued_at, outcome)
WHERE ended_at IS NOT NULL AND outcome IS NOT NULL;

CREATE INDEX dossiers_owner_activity ON dossiers(owner, last_event_at DESC);
CREATE INDEX dossiers_created ON dossiers(created_at);
