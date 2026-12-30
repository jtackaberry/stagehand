// Package store declares the backend-neutral contract for Stagehand's persistent state.
//
// It holds interfaces, shared error values, and plain data types. No SQL, no transactions,
// and no physical types live here, and it must not import its own subpackages: the concrete
// backends depend on this package, not the other way around. Only the wiring layer imports a
// backend directly.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.urandom.ca/stagehand/internal/tv"
)

var (
	// ErrNotStagehand means the file exists and is a database, but isn't ours. Continuing
	// would mean running migrations against somebody else's data.
	ErrNotStagehand = errors.New("not a stagehand database")

	// ErrSchemaNewer means the schema is from a future release. Continuing risks writing
	// data the newer version can no longer read.
	ErrSchemaNewer = errors.New("database was created by a newer version of stagehand")

	// ErrLocked means another process holds the exclusive lock. Errors wrapping this one
	// carry the holder's PID, see LockedError.
	ErrLocked = errors.New("database is in use")

	// ErrNotInitialized means there's no database yet. Commands that only inspect report
	// this rather than quietly creating one, because the path may simply be a typo.
	ErrNotInitialized = errors.New("database is not initialized")

	// ErrUnsupportedBackend means database.type names a backend this build can't open.
	ErrUnsupportedBackend = errors.New("unsupported database backend")

	// ErrNotFound means the series or episode asked for doesn't exist.
	ErrNotFound = errors.New("not found")

	// ErrProviderIDClaimed means a provider id already belongs to a different series. Errors
	// wrapping this one name that series, see ProviderIDClaimedError.
	ErrProviderIDClaimed = errors.New("provider id already belongs to another series")

	// ErrProviderRepointed means a refresh gave a series a different id for a provider it
	// already has one for. The recorded id is the identity of record, and moving it would
	// quietly associate the subscription with a different show.
	ErrProviderRepointed = errors.New("refusing to change a series' provider id")

	// ErrPathInUse means another series already uses the directory. Errors wrapping this one
	// name that series, see PathInUseError.
	ErrPathInUse = errors.New("series directory already in use")

	// ErrPreferredMissing means a refresh didn't include the series' preferred provider.
	// Episode numbering comes from that provider, so without it every episode would look
	// unlisted and be orphaned or deleted.
	ErrPreferredMissing = errors.New("refresh does not include the preferred provider")

	// ErrPreferredChanged means a refresh was built around a provider that's no longer the
	// series' preferred one, typically because the user changed it while the refresh was
	// fetching. Building the refresh again is the fix.
	ErrPreferredChanged = errors.New("preferred provider changed during refresh")

	// ErrOrderingChanged means a refresh was fetched in an ordering the series no longer uses,
	// because the ordering was switched (or a failed switch was undone) while it was fetching.
	// Building the refresh again is the fix, as for ErrPreferredChanged.
	ErrOrderingChanged = errors.New("episode ordering changed during refresh")

	// ErrNoCandidate means an episode has no candidate that may be selected, or that another
	// claim already holds one.
	ErrNoCandidate = errors.New("no selectable candidate")

	// ErrEpisodeBusy accompanies ErrNoCandidate when the reason is a claim already on the
	// episode, which is a download in progress rather than nothing left to try.
	ErrEpisodeBusy = errors.New("episode already being downloaded")

	// ErrCandidateActive means a candidate is being retrieved, and its disposition belongs to
	// the retrieval until that finishes.
	ErrCandidateActive = errors.New("candidate is being retrieved")

	// ErrNotChoosable means a candidate the user chose can't be downloaded: it's no longer
	// available, or disqualified.
	ErrNotChoosable = errors.New("candidate can't be chosen")

	// ErrLeaseLost means a claim is no longer active and owned by the caller: another process
	// took it over, or it was released.
	ErrLeaseLost = errors.New("claim no longer held")
)

