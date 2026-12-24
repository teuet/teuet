-- What a review found is kept as facts, with whether each finding blocked.
ALTER TABLE verdicts ADD COLUMN findings_json TEXT
    CHECK (json_valid(findings_json) AND json_type(findings_json) = 'array');
