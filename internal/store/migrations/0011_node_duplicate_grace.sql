-- Track when a non-draining instance overlap began so node_duplicate can apply its grace
-- window without moving instance_changed_at (which single-instance resolution uses).
ALTER TABLE node_heartbeats ADD COLUMN superseded_since INTEGER;
