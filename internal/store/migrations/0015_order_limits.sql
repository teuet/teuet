-- NULL holds the start of the item.
ALTER TABLE dossier_dependencies ADD COLUMN kind TEXT CHECK (kind IN ('start', 'merge'));
ALTER TABLE dossiers ADD COLUMN order_json TEXT;
ALTER TABLE dossiers ADD COLUMN first_json TEXT;
CREATE TABLE run_limits (
    scope TEXT PRIMARY KEY,
    max_workers INTEGER NOT NULL CHECK (max_workers >= 0),
    set_json TEXT NOT NULL
) STRICT;
