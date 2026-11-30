package library

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/reconcile"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// Identity resolution finds a series on a provider it isn't yet known to, given what the
// providers that do know it have said. Three tiers, cheapest and most certain first:
//
//  1. A cross-reference one of the known providers published for the target.
//  2. The target looking up a reference itself, for providers that implement Resolver.
//  3. Searching the target by name and verifying candidates against the known episodes.
//
// Tier 3 guesses, and a wrong guess quietly pollutes a series with another show's episodes, so
// it only runs when the user is adding a series and can see the outcome. Refreshes use tiers
// 1 and 2, which only fail by finding nothing.

// resolveStep says how far resolution may go.
type resolveStep int

const (
	resolveByReference resolveStep = iota // tiers 1 and 2
	resolveBySearch                       // tiers 1 to 3
)

// resolution is a series found on a provider, and how it was found.
type resolution struct {
	id   string
	tier int
	// series is set when finding it meant fetching it already, as tier 3 does.
	series *provider.Series
}

// resolve finds the series on target, given the sources that already know it, preferred first.
// It returns provider.ErrNotFound wrapped when no tier finds it.
func (l *Library) resolve(ctx context.Context, target provider.Provider, known []source, step resolveStep) (resolution, error) {
	name := target.Name()
	refs := knownRefs(known)

	// Provider names double as reference kinds: a reference of kind "tvmaze" is a TVmaze id.
	if id, ok := refs[tv.RefKind(name)]; ok {
		log.Debug("series resolved by cross-reference", "provider", name, "id", id)
		return resolution{id: id, tier: 1}, nil
	}

	if r, ok := target.(provider.Resolver); ok {
		for _, kind := range r.Resolvable() {
			value, ok := refs[kind]
			if !ok {
				continue
			}
			id, err := r.Resolve(ctx, kind, value)
			if errors.Is(err, provider.ErrNotFound) {
				log.Debug("provider has no series for reference", "provider", name, "kind", kind, "value", value)
				continue
			}
			if err != nil {
				return resolution{}, err
			}
			log.Debug("series resolved by lookup", "provider", name, "kind", kind, "value", value, "id", id)
			return resolution{id: id, tier: 2}, nil
		}
	}

	if step < resolveBySearch {
		return resolution{}, fmt.Errorf("%w: no reference to %s", provider.ErrNotFound, name)
	}
	return l.resolveBySearch(ctx, target, known)
}

// knownRefs collects what the known sources say about the series' identity elsewhere. A
// provider's own id for the series is the most authoritative reference of its kind there is,
// so it's taken over anything another provider claims. Beyond that the preferred provider's
// word wins a disagreement, which is worth a warning: providers disagreeing about where a
// series lives usually means one of them has linked the wrong show.
func knownRefs(known []source) map[tv.RefKind]string {
	refs := map[tv.RefKind]string{}
	for _, src := range known {
		refs[tv.RefKind(src.provider)] = src.series.ID
	}
	for _, src := range known {
		for kind, value := range src.series.Refs {
			existing, ok := refs[kind]
			switch {
			case !ok:
				refs[kind] = value
			case existing != value:
				// Debug, because this runs on every refresh and the disagreement persists.
				log.Debug("providers disagree about a series reference, ignoring one", "kind", kind,
					"kept", existing, "provider", src.provider, "ignored", value)
			}
		}
	}
	return refs
}

// checkRefs reports where the providers disagree about a series' identity elsewhere: two of
// them publishing different references of one kind, or one publishing a reference to another
// provider that doesn't match the id that provider has for the series. Either usually means one
// of them has linked the wrong show. A provider's own id wins over what others say it is, and
// otherwise the preferred provider's word does, as it does for the series' details. This only
// says so.
//
// It warns when adding, which is when a person is looking and a mismatch can still be fixed by
// picking differently. A refresh logs it at debug, since it would say the same thing every time.
func checkRefs(sources []source, preferred string, warn bool) {
	lvl := log.Debug
	if warn {
		lvl = log.Warn
	}
	ranked := preferredFirst(sources, preferred)
	claims := map[tv.RefKind][]string{}
	values := map[tv.RefKind]map[string]bool{}
	var kinds []tv.RefKind
	add := func(kind tv.RefKind, by, value string) {
		if values[kind] == nil {
			values[kind] = map[string]bool{}
			kinds = append(kinds, kind)
		}
		values[kind][value] = true
		claims[kind] = append(claims[kind], by+"="+value)
	}
	for _, src := range ranked {
		add(tv.RefKind(src.provider), src.provider+" (its own id)", src.series.ID)
	}
	for _, src := range ranked {
		for _, kind := range slices.Sorted(maps.Keys(src.series.Refs)) {
			add(kind, src.provider, src.series.Refs[kind])
		}
	}
	for _, kind := range kinds {
		if len(values[kind]) > 1 {
			lvl("providers disagree about a series reference", "series", ranked[0].series.Name, "kind", kind,
				"claims", strings.Join(claims[kind], ", "), "using", strings.SplitN(claims[kind][0], "=", 2)[1])
		}
	}
}

