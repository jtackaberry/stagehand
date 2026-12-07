package manager

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// FileDeletion is one downloaded file that deleting episodes' files deletes, with every episode
// it holds. A multi-episode file holds several, and deleting it for one deletes it for all.
type FileDeletion struct {
	SeriesID int64  `json:"series_id"`
	Series   string `json:"series"`
	// Path is where the file is, absolute and with symlinks resolved.
	Path     string        `json:"path"`
	Episodes []*tv.Episode `json:"episodes"`
	// Missing says the file is already gone, so only the record of it is cleared.
	Missing bool `json:"missing,omitempty"`
	// dir is the series' directory, as a library update names it.
	dir string
}

// PlanDeleteFiles says what DeleteFiles would delete for the episodes, without deleting
// anything. Episodes with no file are left out, and with none left it fails with ErrInvalid.
// So does a recorded file that isn't safely inside the library, which DeleteFiles would refuse.
func (m *Manager) PlanDeleteFiles(ctx context.Context, episodeIDs []int64) ([]FileDeletion, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	cfg := m.config(ctx)
	// Keyed by series and filename, which is what makes two episodes one file.
	type fileKey struct {
		series   int64
		filename string
	}
	plans := map[fileKey]*FileDeletion{}
	var order []fileKey
	seriesEps := map[int64][]*tv.Episode{}
	for _, id := range episodeIDs {
		ep, err := st.Episode(ctx, id)
		if err != nil {
			return nil, err
		}
		if ep.Filename == "" {
			log.Debug("not deleting a file for an episode that has none", "episode_id", id)
			continue
		}
		key := fileKey{ep.SeriesID, ep.Filename}
		if plans[key] != nil {
			continue
		}
		s, err := st.Series(ctx, ep.SeriesID)
		if err != nil {
			return nil, err
		}
		dir := download.SeriesDir(cfg, s)
		path, missing, err := libraryFile(cfg.Misc.TVDir, dir, ep.Filename)
		if err != nil {
			log.Info("refusing to delete a file", "series", s.Name, "code", ep.Code(), "file", ep.Filename, "error", err)
			return nil, invalidf("not deleting %s: %v", filepath.Join(dir, ep.Filename), err)
		}
		if seriesEps[s.ID] == nil {
			if seriesEps[s.ID], err = st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID}); err != nil {
				return nil, err
			}
		}
		p := &FileDeletion{SeriesID: s.ID, Series: s.Name, Path: path, Missing: missing, dir: dir}
		// Every episode recorded in the file goes with it, asked for or not.
		for _, sib := range seriesEps[s.ID] {
			if sib.Filename == ep.Filename {
				p.Episodes = append(p.Episodes, sib)
			}
		}
		slices.SortFunc(p.Episodes, func(a, b *tv.Episode) int {
			return cmp.Or(cmp.Compare(a.Season, b.Season), cmp.Compare(a.Episode, b.Episode))
		})
		plans[key] = p
		order = append(order, key)
	}
	if len(order) == 0 {
		return nil, invalidf("none of the episodes has a downloaded file")
	}
	out := make([]FileDeletion, len(order))
	for i, k := range order {
		out[i] = *plans[k]
	}
	return out, nil
}

// DeleteFiles deletes the episodes' downloaded files and stops wanting the episodes, which
// become ignored. It returns what it deleted, as PlanDeleteFiles describes it, and deletes
// nothing at all if any file would be refused.
//
// A file holding several episodes is deleted for every one of them. A file already gone isn't
// an error: its record is cleared all the same. A replacement being downloaded for one of the
// episodes is stopped first, and its partial discarded, since with the file gone and the
// episode ignored there's nothing left for it to replace. Libraries (Kodi) are told which
// series directories changed, in the background.
func (m *Manager) DeleteFiles(ctx context.Context, episodeIDs []int64) ([]FileDeletion, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	plans, err := m.PlanDeleteFiles(ctx, episodeIDs)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, p := range plans {
		for _, ep := range p.Episodes {
			ids = append(ids, ep.ID)
		}
	}

	// Cancelled through their handles, which discards their partials. A download left running
	// could finish and file itself under the name just deleted.
	running := m.downloadsOf(ids)
	for _, h := range running {
		log.Info("stopping a download of an episode whose file is being deleted", "task", h.ID())
		h.Cancel()
	}
	m.waitForDownloads(ctx, ids)

	var done []FileDeletion
	var forget []int64
	var errs []error
	for _, p := range plans {
		if !p.Missing {
			if err := os.Remove(p.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Info("couldn't delete a downloaded file", "path", p.Path, "error", err)
				errs = append(errs, fmt.Errorf("deleting %s: %w", p.Path, err))
				continue
			}
			log.Info("deleted a downloaded file", "series", p.Series, "path", p.Path)
		} else {
			log.Info("a downloaded file was already gone, forgetting it", "series", p.Series, "path", p.Path)
		}
		done = append(done, p)
		for _, ep := range p.Episodes {
			forget = append(forget, ep.ID)
		}
	}
	if len(forget) > 0 {
		if err := st.ForgetFiles(ctx, forget, tv.StatusIgnore); err != nil {
			// The files are gone and the records say otherwise. A retry finds them missing
			// and clears the records then.
			return done, errors.Join(append(errs, err)...)
		}
		m.discardPartials(ctx, st, forget)
		if d := m.existingDownloader(); d != nil {
			// A download in another process stops at its next heartbeat.
			d.Recheck(forget)
		}
		m.publishEpisodes(ctx, forget)
		m.updateLibrariesFor(done)
	}
	return done, errors.Join(errs...)
}

