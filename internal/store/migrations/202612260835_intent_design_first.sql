ALTER TABLE dossiers ADD COLUMN intent_design_first INTEGER CHECK (intent_design_first IN (0, 1));
