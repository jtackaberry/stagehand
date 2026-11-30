-- What each provider last said about a series, so that operations close together don't ask
-- again. The data is opaque here: whoever writes it decides the encoding, and records which
-- encoding in format, so that a change to it reads as a miss rather than as garbage.
--
-- Not tied to series by a foreign key, because candidates checked while looking for a series
-- on another provider are cached too, and most of those never become subscriptions. Stale
-- entries are purged by age instead.
CREATE TABLE provider_cache (
    provider        TEXT    NOT NULL,
    provider_id     TEXT    NOT NULL,
    ordering        TEXT    NOT NULL DEFAULT '',
    format          INTEGER NOT NULL,
    fetched_at      TEXT    NOT NULL,
    data            BLOB    NOT NULL,
    PRIMARY KEY (provider, provider_id, ordering)
);

CREATE INDEX provider_cache_age ON provider_cache(fetched_at);