// ProviderIDClaimedError names the series that already owns a provider id.
//
// Failing on this rather than skipping it is deliberate. Two series sharing a provider id would
// merge their episode lists on later refreshes, and by the time anyone noticed there'd be no
// record of when it started.
type ProviderIDClaimedError struct {
	Provider   string
	ProviderID string
	SeriesID   int64
	SeriesName string
}

func (e *ProviderIDClaimedError) Error() string {
	return fmt.Sprintf("%s:%s already belongs to series %d (%s)", e.Provider, e.ProviderID, e.SeriesID, e.SeriesName)
}

func (e *ProviderIDClaimedError) Unwrap() error { return ErrProviderIDClaimed }

// PathInUseError names the series already using a directory. Paths are compared without regard
// to case, since they name the same directory on case-insensitive filesystems.
type PathInUseError struct {
	Path       string
	SeriesID   int64
	SeriesName string
}

func (e *PathInUseError) Error() string {
	return fmt.Sprintf("%s: %s is used by series %d (%s)", ErrPathInUse, e.Path, e.SeriesID, e.SeriesName)
}

func (e *PathInUseError) Unwrap() error { return ErrPathInUse }

// LockedError reports which process holds the lock, so the message can name it rather than
// leaving the user to work it out.
type LockedError struct {
	Path string
	PID  int
}

func (e *LockedError) Error() string {
	if e.PID <= 0 {
		return fmt.Sprintf("%s: %s", ErrLocked, e.Path)
	}
	return fmt.Sprintf("%s by pid %d", ErrLocked, e.PID)
}

func (e *LockedError) Unwrap() error { return ErrLocked }

// SettingsStore is the runtime-editable settings table. Values are JSON-encoded scalars or
// arrays, opaque at this layer: interpreting them belongs to whatever owns the key.
type SettingsStore interface {
	Setting(ctx context.Context, key string) (json.RawMessage, bool, error)
	Settings(ctx context.Context) (map[string]json.RawMessage, error)
	SetSetting(ctx context.Context, key string, value json.RawMessage) error
	DeleteSetting(ctx context.Context, key string) error
}