// yearSuffix matches a year or year range in parentheses, which providers append to tell
// remakes apart and which another provider's search won't necessarily know about.
var yearSuffix = regexp.MustCompile(`\([\d-]+\)`)

// resolveBySearch is tier 3: search the target by the series' name, take a candidate whose name
// and start date both match, and otherwise verify the plausible ones by reconciling their
// episodes against the known ones.
func (l *Library) resolveBySearch(ctx context.Context, target provider.Provider, known []source) (resolution, error) {
	pref := known[0].series
	query := strings.TrimSpace(yearSuffix.ReplaceAllString(pref.Name, ""))
	results, err := target.Search(ctx, query)
	if err != nil {
		return resolution{}, err
	}

	// Names are compared without the year too: the year tells remakes apart on the provider that
	// added it, and the start date does that job here.
	nn, aggressive := reconcile.Normalize(query), reconcile.NormalizeAggressive(query)
	var maybe []provider.SeriesSummary
	for _, r := range results {
		for _, rn := range r.Names {
			if reconcile.Normalize(rn) == nn {
				if pref.Started != "" && r.Started == pref.Started {
					log.Debug("series resolved by search", "provider", target.Name(), "id", r.ID, "name", rn,
						"started", r.Started)
					return resolution{id: r.ID, tier: 3}, nil
				}
				maybe = append(maybe, r)
				break
			}
			if reconcile.NormalizeAggressive(rn) == aggressive && len(pref.Started) >= 4 && pref.Started[:4] == r.Year {
				maybe = append(maybe, r)
				break
			}
		}
	}

	// Each candidate costs a full series fetch, and a common name can turn up dozens. The
	// provider's own ranking puts the likely ones first.
	const maxCandidates = 5
	if len(maybe) > maxCandidates {
		log.Debug("search candidates capped", "provider", target.Name(), "found", len(maybe), "checked", maxCandidates)
		maybe = maybe[:maxCandidates]
	}
	var fetchErr error
	for _, r := range maybe {
		candidate, err := l.fetch(ctx, target.Name(), r.ID, "", recentWillDo)
		if err != nil {
			log.Debug("could not fetch search candidate", "provider", target.Name(), "id", r.ID, "error", err)
			fetchErr = cmp.Or(fetchErr, err)
			continue
		}
		if verifyCandidate(known, target.Name(), candidate) {
			return resolution{id: r.ID, tier: 3, series: candidate}, nil
		}
	}
	if fetchErr != nil && !errors.Is(fetchErr, provider.ErrNotFound) {
		// A candidate we couldn't check might have been the one, so this isn't "not found".
		return resolution{}, fetchErr
	}
	return resolution{}, fmt.Errorf("%w: no search result for %q on %s matched", provider.ErrNotFound, query, target.Name())
}

// verifyCandidate decides whether a series found by search is the one we know, by reconciling
// its episodes with the known providers'. It's accepted when the match groups it shares with
// a known provider outnumber the unmatched regular episodes. Groups among the known providers
// alone don't count, or two known providers agreeing would vouch for any candidate.
//
// That compares groups with episodes, which is lopsided on purpose: a real match produces about
// one group per episode with nearly nothing unmatched, and the wrong show leaves nearly
// everything unmatched. It has no corpus behind it, though, so both numbers are logged with
// every decision, as the way to find out if it ever errs.
func verifyCandidate(known []source, name string, candidate *provider.Series) bool {
	_, res := buildRefresh(known[0].provider, append(append([]source(nil), known...), source{name, candidate}))
	matched, unmatched := 0, 0
	for _, g := range res.Matches {
		if slices.ContainsFunc(g.Members, func(r reconcile.Ref) bool { return r.Provider == name }) &&
			slices.ContainsFunc(g.Members, func(r reconcile.Ref) bool { return r.Provider != name }) {
			matched++
		}
	}
	for _, ref := range res.Unmatched {
		if ref.Episode.Season != 0 {
			unmatched++
		}
	}
	accept := matched > unmatched
	log.Debug("search candidate verified", "provider", name, "id", candidate.ID, "name", candidate.Name,
		"matches", matched, "unmatched", unmatched, "accepted", accept)
	return accept
}

