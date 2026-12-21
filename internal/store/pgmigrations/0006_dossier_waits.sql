ALTER TABLE dossiers
    DROP CONSTRAINT dossiers_waiting_on_check,
    DROP CONSTRAINT dossiers_park_kind_check,
    ADD CONSTRAINT dossiers_waiting_on_check
        CHECK (waiting_on IN ('none', 'deps', 'node', 'quota', 'budget', 'l2', 'l3', 'human', 'time', 'external')),
    ADD CONSTRAINT dossiers_park_kind_check
        CHECK (park_kind IN ('steer', 'ask_timeout', 'inactivity', 'budget', 'environment', 'external'));