// Store is what the application holds. Coarse domain operations join this interface in the
// phase that first needs them, along with the types they traffic in.
//
// Reads and writes are routed internally. Callers never choose a connection or see a
// transaction.
type Store interface {
	SettingsStore

	// Status describes the database without modifying it.
	Status(ctx context.Context) (*Info, error)

	// Close releases connections and any lock held.
	Close() error

	// DataVersion is a number that changes whenever another connection to the database (a
	// CLI command, say) commits a change, and never for this store's own writes. Only
	// comparing two readings means anything.
	DataVersion(ctx context.Context) (int64, error)

	// AddSeries subscribes to a series and applies its first refresh, in one transaction so
	// that a subscription never exists without its content.
	AddSeries(ctx context.Context, sub tv.Subscription, r tv.SeriesRefresh) (int64, error)

	// ApplyRefresh writes everything a metadata refresh produced for a series, atomically.
	// The preferred provider is read inside the transaction, never passed in, because it
	// decides episode numbering and a stale copy would renumber the series wrongly.
	//
	// The returned plan describes what was written. It's the zero value on error, since a
	// plan from a rolled-back refresh describes work that never happened.
	ApplyRefresh(ctx context.Context, seriesID int64, r tv.SeriesRefresh) (tv.EpisodePlan, error)

	// SwitchPreferred makes r.Preferred the series' preferred provider, clears its ordering,
	// and applies r, all in one transaction. r must include the new preferred provider. It
	// fails with ErrPreferredChanged unless the series still prefers from.
	SwitchPreferred(ctx context.Context, seriesID int64, from string, r tv.SeriesRefresh) (tv.EpisodePlan, error)

	// UpdateSubscription replaces a series' subscription settings, leaving its content alone.
	UpdateSubscription(ctx context.Context, seriesID int64, sub tv.Subscription) error

	// AckConflicts sets or withdraws the user's acknowledgement of a series' conflicts.
	AckConflicts(ctx context.Context, seriesID int64, acked bool) error

	// RemoveSeries deletes a series and everything belonging to it. Files on disk are not
	// the store's business, but it returns the temp paths its candidates recorded, since
	// those partial downloads become strays that nothing will ever find to clean up. A
	// download in progress loses its lease.
	RemoveSeries(ctx context.Context, seriesID int64) (tempPaths []string, err error)

	Series(ctx context.Context, seriesID int64) (*tv.Series, error)
	SeriesByProviderID(ctx context.Context, provider, providerID string) (*tv.Series, error)
	ListSeries(ctx context.Context) ([]*tv.Series, error)
	// SeriesEpisodeCounts counts, for every series that has episodes, the ones had and the ones
	// wanted, in one read however many series there are. Series with neither are present with
	// zeros, so a missing series means it has no episodes at all.
	SeriesEpisodeCounts(ctx context.Context) (map[int64]EpisodeCounts, error)

	Episode(ctx context.Context, episodeID int64) (*tv.Episode, error)
	ListEpisodes(ctx context.Context, f EpisodeFilter) ([]*tv.Episode, error)

	// SeriesImageURLs returns, by kind, where each of a series' cached images came from,
	// without the images themselves.
	SeriesImageURLs(ctx context.Context, seriesID int64) (map[ImageKind]string, error)
	// SeriesWithImage returns, for each series that has a cached image of the kind, the
	// image's hash (as SeriesImage.Hash), so a page can leave out the images it would only get
	// a 404 for, and name the version of those it shows.
	SeriesWithImage(ctx context.Context, kind ImageKind) (map[int64]string, error)
	// SeriesRefs returns the cross-references providers published, by series: its id in other
	// catalogues (IMDb, TheTVDB), as each provider that knows one says it. Two providers can
	// disagree about a kind, so every claim is listed, in provider then kind order.
	SeriesRefs(ctx context.Context) (map[int64][]SeriesRef, error)
	// SeriesImage returns one of a series' cached images, or ErrNotFound.
	SeriesImage(ctx context.Context, seriesID int64, kind ImageKind) (*SeriesImage, error)
	// SetSeriesImage caches an image of a series, replacing any of the same kind.
	SetSeriesImage(ctx context.Context, seriesID int64, img SeriesImage) error

	// EpisodeClaims returns, by episode id, what each provider claimed about the series'
	// conflicted episodes.
	EpisodeClaims(ctx context.Context, seriesID int64) (map[int64][]tv.ProviderEpisode, error)

	// CachedSeries returns the cached copy of a provider's series, if there is one.
	CachedSeries(ctx context.Context, provider, providerID, ordering string) (CacheEntry, bool, error)
	// CacheSeries stores a provider's series, replacing any earlier copy.
	CacheSeries(ctx context.Context, provider, providerID, ordering string, e CacheEntry) error
	// PurgeCache deletes cached copies fetched before cutoff.
	PurgeCache(ctx context.Context, cutoff time.Time) (int64, error)

	// SetEpisodeStatus sets the status of several episodes at once. If any id doesn't exist,
	// none are changed. Ignore and have also unpin the episodes' candidates, since both say
	// not to download, and a pinned candidate queues its episode whatever its status.
	SetEpisodeStatus(ctx context.Context, episodeIDs []int64, status tv.Status) error

	// ForgetFiles records that the episodes' files are gone: it clears what was known about
	// each file and sets the status, as SetEpisodeStatus does, in one transaction, so an
	// episode never says it has a file it doesn't. All or none, like SetEpisodeStatus.
	ForgetFiles(ctx context.Context, episodeIDs []int64, status tv.Status) error

	// PromoteEpisodes sets each episode that's still undecided to StatusNeed, and returns how
	// many it changed. An episode that's no longer undecided, or no longer exists, is skipped:
	// promotion acts on what it read a moment earlier, and the user may have decided since.
	PromoteEpisodes(ctx context.Context, episodeIDs []int64) (int, error)

	// DemoteEpisodes sets each episode that's still StatusNeed back to undecided, and returns
	// how many it changed. It's for episodes that turn out not to have aired, so one the user
	// has pinned a candidate for, or with a download under way, is skipped and stays wanted.
	DemoteEpisodes(ctx context.Context, episodeIDs []int64) (int, error)

	// ProviderState returns a provider's sync state. A provider never synced has zero times.
	ProviderState(ctx context.Context, provider string) (ProviderState, error)

	// RecordSyncAttempt notes that a sync of the provider started at the given time, whatever
	// comes of it.
	RecordSyncAttempt(ctx context.Context, provider string, at time.Time) error

	// RecordSyncSuccess stores the change-feed watermark a completed sync earned, and when it
	// completed. Only a sync that refreshed everything the provider flagged has earned one.
	RecordSyncSuccess(ctx context.Context, provider string, watermark, at time.Time) error

	// ReplaceCandidates records a search's results, atomically. Each set is everything one
	// searcher returned for one episode it was asked about, which may be nothing.
	//
	// Candidates are upserted on (episode, searcher, dedup key), refreshing what the searcher
	// and ranking own and leaving disposition, reason, attempts and pinning alone. Earlier
	// candidates from that searcher that weren't returned become unavailable, and those that
	// are also still pending and unpinned are deleted. Anything with a history is kept, so a
	// known-bad file isn't taken again if it reappears.
	//
	// An episode keeps at most MaxPossible possible matches from the sets given, those with
	// the fewest extra words and then the best scored, plus any already pinned. The rest are dropped as if they hadn't been returned.
	ReplaceCandidates(ctx context.Context, sets []CandidateSet) (CandidateStats, error)

	// RescoreCandidates replaces candidates' rankings (score, detail, disqualified and
	// refused) in one transaction, leaving everything else about them alone. A candidate
	// that's gone since is skipped.
	RescoreCandidates(ctx context.Context, scores []CandidateScore) error

	// SearchedAt returns, for each of the episodes, when each searcher last answered about it
	// through ReplaceCandidates. Episodes never searched are absent.
	SearchedAt(ctx context.Context, episodeIDs []int64) (map[int64]map[string]time.Time, error)

	// CandidateSummaries counts, for each of the episodes, its candidates and what keeps those
	// that can't be claimed from being claimable, judged against the attempt limit as
	// ClaimCandidate judges it. Episodes with no candidates are absent.
	CandidateSummaries(ctx context.Context, episodeIDs []int64, maxAttempts int) (map[int64]CandidateSummary, error)

	// ListUnqueued returns the episodes that are wanted, or undecided but possibly eligible for
	// promotion, and that the queue doesn't list because nothing they have can be downloaded:
	// no candidate is active or selectable. Orphans and the episodes of paused series are left
	// out. Oldest air date first, with unknown dates last.
	//
	// The air-date bounds are a coarse cut, made by date alone. The caller still decides by
	// exact air time which of these have aired and which undecided ones are eligible.
	ListUnqueued(ctx context.Context, f UnqueuedFilter) ([]*tv.Episode, error)

	// ListCandidates returns an episode's candidates in selection order: pinned first, then
	// by score and size.
	ListCandidates(ctx context.Context, episodeID int64) ([]*tv.Candidate, error)

	// Candidate returns one candidate.
	Candidate(ctx context.Context, candidateID int64) (*tv.Candidate, error)

	// SetCandidateDisposition records what became of a candidate, with an optional reason. It
	// refuses to make a candidate active, which only a claim does, and fails with
	// ErrCandidateActive for one that's being retrieved.
	SetCandidateDisposition(ctx context.Context, candidateID int64, d tv.Disposition, reason string) error

	// PinCandidate pins a candidate, unpinning the episode's others, or unpins it.
	PinCandidate(ctx context.Context, candidateID int64, pinned bool) error

	// ChooseCandidate pins a candidate, as the user's choice for its episode, and makes it
	// selectable again whatever became of it before: failed, rejected, excluded or even
	// retrieved, it's pending with no attempts counted. One that's active stays active.
	// Choosing what can't be had fails with ErrNotChoosable: a candidate no longer
	// available, or one disqualified, since that's a file nothing can use. A refused one can
	// be chosen: refusal is the series' preference, which the user may overrule.
	ChooseCandidate(ctx context.Context, candidateID int64) (*tv.Candidate, error)

	// ClaimCandidate selects an episode's best selectable candidate and marks it active,
	// counting the attempt and taking the lease, in one transaction. Selectable means
	// available, not disqualified, pending or failed, and attempted fewer than MaxAttempts
	// times. It fails with ErrNoCandidate when there's none, or when the episode already has an
	// active one.
	//
	// A multi-episode file claims its siblings too: the same file's candidates for the other
	// wanted episodes it covers, where those are selectable and their episodes have no active
	// candidate. Every candidate in a claim shares one temp path.
	ClaimCandidate(ctx context.Context, episodeID int64, o ClaimOptions) (*Claim, error)

	// Heartbeat renews a claim's lease. It fails with ErrLeaseLost when the claim is no longer
	// active and owned by owner, which means the retrieval must stop.
	Heartbeat(ctx context.Context, candidateID int64, owner string) error

	// PauseClaims gives up the lease on all of owner's claims, leaving them active, so the
	// next process to look resumes them at once rather than waiting for the lease to lapse.
	PauseClaims(ctx context.Context, owner string) error

	// StaleClaims returns active candidates whose lease is older than before, or paused.
	StaleClaims(ctx context.Context, before time.Time) ([]*Claim, error)

	// TakeOverClaim gives a stale claim to owner. It fails with ErrLeaseLost if the claim was
	// renewed or taken since it was found stale.
	TakeOverClaim(ctx context.Context, candidateID int64, owner string, before time.Time) (*Claim, error)

	// SetDestPath records where a claim's download is about to be renamed to.
	SetDestPath(ctx context.Context, candidateID int64, owner, path string) error

	// ReleaseCandidate ends a claim, every candidate in it, recording the outcome. It fails
	// with ErrLeaseLost if the claim isn't active and owner's, so a stale retrieval can't
	// overwrite what happened since.
	ReleaseCandidate(ctx context.Context, candidateID int64, owner string, r Release) error

	// MarkRetrieved completes a claim: its candidates become retrieved, and each of their
	// episodes is had, in filename (relative to the series directory), described by f with
	// the candidate's own score. It clears the episodes' retrieval errors. Like
	// ReleaseCandidate it requires owner's active claim.
	MarkRetrieved(ctx context.Context, candidateID int64, owner, filename string, f tv.FileInfo) error

	// Queue returns the download queue in the order to download it: every episode in a
	// series that isn't paused that is being downloaded or has a selectable candidate, and is
	// either wanted or has a pinned candidate. The pin is the user choosing a file for an
	// episode, which queues it whatever its status, to replace a file it has, say.
	// Episodes the user positioned come first, by position, then the rest by air date, with
	// unknown dates last. A claim whose lease is older than staleBefore is marked Resume.
	Queue(ctx context.Context, maxAttempts int, staleBefore time.Time) ([]QueueItem, error)

	// SetQueuePositions gives the episodes positions in that order, ahead of everything
	// else, and takes away the position of every other episode that had one.
	SetQueuePositions(ctx context.Context, episodeIDs []int64) error

	// Retrievals lists the downloads finished at or after since, most recent first.
	Retrievals(ctx context.Context, since time.Time) ([]Retrieval, error)
	// SeriesRetrievals lists every finished download of a series' episodes, most recent
	// first, so an episode's first is the download that made the file it has (if it has one).
	SeriesRetrievals(ctx context.Context, seriesID int64) ([]Retrieval, error)

	// TempPathInUse reports whether a temp path is held by an active claim, or recorded by a
	// candidate that could still be claimed to resume it. A partial nobody can use is stray.
	TempPathInUse(ctx context.Context, path string, maxAttempts int) (bool, error)

	// RetryCandidates gives episodes' failed candidates, and those out of attempts, a fresh
	// start: pending, with no attempts counted. Availability is untouched, since it says
	// whether the file can still be had at all. It returns how many changed.
	RetryCandidates(ctx context.Context, episodeIDs []int64) (int64, error)

	// ForgetTempPath clears a temp path from every candidate outside a claim, once the file is
	// gone.
	ForgetTempPath(ctx context.Context, path string) error

	// KeptPartials lists the temp paths candidates outside a claim keep: partial downloads
	// held for resuming later.
	KeptPartials(ctx context.Context) ([]string, error)

	// SetRetrievalError records why retrieval left episodes still wanted. An empty message
	// clears it.
	SetRetrievalError(ctx context.Context, episodeIDs []int64, message string) error
}

