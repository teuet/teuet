-- The commit with which a reviewer repaired what it found is kept on its verdict.
ALTER TABLE verdicts ADD COLUMN repair_json TEXT
    CHECK (json_valid(repair_json) AND json_type(repair_json) = 'object');
