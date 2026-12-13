package tv

import "time"

// SeriesRefresh is everything a metadata refresh produces for one series, applied to the
// store as a single atomic operation.
//
// It carries what each provider said rather than a pre-merged result. Merging depends on
// which provider is preferred, and the store reads that from the series row inside the same
// transaction that applies the refresh. A merge done earlier by the caller could be stale by
// then if the preferred provider changed in the meantime, and since the preferred provider
// defines episode numbering, a stale merge renumbers the series wrongly.
type SeriesRefresh struct {
	// Preferred is the provider the refresh was built around: the one whose episodes everything
	// else was reconciled against, fetched with the series' ordering. The store refuses the
	// refresh if the series' preferred provider has changed since, because both the grouping
	// and the numbering would be from the wrong point of view.
	Preferred string
	// Ordering is the preferred provider's ordering the refresh was fetched in, empty for its
	// default. The store refuses the refresh if the series' ordering has changed since, for the
	// same reason as Preferred: the episodes would be numbered by the ordering it left.
	Ordering string

	// Sources holds one entry per provider that took part in this refresh, in configured
	// provider order. That order breaks ties between non-preferred providers when merging.
	//
	// A provider missing from Sources is left alone: its id, its cross-references and its
	// per-episode records all stay as they were. Absence usually means it failed or was
	// disabled this time round, not that it stopped knowing the series.
	Sources []SeriesSource

	Episodes ReconciledSet

	// Verdict is the reconciler's judgement of how far the providers agree. Nil means none was
	// reached, typically because a provider failed and the comparison would be against partial
	// data, and then the stored ratio and every episode's conflicted flag are left as they were.
	// Clearing them on a partial refresh would quietly withdraw a warning nobody had seen yet.
	Verdict *Verdict
}

// Verdict is how far the providers of a series agree about its episodes.
type Verdict struct {
	// Ratio is the share of comparable episodes the providers genuinely disagree about.
	Ratio float64
	// ClearAck withdraws the user's acknowledgement of the series' conflicts. Set when the
	// disagreement has subsided, so that if it returns it's a new conflict worth warning about.
	ClearAck bool
}

// SeriesSource is one provider's view of a series.
type SeriesSource struct {
	Provider string
	ID       string
	Info     SeriesInfo
	// Refs are the cross-references this provider published. They replace whatever this
	// provider published last time, so a reference it withdraws disappears.
	Refs map[RefKind]string
}

// ReconciledSet is a series' episodes grouped across providers: each group is one episode as
// described by every provider that knows it.
type ReconciledSet struct {
	Groups []EpisodeGroup
}

// EpisodeGroup is one episode as each provider describes it.
type EpisodeGroup struct {
	// Members holds at most one entry per provider. A group with no member from the preferred
	// provider has no authoritative numbering and isn't stored.
	Members []ProviderEpisode

	// Status is the initial status for a newly inserted episode. It's ignored for an episode
	// that already exists, because status is local state and a refresh never changes it. Doing
	// it here rather than in a follow-up update keeps the insert and its status in one
	// transaction, so a crash can't leave a new subscription wanting its whole back catalogue.
	Status Status

	// Conflicted marks an episode the providers genuinely disagree about. It's only written
	// when the refresh carries a Verdict.
	Conflicted bool
	// Claims is the whole disagreement behind a conflicted episode: every provider's episodes
	// in it, including ones that weren't stored because they had no slot. Written, like
	// Conflicted, only with a Verdict.
	Claims []ProviderEpisode
}

// ProviderEpisode is one provider's description of one episode.
type ProviderEpisode struct {
	Provider       string
	ProviderID     string
	Season         int
	Episode        int
	AbsoluteNumber int
	Name           string
	Overview       string
	Airdate        string // YYYY-MM-DD, empty when unknown
	AirsAt         *time.Time
}