// QueueItem is one episode in the download queue: being downloaded, or waiting to be.
type QueueItem struct {
	EpisodeID int64  `json:"episode_id"`
	SeriesID  int64  `json:"series_id"`
	Series    string `json:"series"`
	Code      string `json:"code"`
	Airdate   string `json:"airdate,omitempty"`
	// Position is where the user put the episode in the queue, zero when they haven't.
	Position int `json:"position,omitempty"`

	// CandidateID, Filename and Size are the candidate being downloaded, or the one that
	// would be claimed next.
	CandidateID int64  `json:"candidate_id"`
	Filename    string `json:"filename"`
	Size        int64  `json:"size"`

	// Active is set when the candidate is claimed, and Owner says by whom. Resume is set too
	// when the claim's lease has lapsed, so the claim is there for anyone to pick up.
	Active bool   `json:"active"`
	Owner  string `json:"owner,omitempty"`
	Resume bool   `json:"resume"`
}

// Retrieval is one finished download, for the history.
type Retrieval struct {
	EpisodeID int64  `json:"episode_id"`
	SeriesID  int64  `json:"series_id"`
	Series    string `json:"series"`
	Code      string `json:"code"`
	// CandidateID and Release are the candidate retrieved and its release name.
	CandidateID int64  `json:"candidate_id"`
	Release     string `json:"release"`
	// Season, Episode, Title and Airdate are the episode's, and Identifier its series', which
	// together say how to show which episode it was.
	Season      int           `json:"season"`
	Episode     int           `json:"episode"`
	Title       string        `json:"title,omitempty"`
	Airdate     string        `json:"airdate,omitempty"`
	Identifier  tv.Identifier `json:"identifier"`
	Size        int64         `json:"size"`
	RetrievedAt time.Time     `json:"retrieved_at"`
	// Filename is the episode's file now, relative to its series directory, which differs
	// from what this retrieval wrote once something has replaced it. Empty if the episode
	// has no file.
	Filename string `json:"filename,omitempty"`
}

