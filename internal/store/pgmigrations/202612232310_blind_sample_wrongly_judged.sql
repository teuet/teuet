-- A blind sample whose reopening ended with the item closed as right is marked wrongly_judged.
ALTER TABLE blind_samples DROP CONSTRAINT blind_samples_state_check;
ALTER TABLE blind_samples DROP CONSTRAINT blind_samples_check3;
ALTER TABLE blind_samples ADD CONSTRAINT blind_samples_state_check
    CHECK (state IN ('open', 'reviewed_clean', 'missed_drift', 'wrongly_judged'));
ALTER TABLE blind_samples ADD CONSTRAINT blind_samples_check3
    CHECK ((state IN ('missed_drift', 'wrongly_judged')) = (missed_category IS NOT NULL));
