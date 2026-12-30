// Package library manages subscriptions: adding series, and keeping their metadata current.
//
// It's where provider data, the store and policy meet. Fetching belongs to the providers and
// writing to the store, but deciding what a subscription starts out wanting, which provider to
// ask, and what a refresh's outcome means for the user happens here.
//
// Anything that calls out to a provider runs as a task and returns a handle rather than
// blocking. The CLI waits on the handle and renders its progress, and a web request can return
// at once and stream the same events.
package library

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/naming"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/reconcile"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// Store is the part of the store the library uses.
type Store interface {
	AddSeries(ctx context.Context, sub tv.Subscription, r tv.SeriesRefresh) (int64, error)
	ApplyRefresh(ctx context.Context, seriesID int64, r tv.SeriesRefresh) (tv.EpisodePlan, error)
	SwitchPreferred(ctx context.Context, seriesID int64, from string, r tv.SeriesRefresh) (tv.EpisodePlan, error)
	ListEpisodes(ctx context.Context, f store.EpisodeFilter) ([]*tv.Episode, error)
	CachedSeries(ctx context.Context, provider, providerID, ordering string) (store.CacheEntry, bool, error)
	CacheSeries(ctx context.Context, provider, providerID, ordering string, e store.CacheEntry) error
	PurgeCache(ctx context.Context, cutoff time.Time) (int64, error)
	Series(ctx context.Context, seriesID int64) (*tv.Series, error)
	SeriesByProviderID(ctx context.Context, provider, providerID string) (*tv.Series, error)
	ListSeries(ctx context.Context) ([]*tv.Series, error)
	PromoteEpisodes(ctx context.Context, episodeIDs []int64) (int, error)
	DemoteEpisodes(ctx context.Context, episodeIDs []int64) (int, error)
	SeriesImageURLs(ctx context.Context, seriesID int64) (map[store.ImageKind]string, error)
	SeriesWithImage(ctx context.Context, kind store.ImageKind) (map[int64]string, error)
	SetSeriesImage(ctx context.Context, seriesID int64, img store.SeriesImage) error
	ProviderState(ctx context.Context, provider string) (store.ProviderState, error)
	RecordSyncAttempt(ctx context.Context, provider string, at time.Time) error
	RecordSyncSuccess(ctx context.Context, provider string, watermark, at time.Time) error
}

// Providers finds the enabled providers.
type Providers interface {
	ByName(name string) (provider.Provider, error)
	// Names lists the enabled providers in configured order, which breaks ties between
	// providers other than the preferred one.
	Names() []string
}

// Options configure a Library.
type Options struct {
	// Separator replaces spaces in a series directory name derived from its title.
	Separator string
	// Images fetches series artwork to cache. Nil caches none.
	Images *http.Client
	// Language is the language a banner's text is preferred in, after which the series' own
	// language is.
	Language string
	// Now is the clock, for deciding what has already aired and for stamping syncs. Nil means
	// time.Now. Providers judge sync watermarks by the wall clock, so anything but time.Now is
	// only for tests.
	Now func() time.Time
	// CacheTTL and CacheMaxStale bound the use of cached provider data, zero meaning
	// DefaultCacheTTL and DefaultCacheMaxStale.
	CacheTTL, CacheMaxStale time.Duration
	// Defaults, when set, gives what a new series starts from at the moment of asking, so a
	// change the user makes reaches the next series added. Nil means BuiltinRange.
	Defaults func(ctx context.Context) UserRange
	// Changed, when set, is told the id of each series whose stored details or episodes the
	// library has just changed: added, refreshed, renumbered, promoted or given artwork. It's
	// how a live view learns to re-read a series, so it must return quickly.
	Changed func(seriesID int64)
}

// Library manages subscriptions.
type Library struct {
	store     Store
	providers Providers
	tasks     *task.Registry
	opts      Options

	// Concurrent refreshes of one series, say a scheduled sync and a user's request, share
	// one provider fetch instead of each spending a request on it.
	fetches singleflight.Group
}

// New returns a Library.
func New(st Store, providers Providers, tasks *task.Registry, opts Options) *Library {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	opts.CacheTTL = cmp.Or(opts.CacheTTL, DefaultCacheTTL)
	opts.CacheMaxStale = cmp.Or(opts.CacheMaxStale, DefaultCacheMaxStale)
	return &Library{store: st, providers: providers, tasks: tasks, opts: opts}
}

// userRange is what a new series starts from, as the user has it set now.
func (l *Library) userRange(ctx context.Context) UserRange {
	if l.opts.Defaults == nil {
		return BuiltinRange()
	}
	return l.opts.Defaults(ctx)
}

// changed reports a change to a series to whoever asked to hear.
func (l *Library) changed(seriesID int64) {
	if l.opts.Changed != nil {
		l.opts.Changed(seriesID)
	}
}

// Catalogue says what a new subscription wants of the episodes that have already aired.
type Catalogue string

const (
	// CatalogueNone ignores everything already aired: only new episodes are wanted.
	CatalogueNone Catalogue = "none"
	// CatalogueAired wants everything already aired except specials, which is to say the
	// back catalogue.
	CatalogueAired Catalogue = "aired"
)

