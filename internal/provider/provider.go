// Package provider fetches series metadata from the services that publish it.
//
// A provider answers questions and holds no state beyond what it needs to talk to its service.
// It does not read or write the database, and it does not decide what to do with what it
// returns -- reconciling two providers' answers is somebody else's job.
package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	// ErrNotFound means the service has no such series, which is an answer rather than a
	// failure and is worth distinguishing from one.
	ErrNotFound = errors.New("provider: not found")

	// ErrFullRefreshRequired means the service cannot say what changed over the period asked
	// about, so everything has to be refetched.
	ErrFullRefreshRequired = errors.New("provider: full refresh required")
)

// Provider is a source of series metadata.
type Provider interface {
	Name() string

	// Search finds series matching a name. Results are summaries: no episode lists.
	Search(ctx context.Context, query string) ([]SeriesSummary, error)

	// Series fetches a full series including its episodes. An empty ordering means the
	// provider's own default.
	Series(ctx context.Context, id, ordering string) (*Series, error)

	// Orderings lists the episode numbering schemes this series is available in.
	Orderings(ctx context.Context, id string) ([]Ordering, error)

	// ChangedSince returns the ids of series modified since the given time, with the
	// watermark to store if and only if the caller finishes the resulting refreshes. A nil
	// slice with a fresh watermark means nothing changed.
	//
	// Implementations must err toward returning too many ids rather than too few. A redundant
	// refresh costs a request and changes nothing, while a missed one loses an episode
	// quietly and stays lost.
	ChangedSince(ctx context.Context, since time.Time) (ids []string, watermark time.Time, err error)
}

// Resolver is implemented by providers that can find a series from another provider's
// identifier, which is what makes identity resolution across providers possible.
type Resolver interface {
	// Resolvable lists the reference kinds this provider accepts.
	Resolvable() []tv.RefKind

	// Resolve maps a foreign reference to this provider's id, returning ErrNotFound when it
	// has no such mapping.
	Resolve(ctx context.Context, kind tv.RefKind, value string) (string, error)
}

// BannerLister is implemented by providers that offer banners for a series: wide images, about
// 758x140, for showing series as a list. A series record carries only its poster, so these
// cost a request of their own.
type BannerLister interface {
	// Banners lists the series' banners, in no particular order. None is not an error.
	Banners(ctx context.Context, id string) ([]Artwork, error)
}

