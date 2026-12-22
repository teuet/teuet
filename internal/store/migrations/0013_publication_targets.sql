-- One publication target per branch replaces the single target of a repository. The external target
-- string stays the same, so the operation ID of an open change does too.
ALTER TABLE repositories ADD COLUMN targets_json TEXT NOT NULL DEFAULT '[]'
    CHECK (json_valid(targets_json) AND json_type(targets_json) = 'array');

UPDATE repositories SET targets_json = json_array(json_object('branch', 'refs/heads/main', 'publish_to', publish_to))
    WHERE publish_to <> '';

ALTER TABLE repositories DROP COLUMN publish_to;
