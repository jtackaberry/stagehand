package manager

import (
	"testing"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// A series' own ids come first, then a provider's reference (the preferred provider's if
// several differ), and nothing that isn't shaped like an id gets through to a URL.
func TestExternalIDs(t *testing.T) {
	series := func(preferred, imdb string, providers map[string]string) *tv.Series {
		return &tv.Series{Subscription: tv.Subscription{Preferred: preferred}, SeriesInfo: tv.SeriesInfo{IMDBID: imdb}, Providers: providers}
	}
	ref := func(provider string, kind tv.RefKind, value string) store.SeriesRef {
		return store.SeriesRef{Provider: provider, Kind: kind, Value: value}
	}
	for _, c := range []struct {
		name string
		s    *tv.Series
		refs []store.SeriesRef
		want ExternalIDs
	}{
		{"its own", series("thetvdb", "tt1", map[string]string{"thetvdb": "42"}),
			[]store.SeriesRef{ref("tvmaze", tv.RefKindTheTVDB, "99"), ref("tvmaze", tv.RefKindIMDB, "tt2")}, ExternalIDs{"tt1", "42"}},
		{"from references", series("tvmaze", "", map[string]string{"tvmaze": "7"}),
			[]store.SeriesRef{ref("other", tv.RefKindTheTVDB, "1"), ref("tvmaze", tv.RefKindTheTVDB, "2"), ref("tvmaze", tv.RefKindIMDB, "tt3")},
			ExternalIDs{"tt3", "2"}},
		{"misshapen", series("tvmaze", "<b>", map[string]string{"thetvdb": "../x"}),
			[]store.SeriesRef{ref("tvmaze", tv.RefKindTheTVDB, "12a"), ref("tvmaze", tv.RefKindIMDB, "nm123")}, ExternalIDs{}},
		{"none", series("tvmaze", "", nil), nil, ExternalIDs{}},
	} {
		if got := externalIDs(c.s, c.refs); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}
