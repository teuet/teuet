ALTER TABLE objectives ADD COLUMN starts_on TEXT COLLATE "C";
ALTER TABLE objectives ADD COLUMN expected_json TEXT COLLATE "C";
ALTER TABLE key_results ADD COLUMN starts_on TEXT COLLATE "C";
ALTER TABLE key_results ADD COLUMN expected_json TEXT COLLATE "C";