// discardPartials deletes the partial downloads the episodes' candidates hold outside a claim,
// such as a replacement that was paused for another download, and forgets them. Nothing will
// resume them now the episodes aren't wanted.
func (m *Manager) discardPartials(ctx context.Context, st store.Store, episodeIDs []int64) {
	for _, id := range episodeIDs {
		cands, err := st.ListCandidates(ctx, id)
		if err != nil {
			log.Debug("not looking for partials to discard", "episode_id", id, "error", err)
			continue
		}
		for _, c := range cands {
			if c.TempPath == "" || c.Disposition == tv.DispositionActive {
				continue
			}
			// Only ever our own partials, as RemoveSeries is careful to be.
			if _, ok := tv.ParseTempName(filepath.Base(c.TempPath)); !ok {
				log.Info("not deleting a recorded partial that isn't named like one", "path", c.TempPath)
				continue
			}
			if err := os.Remove(c.TempPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Info("couldn't delete a partial download", "path", c.TempPath, "error", err)
				continue
			}
			if err := st.ForgetTempPath(ctx, c.TempPath); err != nil {
				log.Debug("couldn't forget a partial download", "path", c.TempPath, "error", err)
				continue
			}
			log.Info("discarded a partial download", "path", c.TempPath)
		}
	}
}

// updateLibrariesFor tells the media libraries which series directories lost files, in the
// background, since a library may take minutes to answer.
func (m *Manager) updateLibrariesFor(deleted []FileDeletion) {
	var dirs []string
	for _, p := range deleted {
		if !slices.Contains(dirs, p.dir) {
			dirs = append(dirs, p.dir)
		}
	}
	m.inBackground(func(ctx context.Context) {
		// Not cut short by the manager stopping, which a command does as soon as the files
		// are deleted. updateLibraries bounds each notifier, and Close bounds the wait.
		ctx = context.WithoutCancel(ctx)
		notifiers, err := m.Notifiers(ctx, "")
		if err != nil {
			log.Warn("some notifiers can't be used", "error", err)
		}
		// Deleting changes what the media centre should show at once, so a failure is worth
		// telling the user about: until its next scan, Kodi lists files that are gone.
		if err := updateLibraries(ctx, notifiers, dirs); err != nil {
			m.events.Publish(events.Event{Topic: events.TopicToast, Toast: &events.Toast{
				Type:        events.ToastWarning,
				Title:       "Couldn't tell Kodi about the deleted files",
				Description: "It still lists them until its next library scan. " + err.Error(),
			}})
		}
	})
}

// libraryFile resolves an episode's recorded file to the path it's at, refusing anything that
// isn't a regular file inside tvdir: a filename that climbs out of its series directory, a
// series directory outside the library, a symlink anywhere along the way that leads out of
// it, or a directory. A file that's gone (or whose directory is) comes back missing.
func libraryFile(tvdir, seriesDir, filename string) (path string, missing bool, err error) {
	if tvdir == "" {
		return "", false, errors.New("misc.tvdir isn't set")
	}
	lexical := filepath.Join(seriesDir, filename)
	if !within(seriesDir, lexical) {
		return "", false, errors.New("the recorded filename leads out of its series directory")
	}
	root, err := filepath.Abs(tvdir)
	if err != nil {
		return "", false, err
	}
	if !within(root, lexical) {
		return "", false, errors.New("it isn't inside misc.tvdir")
	}
	// The library itself may sit behind a symlink, which is fine. What matters is that the
	// file, every link followed, is still inside wherever that leads.
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	} else if errors.Is(err, fs.ErrNotExist) {
		return lexical, true, nil
	} else {
		return "", false, err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(lexical))
	if errors.Is(err, fs.ErrNotExist) {
		return lexical, true, nil
	}
	if err != nil {
		return "", false, err
	}
	path = filepath.Join(dir, filepath.Base(lexical))
	if !within(root, path) {
		return "", false, fmt.Errorf("it resolves to %s, outside misc.tvdir", path)
	}
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, true, nil
	}
	if err != nil {
		return "", false, err
	}
	// Stagehand only ever writes regular files, so anything else (a directory, a symlink, a
	// device) was put there by someone else and isn't ours to delete.
	if !fi.Mode().IsRegular() {
		return "", false, fmt.Errorf("%s isn't a regular file", path)
	}
	return path, false, nil
}

// within reports whether path is strictly inside dir, both cleaned and absolute or both
// relative to the same place.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
