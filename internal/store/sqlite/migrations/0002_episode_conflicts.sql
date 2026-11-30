-- What each provider claimed about an episode the providers disagree on.
--
-- episode_providers can't hold this: it records the providers' descriptions of an episode as
-- stored, and when one provider splits what another lists as one episode, the other side of
-- the disagreement is exactly what doesn't get stored. These rows are the whole disagreement,
-- every provider's side of it, so it can be shown without asking the providers again.
--
-- Rewritten for the whole series by every refresh that reaches a conflict verdict, and left
-- alone by one that doesn't, like episodes.conflicted.
CREATE TABLE episode_conflicts (
    episode_id      INTEGER NOT NULL REFERENCES episodes(id) ON DELETE CASCADE,
    provider        TEXT    NOT NULL,
    provider_id     TEXT    NOT NULL,
    season          INTEGER NOT NULL,
    episode         INTEGER NOT NULL,
    name            TEXT,
    airdate         TEXT,
    PRIMARY KEY (episode_id, provider, provider_id)
);
