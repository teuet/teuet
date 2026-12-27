ALTER TABLE runs ADD COLUMN resources TEXT COLLATE "C";
CREATE INDEX runs_ended ON runs(ended_at) WHERE ended_at IS NOT NULL;
CREATE INDEX audit_wait_start ON audit_events(CAST(json_extract(detail_json, '$.wait_span.start') AS BIGINT)) WHERE CAST(json_extract(detail_json, '$.wait_span.start') AS BIGINT) IS NOT NULL;
