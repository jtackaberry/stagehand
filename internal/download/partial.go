package download

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// ErrNotOurPartial means a path the database recorded as a partial download was left alone,
// because deleting it wasn't clearly safe.
var ErrNotOurPartial = errors.New("not a partial download of ours")

// RemovePartial deletes a partial download whose path was read from the database, if it's
// safe to. Anything else is left exactly as it is, with a warning, and the error wraps
// ErrNotOurPartial so callers can tell a refusal from a failure.
//
// A recorded path is only as trustworthy as the database it came from, and a database can
// outlive the library it described: a copy made for testing records paths in the real
// library, and a configuration pointed somewhere else makes those paths foreign. So a path
// is deleted only when it's a regular file (not a link, not a directory), named exactly as
// we name partials, and resolves, links followed, to somewhere inside one of roots: misc.tvdir
// or a series' own directory (see LibraryRoots). A path that isn't there is fine and deletes
// nothing.
func RemovePartial(path string, roots ...string) error {
	if path == "" {
		return nil
	}
	if _, ok := tv.ParseTempName(filepath.Base(path)); !ok {
		return refusePartial(path, "its name isn't a partial download's")
	}
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return refusePartial(path, "it isn't a regular file")
	}
	// Only the directory is resolved: the file itself was just seen not to be a link.
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	resolved := filepath.Join(dir, filepath.Base(path))
	for _, root := range roots {
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		// The library may itself sit behind a link, which is fine. A root that doesn't exist
		// holds nothing.
		resolvedRoot, err := filepath.EvalSymlinks(abs)
		if err != nil {
			continue
		}
		if inside(resolvedRoot, resolved) {
			if err := os.Remove(resolved); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			return nil
		}
	}
	return refusePartial(path, "it isn't inside the library")
}

func refusePartial(path, why string) error {
	log.Warn("not deleting a recorded partial download", "path", path, "why", why)
	return fmt.Errorf("%w: %s: %s", ErrNotOurPartial, path, why)
}

// inside reports whether path is strictly inside dir, both cleaned and absolute.
func inside(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// LibraryRoots are the directories a recorded partial download may legitimately be in, whichever
// series it belongs to: misc.tvdir, and the directory of each series whose path is absolute,
// since a series can live outside the library (on a mount of its own, say) and its partials
// live beside its files. A series whose path is relative is inside misc.tvdir by construction.
func LibraryRoots(ctx context.Context, cfg config.Root, st store.Store) []string {
	roots := []string{cfg.Misc.TVDir}
	all, err := st.ListSeries(ctx)
	if err != nil {
		// Without them, a partial of such a series is left alone. That's the safe way to fail.
		log.Debug("couldn't list series for the library's roots", "error", err)
		return roots
	}
	for _, s := range all {
		if filepath.IsAbs(s.Path) {
			roots = append(roots, s.Path)
		}
	}
	return roots
}

// removePartial deletes a recorded partial download if RemovePartial allows. A refusal has
// been logged already, and anything else is only logged: the callers have nothing more to do
// about a partial they can't delete.
func (d *Downloader) removePartial(ctx context.Context, path string) {
	if path == "" {
		return
	}
	roots := LibraryRoots(ctx, d.opts.Config(ctx), d.opts.Store)
	if err := RemovePartial(path, roots...); err != nil && !errors.Is(err, ErrNotOurPartial) {
		log.Info("couldn't delete a partial download", "path", path, "error", err)
	}
}

// SeriesRoots are the directories a file recorded for the series may be deleted in: misc.tvdir,
// and the series' own directory when its path is absolute and so may be outside it.
func SeriesRoots(cfg config.Root, s *tv.Series) []string {
	roots := []string{cfg.Misc.TVDir}
	if filepath.IsAbs(s.Path) {
		roots = append(roots, s.Path)
	}
	return roots
}

// LibraryFile resolves a file the database records for a series (relative to the series'
// directory) to the path it's at, refusing anything that isn't a regular file inside one of
// roots: a filename that climbs out of its series directory, a directory outside the roots, a
// link anywhere along the way that leads out of them, or a directory in the file's place. A file
// that's gone (or whose directory is) comes back missing. This is the one place that decides
// whether a recorded library file may be deleted.
func LibraryFile(seriesDir, filename string, roots ...string) (path string, missing bool, err error) {
	lexical := filepath.Join(seriesDir, filename)
	if !inside(seriesDir, lexical) {
		return "", false, errors.New("the recorded filename leads out of its series directory")
	}
	var abs []string
	for _, r := range roots {
		if r == "" {
			continue
		}
		a, err := filepath.Abs(r)
		if err != nil {
			return "", false, err
		}
		abs = append(abs, a)
	}
	if len(abs) == 0 {
		return "", false, errors.New("misc.tvdir isn't set")
	}
	if !insideAny(abs, lexical) {
		return "", false, errors.New("it isn't inside misc.tvdir or the series' directory")
	}
	// The library itself may sit behind a link, which is fine. What matters is that the file,
	// every link followed, is still inside wherever that leads.
	var real []string
	for _, a := range abs {
		if r, err := filepath.EvalSymlinks(a); err == nil {
			real = append(real, r)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		}
	}
	if len(real) == 0 {
		return lexical, true, nil
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(lexical))
	if errors.Is(err, fs.ErrNotExist) {
		return lexical, true, nil
	}
	if err != nil {
		return "", false, err
	}
	path = filepath.Join(dir, filepath.Base(lexical))
	if !insideAny(real, path) {
		return "", false, fmt.Errorf("it resolves to %s, outside the library", path)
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

func insideAny(dirs []string, path string) bool {
	for _, d := range dirs {
		if inside(d, path) {
			return true
		}
	}
	return false
}

// removeLibraryFile deletes a file the database records inside a series' directory, if
// LibraryFile allows. A refusal is warned about and leaves the file. path is absolute, as a
// recorded destination is.
func (d *Downloader) removeLibraryFile(j *job, path string) {
	rel, err := filepath.Rel(j.seriesDir, path)
	if err != nil {
		log.Warn("not deleting a recorded file", "path", path, "why", err)
		return
	}
	d.removeRecorded(j, rel)
}

// removeRecorded is removeLibraryFile for a filename relative to the series' directory.
func (d *Downloader) removeRecorded(j *job, filename string) {
	p, missing, err := LibraryFile(j.seriesDir, filename, SeriesRoots(j.cfg, j.series)...)
	if err != nil {
		log.Warn("not deleting a recorded file", "series", j.series.Name, "file", filename, "why", err)
		return
	}
	if missing {
		return
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Info("couldn't delete a file", "path", p, "error", err)
	}
}
