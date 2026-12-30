package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

const (
	tvmazeName    = "tvmaze"
	tvmazeBaseURL = "https://api.tvmaze.com"

	// tvmazeCacheTTL is how long TVmaze's edge caches hold a response. It is the basis of the
	// overlap applied to a watermark rather than a number chosen for feel.
	tvmazeCacheTTL = time.Hour
)

// The shapes TVmaze returns, trimmed to what this program uses.

// tvmazeShow is a series. Summary is HTML, and externals is where cross-references live.
type tvmazeShow struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	Summary   string   `json:"summary"`
	Premiered string   `json:"premiered"`
	Runtime   int      `json:"runtime"`
	Status    string   `json:"status"`
	Genres    []string `json:"genres"`
	// Type is TVmaze's broad classification, such as "Scripted" or "Talk Show".
	Type string `json:"type"`
	// Language is the name of the language the show was made in, such as "Japanese".
	Language string `json:"language"`
	Schedule struct {
		Time string   `json:"time"`
		Days []string `json:"days"`
	} `json:"schedule"`
	Image *tvmazeImage `json:"image"`
	// Network is the broadcaster or cable channel the show first aired on, and WebChannel the
	// streaming service. Only their presence is read; see distribution.
	Network    *struct{} `json:"network"`
	WebChannel *struct{} `json:"webChannel"`
	Externals  struct {
		TheTVDB int64  `json:"thetvdb"`
		IMDB    string `json:"imdb"`
		TVRage  int64  `json:"tvrage"`
	} `json:"externals"`
	Embedded struct {
		Episodes []tvmazeEpisode `json:"episodes"`
		// Akas are the show's titles in other countries, which come in the same request.
		Akas []struct {
			Name string `json:"name"`
		} `json:"akas"`
	} `json:"_embedded"`
}

// distribution tells a streaming original from the rest. TVmaze can't say which networks are
// premium cable, so those are DistributionOther like any network. A show with both is taken by
// its network, which is where it airs first in every case seen.
func (s *tvmazeShow) distribution() Distribution {
	switch {
	case s.Network != nil:
		return DistributionOther
	case s.WebChannel != nil:
		return DistributionStreaming
	}
	return DistributionUnknown
}

type tvmazeImage struct {
	Medium   string `json:"medium"`
	Original string `json:"original"`
}

// tvmazeEpisode is one episode. Airstamp is the exact moment with its offset, which is the one
// thing this provider supplies that the other does not.
//
// Season and Number are pointers because TVmaze sends null for them on a special, and the
// difference between "episode 0" and "no episode number" is one this program cannot afford to
// lose: the first is a real address and the second cannot be stored, matched or searched for.
// Decoding them as plain ints would turn the second silently into the first.
type tvmazeEpisode struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Season   *int   `json:"season"`
	Number   *int   `json:"number"`
	Airdate  string `json:"airdate"`
	Airstamp string `json:"airstamp"`
	Summary  string `json:"summary"`
	Type     string `json:"type"`
}

// tvmazeSearchHit is one search result: a relevance score and the whole show.
type tvmazeSearchHit struct {
	Score float64    `json:"score"`
	Show  tvmazeShow `json:"show"`
}

// tvmazeAlternateList is an alternate episode ordering.
//
// It has no name. What distinguishes one is its numeric id together with the flags saying what
// kind of ordering it is and, usually, the network it belongs to. Network is an object rather
// than a string, which is worth being precise about: decoding it as a string does not leave the
// field empty, it fails the whole request.
type tvmazeAlternateList struct {
	ID       int64  `json:"id"`
	Language string `json:"language"`
	Network  *struct {
		Name string `json:"name"`
	} `json:"network"`
	WebChannel *struct {
		Name string `json:"name"`
	} `json:"webChannel"`
	DVDRelease        bool `json:"dvd_release"`
	VerbatimOrder     bool `json:"verbatim_order"`
	CountryPremiere   bool `json:"country_premiere"`
	BroadcastPremiere bool `json:"broadcast_premiere"`
	LanguagePremiere  bool `json:"language_premiere"`
	StreamingPremiere bool `json:"streaming_premiere"`
}

