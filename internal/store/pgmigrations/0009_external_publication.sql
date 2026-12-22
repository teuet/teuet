-- The side-effect states are defined in internal/domain; the schema keeps only a non-empty check.
ALTER TABLE side_effects
    DROP CONSTRAINT side_effects_state_check,
    ADD CONSTRAINT side_effects_state_check CHECK (length(state) > 0);

ALTER TABLE repositories ADD COLUMN publish_to text;
