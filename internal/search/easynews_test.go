package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/tv"
)

// easynewsServer serves the captured fixture, which is a real global5 response for Archer
// s01e02 trimmed to nine items with the download signatures redacted, and records queries.
func easynewsServer(t *testing.T, status int) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	fixture, err := os.ReadFile("testdata/easynews.xml")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "text/xml;charset=UTF-8")
		w.Write(fixture)
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func newTestEasynews(t *testing.T, srv *httptest.Server) *Easynews {
	t.Helper()
	tmpl := srv.URL + "/global5?gps={keywords}&sbj={subject}&d1={date}&b1={size}&px1={res}&fex={extensions}"
	e, err := NewEasynews(srv.Client(), config.EasynewsSearcher{Username: "user", Password: "secret", URL: tmpl})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestEasynewsSearch(t *testing.T) {
	srv, seen := easynewsServer(t, http.StatusOK)
	e := newTestEasynews(t, srv)
	req := Request{
		Series: SeriesRef{Name: "Archer (2009)", Identifier: tv.IdentifierEpcode},
		Episodes: []EpisodeRef{
			{ID: 1, Season: 1, Episode: 2, Airdate: "2010-01-21"},
			{ID: 2, Season: 1, Episode: 3},
		},
		MinSize:   300 << 20,
		NotBefore: time.Date(2009, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	cands, err := e.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}

	if len(*seen) != 2 {
		t.Fatalf("made %d queries, want one per episode", len(*seen))
	}
	for i, want := range []struct{ sbj, d1 string }{{`"s01e02"|"1x02"`, "2010-01-11"}, {`"s01e03"|"1x03"`, "2009-06-01"}} {
		r := (*seen)[i]
		q := r.URL.Query()
		if user, pass, ok := r.BasicAuth(); !ok || user != "user" || pass != "secret" {
			t.Errorf("query %d: no basic auth", i)
		}
		if q.Get("gps") != "archer" || q.Get("sbj") != want.sbj || q.Get("d1") != want.d1 || q.Get("b1") != "300M" ||
			q.Get("fex") != "avi|mkv|mp4|webm" {
			t.Errorf("query %d: %v", i, q)
		}
		if strings.Contains(r.URL.String(), "secret") {
			t.Errorf("query %d: password in the URL", i)
		}
	}

	// Both queries got the same nine items, and each file is one candidate.
	if len(cands) != 9 {
		t.Fatalf("got %d candidates, want 9 after dedup", len(cands))
	}
	byName := make(map[string]tv.Candidate)
	for _, c := range cands {
		byName[c.Filename] = c
	}
	c, ok := byName["Archer (2009) S01E02 Training Day (1080p BDRip x265 10bit DTS-HD MA 5.1 - JBENT)[TAoE].mkv"]
	if !ok {
		t.Fatalf("filename not URL-decoded; have %v", slices.Collect(maps.Keys(byName)))
	}
	if c.Size != mbytes(802.6) || c.DedupKey != "3f0a0ed28b29748bd4d767e78ac1bdd70cb7ad9c42729" ||
		c.Retriever != "http" || !strings.Contains(string(c.Payload), "/dl/auto/443/") || c.PostedAt.IsZero() ||
		!strings.Contains(c.Subject, "AutoUnRAR") {
		t.Errorf("bad candidate: %+v", c)
	}
	if c := byName["archer.2009.s14e03.multi.1080p.web.x264-ukdtv.mkv"]; c.Size != mbytes(1012.5) {
		t.Errorf("size with a thousands separator: %d", c.Size)
	}
}

// A full page is followed up with title phrases, and both answers are kept.
func TestEasynewsFollowsUpFullPage(t *testing.T) {
	fixture, err := os.ReadFile("testdata/easynews.xml")
	if err != nil {
		t.Fatal(err)
	}
	var full strings.Builder
	full.WriteString(`<?xml version="1.0" encoding="utf-8"?><rss version="2.0"><channel>`)
	for i := range easynewsPageSize {
		fmt.Fprintf(&full, `<item><title>x</title><enclosure url="https://example.com/dl/%032x.mkv/Other.S09E09.mkv" length="1 GB"/></item>`, i)
	}
	full.WriteString(`</channel></rss>`)
	var subjects []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sbj := r.URL.Query().Get("sbj")
		subjects = append(subjects, r.URL.Query().Get("gps")+"/"+sbj)
		if strings.Contains(sbj, "|") {
			io.WriteString(w, full.String())
			return
		}
		w.Write(fixture)
	}))
	defer srv.Close()

	req := Request{Series: SeriesRef{Name: "Archer (2009)"}, Episodes: []EpisodeRef{{ID: 1, Season: 1, Episode: 2}}}
	cands, err := newTestEasynews(t, srv).Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`archer/"s01e02"|"1x02"`, `/"archer s01e02"`, `/"archer 2009 s01e02"`, `/"archer 1x02"`, `/"archer 2009 1x02"`}
	if !slices.Equal(subjects, want) {
		t.Errorf("queries %q, want %q", subjects, want)
	}
	if len(cands) != easynewsPageSize+9 {
		t.Errorf("got %d candidates, want the full page's and the fixture's", len(cands))
	}
}

// Each of the user's spellings is its own query, and the name isn't asked about at all.
func TestEasynewsQueriesEachSpelling(t *testing.T) {
	srv, seen := easynewsServer(t, http.StatusOK)
	req := Request{
		Series:   SeriesRef{Name: "Frieren: Beyond Journey's End", SearchString: "frieren, Sousou no Frieren"},
		Episodes: []EpisodeRef{{ID: 1, Season: 1, Episode: 5}},
	}
	if _, err := newTestEasynews(t, srv).Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	var gps []string
	for _, r := range *seen {
		gps = append(gps, r.URL.Query().Get("gps"))
	}
	if want := []string{"frieren", "sousou no frieren"}; !slices.Equal(gps, want) {
		t.Errorf("queried %q, want %q", gps, want)
	}
}

func TestEasynewsErrors(t *testing.T) {
	req := Request{Series: SeriesRef{Name: "Archer"}, Episodes: []EpisodeRef{{ID: 1, Season: 1, Episode: 2}}}
	srv, _ := easynewsServer(t, http.StatusUnauthorized)
	if _, err := newTestEasynews(t, srv).Search(context.Background(), req); !errors.Is(err, ErrAuth) {
		t.Errorf("401: got %v, want ErrAuth", err)
	}
	srv, _ = easynewsServer(t, http.StatusBadGateway)
	if _, err := newTestEasynews(t, srv).Search(context.Background(), req); err == nil || errors.Is(err, ErrAuth) {
		t.Errorf("502: got %v, want a plain error", err)
	}
	if _, err := NewEasynews(http.DefaultClient, config.EasynewsSearcher{Username: "user"}); err == nil {
		t.Error("missing password should be refused")
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"822.0 MB":   mbytes(822),
		"1,012.5 MB": mbytes(1012.5),
		"3.6 GB":     mbytes(3.6 * 1024),
		"1234":       1234,
		"":           0,
		"12 parsecs": 0,
	} {
		if got := parseSize(in); got != want {
			t.Errorf("parseSize(%q) = %d, want %d", in, got, want)
		}
	}
}

// mbytes converts mebibytes the way parseSize does, rounding included.
func mbytes(n float64) int64 { return int64(n * (1 << 20)) }