// TVmaze is a Provider backed by TVmaze's public API.
//
// No authentication, so there is no token to hold and nothing to refresh.
type TVmaze struct {
	client  *http.Client
	baseURL string
}

// TVmazeOptions configure the provider.
type TVmazeOptions struct {
	// Client does the requests. Caching, rate limiting and retries live in its transport.
	Client *http.Client
}

// NewTVmaze returns a provider.
func NewTVmaze(opts TVmazeOptions) *TVmaze {
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}
	return &TVmaze{client: client, baseURL: tvmazeBaseURL}
}

// TVmaze answers both interfaces, checked here so a mistake fails the build.
var (
	_ Provider = (*TVmaze)(nil)
	_ Resolver = (*TVmaze)(nil)
)

func (t *TVmaze) Name() string { return tvmazeName }

// get fetches a path and decodes the response into out.
//
// TVmaze answers with the payload directly rather than wrapping it, so there is no envelope to
// unwrap. A 404 is mapped to ErrNotFound because it is how this API says "no such thing", which
// a caller needs to tell apart from a failure.
func (t *TVmaze) get(ctx context.Context, path string, out any) error {
	return t.fetch(ctx, path, out, false)
}

// fetch retrieves a path, optionally insisting on a response from the server.
//
// Bypassing matters for anything asking what has changed recently. Those requests carry a coarse
// window name rather than a timestamp, so every poll produces the same URL, and a cache keyed on the
// URL would answer the question "what changed lately" with whatever changed the first time it was
// ever asked.
func (t *TVmaze) fetch(ctx context.Context, path string, out any, fresh bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if fresh {
		req.Header.Set("Cache-Control", "no-cache")
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("tvmaze: %s: %w", path, err)
	}
	defer resp.Body.Close()
	log.Trace("tvmaze request", "path", path, "status", resp.StatusCode)

	switch {
	case resp.StatusCode == http.StatusNotFound:
		io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("%w: tvmaze %s", ErrNotFound, path)
	case resp.StatusCode != http.StatusOK:
		io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("tvmaze: %s returned status %d", path, resp.StatusCode)
	}

	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("tvmaze: cannot read %s: %w", path, err)
		}
	}
	return nil
}

// Search finds series by name.
func (t *TVmaze) Search(ctx context.Context, query string) ([]SeriesSummary, error) {
	var hits []tvmazeSearchHit
	for _, q := range searchVariants(query) {
		if err := t.get(ctx, "/search/shows?q="+url.QueryEscape(q), &hits); err != nil {
			return nil, err
		}
		if len(hits) > 0 {
			break
		}
	}

	log.Debug("tvmaze search", "query", query, "results", len(hits))
	summaries := make([]SeriesSummary, 0, len(hits))
	for _, hit := range hits {
		summaries = append(summaries, SeriesSummary{
			ID:       strconv.FormatInt(hit.Show.ID, 10),
			Names:    []string{hit.Show.Name},
			Started:  hit.Show.Premiered,
			Year:     yearOf("", hit.Show.Premiered),
			Overview: plainText(hit.Show.Summary),
			Poster:   posterOf(hit.Show.Image),
			Refs:     hit.Show.refs(),
		})
	}
	return summaries, nil
}

// refs is the cross-references the show carries.
func (s *tvmazeShow) refs() map[tv.RefKind]string {
	refs := map[tv.RefKind]string{}
	if s.Externals.TheTVDB > 0 {
		refs[tv.RefKindTheTVDB] = strconv.FormatInt(s.Externals.TheTVDB, 10)
	}
	if s.Externals.IMDB != "" {
		refs[tv.RefKindIMDB] = s.Externals.IMDB
	}
	return refs
}

