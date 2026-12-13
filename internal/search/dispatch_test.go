package search

import (
	"context"
	"errors"
	"slices"
	"testing"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/tv"
)

// fakeSearcher returns canned files for whichever requested episodes it has, and records what
// it was asked about.
type fakeSearcher struct {
	name  string
	files map[int64][]tv.Candidate
	err   error
	asked [][]int64
}

func (f *fakeSearcher) Name() string { return f.name }

func (f *fakeSearcher) Search(_ context.Context, req Request) ([]tv.Candidate, error) {
	f.asked = append(f.asked, ids(req.Episodes))
	if f.err != nil {
		return nil, f.err
	}
	var out []tv.Candidate
	for _, e := range req.Episodes {
		out = append(out, f.files[e.ID]...)
	}
	return out, nil
}

func file(name string) tv.Candidate {
	return tv.Candidate{Filename: name, DedupKey: name, Size: 700 << 20}
}

func TestDispatcher(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	req := Request{
		Series: SeriesRef{Name: "Show", Runtime: 30, Resolutions: tv.Resolutions{tv.ResolutionHD}},
		Episodes: []EpisodeRef{
			{ID: 1, Season: 1, Episode: 1},
			{ID: 2, Season: 1, Episode: 2},
			{ID: 3, Season: 1, Episode: 3},
		},
	}

	t.Run("later searchers get only what's left", func(t *testing.T) {
		first := &fakeSearcher{name: "first", files: map[int64][]tv.Candidate{
			1: {file("Show.S01E01.720p.mkv")},
			// Disqualified, so episode 2 isn't satisfied.
			2: {file("Show.S01E02.720p.rar")},
		}}
		second := &fakeSearcher{name: "second", files: map[int64][]tv.Candidate{
			2: {file("Show.S01E02.1080p.mkv")},
		}}
		third := &fakeSearcher{name: "third"}
		res, err := Search(context.Background(), []Searcher{first, second, third}, req, sc)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(second.asked[0], []int64{2, 3}) {
			t.Errorf("second asked about %v, want [2 3]", second.asked[0])
		}
		if !slices.Equal(third.asked[0], []int64{3}) {
			t.Errorf("third asked about %v, want [3]", third.asked[0])
		}
		if !slices.Equal(res.Asked["second"], []int64{2, 3}) || !slices.Equal(res.Asked["first"], []int64{1, 2, 3}) {
			t.Errorf("asked = %v", res.Asked)
		}
		// Episode 2 keeps the first searcher's disqualified file alongside the second's.
		if got := res.Ranked[2]; len(got) != 2 || got[0].Searcher != "second" || !got[1].Disqualified {
			t.Errorf("episode 2 ranked %+v", got)
		}
	})

	t.Run("all satisfied stops early", func(t *testing.T) {
		first := &fakeSearcher{name: "first", files: map[int64][]tv.Candidate{
			1: {file("Show.S01E01.720p.mkv")}, 2: {file("Show.S01E02.720p.mkv")}, 3: {file("Show.S01E03.720p.mkv")},
		}}
		second := &fakeSearcher{name: "second"}
		if _, err := Search(context.Background(), []Searcher{first, second}, req, sc); err != nil {
			t.Fatal(err)
		}
		if len(second.asked) != 0 {
			t.Errorf("second was asked %v", second.asked)
		}
	})

	t.Run("a failure is skipped", func(t *testing.T) {
		first := &fakeSearcher{name: "first", err: errors.New("down")}
		second := &fakeSearcher{name: "second", files: map[int64][]tv.Candidate{1: {file("Show.S01E01.720p.mkv")}}}
		res, err := Search(context.Background(), []Searcher{first, second}, req, sc)
		if err != nil {
			t.Fatal(err)
		}
		if res.Failed["first"] == nil || res.Asked["first"] != nil || len(res.Ranked[1]) != 1 {
			t.Errorf("result %+v", res)
		}
	})

	t.Run("every failure fails", func(t *testing.T) {
		first := &fakeSearcher{name: "first", err: ErrAuth}
		if _, err := Search(context.Background(), []Searcher{first}, req, sc); !errors.Is(err, ErrAuth) {
			t.Errorf("got %v", err)
		}
	})

	t.Run("searcher-supplied episode ids", func(t *testing.T) {
		named := file("obfuscated.mkv")
		named.EpisodeID = 3
		stray := file("Show.S01E01.720p.mkv")
		stray.EpisodeID = 99
		first := &fakeSearcher{name: "first", files: map[int64][]tv.Candidate{1: {named, stray}}}
		res, err := Search(context.Background(), []Searcher{first}, req, sc)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Ranked[3]) != 1 || len(res.Ranked) != 1 {
			t.Errorf("ranked %+v", res.Ranked)
		}
	})
}

func TestDispatcherSkipsEpisodesWithoutAliases(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	req := Request{
		Series: SeriesRef{Name: "Daily", Identifier: tv.IdentifierDate},
		Episodes: []EpisodeRef{
			{ID: 1, Airdate: "2024-03-05"},
			{ID: 2}, // no airdate, so nothing to search by
		},
	}
	first := &fakeSearcher{name: "first"}
	res, err := Search(context.Background(), []Searcher{first}, req, sc)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Asked["first"], []int64{1}) || !slices.Equal(first.asked[0], []int64{1}) {
		t.Errorf("asked %v, searcher saw %v; want only episode 1", res.Asked, first.asked)
	}
}

func TestPrepare(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	req := prepare(Request{
		Series: SeriesRef{Resolutions: tv.Resolutions{tv.ResolutionHD}},
		Episodes: []EpisodeRef{
			{ID: 1, Season: 1, Episode: 1, Airdate: "2024-03-20"},
			{ID: 2, Season: 1, Episode: 2, Airdate: "2024-03-05"},
			{ID: 3, Season: 1, Episode: 3},
		},
	}, sc)
	if got := req.NotBefore.Format("2006-01-02"); got != "2024-02-24" {
		t.Errorf("date floor %s, want ten days before the earliest airdate", got)
	}
	if req.Series.Runtime != 30 || req.MinSize != 4*30<<20 {
		t.Errorf("runtime %d, min size %d", req.Series.Runtime, req.MinSize)
	}
	if !slices.Equal(req.Episodes[0].Aliases, []string{"s01e01", "1x01"}) {
		t.Errorf("aliases %v", req.Episodes[0].Aliases)
	}
}

func TestUsesAbsolute(t *testing.T) {
	numbered := []*tv.Episode{{Season: 1, Episode: 1, AbsoluteNumber: 1}}
	plain := []*tv.Episode{{Season: 1, Episode: 1}}
	tests := []struct {
		name   string
		id     tv.Identifier
		genres []string
		eps    []*tv.Episode
		want   bool
	}{
		{"anime with absolute numbers", tv.IdentifierEpcode, []string{"Action", "Anime"}, numbered, true},
		{"cartoon with absolute numbers", tv.IdentifierEpcode, []string{"animation", "comedy"}, numbered, false},
		{"anime without them", tv.IdentifierEpcode, []string{"anime"}, plain, false},
		{"daily anime", tv.IdentifierDate, []string{"anime"}, numbered, false},
	}
	for _, tt := range tests {
		if got := UsesAbsolute(tt.id, tt.genres, tt.eps); got != tt.want {
			t.Errorf("%s: got %v", tt.name, got)
		}
	}
}
