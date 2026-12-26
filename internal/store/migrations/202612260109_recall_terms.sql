DROP INDEX dossiers_with_attempts;
DROP INDEX dossiers_confirmed_at;

CREATE TABLE recall_terms (
    kind TEXT NOT NULL,
    bucket TEXT NOT NULL,
    term TEXT NOT NULL,
    dossier_id TEXT NOT NULL REFERENCES dossiers(id) ON DELETE CASCADE,
    PRIMARY KEY (kind, bucket, term, dossier_id)
) STRICT;

CREATE INDEX recall_terms_dossier ON recall_terms(dossier_id, kind);
