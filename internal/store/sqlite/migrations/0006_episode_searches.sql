-- When each searcher last answered about each episode, which is how long its saved
-- candidates can be trusted. Only an answer counts, including one that found nothing: a
-- searcher that failed leaves its time alone, so the episode is searched again.
CREATE TABLE episode_searches (
    episode_id  INTEGER NOT NULL REFERENCES episodes(id) ON DELETE CASCADE,
    searcher    TEXT    NOT NULL,
    searched_at TEXT    NOT NULL,           -- RFC 3339 UTC
    PRIMARY KEY (episode_id, searcher)
);
