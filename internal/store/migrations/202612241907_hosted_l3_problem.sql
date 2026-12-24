-- Why no hosted session is up, or came up without its brief, in the words of its host.
ALTER TABLE hosted_l3_heartbeats ADD COLUMN problem TEXT NOT NULL DEFAULT '';
