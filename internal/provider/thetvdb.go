package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

const (
	theTVDBName    = "thetvdb"
	theTVDBBaseURL = "https://api4.thetvdb.com/v4"

	// theTVDBAPIKey identifies this application to TheTVDB. It is not a user credential and
	// not a setting: everyone running Stagehand is the same API consumer. A subscriber PIN is
	// the per-user part, and that is configurable.
	theTVDBAPIKey = "17b1544f-5e79-4145-9e61-db722dd252c3"

	// theTVDBTokenLifetime is when a token is replaced rather than when it expires. They last
	// about a month, so renewing a few days early costs one request and avoids racing expiry.
	theTVDBTokenLifetime = 29 * 24 * time.Hour

	// theTVDBUpdateWindow is how far back the updates feed can usefully be asked about.
	// Beyond it the feed cannot say what changed, so the honest answer is to refetch
	// everything rather than to return a list that is quietly incomplete.
	theTVDBUpdateWindow = 85 * 24 * time.Hour

	// theTVDBMaxPages bounds pagination. A server that always advertises another page would
	// otherwise be an infinite loop rather than an error.
	theTVDBMaxPages = 500
)

// The shapes TheTVDB's v4 API returns, trimmed to the fields this program uses. Declared here
// rather than inline at each call site so that the surface being consumed can be read in one
// go, and prefixed because a second provider in this package describes its own world with the
// same words.

// tvdbEnvelope wraps every response.
type tvdbEnvelope struct {
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
	Links  *tvdbLinks      `json:"links"`
}

// tvdbLinks carries pagination. Next is absolute and empty on the last page.
type tvdbLinks struct {
	Next string `json:"next"`
}

// tvdbLogin is the data element of a login response.
type tvdbLogin struct {
	Token string `json:"token"`
}

// tvdbSearchResult is one search hit.
//
// The id arrives under either key and in either form, which is why both are here rather than
// one being chosen at the point of decoding. See searchResultID.
type tvdbSearchResult struct {
	TVDBID       string   `json:"tvdb_id"`
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Aliases      []string `json:"aliases"`
	Overview     string   `json:"overview"`
	FirstAirTime string   `json:"first_air_time"`
	Year         string   `json:"year"`
	ImageURL     string   `json:"image_url"`
	// RemoteIDs are in the same form as an extended record's.
	RemoteIDs []tvdbRemoteID `json:"remote_ids"`
}

// tvdbSeriesExtended is the extended series record.
type tvdbSeriesExtended struct {
	ID                int64            `json:"id"`
	Name              string           `json:"name"`
	Overview          string           `json:"overview"`
	FirstAired        string           `json:"firstAired"`
	AverageRuntime    int              `json:"averageRuntime"`
	AirsTime          string           `json:"airsTime"`
	Image             string           `json:"image"`
	DefaultSeasonType int64            `json:"defaultSeasonType"`
	Status            tvdbStatus       `json:"status"`
	Genres            []tvdbGenre      `json:"genres"`
	RemoteIDs         []tvdbRemoteID   `json:"remoteIds"`
	SeasonTypes       []tvdbSeasonType `json:"seasonTypes"`
	// Where the series airs, which is what its air times are relative to. See theTVDBZone.
	OriginalCountry string       `json:"originalCountry"`
	Country         string       `json:"country"`
	OriginalNetwork *tvdbCompany `json:"originalNetwork"`
	// Tags classify the series, by plot, setting, format and more; see formats.
	Tags []tvdbTag `json:"tags"`
	// Which language names are in, and which translations exist. See thetvdb_language.go.
	OriginalLanguage     string   `json:"originalLanguage"`
	NameTranslations     []string `json:"nameTranslations"`
	OverviewTranslations []string `json:"overviewTranslations"`
	// Aliases are other titles, each in a language. Translations, asked for with
	// meta=translations, has the name in every language it's translated into, aliases among
	// them. Only the names are decoded: the overviews that come with them are discarded.
	Aliases      []tvdbAlias `json:"aliases"`
	Translations struct {
		NameTranslations []tvdbAlias `json:"nameTranslations"`
	} `json:"translations"`
}

