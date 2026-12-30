package manager

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/settings"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// Changing misc.tvdir. Series paths are relative to it, so changing it moves where every
// series' files are looked for and new ones go, though nothing on disk moves. A partial
// download records its absolute path under the old directory, and resuming it would finish
// the file there, so the downloads under it are stopped and their partials discarded: while
// the old directory is still the one in effect when the change is made here, and naming the
// old directory as the root they may be deleted from when the change came from elsewhere. The
// episodes download again under the new directory.

// tvdirMove remembers a change to misc.tvdir this process has already dealt with, so the
// change resolving afterwards doesn't deal with it again.
type tvdirMove struct {
	mu       sync.Mutex
	from, to string
	// busy is held for a whole change, so two at once are one after the other.
	busy sync.Mutex
}

// changeTVDir changes misc.tvdir to dir by calling apply, which stores or removes the
// override: first checking the configuration it makes, then stopping the downloads under the
// current directory and discarding their partials, then applying.
func (m *Manager) changeTVDir(ctx context.Context, dir string, apply func() error) error {
	mv := &m.tvdirMove
	mv.busy.Lock()
	defer mv.busy.Unlock()
	from := m.config(ctx).Misc.TVDir
	if filepath.Clean(dir) == filepath.Clean(from) {
		return apply()
	}
	// Checked before anything is stopped, so a refusal stops nothing. Set checks again.
	def, _ := settings.Lookup("misc.tvdir")
	if err := def.Check(dir); err != nil {
		return &SettingError{Key: def.Key, Message: err.Error()}
	}
	if _, err := m.app.Settings.Candidate(ctx, map[string]string{"misc.tvdir": dir}); err != nil {
		return err
	}
	log.Info("changing the TV folder", "from", from, "to", dir)
	mv.mu.Lock()
	mv.from, mv.to = from, dir
	mv.mu.Unlock()
	err := m.moveLibrary(ctx, from, dir, apply)
	if err != nil {
		mv.mu.Lock()
		mv.from, mv.to = "", ""
		mv.mu.Unlock()
	}
	return err
}

// tvdirChanged deals with a change to misc.tvdir that has resolved, unless this process made
// it and dealt with it already.
func (m *Manager) tvdirChanged(ctx context.Context, from, to string) {
	mv := &m.tvdirMove
	mv.mu.Lock()
	done := mv.from == from && mv.to == to
	if done {
		mv.from, mv.to = "", ""
	}
	mv.mu.Unlock()
	if done {
		return
	}
	mv.busy.Lock()
	defer mv.busy.Unlock()
	log.Info("the TV folder changed", "from", from, "to", to)
	if err := m.moveLibrary(ctx, from, to, nil); err != nil {
		log.Warn("couldn't stop the downloads under the old TV folder", "error", err)
	}
}

// moveLibrary holds the queue, stops this process's downloads of series under from, discards
// every partial download under from that nothing is writing to, then calls apply (if set) and
// lets the queue start again.
func (m *Manager) moveLibrary(ctx context.Context, from, to string, apply func() error) error {
	st, err := m.store()
	if err != nil {
		if apply != nil {
			return apply()
		}
		return nil
	}
	release := m.queue.hold()
	defer func() {
		release()
		m.publishQueue()
	}()

	stopping := m.stopDownloadsUnderTVDir(ctx, st)
	if len(stopping) > 0 {
		log.Info("stopping downloads for the TV folder change", "downloads", len(stopping))
		if !m.waitForDownloads(ctx, stopping) {
			log.Warn("some downloads didn't stop in time for the TV folder change, leaving their partials", "episodes", stopping)
		}
	}
	m.discardPartialsUnder(ctx, st, from, to)
	if apply != nil {
		if err := apply(); err != nil {
			return err
		}
	}
	return nil
}

// stopDownloadsUnderTVDir stops the downloads running in this process of series whose
// directory is under misc.tvdir (a relative path), keeping their partials for
// discardPartialsUnder to find. It returns their episodes. A series with an absolute path
// stays where it is, and so does its download.
func (m *Manager) stopDownloadsUnderTVDir(ctx context.Context, st store.Store) []int64 {
	var stopping []int64
	for _, id := range m.queue.liveEpisodes() {
		ep, err := st.Episode(ctx, id)
		if err != nil {
			continue
		}
		s, err := st.Series(ctx, ep.SeriesID)
		if err != nil || filepath.IsAbs(s.Path) {
			continue
		}
		if m.queue.stop(id, download.ErrLibraryMoved) {
			stopping = append(stopping, id)
		}
	}
	if len(stopping) > 0 {
		m.publishQueue()
	}
	return stopping
}