// ParseCatalogue reads a catalogue name. Empty means CatalogueNone.
func ParseCatalogue(s string) (Catalogue, error) {
	switch c := Catalogue(strings.ToLower(strings.TrimSpace(s))); c {
	case "":
		return CatalogueNone, nil
	case CatalogueNone, CatalogueAired:
		return c, nil
	}
	return "", fmt.Errorf("library: %q is not a catalogue option (want none or aired)", s)
}

// AddRequest describes a new subscription.
type AddRequest struct {
	// Provider and ID name the series to subscribe to. Provider also becomes the preferred
	// provider: the user found the series there, so that's whose numbering they expect.
	Provider string
	ID       string

	// Subscription holds the settings. Preferred is ignored (see Provider), and an empty
	// Resolutions, DynamicRange, Identifier or Path takes the default. Resolutions and dynamic
	// range default from the user's defaults and what the provider says about the series (see
	// DefaultRange).
	Subscription tv.Subscription

	Catalogue Catalogue
}

// errPreferredDisabled means a series can't be refreshed because its preferred provider isn't
// enabled.
var errPreferredDisabled = errors.New("preferred provider not enabled")

// ErrAlreadySubscribed means the series being added is already subscribed.
var ErrAlreadySubscribed = errors.New("already subscribed")

// Add subscribes to a series. The future's value is the new series' id.
func (l *Library) Add(req AddRequest) *task.Future[int64] {
	key := req.Provider + ":" + req.ID
	return task.Start(l.tasks, task.KindRefresh, "add:"+key, func(ctx context.Context, em task.Emitter) (int64, error) {
		return l.add(ctx, em, req)
	})
}

func (l *Library) add(ctx context.Context, em task.Emitter, req AddRequest) (int64, error) {
	sub, err := l.normalizeSubscription(req)
	if err != nil {
		return 0, err
	}
	if existing, err := l.store.SeriesByProviderID(ctx, req.Provider, req.ID); err == nil {
		return 0, fmt.Errorf("%w: %s:%s is series %d (%s)", ErrAlreadySubscribed, req.Provider, req.ID, existing.ID, existing.Name)
	} else if !errors.Is(err, store.ErrNotFound) {
		return 0, err
	}

	em.Progress(0, 0, fmt.Sprintf("fetching %s:%s", req.Provider, req.ID))
	fetched, err := l.fetch(ctx, req.Provider, req.ID, sub.Ordering, recentWillDo)
	if err != nil {
		return 0, err
	}
	if sub.Path == "" {
		if sub.Path, err = l.derivePath(ctx, fetched); err != nil {
			return 0, err
		}
	}
	if len(sub.Resolutions) == 0 || len(sub.DynamicRange) == 0 {
		d := DefaultRange(l.userRange(ctx), fetched)
		log.Debug("range defaults", "series", fetched.Name, "provider", req.Provider, "rule", d.Rule,
			"distribution", fetched.Distribution, "resolutions", d.Resolutions, "dynamic_range", d.DynamicRange)
		if len(sub.Resolutions) == 0 {
			sub.Resolutions = d.Resolutions
		}
		if len(sub.DynamicRange) == 0 {
			sub.DynamicRange = d.DynamicRange
		}
	}

	sources := []source{{req.Provider, fetched}}
	em.Progress(0, 0, "looking for "+fetched.Name+" on other providers")
	found, complete := l.resolveMissing(ctx, nil, sources, resolveBySearch)
	sources = l.inConfiguredOrder(append(sources, found...))
	checkRefs(sources, req.Provider, true)
	if sub.Identifier == "" {
		sub.Identifier = defaultIdentifier(sources)
	}
	refresh, res := buildRefresh(req.Provider, sources)
	if complete && len(sources) > 1 {
		refresh.Verdict = &tv.Verdict{Ratio: res.Ratio}
	}
	sched := tv.Schedule{Airtime: fetched.Airtime, Runtime: time.Duration(fetched.Runtime) * time.Minute}
	counts := applyCatalogue(&refresh.Episodes, req.Catalogue, sched, l.opts.Now(), req.Provider)

	em.Progress(0, 0, "storing "+fetched.Name)
	id, err := l.store.AddSeries(ctx, sub, refresh)
	if err != nil {
		if claimed, ok := errors.AsType[*store.ProviderIDClaimedError](err); ok {
			// Lost a race with another add of the same series since the check above.
			return 0, fmt.Errorf("%w: %s", ErrAlreadySubscribed, claimed)
		}
		if errors.Is(err, store.ErrPathInUse) && req.Subscription.Path != "" {
			return 0, fmt.Errorf("%w; choose another path", err)
		}
		return 0, err
	}
	l.changed(id)
	log.Info("subscribed", "series", id, "name", fetched.Name, "path", sub.Path, "resolutions", sub.Resolutions.String(),
		"dynamic_range", sub.DynamicRange.String(), "episodes", len(fetched.Episodes),
		"wanted", counts[tv.StatusNeed], "ignored", counts[tv.StatusIgnore])
	em.Progress(0, 0, "fetching artwork")
	l.updateImages(ctx, id)
	em.Log(fmt.Sprintf("added series %d: %s (%d episodes)", id, fetched.Name, len(fetched.Episodes)))
	return id, nil
}