// tvdbAlias is a title in a language.
type tvdbAlias struct {
	Language string `json:"language"`
	Name     string `json:"name"`
}

// altTitles is every other title the record lists, aliases first, with its language.
func (r *tvdbSeriesExtended) altTitles() []tv.AltTitle {
	var out []tv.AltTitle
	for _, a := range append(slices.Clone(r.Aliases), r.Translations.NameTranslations...) {
		out = append(out, tv.AltTitle{Name: a.Name, Language: theTVDBOriginalLanguage(a.Language)})
	}
	return out
}

// tvdbTag is one of TheTVDB's tag options: Name is the option ("SVOD", "Late Night"), and Tag
// the id of the tag it's an option of, which TagName names.
type tvdbTag struct {
	Tag     int64  `json:"tag"`
	TagName string `json:"tagName"`
	Name    string `json:"name"`
}

// TheTVDB's tag ids. They're read by id, since the names are display text.
const (
	// theTVDBFormatTag is "TV Type or Format", on series: "Late Night", "Docuseries" and so on.
	theTVDBFormatTag = 3
	// theTVDBCompanyTypeTag is "Company Type", on networks: "SVOD", "Premium Cable" and so on.
	theTVDBCompanyTypeTag = 24
)

// formats are the series' format tags, in lower case.
func (r *tvdbSeriesExtended) formats() []string {
	var out []string
	for _, t := range r.Tags {
		if name := strings.ToLower(strings.TrimSpace(t.Name)); t.Tag == theTVDBFormatTag && name != "" {
			out = append(out, name)
		}
	}
	return out
}

// distribution reads the original network's Company Type. It's set for most US networks and
// few others, so unknown is common.
func (r *tvdbSeriesExtended) distribution() Distribution {
	if r.OriginalNetwork == nil {
		return DistributionUnknown
	}
	for _, t := range r.OriginalNetwork.TagOptions {
		if t.Tag != theTVDBCompanyTypeTag {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(t.Name)) {
		case "svod":
			return DistributionStreaming
		case "premium cable":
			return DistributionPremium
		case "":
			continue
		default:
			// AVOD, Basic Cable and Linear Cable, and anything TheTVDB adds later.
			return DistributionOther
		}
	}
	return DistributionUnknown
}

// tvdbStatus is where a series is in its life, as TheTVDB words it.
type tvdbStatus struct {
	Name string `json:"name"`
}

type tvdbGenre struct {
	Name string `json:"name"`
}

// tvdbRemoteID is a cross-reference to another catalogue.
type tvdbRemoteID struct {
	ID         string `json:"id"`
	SourceName string `json:"sourceName"`
}

// tvdbSeasonType is an episode numbering scheme. Type is the slug an episode request takes.
type tvdbSeasonType struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	AlternateName string `json:"alternateName"`
}

// tvdbEpisodePage is one page of an episode list.
type tvdbEpisodePage struct {
	Episodes []tvdbEpisode `json:"episodes"`
}

type tvdbEpisode struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	Overview       string `json:"overview"`
	SeasonNumber   int    `json:"seasonNumber"`
	Number         int    `json:"number"`
	AbsoluteNumber int    `json:"absoluteNumber"`
	Aired          string `json:"aired"`
}

// tvdbUpdate is one entry in the updates feed. TimeStamp is what a watermark is derived from.
type tvdbUpdate struct {
	RecordID  int64 `json:"recordId"`
	TimeStamp int64 `json:"timeStamp"`
}

// TheTVDB is a Provider backed by TheTVDB's v4 API.
type TheTVDB struct {
	client   *http.Client
	pin      string
	baseURL  string
	language string // TheTVDB's code, or empty for original-language names
	// now is the clock the updates window is judged by, so a test can replay a captured feed
	// as though it were fresh.
	now func() time.Time

	// The token is held in memory only. Persisting it would save one request per start and
	// buy a class of problem -- a stored credential that outlives its validity -- that is not
	// worth one request.
	mu      sync.Mutex
	token   string
	tokenAt time.Time
}

