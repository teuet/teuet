ALTER TABLE objectives ADD COLUMN owner TEXT;
ALTER TABLE objectives ADD COLUMN due_on TEXT;
ALTER TABLE key_results ADD COLUMN owner TEXT;
ALTER TABLE key_results ADD COLUMN due_on TEXT;
ALTER TABLE key_results ADD COLUMN target_value TEXT;
ALTER TABLE key_results ADD COLUMN current_value TEXT;
ALTER TABLE dossiers ADD COLUMN due_on TEXT;