// normalizeSubscription fills defaults and rejects what the store would otherwise trust.
func (l *Library) normalizeSubscription(req AddRequest) (tv.Subscription, error) {
	if req.Provider == "" || req.ID == "" {
		return tv.Subscription{}, errors.New("library: a provider and an id are required")
	}
	if _, err := l.providers.ByName(req.Provider); err != nil {
		return tv.Subscription{}, err
	}
	sub := req.Subscription
	sub.Preferred = req.Provider
	var err error
	// Empty lists are left for add to default, once it has the series.
	if len(sub.Resolutions) > 0 {
		if err := sub.Resolutions.Validate(); err != nil {
			return tv.Subscription{}, fmt.Errorf("library: resolutions: %w", err)
		}
	}
	if len(sub.DynamicRange) > 0 {
		if err := sub.DynamicRange.Validate(); err != nil {
			return tv.Subscription{}, fmt.Errorf("library: dynamic range: %w", err)
		}
	}
	// An empty identifier is left for add to default, once it knows the series' genres.
	if sub.Identifier != "" {
		if sub.Identifier, err = tv.ParseIdentifier(string(sub.Identifier)); err != nil {
			return tv.Subscription{}, err
		}
	}
	if _, err := ParseCatalogue(string(req.Catalogue)); err != nil {
		return tv.Subscription{}, err
	}
	return sub, nil
}

// Promote makes every undecided episode that has become eligible (aired, not yet obsolete, not
// a special) wanted, across every series, and returns how many it promoted.
//
// Paused series are promoted too. Pausing stops searching and downloading, not wanting, so
// unpausing picks up everything that aired in the meantime. Orphaned episodes are left alone:
// the preferred provider no longer lists them, so there's probably nothing to find.
func (l *Library) Promote(ctx context.Context, obsoleteWindow time.Duration) (int, error) {
	orphaned := false
	undecided, err := l.store.ListEpisodes(ctx, store.EpisodeFilter{Statuses: []tv.Status{tv.StatusNone},
		Orphaned: &orphaned})
	if err != nil {
		return 0, err
	}
	all, err := l.store.ListSeries(ctx)
	if err != nil {
		return 0, err
	}
	series := make(map[int64]*tv.Series, len(all))
	for _, s := range all {
		series[s.ID] = s
	}
	now := l.opts.Now()
	var ids []int64
	promoted := map[int64]bool{}
	for _, e := range undecided {
		s := series[e.SeriesID]
		if s == nil || !e.Eligible(now, s.Schedule(), obsoleteWindow) {
			continue
		}
		log.Debug("promoting", "series", s.Name, "code", e.Code(), "airdate", e.Airdate)
		ids = append(ids, e.ID)
		promoted[s.ID] = true
	}
	if len(ids) == 0 {
		log.Debug("nothing to promote", "undecided", len(undecided))
		return 0, nil
	}
	n, err := l.store.PromoteEpisodes(ctx, ids)
	if err != nil {
		return 0, err
	}
	for id := range promoted {
		l.changed(id)
	}
	if n > 0 {
		log.Info("episodes now wanted", "count", n)
	}
	return n, nil
}

