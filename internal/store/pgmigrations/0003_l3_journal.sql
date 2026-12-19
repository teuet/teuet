-- L3 context rotation (SPEC §8.3, requirements 1-4): a versioned journal artifact per member
-- (status vs goals, ordered todos, decisions/owner directions, lessons, stored as opaque
-- text/JSON) plus the hosted-L3 heartbeat facts a rotation decision and the Fleet view need:
-- when the session last rotated, and its latest reported context-left reading or why none is
-- available.
CREATE TABLE l3_journals (
    member_id text NOT NULL,
    version bigint NOT NULL,
    content text NOT NULL,
    ready boolean NOT NULL,
    created_at bigint NOT NULL,
    created_by text NOT NULL,
    created_by_kind text NOT NULL,
    CONSTRAINT l3_journals_pkey PRIMARY KEY (member_id, version),
    CONSTRAINT l3_journals_member_id_check CHECK ((length(member_id) > 0)),
    CONSTRAINT l3_journals_version_check CHECK ((version > 0)),
    CONSTRAINT l3_journals_created_by_check CHECK ((length(created_by) > 0)),
    CONSTRAINT l3_journals_created_by_kind_check CHECK ((created_by_kind = ANY (ARRAY['human'::text, 'l3'::text, 'run'::text, 'node'::text, 'kernel'::text])))
);

ALTER TABLE hosted_l3_heartbeats ADD COLUMN last_rotated_at bigint;
ALTER TABLE hosted_l3_heartbeats ADD COLUMN context_left_pct double precision;
ALTER TABLE hosted_l3_heartbeats ADD COLUMN context_unavailable_reason text DEFAULT ''::text NOT NULL;