// TheTVDBOptions configure the provider.
type TheTVDBOptions struct {
	// Client does the requests. Its transport is where caching, rate limiting and retries
	// live, so this package does none of those things itself.
	Client *http.Client

	// PIN is the subscriber PIN for users on TheTVDB's user-supported licence. Empty for
	// everyone else.
	PIN string

	// Language is the language to ask for names in, as an ISO 639-1 code such as "en". Empty
	// means each series' original language.
	Language string
}

// NewTheTVDB returns a provider. It makes no requests: the first call logs in.
func NewTheTVDB(opts TheTVDBOptions) *TheTVDB {
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}
	return &TheTVDB{client: client, pin: opts.PIN, baseURL: theTVDBBaseURL, language: theTVDBLanguage(opts.Language),
		now: time.Now}
}

// TheTVDB answers the Provider interface, checked here so that it fails to build rather than
// failing to be registered.
var _ Provider = (*TheTVDB)(nil)

func (t *TheTVDB) Name() string { return theTVDBName }

// authToken returns a usable token, logging in when there is not one.
//
// The lock is held across the login request so that several callers arriving at once produce
// one login rather than one each.
// The second return says whether the token came from a login that bypassed the response cache.
// That is the distinction that matters for deciding whether a refusal is worth another try: a
// token handed over by the cache can be long expired, so having "just logged in" is no evidence
// that the token is current.
func (t *TheTVDB) authToken(ctx context.Context, forceRefresh bool) (token string, bypassedCache bool, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !forceRefresh && t.token != "" && time.Since(t.tokenAt) < theTVDBTokenLifetime {
		return t.token, false, nil
	}

	body, err := json.Marshal(map[string]string{"apikey": theTVDBAPIKey, "pin": t.pin})
	if err != nil {
		return "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL+"/login", bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if forceRefresh {
		// The response cache stores this POST, which is what keeps development from asking
		// for a new token on every run. A token it stored can expire, so a refresh has to say
		// it wants the network rather than whatever is on disk, or the client would be handed
		// the same dead token for as long as the cache survives.
		req.Header.Set("Cache-Control", "no-cache")
	}

	log.Debug("logging in to thetvdb", "refresh", forceRefresh, "pin", t.pin != "")
	resp, err := t.client.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("thetvdb: login failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("thetvdb: login refused with status %d", resp.StatusCode)
	}

	var out tvdbEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", false, fmt.Errorf("thetvdb: cannot read login response: %w", err)
	}
	var payload tvdbLogin
	if err := json.Unmarshal(out.Data, &payload); err != nil || payload.Token == "" {
		return "", false, errors.New("thetvdb: login response carried no token")
	}

	t.token = payload.Token
	t.tokenAt = time.Now()
	return t.token, forceRefresh, nil
}

// Login logs in afresh, bypassing any token held and the response cache, which is how to
// check that TheTVDB accepts the PIN.
func (t *TheTVDB) Login(ctx context.Context) error {
	_, _, err := t.authToken(ctx, true)
	return err
}

// get fetches a path and decodes its data element into out.
//
// A 401 means the token was refused, so the answer is to log in again, bypassing the response
// cache, and retry exactly once. Bypassing matters: the first login may itself have been served
// from cache, and a stored token expires. Without it a client could meet a 401, log in, be handed
// the same dead token from disk, and never recover.
//
// One retry and no more. If a token that just came off the network is refused, the credentials
// are wrong and asking again would only be a loop against someone else's API.
func (t *TheTVDB) get(ctx context.Context, path string, out any) (*tvdbEnvelope, error) {
	return t.fetch(ctx, path, out, false)
}