// demoteUnaired makes a series' wanted episodes that haven't aired undecided again, which
// happens when an air date moves after promotion. Left wanted they'd be counted as such while
// showing as upcoming, and promotion will want them again once they do air. An air date that's
// been withdrawn altogether counts the same.
//
// Forced episodes are wanted regardless of date. Specials and orphans are left alone because
// promotion never takes them, so demoting one would lose the wish for good.
func (l *Library) demoteUnaired(ctx context.Context, seriesID int64) error {
	// Read again, since the refresh may have changed the airtime the dates are judged by.
	s, err := l.store.Series(ctx, seriesID)
	if err != nil {
		return err
	}
	orphaned := false
	wanted, err := l.store.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &seriesID,
		Statuses: []tv.Status{tv.StatusNeed}, Orphaned: &orphaned})
	if err != nil {
		return err
	}
	now := l.opts.Now()
	var ids []int64
	for _, e := range wanted {
		if e.Season == 0 || e.Aired(now, s.Schedule()) {
			continue
		}
		log.Debug("demoting", "series", s.Name, "code", e.Code(), "airdate", e.Airdate)
		ids = append(ids, e.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	n, err := l.store.DemoteEpisodes(ctx, ids)
	if err != nil {
		return err
	}
	if n > 0 {
		log.Info("episodes no longer wanted until they air", "series", s.Name, "count", n)
	}
	return nil
}

// dateGenres are the genres whose shows are posted by air date rather than episode code.
var dateGenres = []string{"talk show", "news"}

// defaultIdentifier picks how a new subscription's releases are named: by date for talk shows
// and news, by episode code for everything else. Any provider's genres count, since providers
// classify shows differently and one saying "talk show" is enough. It's only a default for
// subscribing: changing the identifier later sticks, whatever the genres say.
func defaultIdentifier(sources []source) tv.Identifier {
	for _, src := range sources {
		for _, g := range src.series.Genres {
			if slices.ContainsFunc(dateGenres, func(d string) bool { return strings.EqualFold(g, d) }) {
				log.Debug("defaulting to date identifier", "provider", src.provider, "genre", g)
				return tv.IdentifierDate
			}
		}
	}
	return tv.IdentifierEpcode
}

// applyCatalogue sets each episode's initial status, returning how many got each.
//
// Only episodes that have aired are decided here. Anything still to come, or with no known air
// date, starts undecided and is promoted to wanted once it airs, which is the normal path for
// every new episode of a subscription.
func applyCatalogue(set *tv.ReconciledSet, catalogue Catalogue, sched tv.Schedule, now time.Time, preferred string) map[tv.Status]int {
	counts := map[tv.Status]int{}
	for i := range set.Groups {
		g := &set.Groups[i]
		if !slices.ContainsFunc(g.Members, func(m tv.ProviderEpisode) bool { return m.Provider == preferred }) {
			continue // not stored, so nothing to decide or count
		}
		// The merged episode, as it will be stored: the code is the preferred provider's, and
		// the air date may come from another provider when the preferred one has none.
		ep := tv.MergeEpisode(g.Members, preferred, nil)
		switch {
		case !ep.Aired(now, sched):
			g.Status = tv.StatusNone
		case catalogue == CatalogueAired && ep.Season != 0:
			g.Status = tv.StatusNeed
		default:
			// Including aired specials under CatalogueAired. Left undecided they'd never be
			// promoted anyway, since promotion skips season 0, so this just says so.
			g.Status = tv.StatusIgnore
		}
		counts[g.Status]++
	}
	return counts
}

// Refresh re-fetches a series and merges the result into the store.
func (l *Library) Refresh(seriesID int64) *task.Future[RefreshResult] {
	scope := task.Scope{SeriesIDs: []int64{seriesID}}
	return task.StartScoped(l.tasks, task.KindRefresh, fmt.Sprintf("series:%d", seriesID), scope,
		func(ctx context.Context, em task.Emitter) (RefreshResult, error) {
			em.Progress(0, 0, fmt.Sprintf("refreshing series %d", seriesID))
			return l.refresh(ctx, seriesID)
		})
}

// RefreshResult is what refreshing a series did.
type RefreshResult struct {
	// New counts the episodes the refresh added.
	New int
	// Failed names the providers other than the preferred one that couldn't be fetched,
	// which the refresh carried on without.
	Failed []string
}

// RefreshAll refreshes every series, carrying on past failures. It fails if any series did,
// after trying them all, since one provider error shouldn't stop the rest from updating.
func (l *Library) RefreshAll() *task.Handle {
	// It covers every series, so each one's page shows it as refreshing.
	f := task.StartScoped(l.tasks, task.KindRefresh, "series:all", task.Scope{All: true}, func(ctx context.Context, em task.Emitter) (struct{}, error) {
		return struct{}{}, l.refreshAll(ctx, em)
	})
	return f.Handle
}

func (l *Library) refreshAll(ctx context.Context, em task.Emitter) error {
	all, err := l.store.ListSeries(ctx)
	if err != nil {
		return err
	}
	var failed []string
	for i, s := range all {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Current counts series finished, so this reads as "i of n done, now on this one".
		em.Progress(int64(i), int64(len(all)), "refreshing "+s.Name)
		if _, err := l.refresh(ctx, s.ID); err != nil {
			log.Warn("refresh failed", "series", s.ID, "name", s.Name, "error", err)
			em.Log(fmt.Sprintf("%s: %v", s.Name, err))
			failed = append(failed, s.Name)
		}
	}
	em.Progress(int64(len(all)), int64(len(all)), "")
	if n, err := l.store.PurgeCache(ctx, l.opts.Now().Add(-l.opts.CacheMaxStale)); err != nil {
		log.Warn("purging the provider cache failed", "error", err)
	} else if n > 0 {
		log.Debug("provider cache purged", "entries", n)
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d of %d series failed to refresh: %s", len(failed), len(all), strings.Join(failed, ", "))
	}
	return nil
}

// ErrConfirmationNeeded means an operation would change something the user may not expect,
// and needs asking again with confirmation.
var ErrConfirmationNeeded = errors.New("confirmation needed")

// SwitchRequest asks for a series' preferred provider to change.
type SwitchRequest struct {
	SeriesID int64
	Provider string
	// Confirmed allows the switch even though downloaded episodes may be renumbered.
	Confirmed bool
}

// SwitchPreferred makes another provider the series' preferred one, finding the series there
// first if need be, and renumbers the episodes to match. The future's value is what the
// renumbering did.
//
// Downloaded files keep their names, so any episode the switch renumbers ends up with a file
// named for its old code. That's why a series with downloads needs the request confirmed.
func (l *Library) SwitchPreferred(req SwitchRequest) *task.Future[tv.EpisodePlan] {
	// Only an identical request may join one in flight, since anything else would hand the
	// caller a result for something it didn't ask: a refresh, a switch to another provider, or
	// an unconfirmed switch's refusal. Switches that differ race in the store instead, which
	// refuses whichever loses.
	key := switchKeyPrefix(req.SeriesID) + fmt.Sprintf("%s:%t", req.Provider, req.Confirmed)
	scope := task.Scope{SeriesIDs: []int64{req.SeriesID}}
	return task.StartScoped(l.tasks, task.KindRefresh, key, scope, func(ctx context.Context, em task.Emitter) (tv.EpisodePlan, error) {
		return l.switchPreferred(ctx, em, req)
	})
}

// switchKeyPrefix begins the operation key of every switch of the series' preferred provider.
func switchKeyPrefix(seriesID int64) string { return fmt.Sprintf("preferred:%d:", seriesID) }

// IsSwitch reports whether an operation is a switch of the series' preferred provider. A
// switch is a refresh as far as its kind goes, since it refetches the episodes too.
func IsSwitch(h *task.Handle, seriesID int64) bool {
	return h.Kind() == task.KindRefresh && strings.HasPrefix(h.Key(), switchKeyPrefix(seriesID))
}

func (l *Library) switchPreferred(ctx context.Context, em task.Emitter, req SwitchRequest) (tv.EpisodePlan, error) {
	s, err := l.store.Series(ctx, req.SeriesID)
	if err != nil {
		return tv.EpisodePlan{}, err
	}
	if s.Preferred == req.Provider {
		return tv.EpisodePlan{}, fmt.Errorf("%s already prefers %s", s.Name, req.Provider)
	}
	if _, err := l.providers.ByName(req.Provider); err != nil {
		return tv.EpisodePlan{}, err
	}
	if !req.Confirmed {
		downloaded, err := l.store.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID, Statuses: []tv.Status{tv.StatusHave}})
		if err != nil {
			return tv.EpisodePlan{}, err
		}
		if n := len(downloaded); n > 0 {
			return tv.EpisodePlan{}, fmt.Errorf("%w: %s has %d downloaded episodes, and any the switch renumbers "+
				"keep files named for their old codes", ErrConfirmationNeeded, s.Name, n)
		}
	}

	if _, ok := s.Providers[req.Provider]; !ok {
		em.Progress(0, 0, fmt.Sprintf("looking for %s on %s", s.Name, req.Provider))
		sources, _, err := l.fetchAll(ctx, s, recentWillDo)
		if err != nil {
			return tv.EpisodePlan{}, fmt.Errorf("fetching %s: %w", s.Name, err)
		}
		// The user asked for this provider and is waiting on the answer, which is when
		// searching is fair game.
		found, _ := l.resolveMissing(ctx, s, preferredFirst(sources, s.Preferred), resolveBySearch)
		i := slices.IndexFunc(found, func(src source) bool { return src.provider == req.Provider })
		if i < 0 {
			return tv.EpisodePlan{}, fmt.Errorf("%w: couldn't find %s on %s", provider.ErrNotFound, s.Name, req.Provider)
		}
		s.Providers[req.Provider] = found[i].series.ID
	}

	// From here on the series is seen from the new provider, with its default ordering.
	from := s.Preferred
	s.Preferred, s.Ordering = req.Provider, ""
	em.Progress(0, 0, fmt.Sprintf("refreshing %s from %s", s.Name, req.Provider))
	// A recent copy will do: switching back and forth shouldn't ask the providers each time.
	refresh, _, _, err := l.collect(ctx, s, recentWillDo)
	if err != nil {
		return tv.EpisodePlan{}, err
	}
	plan, err := l.store.SwitchPreferred(ctx, s.ID, from, refresh)
	if err != nil {
		return tv.EpisodePlan{}, fmt.Errorf("storing %s: %w", s.Name, err)
	}
	// The new provider may date episodes differently.
	err = l.demoteUnaired(ctx, s.ID)
	l.changed(s.ID)
	if err != nil {
		return tv.EpisodePlan{}, err
	}
	log.Info("preferred provider switched", "series", s.Name, "provider", req.Provider)
	reportPlan(s, plan)
	return plan, nil
}

