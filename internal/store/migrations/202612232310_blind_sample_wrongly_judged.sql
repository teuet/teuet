-- A blind sample whose reopening ended with the item closed as right is marked wrongly_judged.
CREATE TABLE blind_samples_next (
    id TEXT PRIMARY KEY,
    week_key TEXT NOT NULL CHECK (length(week_key) > 0),
    dossier_id TEXT NOT NULL REFERENCES dossiers(id),
    state TEXT NOT NULL CHECK (state IN ('open', 'reviewed_clean', 'missed_drift', 'wrongly_judged')),
    missed_category TEXT CHECK (missed_category IN ('intent_deviation', 'over_building', 'misprioritization')),
    notes TEXT NOT NULL DEFAULT '',
    evidence_refs_json TEXT NOT NULL CHECK (json_valid(evidence_refs_json) AND json_type(evidence_refs_json) = 'array'),
    reviewer_id TEXT,
    reviewer_kind TEXT CHECK (reviewer_kind IN ('human', 'run')),
    selected_at INTEGER NOT NULL,
    reviewed_at INTEGER CHECK (reviewed_at >= selected_at),
    UNIQUE (week_key, dossier_id),
    CHECK ((reviewer_id IS NULL) = (reviewer_kind IS NULL)),
    CHECK ((state = 'open') = (reviewed_at IS NULL)),
    CHECK ((state IN ('missed_drift', 'wrongly_judged')) = (missed_category IS NOT NULL))
) STRICT;

INSERT INTO blind_samples_next SELECT * FROM blind_samples;
DROP TABLE blind_samples;
ALTER TABLE blind_samples_next RENAME TO blind_samples;

CREATE INDEX blind_samples_dossier ON blind_samples(dossier_id);
CREATE INDEX blind_samples_week ON blind_samples(week_key, state);
