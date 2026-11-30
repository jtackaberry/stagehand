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
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"go.urandom.ca/stagehand/internal/log"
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
	Series(ctx context.Context, seriesID int64) (*tv.Series, error)
	SeriesByProviderID(ctx context.Context, provider, providerID string) (*tv.Series, error)
	ListSeries(ctx context.Context) ([]*tv.Series, error)
}

// Providers finds a provider by name.
type Providers interface {
	ByName(name string) (provider.Provider, error)
}

// Options configure a Library.
type Options struct {
	// Separator replaces spaces in a series directory name derived from its title.
	Separator string
	// Now is the clock, for deciding what has already aired. Nil means time.Now.
	Now func() time.Time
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
	return &Library{store: st, providers: providers, tasks: tasks, opts: opts}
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
	// provider, since resolving the series on any other provider isn't possible yet.
	Provider string
	ID       string

	// Subscription holds the settings. Preferred is ignored (see Provider), and a zero
	// Quality, Identifier or Path takes the default.
	Subscription tv.Subscription

	Catalogue Catalogue
}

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
	fetched, err := l.fetch(ctx, req.Provider, req.ID, sub.Ordering)
	if err != nil {
		return 0, err
	}
	if sub.Path == "" {
		if sub.Path, err = l.derivePath(ctx, fetched); err != nil {
			return 0, err
		}
	}

	refresh := buildRefresh(req.Provider, fetched)
	sched := tv.Schedule{Airtime: fetched.Airtime, Runtime: time.Duration(fetched.Runtime) * time.Minute}
	counts := applyCatalogue(&refresh.Episodes, req.Catalogue, sched, l.opts.Now())

	em.Progress(0, 0, "storing "+fetched.Name)
	id, err := l.store.AddSeries(ctx, sub, refresh)
	if err != nil {
		var claimed *store.ProviderIDClaimedError
		if errors.As(err, &claimed) {
			// Lost a race with another add of the same series since the check above.
			return 0, fmt.Errorf("%w: %s", ErrAlreadySubscribed, claimed)
		}
		if errors.Is(err, store.ErrPathInUse) && req.Subscription.Path != "" {
			return 0, fmt.Errorf("%w; choose another path", err)
		}
		return 0, err
	}
	log.Info("subscribed", "series", id, "name", fetched.Name, "path", sub.Path, "episodes", len(fetched.Episodes),
		"wanted", counts[tv.StatusNeed], "ignored", counts[tv.StatusIgnore])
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
	if sub.Quality == "" {
		sub.Quality = tv.QualityHD
	} else if sub.Quality, err = tv.ParseQuality(string(sub.Quality)); err != nil {
		return tv.Subscription{}, err
	}
	if sub.Identifier == "" {
		sub.Identifier = tv.IdentifierEpcode
	} else if sub.Identifier, err = tv.ParseIdentifier(string(sub.Identifier)); err != nil {
		return tv.Subscription{}, err
	}
	if _, err := ParseCatalogue(string(req.Catalogue)); err != nil {
		return tv.Subscription{}, err
	}
	return sub, nil
}