// ClaimOptions are how to claim.
type ClaimOptions struct {
	// Owner identifies the claiming process for the lease.
	Owner string
	// Dir is the episode's destination directory, where the temp file goes.
	Dir string
	// MaxAttempts is the attempt limit beyond which a candidate isn't selectable. It must be
	// at least 1.
	MaxAttempts int
	// CandidateID claims that candidate rather than the best one. It must still be
	// selectable.
	CandidateID int64
}

// Claim is a set of active candidates being retrieved as one file.
type Claim struct {
	// Candidates are the primary, the one claimed for the requested episode, then its
	// siblings in episode order.
	Candidates []*tv.Candidate
	// Episodes are all the episodes of the series the file covers, in order, whether claimed
	// or not, since the file is named for what it holds.
	Episodes []int64
	// Abandoned are partial downloads the claimed candidates had at other paths, which this
	// claim doesn't resume, for the caller to delete.
	Abandoned []string
}

// Primary is the candidate claimed for the requested episode.
func (c *Claim) Primary() *tv.Candidate { return c.Candidates[0] }

// Release is the outcome of a claim.
type Release struct {
	Disposition tv.Disposition
	Reason      string
	// Refund gives back the attempt the claim counted, when the failure wasn't the file's.
	Refund bool
	// KeepTemp leaves the temp path recorded, so a later claim resumes the partial download.
	// Otherwise it's cleared, and the caller deletes the file.
	KeepTemp bool
}