// ConflictThreshold is the conflict ratio above which a series' providers disagree enough to
// tell the user about. Below it, the odd disagreement is normal: providers differ on specials
// and double episodes all the time.
const ConflictThreshold = 0.10

// WarnsOfConflicts reports whether the user should hear about a series' conflicts: they're
// above the threshold, the user hasn't acknowledged them, and hasn't turned warnings off.
func WarnsOfConflicts(s *tv.Series) bool {
	return s.WarnConflicts && !s.ConflictAcked && s.ConflictRatio > ConflictThreshold
}

// refresh refreshes one series, building the refresh again if the preferred provider or the
// ordering changed while it was being fetched. Once is enough: losing that race twice in a
// row takes a user switching back and forth, and the next refresh will catch up anyway.
func (l *Library) refresh(ctx context.Context, seriesID int64) (RefreshResult, error) {
	res, err := l.refreshOnce(ctx, seriesID)
	if errors.Is(err, store.ErrPreferredChanged) || errors.Is(err, store.ErrOrderingChanged) {
		log.Debug("series changed point of view during refresh, retrying", "series", seriesID, "error", err)
		res, err = l.refreshOnce(ctx, seriesID)
	}
	return res, err
}

func (l *Library) refreshOnce(ctx context.Context, seriesID int64) (RefreshResult, error) {
	s, err := l.store.Series(ctx, seriesID)
	if err != nil {
		return RefreshResult{}, err
	}
	if _, ok := s.Providers[s.Preferred]; !ok {
		return RefreshResult{}, fmt.Errorf("series %d (%s) has no %s id to refresh from", s.ID, s.Name, s.Preferred)
	}

	// An explicit refresh asks every provider afresh: that's what refreshing means.
	refresh, res, failed, err := l.collect(ctx, s, mustAsk)
	if err != nil {
		return RefreshResult{}, err
	}
	plan, err := l.store.ApplyRefresh(ctx, seriesID, refresh)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("storing %s: %w", s.Name, err)
	}
	err = l.demoteUnaired(ctx, seriesID)
	// The refresh itself is stored either way, so it's announced before any error.
	l.changed(seriesID)
	if err != nil {
		return RefreshResult{}, err
	}
	reportPlan(s, plan)
	l.updateImages(ctx, seriesID)
	if refresh.Verdict != nil {
		log.Debug("providers compared", "series", s.ID, "name", s.Name, "providers", len(refresh.Sources),
			"matches", len(res.Matches), "conflicts", len(res.Conflicts), "real", res.RealConflicts,
			"unmatched", len(res.Unmatched), "ratio", res.Ratio)
		if res.Ratio > ConflictThreshold && s.WarnConflicts && !s.ConflictAcked {
			log.Info("providers disagree about this series' episodes", "series", s.Name,
				"ratio", fmt.Sprintf("%.2f", res.Ratio), "conflicts", res.RealConflicts)
		}
	}
	return RefreshResult{New: len(plan.Insert), Failed: failed}, nil
}

