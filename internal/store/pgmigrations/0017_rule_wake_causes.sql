-- L0 has rules for five more causes. The first four can wake L2; the fifth wakes nobody yet.
ALTER TABLE wake_triggers
    DROP CONSTRAINT wake_triggers_cause_check,
    ADD CONSTRAINT wake_triggers_cause_check CHECK (cause IN (
        'acceptance_failure', 'inconclusive', 'coordination', 'review_block', 'l3_request',
        'worker_stopped', 'run_silent', 'merge_conflict', 'post_merge_failure', 'upstream_changed'));