// CandidateSet is what one searcher returned for one episode.
type CandidateSet struct {
	EpisodeID  int64
	Searcher   string
	Candidates []tv.Candidate
}

// MaxPossible is the most possible matches ReplaceCandidates keeps for an episode, pinned ones
// aside. They're never downloaded unless chosen, so a long tail of them is only clutter, and a
// vague title can bring back hundreds.
const MaxPossible = 20

// ScoreLayoutKey is the settings row holding the layout stored scores were packed in. Rows
// under "state." are bookkeeping, never applied as configuration.
const ScoreLayoutKey = "state.score_layout"

// CandidateScore is a candidate's ranking, as RescoreCandidates writes it.
type CandidateScore struct {
	ID           int64
	Score        int64
	Detail       []byte
	Disqualified bool
	Refused      string
}

// CandidateStats counts what ReplaceCandidates did.
type CandidateStats struct {
	Inserted    int `json:"inserted"`
	Updated     int `json:"updated"`
	Unavailable int `json:"unavailable"`
	Deleted     int `json:"deleted"`
}

// ProviderState is where a provider's metadata sync stands. Zero times mean never.
type ProviderState struct {
	Provider string `json:"provider"`
	// Watermark is the change-feed position to ask from next. It only moves when a sync
	// completes, so a sync that fails partway is repeated over the same window.
	Watermark time.Time `json:"watermark,omitzero"`
	// LastAttempt is when a sync last started, and LastSuccess when one last completed.
	LastAttempt time.Time `json:"last_attempt,omitzero"`
	LastSuccess time.Time `json:"last_success,omitzero"`
}