// collect builds a refresh of s from every provider that knows it, as s describes it: its
// preferred provider and ordering decide the point of view.
//
// failed names the providers that couldn't be fetched, the preferred one aside, whose failure
// is an error.
func (l *Library) collect(ctx context.Context, s *tv.Series, want freshness) (tv.SeriesRefresh, reconcile.Result, []string, error) {
	sources, failed, err := l.fetchAll(ctx, s, want)
	if err != nil {
		return tv.SeriesRefresh{}, reconcile.Result{}, nil, fmt.Errorf("fetching %s: %w", s.Name, err)
	}
	complete := len(failed) == 0
	// Providers that don't know the series yet are looked for by reference only. Searching is
	// guesswork best done while the user is watching, at add time.
	found, ok := l.resolveMissing(ctx, s, preferredFirst(sources, s.Preferred), resolveByReference)
	sources, complete = l.inConfiguredOrder(append(sources, found...)), complete && ok
	checkRefs(sources, s.Preferred, false)
	refresh, res := buildRefresh(s.Preferred, sources)
	refresh.Ordering = s.Ordering
	// A verdict reached without every provider would compare against partial data, and could
	// clear a warning on the strength of a provider merely being down. With only one provider
	// there's nothing to compare at all, and that includes a series whose other provider was
	// disabled: the user turning it off isn't evidence that the disagreement went away.
	if complete && len(sources) > 1 {
		refresh.Verdict = &tv.Verdict{Ratio: res.Ratio, ClearAck: res.Ratio <= ConflictThreshold}
	}
	return refresh, res, failed, nil
}

// source is one provider's fetched series.
type source struct {
	provider string
	series   *provider.Series
}