// Series fetches a series and its episodes in one request.
func (t *TVmaze) Series(ctx context.Context, id, ordering string) (*Series, error) {
	if ordering != "" && ordering != "default" {
		// The alternate lists are reported by Orderings, but fetching one uses a different
		// endpoint and a different shape. Refusing plainly beats guessing at it.
		return nil, fmt.Errorf("tvmaze: fetching an alternate ordering is not implemented, ask for the default")
	}

	// Deliberately not asking for specials.
	//
	// TVmaze does not model them as season 0. A special carries a real season number, a null
	// episode number, and type "insignificant_special", so asking for them yields episodes with
	// no number: for one series that is twelve extra records claiming seasons 1 through 8 and no
	// position within any of them.
	//
	// There is nowhere to put those. An episode is identified by its season and number, both
	// here and in the database, and reconciliation matches two providers' episodes on exactly
	// that pair. Mapping a null number to zero would collide the moment a series had two
	// specials in one season, and inventing numbers would invent facts.
	//
	// So the embed is used, which returns the numbered episodes and nothing else, in one request.
	// The show's other titles are embedded alongside, at no extra request.
	var show tvmazeShow
	path := "/shows/" + url.PathEscape(id) + "?embed[]=episodes&embed[]=akas"
	if err := t.get(ctx, path, &show); err != nil {
		if strings.Contains(err.Error(), ErrNotFound.Error()) {
			return nil, fmt.Errorf("%w: tvmaze has no series %s", ErrNotFound, id)
		}
		return nil, err
	}

	series := &Series{
		ID:               strconv.FormatInt(show.ID, 10),
		Name:             show.Name,
		Overview:         plainText(show.Summary),
		Started:          show.Premiered,
		Runtime:          show.Runtime,
		Airtime:          normalizeAirtime(show.Schedule.Time),
		Status:           tvmazeStatus(show.Status),
		Poster:           posterOf(show.Image),
		Refs:             map[tv.RefKind]string{},
		OriginalLanguage: tvmazeLanguage(show.Language),
		// Only the main list, though the series may have alternates (see Orderings): this
		// can't fetch them, and an ordering a series is offered must be one it can be
		// refreshed in. It also costs no request, where listing the alternates costs one.
		Orderings: []Ordering{tvmazeMainList},
	}
	for _, genre := range show.Genres {
		if name := strings.ToLower(strings.TrimSpace(genre)); name != "" {
			series.Genres = append(series.Genres, name)
		}
	}
	// TVmaze files some of what other providers call genres under the show's type instead: a
	// talk show is type "Talk Show" with genres like ["Comedy"], and a newscast is type "News"
	// with no genres at all. Folding the type in makes the genres mean the same thing whichever
	// provider they came from. "Scripted" is the type of most drama and comedy, and says
	// nothing a genre would, so it's left out.
	if t := strings.ToLower(strings.TrimSpace(show.Type)); t != "" && t != "scripted" && !slices.Contains(series.Genres, t) {
		series.Genres = append(series.Genres, t)
	}
	series.Distribution = show.distribution()
	for kind, id := range show.refs() {
		series.Refs[kind] = id
	}
	for _, a := range show.Embedded.Akas {
		// An aka is for a country, not a language, so it has none.
		series.AltTitles = append(series.AltTitles, tv.AltTitle{Name: a.Name})
	}

	for _, episode := range show.Embedded.Episodes {
		if episode.Season == nil || episode.Number == nil {
			// An episode with no number cannot be addressed, stored under the uniqueness rule,
			// matched against another provider's, or found in a release name. The embed does
			// not currently return these, so this is a guard rather than a filter: if that ever
			// changes, the result should be a logged omission and not a row colliding at
			// episode zero.
			log.Debug("skipping a tvmaze episode with no season or number",
				"series", id, "episode", episode.Name, "type", episode.Type)
			continue
		}
		series.Episodes = append(series.Episodes, Episode{
			ID:       strconv.FormatInt(episode.ID, 10),
			Season:   *episode.Season,
			Episode:  *episode.Number,
			Name:     episode.Name,
			Overview: plainText(episode.Summary),
			Airdate:  parseAirdate(episode.Airdate),
			AirsAt:   parseAirstamp(episode.Airstamp),
		})
	}

	log.Debug("tvmaze series fetched", "id", id, "name", series.Name, "episodes", len(series.Episodes))
	return series, nil
}