// fetch retrieves a path, optionally insisting on a response from the server rather than the cache.
//
// Asking what changed recently is the case that needs it. Such a request is a question about the
// present moment, so a stored answer is wrong by the time it is read, and it would also fill the
// cache with entries that can never be reused because each poll names a different instant.
func (t *TheTVDB) fetch(ctx context.Context, path string, out any, fresh bool) (*tvdbEnvelope, error) {
	for attempt := range 2 {
		token, bypassedCache, err := t.authToken(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}

		env, status, err := t.request(ctx, path, token, fresh)
		if err != nil {
			return nil, err
		}

		switch {
		case status == http.StatusUnauthorized && bypassedCache:
			return nil, fmt.Errorf("thetvdb: a newly issued token was refused for %s", path)
		case status == http.StatusUnauthorized:
			log.Debug("thetvdb refused the token, logging in again", "path", path)
			continue
		case status == http.StatusNotFound:
			return nil, fmt.Errorf("%w: thetvdb %s", ErrNotFound, path)
		case status != http.StatusOK:
			return nil, fmt.Errorf("thetvdb: %s returned status %d", path, status)
		}

		if out != nil {
			if len(env.Data) == 0 {
				return nil, fmt.Errorf("thetvdb: %s returned no data element", path)
			}
			if err := json.Unmarshal(env.Data, out); err != nil {
				return nil, fmt.Errorf("thetvdb: cannot read %s: %w", path, err)
			}
		}
		return env, nil
	}
	return nil, fmt.Errorf("thetvdb: %s kept refusing the token", path)
}

// request makes one authenticated call, returning the decoded envelope and the status.
func (t *TheTVDB) request(ctx context.Context, path, token string, fresh bool) (*tvdbEnvelope, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.baseURL+path, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if fresh {
		req.Header.Set("Cache-Control", "no-cache")
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("thetvdb: %s: %w", path, err)
	}
	defer resp.Body.Close()
	log.Trace("thetvdb request", "path", path, "status", resp.StatusCode)

	// A non-200 body is drained rather than decoded: the status is the whole message, and
	// leaving it unread would keep the connection from being reused.
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return &tvdbEnvelope{}, resp.StatusCode, nil
	}

	var env tvdbEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("thetvdb: cannot read %s: %w", path, err)
	}
	return &env, resp.StatusCode, nil
}

// Search finds series by name.
func (t *TheTVDB) Search(ctx context.Context, query string) ([]SeriesSummary, error) {
	var results []tvdbSearchResult
	for _, q := range searchVariants(query) {
		path := "/search?query=" + url.QueryEscape(q) + "&type=series"
		if _, err := t.get(ctx, path, &results); err != nil {
			return nil, err
		}
		if len(results) > 0 {
			break
		}
	}

	log.Debug("thetvdb search", "query", query, "results", len(results))
	summaries := make([]SeriesSummary, 0, len(results))
	for _, result := range results {
		id := searchResultID(result.TVDBID, result.ID)
		if id == "" {
			log.Debug("skipping a search result with no usable id", "name", result.Name)
			continue
		}
		summaries = append(summaries, SeriesSummary{
			ID:       id,
			Names:    append([]string{result.Name}, result.Aliases...),
			Started:  result.FirstAirTime,
			Year:     yearOf(result.Year, result.FirstAirTime),
			Overview: result.Overview,
			Poster:   result.ImageURL,
			Refs:     remoteRefs(result.RemoteIDs),
		})
	}
	return summaries, nil
}

// searchResultID extracts the series id a search result carries.
//
// Search results are not consistent about this: the id may be under tvdb_id or under id, and
// the latter is sometimes plain and sometimes of the form "series-12345". Preferring tvdb_id
// and taking everything after the last hyphen handles every form seen.
func searchResultID(tvdbID, id string) string {
	raw := tvdbID
	if raw == "" {
		raw = id
	}
	if raw == "" {
		return ""
	}
	if cut := strings.LastIndex(raw, "-"); cut >= 0 {
		raw = raw[cut+1:]
	}
	return raw
}

// yearOf prefers the year a result states and falls back to the year its start date implies.
func yearOf(year, started string) string {
	if year != "" {
		return year
	}
	if parts := strings.Split(started, "-"); len(parts) == 3 {
		return parts[0]
	}
	return started
}

