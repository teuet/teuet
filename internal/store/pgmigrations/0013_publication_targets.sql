-- One publication target per branch replaces the single target of a repository. The external target
-- string stays the same, so the operation ID of an open change does too.
ALTER TABLE repositories ADD COLUMN targets_json text NOT NULL DEFAULT '[]'
    CONSTRAINT repositories_targets_json_check CHECK (jsonb_typeof(targets_json::jsonb) = 'array');

UPDATE repositories SET targets_json = jsonb_build_array(jsonb_build_object('branch', 'refs/heads/main', 'publish_to', publish_to))::text
    WHERE publish_to <> '';

ALTER TABLE repositories DROP COLUMN publish_to;
