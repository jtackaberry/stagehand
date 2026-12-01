-- Where finalization is renaming a download to, written just before the rename. Recovery
-- needs it because the destination's name depends on the naming config and the probed
-- container, neither of which can be trusted to give the same answer after a restart.
ALTER TABLE episode_candidates ADD COLUMN dest_path TEXT;

-- The lease on an active candidate: the process retrieving it, and when that process last
-- said so. A NULL heartbeat on an active candidate is a claim paused by a clean exit.
ALTER TABLE episode_candidates ADD COLUMN claim_owner TEXT;
ALTER TABLE episode_candidates ADD COLUMN heartbeat_at TEXT;

-- Why the last retrieval left an episode still wanted, when the reason is the episode's
-- rather than one candidate's: a file already in the way, every candidate exhausted.
ALTER TABLE episodes ADD COLUMN retrieval_error TEXT;
ALTER TABLE episodes ADD COLUMN retrieval_error_at TEXT;

-- Claims are grouped by temp path, so finding a claim's other candidates is a lookup.
CREATE INDEX candidates_temp_path ON episode_candidates(temp_path) WHERE temp_path IS NOT NULL;