// Series fetches a series and its episodes.
func (t *TheTVDB) Series(ctx context.Context, id, ordering string) (*Series, error) {
	record, err := t.extended(ctx, id)
	if err != nil {
		return nil, err
	}
	if ordering == "" {
		ordering = "default"
	}

	series := &Series{
		ID:       strconv.FormatInt(record.ID, 10),
		Name:     record.Name,
		Overview: record.Overview,
		Started:  record.FirstAired,
		Runtime:  record.AverageRuntime,
		Airtime:  normalizeAirtime(record.AirsTime),
		Status:   seriesStatus(record.Status.Name),
		// The series record's one image is its poster. Banners are artwork, from Banners.
		Poster:           record.Image,
		Refs:             map[tv.RefKind]string{},
		OriginalLanguage: theTVDBOriginalLanguage(record.OriginalLanguage),
		AltTitles:        record.altTitles(),
		Orderings:        record.orderings(),
		Formats:          record.formats(),
		Distribution:     record.distribution(),
	}
	for _, genre := range record.Genres {
		if name := strings.ToLower(strings.TrimSpace(genre.Name)); name != "" {
			series.Genres = append(series.Genres, name)
		}
	}
	for kind, id := range remoteRefs(record.RemoteIDs) {
		series.Refs[kind] = id
	}

	if t.wantsTranslation(record) {
		if err := t.translateSeries(ctx, id, record, series); err != nil {
			return nil, err
		}
		series.Episodes, err = t.translatedEpisodes(ctx, id, ordering)
	} else {
		series.Episodes, err = t.episodes(ctx, id, ordering, "")
	}
	if err != nil {
		return nil, err
	}
	// TheTVDB gives episodes a date and the series a time, both in the series' local zone, so
	// the exact moment is assembled here, where that zone is known.
	if series.Airtime != "" {
		loc := theTVDBZone(record)
		for i := range series.Episodes {
			series.Episodes[i].AirsAt = theTVDBAirsAt(series.Episodes[i].Airdate, series.Airtime, loc)
		}
		log.Debug("thetvdb air times resolved", "id", id, "zone", loc.String())
	}
	log.Debug("thetvdb series fetched", "id", id, "name", series.Name, "episodes", len(series.Episodes))
	return series, nil
}

// extended fetches the extended series record.
//
// short=true omits the artwork and character lists, which are large and unused. Without it a
// popular series is a multi-megabyte response answering a question nobody asked.
// meta=translations adds the name in every language, which matching accepts as titles: about
// double the bytes, where asking for each language would be twenty or forty requests.
func (t *TheTVDB) extended(ctx context.Context, id string) (*tvdbSeriesExtended, error) {
	var record tvdbSeriesExtended
	_, err := t.get(ctx, "/series/"+url.PathEscape(id)+"/extended?short=true&meta=translations", &record)
	switch {
	case errors.Is(err, ErrNotFound):
		// Reworded around the series rather than the URL that failed to find it, since the
		// caller asked about a series and the path is an implementation detail.
		return nil, fmt.Errorf("%w: thetvdb has no series %s", ErrNotFound, id)
	case err != nil:
		return nil, err
	}
	return &record, nil
}

// episodes walks the paginated episode list, in the given language or, when that's empty, the
// series' original language.
func (t *TheTVDB) episodes(ctx context.Context, id, ordering, language string) ([]Episode, error) {
	path := fmt.Sprintf("/series/%s/episodes/%s", url.PathEscape(id), url.PathEscape(ordering))
	if language != "" {
		path += "/" + url.PathEscape(language)
	}
	path += "?page=0"

	var episodes []Episode
	for page := 0; page < theTVDBMaxPages; page++ {
		var page tvdbEpisodePage
		env, err := t.get(ctx, path, &page)
		if err != nil {
			return nil, err
		}
		for _, episode := range page.Episodes {
			episodes = append(episodes, Episode{
				ID:             strconv.FormatInt(episode.ID, 10),
				Season:         episode.SeasonNumber,
				Episode:        episode.Number,
				AbsoluteNumber: episode.AbsoluteNumber,
				Name:           episode.Name,
				Overview:       episode.Overview,
				Airdate:        parseAirdate(episode.Aired),
				// Filled in by Series, which knows the series' air time and zone.
			})
		}

		next := t.nextPath(env)
		if next == "" {
			return episodes, nil
		}
		path = next
	}
	return nil, fmt.Errorf("thetvdb: episode list for %s did not end within %d pages", id, theTVDBMaxPages)
}

