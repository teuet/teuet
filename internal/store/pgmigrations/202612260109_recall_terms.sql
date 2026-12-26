DROP INDEX dossiers_with_attempts;
DROP INDEX dossiers_confirmed_at;

CREATE TABLE recall_terms (
    kind TEXT COLLATE "C" NOT NULL,
    bucket TEXT COLLATE "C" NOT NULL,
    term TEXT COLLATE "C" NOT NULL,
    dossier_id TEXT COLLATE "C" NOT NULL REFERENCES dossiers(id) ON DELETE CASCADE,
    PRIMARY KEY (kind, bucket, term, dossier_id)
);

CREATE INDEX recall_terms_dossier ON recall_terms(dossier_id, kind);
