package manager

import (
	"context"
	"path/filepath"
	"slices"

	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/settings"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// NamingExample is one episode, or one multi-episode file, named by the naming settings.
type NamingExample struct {
	// Kind says what the example shows: single, multi (a multi-episode file) or date (a
	// series named by air date). Example is set when the library has nothing to show, and the
	// episode is made up.
	Kind    string   `json:"kind"`
	Example bool     `json:"example,omitempty"`
	Series  string   `json:"series"`
	Codes   []string `json:"codes"`
	Path    string   `json:"path"`
}

// PreviewNaming names a few episodes from the library with the naming settings as they'd be
// with values saved (unsaved naming.* values, as text): a single episode, a multi-episode file
// and an episode of a series named by date, whichever the library has. Invalid templates fail
// with a SettingError naming the template at fault.
func (m *Manager) PreviewNaming(ctx context.Context, values map[string]string) ([]NamingExample, error) {
	for key := range values {
		if def, ok := settings.Lookup(key); !ok || def.Group != settings.GroupNaming {
			return nil, &SettingError{Key: key, Message: "isn't a naming setting"}
		}
	}
	cfg, err := m.candidate(ctx, values)
	if err != nil {
		return nil, err
	}
	var examples []namingCase
	if st, err := m.store(); err == nil {
		examples, err = namingCases(ctx, st)
		if err != nil {
			return nil, err
		}
	}
	if len(examples) == 0 {
		examples = madeUpNamingCases()
	}
	out := make([]NamingExample, 0, len(examples))
	for _, ex := range examples {
		path, err := download.LibraryPath(cfg, ex.series, ex.episodes, "mkv", ex.release)
		if err != nil {
			return nil, &SettingError{Message: err.Error()}
		}
		codes := make([]string, len(ex.episodes))
		for i, e := range ex.episodes {
			codes[i] = e.Code()
		}
		out = append(out, NamingExample{Kind: ex.kind, Example: ex.madeUp, Series: ex.series.Name, Codes: codes, Path: path})
	}
	return out, nil
}

type namingCase struct {
	kind     string
	madeUp   bool
	series   *tv.Series
	episodes []*tv.Episode
	release  string
}

// namingCases picks the episodes to preview naming with from the library: the most recent
// episode with a file of a series named by code, the most recent file holding several
// episodes, and the most recent episode of a series named by date. Episodes with files come
// first because their names are the ones the user knows.
func namingCases(ctx context.Context, st store.Store) ([]namingCase, error) {
	all, err := st.ListSeries(ctx)
	if err != nil {
		return nil, err
	}
	series := make(map[int64]*tv.Series, len(all))
	for _, s := range all {
		series[s.ID] = s
	}
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{})
	if err != nil {
		return nil, err
	}
	// Later air dates win, and an episode with a file beats one without.
	better := func(a, b *tv.Episode) bool {
		if (a.Filename != "") != (b.Filename != "") {
			return a.Filename != ""
		}
		return a.Airdate > b.Airdate
	}
	var single, dated *tv.Episode
	type file struct {
		series int64
		name   string
	}
	files := map[file][]*tv.Episode{}
	for _, ep := range eps {
		s := series[ep.SeriesID]
		if s == nil || ep.Season == 0 || ep.Episode == 0 {
			continue
		}
		if s.Identifier == tv.IdentifierDate {
			if ep.Airdate != "" && (dated == nil || better(ep, dated)) {
				dated = ep
			}
			continue
		}
		if single == nil || better(ep, single) {
			single = ep
		}
		if ep.Filename != "" {
			k := file{ep.SeriesID, ep.Filename}
			files[k] = append(files[k], ep)
		}
	}
	var multi []*tv.Episode
	for _, group := range files {
		if len(group) < 2 {
			continue
		}
		slices.SortFunc(group, func(a, b *tv.Episode) int { return a.Episode - b.Episode })
		if multi == nil || group[0].Airdate > multi[0].Airdate {
			multi = group
		}
	}
	release := func(ep *tv.Episode) string {
		if ep.Filename != "" {
			return filepath.Base(ep.Filename)
		}
		return "release.mkv"
	}
	var out []namingCase
	if single != nil {
		out = append(out, namingCase{kind: "single", series: series[single.SeriesID], episodes: []*tv.Episode{single},
			release: release(single)})
	}
	if multi != nil {
		out = append(out, namingCase{kind: "multi", series: series[multi[0].SeriesID], episodes: multi,
			release: release(multi[0])})
	}
	if dated != nil {
		out = append(out, namingCase{kind: "date", series: series[dated.SeriesID], episodes: []*tv.Episode{dated},
			release: release(dated)})
	}
	return out, nil
}

// madeUpNamingCases are what the preview shows of an empty library.
func madeUpNamingCases() []namingCase {
	s := &tv.Series{Name: "Example Show", Path: "Example_Show", Identifier: tv.IdentifierEpcode}
	e1 := &tv.Episode{Season: 1, Episode: 1, Name: "Pilot", Airdate: "2024-01-08"}
	e2 := &tv.Episode{Season: 1, Episode: 2, Name: "The Second One", Airdate: "2024-01-15"}
	news := &tv.Series{Name: "Example News", Path: "Example_News", Identifier: tv.IdentifierDate}
	n := &tv.Episode{Season: 2024, Episode: 12, Name: "Episode 12", Airdate: "2024-03-21"}
	return []namingCase{
		{kind: "single", madeUp: true, series: s, episodes: []*tv.Episode{e1}, release: "release.mkv"},
		{kind: "multi", madeUp: true, series: s, episodes: []*tv.Episode{e1, e2}, release: "release.mkv"},
		{kind: "date", madeUp: true, series: news, episodes: []*tv.Episode{n}, release: "release.mkv"},
	}
}
