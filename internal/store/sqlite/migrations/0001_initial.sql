-- Initial schema.
--
-- Conventions, which the rest of the schema assumes throughout:
--   * Timestamps are TEXT in RFC 3339, UTC, e.g. 2026-09-05T19:12:44Z. Readable beats
--     compact, because someone will open this file with the sqlite3 CLI to work out why an
--     episode didn't download. The exceptions are airdate, a bare YYYY-MM-DD because that
--     is what providers publish and what reconciliation keys on, and airstamp, which keeps
--     its original offset because that offset is the information it carries.
--   * Booleans are INTEGER 0 or 1. SQLite has no boolean type.

-- Subscribed series. Holds both the reconciled provider content and the user's subscription
-- settings, because there is no such thing as a series row that isn't subscribed.
CREATE TABLE series (
    id              INTEGER PRIMARY KEY,

    -- Subscription settings. Local state, and survives a refresh.
    preferred       TEXT    NOT NULL,           -- provider name, e.g. 'thetvdb'
    ordering        TEXT,                       -- provider ordering slug, NULL means default
    -- What the series accepts, each a JSON array of names, most preferred first, never empty.
    -- resolutions is drawn from "UHD", "HD", "SD", and dynamic_range from "DV", "HDR10+",
    -- "HDR", "SDR".
    resolutions     TEXT    NOT NULL DEFAULT '["HD"]',
    dynamic_range   TEXT    NOT NULL DEFAULT '["DV","HDR10+","HDR","SDR"]',
    -- Always materialized, never derived at read time. episodes.filename is relative to
    -- this, so deriving it from name would silently relocate a whole series the first time
    -- a provider renamed it, leaving existing files unreachable and reporting no error.
    path            TEXT    NOT NULL,
    flat            INTEGER NOT NULL DEFAULT 0,
    paused          INTEGER NOT NULL DEFAULT 0,
    upgrade         INTEGER NOT NULL DEFAULT 0, -- reserved, not implemented
    identifier      TEXT    NOT NULL DEFAULT 'epcode', -- 'epcode' or 'date'
    search_string   TEXT,                       -- override for the search query
    -- Ordered audio preference, a JSON array of language codes and "original", most
    -- preferred first. NULL means misc.audio.
    audio           TEXT,
    warn_conflicts  INTEGER NOT NULL DEFAULT 1,

    -- Reconciled provider content. Replaced on every refresh.
    name            TEXT    NOT NULL,
    overview        TEXT,
    status          INTEGER NOT NULL DEFAULT 0, -- tv.SeriesStatus
    started         TEXT,                       -- YYYY-MM-DD
    runtime         INTEGER,                    -- minutes
    airtime         TEXT,                       -- HH:MM
    imdb_id         TEXT,
    genres          TEXT,                       -- JSON array of strings
    -- The language the series was made in, as an ISO 639-2/T code, from the providers. NULL
    -- until a refresh learns it.
    original_language TEXT,
    -- The other titles providers list the series under (aliases and name translations), which
    -- matching accepts as it does the user's spellings. A JSON array.
    alt_titles      TEXT,
    -- The episode orderings the preferred provider publishes the series in, so its page can
    -- offer them without asking the provider. A JSON array, kept by a refresh that doesn't
    -- bring any. NULL means not known.
    orderings       TEXT,
    poster_url      TEXT,
    banner_url      TEXT,

    -- Conflict reporting.
    conflict_ratio  REAL    NOT NULL DEFAULT 0,
    conflict_acked  INTEGER NOT NULL DEFAULT 0,

    added_at        TEXT    NOT NULL,
    refreshed_at    TEXT
);

-- One series per directory. Two subscriptions sharing one would mix their downloads, and their
-- episode filenames could collide. NOCASE because the directory names are the same on
-- case-insensitive filesystems, which is the default on macOS and the rule on Windows. NOCASE
-- folds ASCII only, so this is a backstop: the store checks first, to name the owner.
CREATE UNIQUE INDEX series_path ON series(path COLLATE NOCASE);

-- Cached artwork. A separate table so the bytes don't bloat every series query.
CREATE TABLE series_images (
    series_id       INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    kind            TEXT    NOT NULL,           -- 'poster' or 'banner'
    url             TEXT    NOT NULL,
    data            BLOB    NOT NULL,
    -- A digest of data, which pages put in the image's URL. The URL then changes exactly when
    -- the image does, and browsers may keep an image for as long as they like.
    hash            TEXT    NOT NULL DEFAULT '',
    fetched_at      TEXT    NOT NULL,
    PRIMARY KEY (series_id, kind)
);

