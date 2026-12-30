package search

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

// EasynewsName is the Easynews searcher's name in config and in stored candidates.
const EasynewsName = "easynews"

// easynewsURL is the global5 search returning RSS. Placeholders are filled with query-escaped
// values. The path is the one the unversioned /global5/ redirects to, which saves a round trip.
//
// res stays empty: Easynews doesn't classify the resolution of HEVC files, so filtering on it
// silently drops them. Ranking reads resolution from the filename instead.
//
// Files are filtered by extension, not by Easynews' file type (fty[]=VIDEO), which leaves
// out many video files, often ones unpacked from an archive. Those that aren't video, the par2
// and rar files posted alongside, would only use up the page, since ranking turns them down.
const easynewsURL = "https://members.easynews.com/1.0/global5/index.html?gps={keywords}&sbj={subject}" +
	"&from=&ns=&fil=&fex={extensions}&vc=&ac=&s1=nsubject&s1d=%2B&s2=nrfile&s2d=%2B&s3=dsize&s3d=%2B" +
	"&pby=500&u=1&svL=&d1={date}&d1t=&d2=&d2t=&b1={size}&b1t=&b2=&b2t=&px1={res}&px1t=&px2=&px2t=" +
	"&fps1=&fps1t=&fps2=&fps2t=&bps1=&bps1t=&bps2=&bps2t=&hz1=&hz1t=&hz2=&hz2t=&rn1=&rn1t=&rn2=&rn2t=" +
	"&fly=2&pno=1&sS=5"

// easynewsExtensions are the extensions a search asks for, which are those ranking scores:
// any other container would rank last, if it weren't disqualified. Easynews takes several
// separated by "|".
var easynewsExtensions = strings.Join(slices.Sorted(maps.Keys(extensions)), "|")

// easynewsPageSize is the pby above. A response this long has probably been cut off.
const easynewsPageSize = 500

// dateSlop allows for posts that beat the listed air date: early releases, and time zones.
const dateSlop = 10 * 24 * time.Hour

// ErrAuth means the searcher's credentials were refused. It fails that searcher's search
// without retrying, since asking again won't help.
var ErrAuth = errors.New("search: credentials refused")

// Easynews searches Easynews' global index.
type Easynews struct {
	client             *http.Client
	username, password string
	template           string
}

// NewEasynews builds the searcher. The client's retry and bind settings are the caller's
// business.
func NewEasynews(client *http.Client, cfg config.EasynewsSearcher) (*Easynews, error) {
	if cfg.Username == "" || cfg.Password == "" {
		return nil, errors.New("search: easynews credentials not configured (searchers.easynews.username and searchers.easynews.password)")
	}
	template := cfg.URL
	if template == "" {
		template = easynewsURL
	}
	return &Easynews{client: client, username: cfg.Username, password: cfg.Password, template: template}, nil
}

// Name implements Searcher.
func (e *Easynews) Name() string { return EasynewsName }

// Search implements Searcher with one query per episode, its aliases joined as alternatives.
//
// Easynews returns one page of at most 500 results and silently drops the rest, and its
// alternation is loose: each alternative matches results mentioning any piece of it. Batching
// several episodes into one query fills the page with other episodes, and whatever real result
// falls past the cut is lost where no filtering can recover it. One episode per query stays
// well under the cap for most titles.
//
// A short, common title ("House", "Lost") still overflows, because the keywords match every
// show with the word in it. Then the episode is also asked for as phrases joining the title
// and each alias ("house s01e02"), and with the title's year or country if it has one ("house
// 2004 s01e02"). Those miss releases that put something else between title and code, so
// they're added to the full page's results rather than replacing them. For House s01e02 that
// found 27 releases where the full page held 6.
//
// Any failed query fails the whole search. Results from the queries that worked would be
// incomplete in a way the caller couldn't see, and an episode whose query failed would look
// like one whose candidates have all vanished.
func (e *Easynews) Search(ctx context.Context, req Request) ([]tv.Candidate, error) {
	// A spelling without its own year or country borrows the name's, so the follow-up
	// phrases still find "archer 2009 s01e02" when the user spelled it plain "archer".
	nameQualifier := qualifierOf(parseTitle(req.Series.Name))
	seen := make(map[string]bool)
	var out []tv.Candidate
	for _, ep := range req.Episodes {
		aliases := ep.Aliases
		if aliases == nil {
			aliases = Aliases(req.Series, ep)
		}
		if len(aliases) == 0 {
			continue
		}
		floor := episodeFloor(ep, req.NotBefore)
		var found []tv.Candidate
		for _, title := range req.Series.QueryTitles() {
			keywords := strings.Join(TitleTokens(title), " ")
			qualifier := cmp.Or(qualifierOf(parseTitle(title)), nameQualifier)
			more, err := e.queryEpisode(ctx, keywords, qualifier, aliases, floor, req.MinSize)
			if err != nil {
				return nil, err
			}
			found = append(found, more...)
		}
		for _, c := range found {
			// The same file turns up for each alias that names it, and for each episode of a
			// multi-episode file.
			if !seen[c.DedupKey] {
				seen[c.DedupKey] = true
				out = append(out, c)
			}
		}
	}
	return out, nil
}