// resolveMissing finds the series on each enabled provider that doesn't know it yet, and
// fetches it there. known holds the sources that do, preferred first. series is the series
// being refreshed, or nil when adding, and any provider it already has an id for is skipped
// even if it's missing from known: that provider failed this time, and its id stands.
//
// A provider that simply doesn't have the series is no failure: plenty of series exist on one
// provider only. complete is false only when a provider errored, so a verdict built without it
// would be missing data that exists.
func (l *Library) resolveMissing(ctx context.Context, series *tv.Series, known []source, step resolveStep) (found []source, complete bool) {
	complete = true
	have := map[string]bool{}
	var seriesID int64
	if series != nil {
		seriesID = series.ID
		for name := range series.Providers {
			have[name] = true
		}
	}
	for _, src := range known {
		have[src.provider] = true
	}
	for _, name := range l.providers.Names() {
		if have[name] {
			continue
		}
		have[name] = true
		p, err := l.providers.ByName(name)
		if err != nil {
			log.Warn("provider unavailable", "provider", name, "error", err)
			complete = false
			continue
		}

		res, err := l.resolve(ctx, p, append(known, found...), step)
		if errors.Is(err, provider.ErrNotFound) {
			// Logged quietly on refresh, which tries this every time and would otherwise
			// repeat it for as long as the series is subscribed.
			if step == resolveBySearch {
				log.Info("series not found on provider", "provider", name, "series", known[0].series.Name)
			} else {
				log.Debug("series not found on provider", "provider", name, "series", known[0].series.Name, "reason", err)
			}
			continue
		}
		if err != nil {
			log.Warn("could not look up series on provider", "provider", name, "series", known[0].series.Name, "error", err)
			complete = false
			continue
		}

		// Two subscriptions resolving to one provider's series would make the store refuse the
		// second's refresh outright. Better to go without that provider for this series and
		// say why, since it usually means one of the two subscriptions is the wrong show.
		other, err := l.store.SeriesByProviderID(ctx, name, res.id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			log.Warn("could not check who owns a resolved series", "provider", name, "id", res.id, "error", err)
			complete = false
			continue
		}
		if err == nil && other.ID != seriesID {
			// Warned once, at add. A refresh finds the same thing every time.
			lvl := log.Debug
			if step == resolveBySearch {
				lvl = log.Warn
			}
			lvl("series resolved to one already subscribed, leaving the provider out", "provider", name,
				"id", res.id, "series", known[0].series.Name, "subscribed_as", other.Name)
			continue
		}

		s := res.series
		if s == nil {
			s, err = l.fetch(ctx, name, res.id, "", recentWillDo)
			if errors.Is(err, provider.ErrNotFound) {
				// A published reference to a record that's since gone. Not a failure: the
				// provider just doesn't have the series under that id.
				log.Debug("resolved series doesn't exist", "provider", name, "id", res.id, "tier", res.tier)
				continue
			}
			if err != nil {
				log.Warn("could not fetch resolved series", "provider", name, "id", res.id, "error", err)
				complete = false
				continue
			}
		}
		log.Info("series found on provider", "provider", name, "id", res.id, "tier", res.tier,
			"series", known[0].series.Name, "as", s.Name)
		found = append(found, source{name, s})
	}
	return found, complete
}

// inConfiguredOrder sorts sources into the configured provider order, which the store uses to
// rank providers other than the preferred one.
func (l *Library) inConfiguredOrder(sources []source) []source {
	names := l.providers.Names()
	slices.SortStableFunc(sources, func(a, b source) int {
		return cmp.Compare(slices.Index(names, a.provider), slices.Index(names, b.provider))
	})
	return sources
}

// preferredFirst returns sources with the preferred provider moved to the front.
func preferredFirst(sources []source, preferred string) []source {
	out := make([]source, 0, len(sources))
	for _, src := range sources {
		if src.provider == preferred {
			out = append(out, src)
		}
	}
	for _, src := range sources {
		if src.provider != preferred {
			out = append(out, src)
		}
	}
	return out
}