// tvmazeMainList is TVmaze's main episode list. It has no identifier of its own, so it is
// reported as "default". The alternates are identified by a numeric list id, which is what
// fetching one would take.
var tvmazeMainList = Ordering{Slug: "default", Name: "Main episode list", IsDefault: true}

// Orderings lists the numbering schemes available for a series, alternates included. That's
// for looking at what TVmaze has: a series fetched through Series reports only the main list,
// since that's all Series can fetch.
func (t *TVmaze) Orderings(ctx context.Context, id string) ([]Ordering, error) {
	orderings := []Ordering{tvmazeMainList}

	var lists []tvmazeAlternateList
	if err := t.get(ctx, "/shows/"+url.PathEscape(id)+"/alternatelists", &lists); err != nil {
		// A series with no alternate lists answers with an empty array, so the loop below
		// handles that case. A 404 means no such series, and reporting the main list for a
		// series that does not exist would be a lie.
		return nil, err
	}

	for _, list := range lists {
		orderings = append(orderings, Ordering{
			Slug: strconv.FormatInt(list.ID, 10),
			Name: alternateListName(list),
		})
	}
	return orderings, nil
}

// alternateListName describes an alternate list, since TVmaze does not name them.
//
// Built from the flags saying what kind of ordering it is and the channel it belongs to, which
// together are the only things that tell two of them apart in a way a person can read.
func alternateListName(list tvmazeAlternateList) string {
	var parts []string
	for _, flag := range []struct {
		set  bool
		name string
	}{
		{list.DVDRelease, "DVD release order"},
		{list.VerbatimOrder, "verbatim order"},
		{list.CountryPremiere, "country premiere"},
		{list.BroadcastPremiere, "broadcast premiere"},
		{list.LanguagePremiere, "language premiere"},
		{list.StreamingPremiere, "streaming premiere"},
	} {
		if flag.set {
			parts = append(parts, flag.name)
		}
	}
	switch {
	case list.Network != nil && list.Network.Name != "":
		parts = append(parts, list.Network.Name)
	case list.WebChannel != nil && list.WebChannel.Name != "":
		parts = append(parts, list.WebChannel.Name)
	}
	if list.Language != "" {
		parts = append(parts, list.Language)
	}
	if len(parts) == 0 {
		// Nothing distinguishing, so the id is all there is to go on.
		return "alternate list " + strconv.FormatInt(list.ID, 10)
	}
	return strings.Join(parts, ", ")
}

// Resolvable says which foreign references this provider can look up.
func (t *TVmaze) Resolvable() []tv.RefKind {
	return []tv.RefKind{tv.RefKindTheTVDB, tv.RefKindIMDB}
}

// Resolve maps another provider's id onto a TVmaze id.
//
// The lookup endpoint answers with a redirect to the show, which the client follows, so the
// show record itself comes back and its id is the answer.
func (t *TVmaze) Resolve(ctx context.Context, kind tv.RefKind, value string) (string, error) {
	var param string
	switch kind {
	case tv.RefKindTheTVDB:
		param = "thetvdb"
	case tv.RefKindIMDB:
		param = "imdb"
	default:
		return "", fmt.Errorf("tvmaze: cannot look up a %s reference", kind)
	}

	var show tvmazeShow
	path := "/lookup/shows?" + param + "=" + url.QueryEscape(value)
	if err := t.get(ctx, path, &show); err != nil {
		if strings.Contains(err.Error(), ErrNotFound.Error()) {
			return "", fmt.Errorf("%w: tvmaze knows no series with %s %s", ErrNotFound, kind, value)
		}
		return "", err
	}
	if show.ID == 0 {
		return "", fmt.Errorf("%w: tvmaze knows no series with %s %s", ErrNotFound, kind, value)
	}
	return strconv.FormatInt(show.ID, 10), nil
}

