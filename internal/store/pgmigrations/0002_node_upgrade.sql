-- Node self-upgrade (SPEC requirement 1-4): a node's self-reported release version and
-- upgrade policy, alongside its existing build (VCS revision) heartbeat facts, so the Fleet
-- view can show each node's running version against the fleet target (requirement 3).
ALTER TABLE node_heartbeats ADD COLUMN version TEXT NOT NULL DEFAULT '';
ALTER TABLE node_heartbeats ADD COLUMN upgrade_policy TEXT NOT NULL DEFAULT '';