-- Which provider ids map to this series. One row per provider that knows it.
CREATE TABLE series_providers (
    series_id       INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    provider        TEXT    NOT NULL,
    provider_id     TEXT    NOT NULL,
    PRIMARY KEY (series_id, provider),
    UNIQUE (provider, provider_id)
);

-- Cross-provider references a provider published for this series, used to resolve identity
-- without fuzzy matching. One row per asserting provider, because two providers can publish
-- the same kind and disagree.
CREATE TABLE series_refs (
    series_id       INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    provider        TEXT    NOT NULL,           -- who asserted it
    kind            TEXT    NOT NULL,           -- 'thetvdb', 'tvmaze', 'imdb', 'tmdb'
    value           TEXT    NOT NULL,
    PRIMARY KEY (series_id, provider, kind)
);

CREATE INDEX series_refs_lookup ON series_refs(kind, value);

-- The reconciled episode list.
CREATE TABLE episodes (
    id              INTEGER PRIMARY KEY,
    series_id       INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,

    -- Reconciled content. Replaced on refresh.
    season          INTEGER NOT NULL,
    episode         INTEGER NOT NULL,
    absolute_number INTEGER,                    -- when a provider supplies it
    name            TEXT,
    overview        TEXT,
    airdate         TEXT,                       -- YYYY-MM-DD, NULL if unknown
    airstamp        TEXT,                       -- RFC 3339 with offset, when supplied

    -- Local state. Survives refresh.
    status          INTEGER NOT NULL DEFAULT 0, -- tv.Status
    filename        TEXT,                       -- relative to the series directory

    -- What we actually downloaded, for display and for future upgrade support.
    file_size       INTEGER,
    file_width      INTEGER,
    file_height     INTEGER,
    file_codec      TEXT,
    file_score      INTEGER,

    -- Set when reconciliation placed this episode in a real conflict group. Maintained on
    -- every refresh so that listings match the reconciler's own definition rather than
    -- approximating it from episode_providers.
    conflicted      INTEGER NOT NULL DEFAULT 0,

    -- Set when a failure notification has been sent for this episode. Cleared when the
    -- candidate set or the status changes.
    notified_failed_at TEXT,

    -- Why the last retrieval left an episode still wanted, when the reason is the episode's
    -- rather than one candidate's: a file already in the way, every candidate exhausted.
    retrieval_error    TEXT,
    retrieval_error_at TEXT,

    -- Where the user has put the episode in the download queue. Episodes with a position come
    -- first, in position order, and the rest follow in air-date order. NULL is the usual case:
    -- only episodes moved by hand get one, and it's cleared once the episode is retrieved, so
    -- a later download of it (a replacement, say) doesn't jump the queue on an old arrangement.
    queue_position  INTEGER,

    -- Set when a refresh no longer sees this episode but local state exists.
    orphaned        INTEGER NOT NULL DEFAULT 0
);

-- One live episode per slot. Orphans are exempt because they keep the code they last had, for
-- display, and a provider is free to put a new episode in that slot. Without the exemption an
-- orphan would block a renumbering or an insert into its old slot and fail the whole refresh.
CREATE UNIQUE INDEX episodes_slot ON episodes(series_id, season, episode) WHERE orphaned = 0;

CREATE INDEX episodes_series_status ON episodes(series_id, status);
CREATE INDEX episodes_airdate ON episodes(airdate);

-- Per-provider view of each episode. Annotates the reconciled row with what each provider
-- actually said, which is what makes the conflict warning computable without refetching.
CREATE TABLE episode_providers (
    episode_id      INTEGER NOT NULL REFERENCES episodes(id) ON DELETE CASCADE,
    provider        TEXT    NOT NULL,
    provider_id     TEXT    NOT NULL,
    season          INTEGER,
    episode         INTEGER,
    absolute_number INTEGER,
    name            TEXT,
    airdate         TEXT,
    PRIMARY KEY (episode_id, provider)
);

CREATE INDEX episode_providers_lookup ON episode_providers(provider, provider_id);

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

