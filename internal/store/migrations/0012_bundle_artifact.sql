-- The unused artifact type deploy_receipt becomes bundle.
CREATE TABLE artifacts_next (
    sha256 TEXT PRIMARY KEY CHECK (length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    type TEXT NOT NULL CHECK (type IN (
        'plan', 'design', 'patch', 'commit', 'test_receipt', 'bundle',
        'acceptance_receipt', 'review', 'log', 'contract', 'other'
    )),
    schema_ver INTEGER NOT NULL CHECK (schema_ver > 0),
    cas_ref TEXT NOT NULL,
    size INTEGER NOT NULL CHECK (size >= 0),
    retention_class TEXT NOT NULL,
    secret_scan TEXT NOT NULL CHECK (secret_scan IN ('clean', 'redacted'))
) STRICT;

INSERT INTO artifacts_next SELECT * FROM artifacts;
DROP TABLE artifacts;
ALTER TABLE artifacts_next RENAME TO artifacts;
