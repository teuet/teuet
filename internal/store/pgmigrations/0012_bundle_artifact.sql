-- The unused artifact type deploy_receipt becomes bundle.
ALTER TABLE artifacts
    DROP CONSTRAINT artifacts_type_check,
    ADD CONSTRAINT artifacts_type_check
        CHECK (type IN ('plan', 'design', 'patch', 'commit', 'test_receipt', 'bundle',
            'acceptance_receipt', 'review', 'log', 'contract', 'other'));