// applyCatalogue sets each episode's initial status, returning how many got each.
//
// Only episodes that have aired are decided here. Anything still to come, or with no known air
// date, starts undecided and is promoted to wanted once it airs, which is the normal path for
// every new episode of a subscription.
func applyCatalogue(set *tv.ReconciledSet, catalogue Catalogue, sched tv.Schedule, now time.Time) map[tv.Status]int {
	counts := map[tv.Status]int{}
	for i := range set.Groups {
		g := &set.Groups[i]
		m := g.Members[0]
		ep := tv.Episode{Season: m.Season, Episode: m.Episode, Airdate: m.Airdate, AirsAt: m.AirsAt}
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
func (l *Library) Refresh(seriesID int64) *task.Handle {
	return l.tasks.Start(task.KindRefresh, fmt.Sprintf("series:%d", seriesID), func(ctx context.Context, em task.Emitter) error {
		em.Progress(0, 0, fmt.Sprintf("refreshing series %d", seriesID))
		return l.refresh(ctx, seriesID)
	})
}

// RefreshAll refreshes every series, carrying on past failures. It fails if any series did,
// after trying them all, since one provider error shouldn't stop the rest from updating.
func (l *Library) RefreshAll() *task.Handle {
	return l.tasks.Start(task.KindRefresh, "series:all", func(ctx context.Context, em task.Emitter) error {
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
			if err := l.refresh(ctx, s.ID); err != nil {
				log.Warn("refresh failed", "series", s.ID, "name", s.Name, "error", err)
				em.Log(fmt.Sprintf("%s: %v", s.Name, err))
				failed = append(failed, s.Name)
			}
		}
		em.Progress(int64(len(all)), int64(len(all)), "")
		if len(failed) > 0 {
			return fmt.Errorf("%d of %d series failed to refresh: %s", len(failed), len(all), strings.Join(failed, ", "))
		}
		return nil
	})
}

func (l *Library) refresh(ctx context.Context, seriesID int64) error {
	s, err := l.store.Series(ctx, seriesID)
	if err != nil {
		return err
	}
	id, ok := s.Providers[s.Preferred]
	if !ok {
		return fmt.Errorf("series %d (%s) has no %s id to refresh from", s.ID, s.Name, s.Preferred)
	}
	fetched, err := l.fetch(ctx, s.Preferred, id, s.Ordering)
	if err != nil {
		return fmt.Errorf("fetching %s: %w", s.Name, err)
	}

	plan, err := l.store.ApplyRefresh(ctx, seriesID, buildRefresh(s.Preferred, fetched))
	if err != nil {
		return fmt.Errorf("storing %s: %w", s.Name, err)
	}
	reportPlan(s, plan)
	return nil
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
// in flight.
func (l *Library) fetch(ctx context.Context, providerName, id, ordering string) (*provider.Series, error) {
	p, err := l.providers.ByName(providerName)
	if err != nil {
		return nil, err
	}
	v, err, shared := l.fetches.Do(providerName+":"+id+":"+ordering, func() (any, error) {
		log.Debug("fetching series", "provider", providerName, "id", id)
		return p.Series(ctx, id, ordering)
	})
	if err != nil {
		return nil, err
	}
	if shared {
		log.Debug("shared an in-flight fetch", "provider", providerName, "id", id)
	}
	return v.(*provider.Series), nil
}

// buildRefresh wraps one provider's series as a refresh: one source, and one single-member
// group per episode.
func buildRefresh(providerName string, s *provider.Series) tv.SeriesRefresh {
	r := tv.SeriesRefresh{Sources: []tv.SeriesSource{{
		Provider: providerName,
		ID:       s.ID,
		Info: tv.SeriesInfo{
			Name: s.Name, Overview: s.Overview, Status: s.Status, Started: s.Started, Runtime: s.Runtime,
			Airtime: s.Airtime, IMDBID: s.Refs[tv.RefKindIMDB], Genres: s.Genres, Poster: s.Poster, Banner: s.Banner,
		},
		Refs: s.Refs,
	}}}
	r.Episodes.Groups = make([]tv.EpisodeGroup, 0, len(s.Episodes))
	for _, e := range s.Episodes {
		r.Episodes.Groups = append(r.Episodes.Groups, tv.EpisodeGroup{Members: []tv.ProviderEpisode{{
			Provider: providerName, ProviderID: e.ID, Season: e.Season, Episode: e.Episode,
			AbsoluteNumber: e.AbsoluteNumber, Name: e.Name, Overview: e.Overview, Airdate: e.Airdate, AirsAt: e.AirsAt,
		}}})
	}
	return r
}

var (
	// Path separators and colons become spaces. Colons are legal on most Unix filesystems,
	// but a directory containing one can't be read over CIFS or from Windows, and libraries
	// get copied between machines.
	pathSpaced = regexp.MustCompile(`[/\\:]`)
	// Characters Windows forbids outright are dropped.
	pathDropped = regexp.MustCompile(`[?"*<>|]`)
	spaces      = regexp.MustCompile(`\s+`)
)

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
func seriesDir(name, separator string) string {
	s := pathSpaced.ReplaceAllString(name, " ")
	s = pathDropped.ReplaceAllString(s, "")
	s = strings.TrimSpace(spaces.ReplaceAllString(s, " "))
	return strings.ReplaceAll(s, " ", separator)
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