// nextPath returns the path of the next page, or empty when there is none.
//
// The link arrives absolute. Only its path and query are kept, relative to the base URL, which
// also means a link pointing somewhere else cannot send an authenticated request to another host.
func (t *TheTVDB) nextPath(env *tvdbEnvelope) string {
	if env == nil || env.Links == nil || env.Links.Next == "" {
		return ""
	}
	parsed, err := url.Parse(env.Links.Next)
	if err != nil {
		log.Debug("ignoring an unparseable pagination link", "link", env.Links.Next)
		return ""
	}
	path := parsed.Path
	if base, err := url.Parse(t.baseURL); err == nil && base.Path != "" {
		path = strings.TrimPrefix(path, base.Path)
	}
	if parsed.RawQuery != "" {
		path += "?" + parsed.RawQuery
	}
	return path
}

// Orderings lists the numbering schemes this series is published in.
func (t *TheTVDB) Orderings(ctx context.Context, id string) ([]Ordering, error) {
	record, err := t.extended(ctx, id)
	if err != nil {
		return nil, err
	}
	return record.orderings(), nil
}

// orderings is the numbering schemes the series is published in, which the extended record
// lists whichever one its episodes are then fetched in.
func (r *tvdbSeriesExtended) orderings() []Ordering {
	orderings := make([]Ordering, 0, len(r.SeasonTypes))
	for _, seasonType := range r.SeasonTypes {
		orderings = append(orderings, Ordering{
			Slug:        seasonType.Type,
			Name:        seasonType.Name,
			Description: seasonType.AlternateName,
			IsDefault:   seasonType.ID == r.DefaultSeasonType,
		})
	}
	return orderings
}

// ChangedSince reports which series changed, and the watermark to store afterwards.
func (t *TheTVDB) ChangedSince(ctx context.Context, since time.Time) ([]string, time.Time, error) {
	if since.IsZero() {
		// Nothing has been recorded, so there is no window to ask about.
		return nil, time.Time{}, ErrFullRefreshRequired
	}
	if elapsed := t.now().Sub(since); elapsed > theTVDBUpdateWindow {
		log.Info("the updates feed does not reach back far enough, refreshing everything",
			"since", since, "elapsed", elapsed.Round(time.Hour))
		return nil, time.Time{}, ErrFullRefreshRequired
	}

	path := fmt.Sprintf("/updates?since=%d&type=series", since.Unix())
	var ids []string
	var latest int64
	var records int
	// The feed is a change log, with one record per edit, so a series revised a dozen times in the
	// window appears a dozen times. The answer wanted here is which series to look at, and looking
	// at one twice is wasted work.
	seen := make(map[int64]bool)

	for page := 0; page < theTVDBMaxPages; page++ {
		var updates []tvdbUpdate
		env, err := t.fetch(ctx, path, &updates, true)
		if err != nil {
			return nil, time.Time{}, err
		}
		for _, update := range updates {
			records++
			if !seen[update.RecordID] {
				seen[update.RecordID] = true
				ids = append(ids, strconv.FormatInt(update.RecordID, 10))
			}
			if update.TimeStamp > latest {
				latest = update.TimeStamp
			}
		}

		next := t.nextPath(env)
		if next == "" {
			log.Debug("thetvdb updates", "since", since, "records", records, "changed", len(ids))
			return ids, watermark(t.now(), since, latest), nil
		}
		path = next
	}
	return nil, time.Time{}, fmt.Errorf("thetvdb: updates feed did not end within %d pages", theTVDBMaxPages)
}

// watermarkSkew is how far behind the local clock a watermark is left when the feed reported
// nothing. It absorbs disagreement between our clock and the service's, at the cost of
// re-examining a few minutes that were already examined.
const watermarkSkew = 5 * time.Minute

// watermark decides what to store after reading the updates feed.
//
// When records came back, the newest timestamp among them is used, because those come from the
// service and involve no clock of ours. The feed's envelope carries no server time to use when
// nothing changed, so in that case the local clock is used with an allowance for skew.
//
// It never goes backwards. A watermark that retreated would widen the window every poll until
// it crossed the feed's horizon and forced a full refresh for no reason.
func watermark(now, since time.Time, latest int64) time.Time {
	candidate := now.Add(-watermarkSkew)
	if latest > 0 {
		candidate = time.Unix(latest, 0)
	}
	if candidate.Before(since) {
		return since
	}
	return candidate
}

