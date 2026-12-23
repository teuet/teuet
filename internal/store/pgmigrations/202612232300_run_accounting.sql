ALTER TABLE runs ADD COLUMN cause TEXT;
ALTER TABLE runs ADD COLUMN tokens_before_first_write BIGINT;
ALTER TABLE runs ADD COLUMN tokens_unavailable TEXT;
ALTER TABLE runs ADD COLUMN session_usage_json TEXT;
