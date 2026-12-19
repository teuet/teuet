ALTER TABLE pools ADD COLUMN instruction_surface_digest TEXT;
ALTER TABLE runs ADD COLUMN instruction_surface_digest TEXT;
ALTER TABLE runs ADD COLUMN pinned_instruction_surface_digest TEXT;
ALTER TABLE shadow_observations ADD COLUMN instruction_pin_deviation TEXT;
ALTER TABLE experiments ADD COLUMN control_instruction_digest TEXT NOT NULL DEFAULT '';
ALTER TABLE experiments ADD COLUMN treatment_instruction_digest TEXT NOT NULL DEFAULT '';
