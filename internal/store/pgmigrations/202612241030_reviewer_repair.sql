-- The commit with which a reviewer repaired what it found is kept on its verdict.
ALTER TABLE verdicts ADD COLUMN repair_json text
    CONSTRAINT verdicts_repair_json_check CHECK (jsonb_typeof(repair_json::jsonb) = 'object');
