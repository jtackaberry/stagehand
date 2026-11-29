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
    quality         TEXT    NOT NULL DEFAULT 'HD',
    -- Always materialized, never derived at read time. episodes.filename is relative to
    -- this, so deriving it from name would silently relocate a whole series the first time
    -- a provider renamed it, leaving existing files unreachable and reporting no error.
    path            TEXT    NOT NULL,
    flat            INTEGER NOT NULL DEFAULT 0,
    paused          INTEGER NOT NULL DEFAULT 0,
    upgrade         INTEGER NOT NULL DEFAULT 0, -- reserved, not implemented
    identifier      TEXT    NOT NULL DEFAULT 'epcode', -- 'epcode' or 'date'
    search_string   TEXT,                       -- override for the search query
    language        TEXT,                       -- overrides misc.language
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

    disposition     TEXT    NOT NULL DEFAULT 'pending',
    reason          TEXT,                       -- why it failed or was rejected
    attempts        INTEGER NOT NULL DEFAULT 0,
    pinned          INTEGER NOT NULL DEFAULT 0, -- user explicitly chose this one

    -- Absolute path of the partial download, a dotfile in the episode's own destination
    -- directory. Set on claim, cleared on finalization. Recorded rather than recomputed so
    -- that a restart after the series path or misc.tvdir changed can still find the file.
    temp_path       TEXT,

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

-- Per-provider sync state. Three timestamps rather than one, because conflating them breaks
-- recovery after an outage: a failed attempt must not advance the change-feed position.
CREATE TABLE provider_state (
    provider        TEXT PRIMARY KEY,
    data_watermark  TEXT,                       -- change-feed position, RFC 3339 UTC
    last_attempt_at TEXT,                       -- last sync attempt, success or not
    last_success_at TEXT                        -- last cleanly completed sync
);

-- Runtime-editable settings. A stored value here outranks the config file and the
-- environment, but yields to a value the user named explicitly on the command line.
CREATE TABLE settings (
    key             TEXT PRIMARY KEY,           -- dotted path, e.g. 'searchers.hours'
    value           TEXT NOT NULL               -- JSON-encoded scalar or array
);
