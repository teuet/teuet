-- L2, a run, can add a line to a running worker.
ALTER TABLE steers
    DROP CONSTRAINT steers_author_kind_check,
    ADD CONSTRAINT steers_author_kind_check CHECK (author_kind IN ('human', 'l3', 'run'));