// Artwork is one image a provider offers for a series.
type Artwork struct {
	URL    string `json:"url"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	// Language is the ISO 639-2/T code of the language of any text in the image, empty when
	// the provider doesn't say.
	Language string `json:"language,omitempty"`
	// Score is the provider's rating of the image, higher being better, and zero when it
	// doesn't rate them.
	Score int64 `json:"score,omitempty"`
}

// Ordering is an episode numbering scheme.
type Ordering = tv.Ordering

// SeriesSummary is a search result: enough to choose between candidates, no more.
type SeriesSummary struct {
	// ID is provider-local and carries no prefix.
	ID string `json:"id"`
	// Names has the primary name first, then any aliases.
	Names    []string `json:"names"`
	Started  string   `json:"started,omitempty"` // YYYY-MM-DD
	Year     string   `json:"year,omitempty"`
	Overview string   `json:"overview,omitempty"`
	Poster   string   `json:"poster,omitempty"`
	// Refs holds the cross-references the search response itself carries (the other
	// provider's id for the series, its IMDb id), which is enough to tell that two providers'
	// results are one series without fetching either.
	Refs map[tv.RefKind]string `json:"refs,omitempty"`
}

// Series is a full series record.
type Series struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Overview string          `json:"overview,omitempty"`
	Started  string          `json:"started,omitempty"` // YYYY-MM-DD
	Runtime  int             `json:"runtime,omitempty"` // minutes
	Airtime  string          `json:"airtime,omitempty"` // HH:MM
	Status   tv.SeriesStatus `json:"status"`
	Genres   []string        `json:"genres,omitempty"`
	// OriginalLanguage is the ISO 639-2/T code of the language the series was made in, empty
	// when the provider doesn't say.
	OriginalLanguage string `json:"original_language,omitempty"`
	Poster           string `json:"poster,omitempty"`
	// AltTitles are other titles the provider lists the series under: aliases and the name in
	// other languages, in no particular order, perhaps repeating the name.
	AltTitles []tv.AltTitle `json:"alt_titles,omitempty"`
	// Orderings are the episode numberings the provider publishes the series in, which a
	// fetch carries so storing the series stores them too. Empty when the provider didn't
	// say, which isn't the same as saying there's only the one.
	Orderings []Ordering `json:"orderings,omitempty"`
	// Formats are the provider's words for the kind of programme the series is, beyond its
	// genres (TheTVDB's "late night", say), in lower case.
	Formats []string `json:"formats,omitempty"`
	// Distribution is how the series first reached its audience, as far as the provider says.
	Distribution Distribution `json:"distribution,omitempty"`

	// Refs holds the cross-references this provider published. Worth storing: they make
	// working out that two providers mean the same series a lookup rather than a guess.
	Refs map[tv.RefKind]string `json:"refs,omitempty"`

	Episodes []Episode `json:"episodes,omitempty"`
}

// Distribution is how a series first reached its audience, which is the best hint a provider
// gives of how it was made: a subscription streaming service's own series are mostly made in
// 4K with HDR, and premium cable's often are.
type Distribution string

const (
	// DistributionUnknown is a provider that didn't say.
	DistributionUnknown Distribution = ""
	// DistributionStreaming is a subscription streaming service's own series.
	DistributionStreaming Distribution = "streaming"
	// DistributionPremium is premium cable, HBO and the like.
	DistributionPremium Distribution = "premium"
	// DistributionOther is everything else: broadcast, basic cable, free streaming.
	DistributionOther Distribution = "other"
)

// Episode is one episode as a provider describes it.
type Episode struct {
	ID             string `json:"id"`
	Season         int    `json:"season"`
	Episode        int    `json:"episode"`
	AbsoluteNumber int    `json:"absolute_number,omitempty"`
	Name           string `json:"name,omitempty"`
	// OriginalName is the title in the series' own language, when Name is a translation of it.
	// Another provider may use either, so matching episodes across providers tries both.
	OriginalName string `json:"original_name,omitempty"`
	Overview     string `json:"overview,omitempty"`
	// Airdate is YYYY-MM-DD, empty when the provider does not know yet.
	Airdate string `json:"airdate,omitempty"`
	// AirsAt is the exact moment with its offset, for providers that publish one. Nil is
	// normal: most give a date and leave the time to the series-level airtime.
	AirsAt *time.Time `json:"airs_at,omitempty"`
}

// parseAirdate passes on an episode's air date only if it really is YYYY-MM-DD, and otherwise
// treats it as unknown. Everything downstream (reconciling providers by year, naming, the
// date range filters in the store) relies on the format, and a provider's API is the one
// place that doesn't promise it.
func parseAirdate(value string) string {
	if value == "" {
		return ""
	}
	if _, err := time.Parse(time.DateOnly, value); err != nil {
		log.Debug("ignoring an air date that isn't a date", "value", value)
		return ""
	}
	return value
}

// searchVariants lists the forms of a query to try, in order, stopping at the first that finds
// anything.
//
// A query often arrives filename-shaped, where hyphens and underscores stand in for spaces, so
// a version with them replaced is worth trying. But only second: some titles contain a real
// hyphen, and at least TVmaze finds nothing for "Stargate SG 1" when asked for it in place of
// "Stargate SG-1".
func searchVariants(query string) []string {
	cleaned := strings.NewReplacer("-", " ", "_", " ").Replace(query)
	if cleaned == query {
		return []string{query}
	}
	return []string{query, cleaned}
}

// ParseQualifiedID splits "thetvdb:121361" into its parts.
//
// The qualified form exists at the command line and in log messages. Everywhere else an id is
// provider-local, because a provider has no use for a prefix naming itself.
func ParseQualifiedID(s string) (provider, id string, err error) {
	provider, id, found := strings.Cut(s, ":")
	if !found || provider == "" || id == "" {
		return "", "", fmt.Errorf("provider: %q is not a qualified id, want provider:id", s)
	}
	return provider, id, nil
}
