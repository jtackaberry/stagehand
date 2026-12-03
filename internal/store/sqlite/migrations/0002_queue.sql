-- Where the user has put an episode in the download queue. Episodes with a position come
-- first, in position order, and the rest follow in air-date order. NULL is the usual case:
-- only episodes moved by hand get one, and it's cleared once the episode is retrieved, so a
-- later download of it (a replacement, say) doesn't jump the queue on an old arrangement.
ALTER TABLE episodes ADD COLUMN queue_position INTEGER;

-- When a candidate was retrieved, for the history of finished downloads. Candidates retrieved
-- before this column existed have none.
ALTER TABLE episode_candidates ADD COLUMN retrieved_at TEXT;

CREATE INDEX candidates_retrieved ON episode_candidates(retrieved_at) WHERE retrieved_at IS NOT NULL;
