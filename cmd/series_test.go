package cmd

import (
	"fmt"
	"testing"

	"go.urandom.ca/stagehand/internal/provider"
)

func TestMatchSeries(t *testing.T) {
	results := []provider.SeriesSummary{
		{ID: "uk", Names: []string{"The Office"}, Year: "2001"},
		{ID: "us", Names: []string{"The Office (US)"}, Year: "2005"},
		{ID: "old", Names: []string{"The Office (1995)"}, Year: "1995"},
		{ID: "undated", Names: []string{"The Office Hours"}},
	}
	ids := func(rs []provider.SeriesSummary) string {
		var out []string
		for _, r := range rs {
			out = append(out, r.ID)
		}
		return fmt.Sprint(out)
	}
	for _, tt := range []struct{ query, exact, candidates string }{
		// Two named exactly that, once a provider's own year suffix is set aside.
		{"The Office", "[uk old]", "[uk old]"},
		{"The Office (2001)", "[uk]", "[uk]"},
		// Nothing named exactly that from 2005, but the year still narrows the offer.
		{"The Office (2005)", "[]", "[us]"},
		// No year given and nothing exact: everything is offered, not just the undated.
		{"Office Space", "[]", "[uk us old undated]"},
	} {
		exact, candidates, _ := matchSeries(results, tt.query)
		if got := ids(exact); got != tt.exact {
			t.Errorf("%q: exact %s, want %s", tt.query, got, tt.exact)
		}
		if got := ids(candidates); got != tt.candidates {
			t.Errorf("%q: candidates %s, want %s", tt.query, got, tt.candidates)
		}
	}
}
