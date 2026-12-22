-- The alert kinds are defined in internal/domain; the schema keeps only a non-empty check.
ALTER TABLE alerts
    DROP CONSTRAINT alerts_kind_check,
    ADD CONSTRAINT alerts_kind_check CHECK (length(kind) > 0);