// queryEpisode asks for one episode under one title, following a full page up with phrases.
func (e *Easynews) queryEpisode(ctx context.Context, keywords, qualifier string, aliases []string, floor time.Time,
	minSize int64) ([]tv.Candidate, error) {
	found, full, err := e.query(ctx, keywords, aliases, floor, minSize)
	if err != nil || !full {
		return found, err
	}
	log.Debug("easynews page full, asking for title phrases too", "keywords", keywords, "aliases", aliases)
	for _, alias := range aliases {
		for _, phrase := range titlePhrases(keywords, qualifier, alias) {
			more, full, err := e.query(ctx, "", []string{phrase}, floor, minSize)
			if err != nil {
				return nil, err
			}
			if full {
				log.Warn("easynews returned a full page, so some results were probably cut off", "subject", phrase)
			}
			found = append(found, more...)
		}
	}
	return found, nil
}

func qualifierOf(t titleSpec) string { return cmp.Or(t.year, t.country) }

// titlePhrases are the phrases a full page is retried with: the title and alias together, and
// with the title's qualifier between them when it has one.
func titlePhrases(keywords, qualifier, alias string) []string {
	phrases := []string{keywords + " " + alias}
	if qualifier != "" {
		phrases = append(phrases, keywords+" "+qualifier+" "+alias)
	}
	return phrases
}

// episodeFloor is the earliest post date worth asking about for one episode. Each query gets
// its own, so one old episode in a request doesn't widen the others' searches.
func episodeFloor(ep EpisodeRef, fallback time.Time) time.Time {
	if day, err := time.Parse(time.DateOnly, ep.Airdate); err == nil {
		return day.Add(-dateSlop)
	}
	return fallback
}

// query runs one search for any of the aliases, reporting whether the page came back full.
func (e *Easynews) query(ctx context.Context, keywords string, aliases []string, floor time.Time, minSize int64) ([]tv.Candidate, bool, error) {
	date := ""
	if !floor.IsZero() {
		date = floor.Format(time.DateOnly)
	}
	size := "100M"
	if minSize > 0 {
		size = strconv.FormatInt(minSize/mib, 10) + "M"
	}
	// Quoted, an alias is matched as a phrase. Unquoted, it's split into pieces that each
	// match anywhere, so "s01e02" finds "(01/92)" in a post subject.
	quoted := make([]string, len(aliases))
	for i, a := range aliases {
		quoted[i] = `"` + a + `"`
	}
	subject := strings.Join(quoted, "|")
	target := strings.NewReplacer(
		"{keywords}", url.QueryEscape(keywords),
		"{subject}", url.QueryEscape(subject),
		"{date}", url.QueryEscape(date),
		"{size}", url.QueryEscape(size),
		"{res}", "",
		"{extensions}", url.QueryEscape(easynewsExtensions),
	).Replace(e.template)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, false, fmt.Errorf("search: easynews: %w", err)
	}
	// A header rather than credentials in the URL, which would end up in logs and the
	// development cache's keys.
	req.SetBasicAuth(e.username, e.password)

	started := time.Now()
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("search: easynews: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, false, fmt.Errorf("%w by easynews (HTTP %d): check searchers.easynews.username and searchers.easynews.password",
			ErrAuth, resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return nil, false, fmt.Errorf("search: easynews: HTTP %d", resp.StatusCode)
	}

	// 500 items is about 1.5 MB. The cap only guards against something that isn't Easynews,
	// like a captive portal, streaming forever.
	found, total, err := parseEasynews(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, false, fmt.Errorf("search: easynews: %w", err)
	}
	log.Debug("easynews query", "keywords", keywords, "subject", subject, "since", date, "min_size", size,
		"results", total, "elapsed", time.Since(started).Round(time.Millisecond))
	return found, total >= easynewsPageSize, nil
}

