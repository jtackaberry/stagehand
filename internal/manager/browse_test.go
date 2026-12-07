package manager

import (
	"fmt"
	"strings"
	"testing"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/tv"
)

func summary(id, name string, refs ...string) provider.SeriesSummary {
	s := provider.SeriesSummary{ID: id, Names: []string{name}, Year: "2000"}
	if len(refs) > 0 {
		s.Refs = map[tv.RefKind]string{}
		for _, r := range refs {
			kind, value, _ := strings.Cut(r, "=")
			s.Refs[tv.RefKind(kind)] = value
		}
	}
	return s
}

// describe writes hits as "provider:id+provider:id" per row, in order.
func describe(hits []ProviderHit) string {
	var rows []string
	for _, h := range hits {
		var members []string
		for _, m := range h.Members {
			members = append(members, fmt.Sprintf("%s:%s", m.Provider, m.ID))
		}
		rows = append(rows, strings.Join(members, "+"))
	}
	return strings.Join(rows, " ")
}

// Results are one series when ids or IMDb ids say so, never when names do, and ambiguous data
// merges nothing. The preferred provider (first) leads, its results in its order.
func TestMergeHits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []ProviderResults
		want    string
	}{
		{"matched by the other provider's id", []ProviderResults{
			{"thetvdb", []provider.SeriesSummary{summary("121361", "Game of Thrones")}},
			{"tvmaze", []provider.SeriesSummary{summary("82", "Game of Thrones", "thetvdb=121361")}},
		}, "thetvdb:121361+tvmaze:82"},
		{"matched by the preferred provider's id in the other's refs", []ProviderResults{
			{"tvmaze", []provider.SeriesSummary{summary("82", "Game of Thrones")}},
			{"thetvdb", []provider.SeriesSummary{summary("121361", "Game of Thrones", "tvmaze=82")}},
		}, "tvmaze:82+thetvdb:121361"},
		{"matched by IMDb alone", []ProviderResults{
			{"thetvdb", []provider.SeriesSummary{summary("1", "Hell's Kitchen (US)", "imdb=tt0437005")}},
			{"tvmaze", []provider.SeriesSummary{summary("2", "Hell's Kitchen", "imdb=tt0437005")}},
		}, "thetvdb:1+tvmaze:2"},
		{"same name, no refs: separate", []ProviderResults{
			{"thetvdb", []provider.SeriesSummary{summary("1", "Hell's Kitchen")}},
			{"tvmaze", []provider.SeriesSummary{summary("2", "Hell's Kitchen")}},
		}, "thetvdb:1 tvmaze:2"},
		{"different series with different IMDb ids stay apart", []ProviderResults{
			{"thetvdb", []provider.SeriesSummary{summary("1", "Hell's Kitchen (UK)", "imdb=tt1"), summary("2", "Hell's Kitchen (US)", "imdb=tt2")}},
			{"tvmaze", []provider.SeriesSummary{summary("20", "Hell's Kitchen", "imdb=tt2"), summary("10", "Hell's Kitchen", "imdb=tt1")}},
		}, "thetvdb:1+tvmaze:10 thetvdb:2+tvmaze:20"},
		{"two of one provider in a group: unmerged", []ProviderResults{
			{"thetvdb", []provider.SeriesSummary{summary("5", "Show")}},
			{"tvmaze", []provider.SeriesSummary{summary("1", "Show A", "thetvdb=5"), summary("2", "Show B", "thetvdb=5")}},
		}, "thetvdb:5 tvmaze:1 tvmaze:2"},
		{"the preferred provider's order, then the others' alone", []ProviderResults{
			{"thetvdb", []provider.SeriesSummary{summary("1", "One"), summary("2", "Two"), summary("3", "Three")}},
			{"tvmaze", []provider.SeriesSummary{summary("30", "Only theirs"), summary("3", "Three", "thetvdb=3"), summary("1", "One", "thetvdb=1")}},
		}, "thetvdb:1+tvmaze:1 thetvdb:2 thetvdb:3+tvmaze:3 tvmaze:30"},
		{"one provider failed: the other's results stand alone", []ProviderResults{
			{"tvmaze", []provider.SeriesSummary{summary("1", "One", "thetvdb=9")}},
		}, "tvmaze:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := describe(MergeHits(tc.results)); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}
