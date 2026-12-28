CREATE INDEX alerts_by_root_time ON alerts(root_cause_key, opened_at DESC, id DESC);
CREATE INDEX alerts_accepted_by_cause ON alerts(root_cause_key, json_extract(answer, '$.cause'), opened_at DESC, id DESC)
    WHERE state = 'resolved' AND json_extract(answer, '$.option') = 'accepted';
CREATE INDEX audit_kind_time ON audit_events(kind, at);