// seriesStatus maps what TheTVDB calls a status onto what this program calls one.
//
// Matched by prefix because the wording varies: "Continuing", "On Hiatus", "Ended", "Upcoming".
// Upcoming counts as running -- a series that has not aired yet is one to keep watching for.
func seriesStatus(name string) tv.SeriesStatus {
	switch normalized := strings.ToLower(strings.TrimSpace(name)); {
	case strings.HasPrefix(normalized, "cont"), strings.HasPrefix(normalized, "upcom"):
		return tv.SeriesStatusRunning
	case strings.HasPrefix(normalized, "end"):
		return tv.SeriesStatusEnded
	case strings.HasPrefix(normalized, "on"):
		return tv.SeriesStatusSuspended
	default:
		return tv.SeriesStatusUnknown
	}
}

// normalizeAirtime turns whatever form an airtime arrives in into HH:MM.
//
// Both forms occur in practice, a 24-hour "21:00" and a 12-hour "9:00 PM", and an airtime that
// is sometimes one and sometimes the other is unusable for building a timestamp later.
func normalizeAirtime(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	for _, layout := range []string{"15:04", "3:04 PM", "3:04PM", "15:04:05"} {
		if parsed, err := time.Parse(layout, strings.ToUpper(value)); err == nil {
			return parsed.Format("15:04")
		}
	}
	log.Debug("cannot make sense of an airtime", "value", value)
	return ""
}

// refKind maps a remote id's source name onto a reference kind.
// remoteRefs keeps the cross-references we know how to use out of a record's remote ids.
func remoteRefs(remotes []tvdbRemoteID) map[tv.RefKind]string {
	refs := map[tv.RefKind]string{}
	for _, remote := range remotes {
		if kind, ok := refKind(remote.SourceName); ok && remote.ID != "" {
			refs[kind] = remote.ID
		}
	}
	return refs
}

func refKind(sourceName string) (tv.RefKind, bool) {
	// Reduced to letters and digits before matching, and matched by prefix, because the names
	// carry punctuation and spacing that varies: "TV Maze", "TheMovieDB.com".
	var normalized strings.Builder
	for _, r := range strings.ToLower(sourceName) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			normalized.WriteRune(r)
		}
	}
	name := normalized.String()

	switch {
	case strings.HasPrefix(name, "imdb"):
		return tv.RefKindIMDB, true
	case strings.HasPrefix(name, "themoviedb"), strings.HasPrefix(name, "tmdb"):
		return tv.RefKindTMDB, true
	case strings.HasPrefix(name, "tvmaze"):
		return tv.RefKindTVmaze, true
	default:
		return "", false
	}
}

// theTVDBBannerType is TheTVDB's artwork type for a series banner, 758x140, from its
// /artwork/types list.
const theTVDBBannerType = 1

// tvdbArtworks is the part of an artworks response this client reads.
type tvdbArtworks struct {
	Artworks []struct {
		Image    string `json:"image"`
		Language string `json:"language"`
		Type     int    `json:"type"`
		Score    int64  `json:"score"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
	} `json:"artworks"`
}

// Banners implements BannerLister. Every language is asked for, since choosing between them is
// the caller's business, and TheTVDB scores its artwork, which helps it choose.
func (t *TheTVDB) Banners(ctx context.Context, id string) ([]Artwork, error) {
	var data tvdbArtworks
	path := "/series/" + url.PathEscape(id) + "/artworks?type=" + strconv.Itoa(theTVDBBannerType)
	if _, err := t.get(ctx, path, &data); err != nil {
		return nil, err
	}
	var out []Artwork
	for _, a := range data.Artworks {
		// Asked for by type, but the filter is the server's, and a poster mistaken for a
		// banner would look absurd.
		if a.Type != theTVDBBannerType || a.Image == "" {
			continue
		}
		art := Artwork{URL: a.Image, Width: a.Width, Height: a.Height, Score: a.Score}
		if lang := tv.NormalizeLanguage(a.Language); lang != tv.Undetermined {
			art.Language = lang
		}
		out = append(out, art)
	}
	return out, nil
}