// ChangedSince reports which series changed, and the watermark to store afterwards.
//
// TVmaze publishes no server time, so the watermark comes from our own clock, and that needs
// care in two places. The clock is read *before* the request, so changes landing while it is in
// flight fall inside the next window rather than between the two. And the result is rolled back
// by twice the edge cache lifetime, because a response can be an hour stale and the refreshes a
// result triggers take time during which more changes arrive.
//
// The overlap means some series are examined twice. That is free, since refreshing one is
// idempotent, and it is the only defence against the failure that actually costs something:
// missing a change and never looking again.
func (t *TVmaze) ChangedSince(ctx context.Context, since time.Time) ([]string, time.Time, error) {
	if since.IsZero() {
		return nil, time.Time{}, ErrFullRefreshRequired
	}
	observed := time.Now()

	path := "/updates/shows"
	if window, ok := updateWindow(time.Since(since)); ok {
		path += "?since=" + window
	}
	// No window means asking for every show TVmaze has ever updated. That is a large response
	// rather than a wrong one: the filter below still decides what counts.

	var updates map[string]int64
	if err := t.fetch(ctx, path, &updates, true); err != nil {
		return nil, time.Time{}, err
	}

	watermark := since.Unix()
	var ids []string
	for id, timestamp := range updates {
		// Inclusive, so a change stamped exactly at the watermark is examined rather than
		// falling between two polls.
		if timestamp >= watermark {
			ids = append(ids, id)
		}
	}

	// Deliberately not the newest timestamp seen. That reflects only the series that changed,
	// says nothing about the period actually observed, and is undefined when nothing did.
	next := observed.Add(-2 * tvmazeCacheTTL)
	if next.Before(since) {
		next = since
	}
	log.Debug("tvmaze updates", "since", since, "changed", len(ids), "watermark", next)
	return ids, next, nil
}

// updateWindow picks the smallest window that covers the age of the watermark.
//
// The thresholds sit inside each window rather than at its edge, so a poll that runs a little
// late does not fall through the gap between two of them.
func updateWindow(age time.Duration) (string, bool) {
	switch {
	case age < 20*time.Hour:
		return "day", true
	case age < 6*24*time.Hour:
		return "week", true
	case age < 25*24*time.Hour:
		return "month", true
	default:
		return "", false
	}
}

// tvmazeStatus maps TVmaze's status wording onto this program's.
func tvmazeStatus(name string) tv.SeriesStatus {
	switch normalized := strings.ToLower(strings.TrimSpace(name)); {
	case strings.HasPrefix(normalized, "run"):
		return tv.SeriesStatusRunning
	case strings.HasPrefix(normalized, "end"):
		return tv.SeriesStatusEnded
	default:
		// "To Be Determined" and "In Development" both land here. Neither is a statement that
		// the series is running or finished, so claiming either would be inventing information.
		return tv.SeriesStatusUnknown
	}
}

// parseAirstamp reads the exact air time, when there is one.
//
// This is the one provider that publishes a moment rather than a date, and it matters: an
// episode airing at 22:00 Eastern is not something that aired on the following UTC day.
func parseAirstamp(value string) *time.Time {
	if value == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		log.Debug("cannot read an airstamp", "value", value, "error", err)
		return nil
	}
	return &parsed
}

// posterOf picks the image to use, preferring the larger one.
func posterOf(image *tvmazeImage) string {
	switch {
	case image == nil:
		return ""
	case image.Original != "":
		return image.Original
	default:
		return image.Medium
	}
}