// CandidateSummary counts an episode's candidates. Selectable are those a claim could take.
// Each of the rest is counted once, under the first of these that applies: active (being
// downloaded), retrieved, excluded by the user, rejected by verification, out of attempts,
// disqualified by ranking, no longer available, a possible match the user hasn't chosen, and
// one the series refuses that the user hasn't chosen. A reserved disposition counts in Total
// alone.
type CandidateSummary struct {
	Total        int `json:"total"`
	Selectable   int `json:"selectable"`
	Active       int `json:"active,omitempty"`
	Retrieved    int `json:"retrieved,omitempty"`
	Excluded     int `json:"excluded,omitempty"`
	Rejected     int `json:"rejected,omitempty"`
	Exhausted    int `json:"exhausted,omitempty"`
	Disqualified int `json:"disqualified,omitempty"`
	Unavailable  int `json:"unavailable,omitempty"`
	Possible     int `json:"possible,omitempty"`
	Refused      int `json:"refused,omitempty"`
}

// UnqueuedFilter bounds ListUnqueued.
type UnqueuedFilter struct {
	// MaxAttempts is the attempt limit, as for ClaimCandidate.
	MaxAttempts int
	// AiredBy (YYYY-MM-DD) leaves out needed and undecided episodes whose air date is later,
	// or unknown. Forced episodes are kept whatever their date.
	AiredBy string
	// UndecidedSince (YYYY-MM-DD) leaves out undecided episodes whose air date is earlier,
	// and specials are always left out of those, since promotion never takes either.
	UndecidedSince string
}