// discardPartialsUnder deletes the partial downloads recorded under from (and not under to,
// should one directory be inside the other) and forgets them: those kept for resuming, and
// those of claims nobody is renewing (a process that died, or one paused on its way out),
// which are taken over and let go first. A claim another process is still renewing is left
// alone, and that download finishes under from.
func (m *Manager) discardPartialsUnder(ctx context.Context, st store.Store, from, to string) {
	under := func(p string) bool { return p != "" && within(from, p) && !within(to, p) }
	d, err := m.Downloader(ctx)
	if err != nil {
		log.Info("not discarding partial downloads", "error", err)
		return
	}
	before := time.Now().Add(-download.StaleAfter)
	claims, err := st.StaleClaims(ctx, before)
	if err != nil {
		log.Info("couldn't look for interrupted downloads under the old TV folder", "error", err)
	}
	for _, claim := range claims {
		c := claim.Primary()
		if !under(c.TempPath) {
			continue
		}
		if _, err := st.TakeOverClaim(ctx, c.ID, d.Owner(), before); err != nil {
			continue
		}
		// Kept, for the sweep below to delete with the rest.
		if err := st.ReleaseCandidate(ctx, c.ID, d.Owner(), store.Release{Disposition: tv.DispositionPending,
			Reason: "the TV folder changed", Refund: true, KeepTemp: true}); err != nil {
			log.Info("couldn't let go of an interrupted download", "candidate_id", c.ID, "error", err)
		}
	}
	paths, err := st.KeptPartials(ctx)
	if err != nil {
		log.Info("couldn't look for partial downloads under the old TV folder", "error", err)
		return
	}
	discarded := 0
	for _, p := range paths {
		if !under(p) {
			continue
		}
		// The old directory is named as the root explicitly: by now it may no longer be
		// misc.tvdir, which is what the deletion guard would otherwise insist on.
		if err := download.RemovePartial(p, from); err != nil {
			if !errors.Is(err, download.ErrNotOurPartial) {
				log.Info("couldn't delete a partial download", "path", p, "error", err)
			}
			continue
		}
		if err := st.ForgetTempPath(ctx, p); err != nil {
			log.Info("couldn't forget a partial download", "path", p, "error", err)
			continue
		}
		log.Debug("discarded a partial download under the old TV folder", "path", p)
		discarded++
	}
	if active := m.activeElsewhereUnder(ctx, st, d.Owner(), under); active > 0 {
		log.Info("downloads in another process carry on under the old TV folder", "downloads", active)
	}
	log.Info("discarded partial downloads under the old TV folder", "partials", discarded, "folder", from)
}

// activeElsewhereUnder counts the downloads other processes are running whose partials are
// where under says.
func (m *Manager) activeElsewhereUnder(ctx context.Context, st store.Store, owner string, under func(string) bool) int {
	items, err := st.Queue(ctx, m.config(ctx).Retrievers.MaxAttempts, time.Now().Add(-download.StaleAfter))
	if err != nil {
		return 0
	}
	n := 0
	for _, it := range items {
		if !it.Active || it.Resume || it.Owner == owner {
			continue
		}
		cands, err := st.ListCandidates(ctx, it.EpisodeID)
		if err != nil {
			continue
		}
		for _, c := range cands {
			if c.Disposition == tv.DispositionActive && under(c.TempPath) {
				n++
				break
			}
		}
	}
	return n
}

// within says whether path is inside dir, lexically.
func within(dir, path string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// TVDirImpact is what changing misc.tvdir affects, for the warning before it's changed.
type TVDirImpact struct {
	// Dir is misc.tvdir as it is.
	Dir string `json:"dir"`
	// Series are those whose folders are under it, and Files the downloaded files recorded
	// for them, which stay where they are and stop being found.
	Series int `json:"series"`
	Files  int `json:"files"`
	// Downloads are those running in this process that would stop and start over.
	Downloads int `json:"downloads"`
}

// TVDirImpact says what changing misc.tvdir now would affect. Files are counted from the
// database, not the disk.
func (m *Manager) TVDirImpact(ctx context.Context) (TVDirImpact, error) {
	out := TVDirImpact{Dir: m.config(ctx).Misc.TVDir}
	st, err := m.store()
	if err != nil {
		return out, err
	}
	all, err := st.ListSeries(ctx)
	if err != nil {
		return out, err
	}
	under := map[int64]bool{}
	for _, s := range all {
		if !filepath.IsAbs(s.Path) {
			under[s.ID] = true
		}
	}
	out.Series = len(under)
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{})
	if err != nil {
		return out, err
	}
	type file struct {
		series int64
		name   string
	}
	files := map[file]bool{}
	for _, ep := range eps {
		if ep.Filename != "" && under[ep.SeriesID] {
			files[file{ep.SeriesID, ep.Filename}] = true
		}
	}
	out.Files = len(files)
	for _, id := range m.queue.liveEpisodes() {
		if ep, err := st.Episode(ctx, id); err == nil && under[ep.SeriesID] {
			out.Downloads++
		}
	}
	return out, nil
}