// tagPattern matches an HTML tag.
var tagPattern = regexp.MustCompile(`<[^>]*>`)

// plainText turns TVmaze's HTML summaries into text.
//
// The field has to mean the same thing whichever provider filled it in, because reconciliation
// compares and chooses between them, and one provider's markup would make that comparison a
// question about tags. Entities are unescaped so an ampersand arrives as an ampersand.
func plainText(value string) string {
	if value == "" {
		return ""
	}
	stripped := tagPattern.ReplaceAllString(value, " ")
	return strings.Join(strings.Fields(html.UnescapeString(stripped)), " ")
}

// tvmazeLanguages maps the language names TVmaze uses to ISO 639-1 codes. TVmaze names
// languages in English rather than giving codes, and x/text can't read names, so this covers
// the languages television is realistically made in.
var tvmazeLanguages = map[string]string{
	"afrikaans": "af", "albanian": "sq", "arabic": "ar", "armenian": "hy", "azerbaijani": "az",
	"basque": "eu", "bengali": "bn", "bosnian": "bs", "bulgarian": "bg", "catalan": "ca",
	"chinese": "zh", "croatian": "hr", "czech": "cs", "danish": "da", "dutch": "nl",
	"english": "en", "estonian": "et", "filipino": "fil", "finnish": "fi", "french": "fr",
	"galician": "gl", "georgian": "ka", "german": "de", "greek": "el", "gujarati": "gu",
	"hebrew": "he", "hindi": "hi", "hungarian": "hu", "icelandic": "is", "indonesian": "id",
	"irish": "ga", "italian": "it", "japanese": "ja", "kannada": "kn", "kazakh": "kk",
	"korean": "ko", "latvian": "lv", "lithuanian": "lt", "macedonian": "mk", "malay": "ms",
	"malayalam": "ml", "marathi": "mr", "mongolian": "mn", "norwegian": "no", "persian": "fa",
	"polish": "pl", "portuguese": "pt", "punjabi": "pa", "romanian": "ro", "russian": "ru",
	"scottish": "gd", "serbian": "sr", "slovak": "sk", "slovenian": "sl", "spanish": "es",
	"swahili": "sw", "swedish": "sv", "tagalog": "tl", "tamil": "ta", "telugu": "te",
	"thai": "th", "turkish": "tr", "ukrainian": "uk", "urdu": "ur", "vietnamese": "vi",
	"welsh": "cy",
}

// tvmazeLanguage turns a TVmaze language name into ISO 639-2/T, or empty when it's unknown.
func tvmazeLanguage(name string) string {
	code, ok := tvmazeLanguages[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		if name != "" {
			log.Debug("unknown tvmaze language", "language", name)
		}
		return ""
	}
	return tv.NormalizeLanguage(code)
}

// tvmazeImages is a show's images response.
type tvmazeImages []struct {
	Type        string `json:"type"`
	Resolutions map[string]struct {
		URL    string `json:"url"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
	} `json:"resolutions"`
}

// Banners implements BannerLister. TVmaze's banners are uploaded in whatever shape their
// uploader had, but it also offers each at 758x140, the shape of a banner anywhere else, and
// that's the one taken when it's there. Its images carry no language or rating.
func (t *TVmaze) Banners(ctx context.Context, id string) ([]Artwork, error) {
	var images tvmazeImages
	if err := t.get(ctx, "/shows/"+url.PathEscape(id)+"/images", &images); err != nil {
		return nil, err
	}
	var out []Artwork
	for _, img := range images {
		if img.Type != "banner" {
			continue
		}
		r, ok := img.Resolutions["medium"]
		if !ok || r.URL == "" {
			r = img.Resolutions["original"]
		}
		if r.URL != "" {
			out = append(out, Artwork{URL: r.URL, Width: r.Width, Height: r.Height})
		}
	}
	return out, nil
}
