-- What a review found is kept as facts, with whether each finding blocked.
ALTER TABLE verdicts ADD COLUMN findings_json text
    CONSTRAINT verdicts_findings_json_check CHECK (jsonb_typeof(findings_json::jsonb) = 'array');