// EpisodeFilter narrows ListEpisodes. Every field set must match, and the zero value
// matches everything.
type EpisodeFilter struct {
	// IDs keeps only these episodes. Empty doesn't narrow.
	IDs      []int64
	SeriesID *int64
	Season   *int
	Statuses []tv.Status
	// HasAirdate keeps only episodes whose air date is known.
	HasAirdate bool
	// AirdateFrom and AirdateTo (YYYY-MM-DD, inclusive) keep only episodes whose air date is in
	// the range, which leaves out those with none. Empty leaves that end open.
	AirdateFrom, AirdateTo string
	// Wanted keeps only episodes whose status says to search for them.
	Wanted bool
	// Conflicted keeps only episodes reconciliation flagged.
	Conflicted bool
	Orphaned   *bool
}

// SeriesRef is one provider's claim of a series' id in another catalogue.
type SeriesRef struct {
	// Provider is who published it, and Kind the catalogue it's an id in.
	Provider string
	Kind     tv.RefKind
	Value    string
}

// EpisodeCounts is how many of a series' episodes are had and how many are wanted, which is
// what a list of series shows beside each. Wanted is the status "need" or "forced", as the
// Wanted filter counts it, so orphaned episodes count like any other.
type EpisodeCounts struct {
	Have   int
	Wanted int
}

// ImageKind is the sort of image a series has.
type ImageKind string

const (
	// ImagePoster is a series' poster, portrait, around 680x1000.
	ImagePoster ImageKind = "poster"
	// ImageBanner is a series' banner, landscape, around 758x140.
	ImageBanner ImageKind = "banner"
)

// SeriesImage is a cached image of a series: the bytes, kept so the web UI serves them itself
// rather than sending every browser to a provider, and the URL they came from, which says
// whether they're out of date.
type SeriesImage struct {
	Kind ImageKind
	URL  string
	Data []byte
	// Hash is a digest of Data, which the store computes as it saves the image. It changes
	// whenever the image does, so it can name the image's version in a URL.
	Hash      string
	FetchedAt time.Time
}

// CacheEntry is a cached copy of what a provider said about a series. Data is opaque to the
// store, and Format names its encoding, so a reader can tell an entry it can't decode.
type CacheEntry struct {
	Format    int
	FetchedAt time.Time
	Data      []byte
}

// Backupper is implemented by backends that can snapshot themselves. It's a separate
// interface because not every backend can: a PostgreSQL database is the operator's to back
// up, and pretending otherwise would mean a method that always fails.
type Backupper interface {
	// Backup writes a consistent snapshot to path.
	Backup(ctx context.Context, path string) error
}

// Info is a backend-neutral snapshot of a database's identity and contents, so that
// reporting it never has to branch on which backend is in use.
//
// The JSON names are part of the CLI's contract, since --json output is meant to be parsed.
type Info struct {
	// Backend names the implementation, for example "sqlite".
	Backend string `json:"backend"`
	// Location is where the data lives, with any credentials removed.
	Location string `json:"location"`
	// Identity is "stagehand" for a database we recognize as ours, and empty otherwise.
	Identity string `json:"identity"`
	// SchemaVersion is the schema currently on disk. LatestVersion is the highest this
	// binary knows how to apply. Equal means fully migrated.
	SchemaVersion int `json:"schema_version"`
	LatestVersion int `json:"latest_version"`
	// SizeBytes is nil where the backend can't cheaply report a size.
	SizeBytes *int64 `json:"size_bytes"`
	// RowCounts is keyed by table name.
	RowCounts map[string]int64 `json:"row_counts"`
	// Details carries backend-specific facts that don't generalize.
	Details map[string]any `json:"backend_details"`
}

// OpenOptions are the backend-neutral options for opening a store. Deliberately minimal:
// options arrive when something needs them.
type OpenOptions struct {
	// Exclusive takes a process lock, failing with ErrLocked if another process holds it.
	// Only operations that must be singular ask for this.
	Exclusive bool

	// Migrate applies pending migrations, creating the database if absent. Without it, a
	// database that needs migrating is opened as-is and reported by Status.
	Migrate bool
}