-- Every search result we've seen for an episode, with what became of it.
CREATE TABLE episode_candidates (
    id              INTEGER PRIMARY KEY,
    episode_id      INTEGER NOT NULL REFERENCES episodes(id) ON DELETE CASCADE,

    searcher        TEXT    NOT NULL,
    dedup_key       TEXT    NOT NULL,           -- stable identity within a searcher
    filename        TEXT    NOT NULL,
    size            INTEGER NOT NULL,
    posted_at       TEXT,

    retriever       TEXT    NOT NULL,           -- which retriever can fetch this
    payload         TEXT    NOT NULL,           -- retriever-specific JSON

    score           INTEGER NOT NULL,           -- scalar rank, higher is better
    score_detail    TEXT,                       -- JSON score vector, for explain and UI
    disqualified    INTEGER NOT NULL DEFAULT 0,
    -- A possible match is a release that failed the title rule only on the title. It's kept so
    -- the user can choose it, and is never taken automatically unless pinned.
    possible        INTEGER NOT NULL DEFAULT 0,
    -- Why the series doesn't accept this candidate (its resolution or dynamic range), NULL
    -- when it does. A refused candidate is only downloaded once the user pins it, as a possible
    -- match is, where a disqualified one can never be.
    refused         TEXT,

    disposition     TEXT    NOT NULL DEFAULT 'pending',
    reason          TEXT,                       -- why it failed or was rejected
    attempts        INTEGER NOT NULL DEFAULT 0,
    pinned          INTEGER NOT NULL DEFAULT 0, -- user explicitly chose this one

    -- Absolute path of the partial download, a dotfile in the episode's own destination
    -- directory. Set on claim, cleared on finalization. Recorded rather than recomputed so
    -- that a restart after the series path or misc.tvdir changed can still find the file.
    temp_path       TEXT,

    -- Where finalization is renaming a download to, written just before the rename. Recovery
    -- needs it because the destination's name depends on the naming config and the probed
    -- container, neither of which can be trusted to give the same answer after a restart.
    dest_path       TEXT,

    -- The lease on an active candidate: the process retrieving it, and when that process last
    -- said so. A NULL heartbeat on an active candidate is a claim paused by a clean exit.
    claim_owner     TEXT,
    heartbeat_at    TEXT,

    -- When the candidate was retrieved, for the history of finished downloads.
    retrieved_at    TEXT,

    available       INTEGER NOT NULL DEFAULT 1,
    first_seen      TEXT    NOT NULL,
    last_seen       TEXT    NOT NULL,

    UNIQUE (episode_id, searcher, dedup_key)
);

CREATE INDEX candidates_selection
    ON episode_candidates(episode_id, disposition, available, score DESC);

-- At most one candidate per episode may be active at a time. A partial unique index makes
-- the database enforce the invariant, so a race between two workers claiming the same
-- episode fails on a constraint violation instead of downloading two files.
CREATE UNIQUE INDEX candidates_one_active
    ON episode_candidates(episode_id) WHERE disposition = 'active';

-- Claims are grouped by temp path, so finding a claim's other candidates is a lookup.
CREATE INDEX candidates_temp_path ON episode_candidates(temp_path) WHERE temp_path IS NOT NULL;

CREATE INDEX candidates_retrieved ON episode_candidates(retrieved_at) WHERE retrieved_at IS NOT NULL;

-- When each searcher last answered about each episode, which is how long its saved
-- candidates can be trusted. Only an answer counts, including one that found nothing: a
-- searcher that failed leaves its time alone, so the episode is searched again.
CREATE TABLE episode_searches (
    episode_id      INTEGER NOT NULL REFERENCES episodes(id) ON DELETE CASCADE,
    searcher        TEXT    NOT NULL,
    searched_at     TEXT    NOT NULL,           -- RFC 3339 UTC
    PRIMARY KEY (episode_id, searcher)
);

-- Per-provider sync state. Three timestamps rather than one, because conflating them breaks
-- recovery after an outage: a failed attempt must not advance the change-feed position.
CREATE TABLE provider_state (
    provider        TEXT PRIMARY KEY,
    data_watermark  TEXT,                       -- change-feed position, RFC 3339 UTC
    last_attempt_at TEXT,                       -- last sync attempt, success or not
    last_success_at TEXT                        -- last cleanly completed sync
);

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

-- Runtime-editable settings. A stored value here outranks the config file and the
-- environment, but yields to a value the user named explicitly on the command line.
CREATE TABLE settings (
    key             TEXT PRIMARY KEY,           -- dotted path, e.g. 'searchers.hours'
    value           TEXT NOT NULL               -- JSON-encoded scalar or array
);