// Login checks that Easynews accepts the credentials, with a search that finds nothing: a
// made-up word, posted today. Easynews has no lighter request that needs a login.
func (e *Easynews) Login(ctx context.Context) error {
	target := strings.NewReplacer(
		"{keywords}", "stagehandlogincheck",
		"{subject}", "",
		"{date}", url.QueryEscape(time.Now().Format(time.DateOnly)),
		"{size}", "100M",
		"{res}", "",
		"{extensions}", url.QueryEscape(easynewsExtensions),
	).Replace(e.template)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("search: easynews: %w", err)
	}
	req.SetBasicAuth(e.username, e.password)
	// The development response cache would otherwise answer for credentials it saw before.
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("search: easynews: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w by easynews (HTTP %d)", ErrAuth, resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return fmt.Errorf("search: easynews: HTTP %d", resp.StatusCode)
	}
	if _, _, err := parseEasynews(io.LimitReader(resp.Body, 64<<20)); err != nil {
		// A login page or a captive portal answers 200 too.
		return fmt.Errorf("search: easynews: the answer isn't a search result: %w", err)
	}
	log.Debug("easynews accepted the credentials")
	return nil
}

type easynewsRSS struct {
	Items []struct {
		Title     string `xml:"title"`
		PubDate   string `xml:"pubDate"`
		Enclosure struct {
			URL    string `xml:"url,attr"`
			Length string `xml:"length,attr"`
		} `xml:"enclosure"`
	} `xml:"channel>item"`
}

var reDedupHash = regexp.MustCompile(`/([0-9a-f]{32,})`)

// parseEasynews reads a global5 RSS response. It returns the candidates it could make sense of
// and how many items there were, which is what says whether the page was full.
func parseEasynews(r io.Reader) ([]tv.Candidate, int, error) {
	var feed easynewsRSS
	if err := xml.NewDecoder(r).Decode(&feed); err != nil {
		return nil, 0, fmt.Errorf("reading the RSS: %w", err)
	}
	var out []tv.Candidate
	for _, item := range feed.Items {
		u, err := url.Parse(item.Enclosure.URL)
		if err != nil || item.Enclosure.URL == "" {
			log.Trace("easynews item without a usable URL", "title", item.Title)
			continue
		}
		c := tv.Candidate{
			Searcher:  EasynewsName,
			Filename:  filename(u),
			Subject:   item.Title,
			Size:      parseSize(item.Enclosure.Length),
			PostedAt:  parsePubDate(item.PubDate),
			DedupKey:  item.Enclosure.URL,
			Retriever: "http",
		}
		// The hash identifies the file. The rest of the URL, its signature especially, changes
		// from one search to the next.
		if m := reDedupHash.FindStringSubmatch(u.Path); m != nil {
			c.DedupKey = m[1]
		}
		c.Payload, _ = json.Marshal(map[string]string{"url": item.Enclosure.URL})
		out = append(out, c)
	}
	return out, len(feed.Items), nil
}

// filename is the URL's last path segment, decoded. It's taken from the escaped path so an
// encoded slash in the name stays part of it.
func filename(u *url.URL) string {
	base := path.Base(u.EscapedPath())
	if name, err := url.PathUnescape(base); err == nil {
		return name
	}
	return base
}

var sizeUnits = map[string]float64{
	"": 1, "b": 1,
	"kb": 1 << 10, "kib": 1 << 10,
	"mb": 1 << 20, "mib": 1 << 20,
	"gb": 1 << 30, "gib": 1 << 30,
	"tb": 1 << 40, "tib": 1 << 40,
}

// parseSize reads sizes like "822.0 MB" and "1,012.5 MB". Easynews' MB is a mebibyte: an
// item listed as 822.0 MB is served as 861,899,320 bytes. Zero means unreadable, which ranking
// disqualifies.
func parseSize(s string) int64 {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	num, unit, _ := strings.Cut(s, " ")
	n, err := strconv.ParseFloat(num, 64)
	mult, ok := sizeUnits[strings.ToLower(strings.TrimSpace(unit))]
	if err != nil || !ok || n < 0 {
		return 0
	}
	return int64(n * mult)
}

// parsePubDate reads an RSS date, taking a missing zone as UTC. Zero when unreadable, which
// only costs the candidate its recency.
func parsePubDate(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC1123Z, time.RFC1123, "Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