// fetchAll fetches a series from every enabled provider it has an id for, concurrently, and
// returns them in configured provider order. The preferred provider failing fails the lot,
// since it defines the numbering. Any other failing is logged and left out, and failed names
// the providers that did.
//
// A secondary that fails is stood in for by its cached copy, if that's no older than
// CacheMaxStale. It still counts against completeness: the copy is good for descriptions and
// ids, but a conflict verdict should only come from what the providers say now.
func (l *Library) fetchAll(ctx context.Context, s *tv.Series, want freshness) (sources []source, failed []string, err error) {
	var names []string
	for _, name := range l.providers.Names() {
		// A provider configured twice would otherwise be compared against itself.
		if _, ok := s.Providers[name]; ok && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if !slices.Contains(names, s.Preferred) {
		// Not enabled. ByName says why better than we could.
		_, err := l.providers.ByName(s.Preferred)
		return nil, nil, cmp.Or(err, fmt.Errorf("%w: provider %s is not enabled", errPreferredDisabled, s.Preferred))
	}
	for name := range s.Providers {
		if !slices.Contains(names, name) {
			log.Debug("provider not enabled, left out of refresh", "series", s.ID, "provider", name)
		}
	}

	fetched := make([]*provider.Series, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		// The ordering names a numbering scheme of the preferred provider, and means nothing
		// to the others, which are only compared against it.
		ordering := ""
		if name == s.Preferred {
			ordering = s.Ordering
		}
		wg.Go(func() { fetched[i], errs[i] = l.fetch(ctx, name, s.Providers[name], ordering, want) })
	}
	wg.Wait()

	for i, name := range names {
		switch {
		case errs[i] == nil:
			sources = append(sources, source{name, fetched[i]})
		case name == s.Preferred:
			return nil, nil, errs[i]
		default:
			failed = append(failed, name)
			if c, age, ok := l.cached(ctx, name, s.Providers[name], ""); ok && age <= l.opts.CacheMaxStale {
				log.Warn("provider failed, using its cached copy", "series", s.Name, "provider", name,
					"age", age.Round(time.Minute), "error", errs[i])
				sources = append(sources, source{name, c})
				continue
			}
			log.Warn("provider failed, refreshing without it", "series", s.Name, "provider", name, "error", errs[i])
		}
	}
	return sources, failed, nil
}

// reportPlan logs what a committed refresh did. Only after commit, so the user-facing lines
// describe things that actually happened.
func reportPlan(s *tv.Series, plan tv.EpisodePlan) {
	for _, u := range plan.Update {
		if u.Renumbered() {
			// Files aren't renamed, so a downloaded episode's filename now names its old code.
			log.Info("episode renumbered by provider", "series", s.Name,
				"from", tv.FormatCode(u.PrevSeason, u.PrevEpisode), "to", u.Episode.Code())
		}
	}
	for _, d := range plan.Duplicates {
		log.Warn("provider lists two episodes with one code, keeping one", "series", s.Name,
			"code", tv.FormatCode(d.Season, d.Episode), "discarded", d.Provider+":"+d.ProviderID)
	}
	if len(plan.Orphan) > 0 {
		log.Info("episodes no longer listed by any provider, kept as orphans", "series", s.Name, "count", len(plan.Orphan))
	}
	log.Debug("series refreshed", "series", s.ID, "name", s.Name, "updated", len(plan.Update), "inserted", len(plan.Insert),
		"orphaned", len(plan.Orphan), "deleted", len(plan.Delete), "dropped", plan.Dropped)
}

// fetch gets a series from a provider, sharing the request with any identical fetch already
// in flight, and keeps what it gets in the cache. With recentWillDo, a recent enough cached copy
// answers instead.
func (l *Library) fetch(ctx context.Context, providerName, id, ordering string, want freshness) (*provider.Series, error) {
	if want == recentWillDo {
		if s, age, ok := l.cached(ctx, providerName, id, ordering); ok && age < l.opts.CacheTTL {
			log.Debug("series from cache", "provider", providerName, "id", id, "age", age.Round(time.Second))
			return s, nil
		}
	}
	p, err := l.providers.ByName(providerName)
	if err != nil {
		return nil, err
	}
	// The fetch is shared, so it can't run under any one caller's context: the first to ask
	// would otherwise decide for everyone, and a preview the browser abandoned would fail the
	// add or the sync that joined it. It runs detached, bounded by the HTTP client's own
	// timeouts, while each caller waits only as long as its own context allows. One left
	// running after everyone has given up still finishes into the cache.
	ch := l.fetches.DoChan(providerName+":"+id+":"+ordering, func() (any, error) {
		ctx := context.WithoutCancel(ctx)
		log.Debug("fetching series", "provider", providerName, "id", id)
		s, err := p.Series(ctx, id, ordering)
		if err == nil {
			l.remember(ctx, providerName, id, ordering, s)
		}
		return s, err
	})
	var res singleflight.Result
	select {
	case res = <-ch:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if res.Err != nil {
		return nil, res.Err
	}
	if res.Shared {
		log.Debug("shared an in-flight fetch", "provider", providerName, "id", id)
	}
	return res.Val.(*provider.Series), nil
}

// buildRefresh reconciles what the providers said about a series' episodes and wraps the
// result as a refresh, without a verdict: whether one is warranted is the caller's call. The
// reconciler's result comes back too, for reporting.
func buildRefresh(preferred string, sources []source) (tv.SeriesRefresh, reconcile.Result) {
	r := tv.SeriesRefresh{Preferred: preferred}
	in := reconcile.Input{Preferred: preferred, Providers: []string{preferred}, Episodes: map[string][]reconcile.Episode{}}
	// The reconciler hands back pointers into its input, so this finds the full episode each
	// one was converted from.
	origin := map[*reconcile.Episode]tv.ProviderEpisode{}
	for _, src := range sources {
		s := src.series
		r.Sources = append(r.Sources, tv.SeriesSource{
			Provider: src.provider,
			ID:       s.ID,
			Info: tv.SeriesInfo{
				Name: s.Name, Overview: s.Overview, Status: s.Status, Started: s.Started, Runtime: s.Runtime,
				Airtime: s.Airtime, IMDBID: s.Refs[tv.RefKindIMDB], Genres: s.Genres, Poster: s.Poster,
				OriginalLanguage: s.OriginalLanguage, AltTitles: s.AltTitles, Orderings: s.Orderings,
			},
			Refs: s.Refs,
		})
		if src.provider != preferred {
			in.Providers = append(in.Providers, src.provider)
		}
		eps := ReconcileEpisodes(s)
		in.Episodes[src.provider] = eps
		for i, e := range s.Episodes {
			origin[&eps[i]] = tv.ProviderEpisode{
				Provider: src.provider, ProviderID: e.ID, Season: e.Season, Episode: e.Episode,
				AbsoluteNumber: e.AbsoluteNumber, Name: e.Name, Overview: e.Overview, Airdate: e.Airdate, AirsAt: e.AirsAt,
			}
		}
	}

	res := reconcile.Reconcile(in)
	r.Episodes = reconciledSet(res, origin)
	return r, res
}

// reconciledSet turns the reconciler's groups into episode groups.
//
// A group where each provider has at most one member is one episode, described by each of
// them. A group where some provider has several, say one provider's double episode against
// another's two halves, can't be merged member by member, because there's no telling which
// half goes with what. So it's split into one episode group per member, and each provider's
// episodes stand on their own. Only the preferred provider's survive into the store, which is
// right: its numbering is the one that counts.
func reconciledSet(res reconcile.Result, origin map[*reconcile.Episode]tv.ProviderEpisode) tv.ReconciledSet {
	var set tv.ReconciledSet
	add := func(g reconcile.Group, conflicted bool) {
		var claims []tv.ProviderEpisode
		if conflicted {
			for _, m := range g.Members {
				claims = append(claims, origin[m.Episode])
			}
		}
		perProvider := map[string]int{}
		split := false
		for _, m := range g.Members {
			perProvider[m.Provider]++
			split = split || perProvider[m.Provider] > 1
		}
		if !split {
			eg := tv.EpisodeGroup{Conflicted: conflicted, Claims: claims}
			for _, m := range g.Members {
				eg.Members = append(eg.Members, origin[m.Episode])
			}
			set.Groups = append(set.Groups, eg)
			return
		}
		for _, m := range g.Members {
			set.Groups = append(set.Groups, tv.EpisodeGroup{Members: []tv.ProviderEpisode{origin[m.Episode]},
				Conflicted: conflicted, Claims: claims})
		}
	}
	for _, g := range res.Matches {
		add(g, false)
	}
	for _, g := range res.Conflicts {
		add(g, g.Real)
	}
	for _, ref := range res.Unmatched {
		set.Groups = append(set.Groups, tv.EpisodeGroup{Members: []tv.ProviderEpisode{origin[ref.Episode]}})
	}
	return set
}

// derivePath picks a directory for a new series: its title made safe for a filesystem, or, if
// another series already has that, the title with the year it started, and failing that a
// number. Only a collision earns a suffix, so most series get the plain title.
//
// Comparison ignores case, matching the store, because two names differing only in case are
// one directory on a case-insensitive filesystem.
func (l *Library) derivePath(ctx context.Context, s *provider.Series) (string, error) {
	base := seriesDir(s.Name, l.opts.Separator)
	if base == "" {
		return "", fmt.Errorf("%q leaves nothing to name a directory with; give a path explicitly", s.Name)
	}
	all, err := l.store.ListSeries(ctx)
	if err != nil {
		return "", err
	}
	taken := make(map[string]bool, len(all))
	for _, existing := range all {
		taken[strings.ToLower(existing.Path)] = true
	}

	candidates := []string{base}
	if len(s.Started) >= 4 {
		base += l.opts.Separator + s.Started[:4]
		candidates = append(candidates, base)
	}
	for _, c := range candidates {
		if !taken[strings.ToLower(c)] {
			return c, nil
		}
	}
	for n := 2; ; n++ {
		if c := fmt.Sprintf("%s%s%d", base, l.opts.Separator, n); !taken[strings.ToLower(c)] {
			log.Debug("series directory taken, numbered", "name", s.Name, "path", c)
			return c, nil
		}
	}
}

// seriesDir derives a directory name from a series title. It's computed once, when the series
// is added, and stored: episode filenames are relative to it, so deriving it again later from
// a title the provider has since changed would quietly relocate the series.
//
// It returns "" when the title has nothing usable, so the caller can ask for a path rather
// than file the series under a placeholder.
func seriesDir(name, separator string) string {
	// The safe form, so a whole library path can be handed to a shell unquoted.
	safe := naming.Safe(name, separator)
	if strings.Trim(safe, ". ") == "" {
		return ""
	}
	return naming.Component(safe, separator)
}

// ReconcileEpisodes converts a provider's episodes to the reconciler's form.
func ReconcileEpisodes(s *provider.Series) []reconcile.Episode {
	out := make([]reconcile.Episode, len(s.Episodes))
	for i, e := range s.Episodes {
		out[i] = reconcile.Episode{ProviderID: e.ID, Season: e.Season, Episode: e.Episode,
			AbsoluteNumber: e.AbsoluteNumber, Name: e.Name, OriginalName: e.OriginalName, Airdate: e.Airdate}
	}
	return out
}
