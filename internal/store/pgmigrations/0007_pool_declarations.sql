ALTER TABLE pools ADD COLUMN declarations_at BIGINT;
ALTER TABLE pools ADD COLUMN approved_declarations_json TEXT NOT NULL DEFAULT '[]';
UPDATE pools SET declarations_at = updated_at;

ALTER TABLE proposals ADD COLUMN source_citation TEXT NOT NULL DEFAULT '';
ALTER TABLE proposals ADD COLUMN source_date BIGINT;
