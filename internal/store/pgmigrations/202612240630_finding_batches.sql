-- Findings no longer expire, and L2 is woken for those of closed items.
DROP INDEX audit_findings_expiry;
ALTER TABLE audit_findings DROP COLUMN expires_at;
ALTER TABLE wake_triggers
    DROP CONSTRAINT wake_triggers_cause_check,
    ADD CONSTRAINT wake_triggers_cause_check CHECK (cause IN (
        'acceptance_failure', 'inconclusive', 'coordination', 'review_block', 'l3_request',
        'worker_stopped', 'run_silent', 'merge_conflict', 'post_merge_failure', 'upstream_changed',
        'closed_findings'));
