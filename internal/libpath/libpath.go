// Package libpath says where things are in the library on disk, and decides when a path the
// database recorded may be deleted.
//
// The library is misc.tvdir, plus the directory of any series whose path is absolute, since
// a series can live outside it (on a mount of its own, say). Paths the database records are
// only as trustworthy as the database: a copy made for testing records paths in the real
// library, and a configuration pointed somewhere else makes them foreign. So nothing is
// deleted on a recorded path's say-so alone. It has to resolve, every link followed, to
// somewhere inside the library, and be a regular file of the kind expected.
package libpath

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
	"go.urandom.ca/stagehand/internal/naming"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// SeriesDir is a series' directory, absolute: its path, under misc.tvdir unless the path is
// absolute already.
func SeriesDir(cfg config.Root, s *tv.Series) string {
	if filepath.IsAbs(s.Path) {
		return s.Path
	}
	return filepath.Join(cfg.Misc.TVDir, s.Path)
}

// FilePath is where a file holding eps is filed, absolute: under the series' directory
// seriesDir, named by namer from a release with the given name and extension (without the
// dot).
func FilePath(namer *naming.Namer, seriesDir string, s *tv.Series, eps []*tv.Episode, ext, release string) (string, error) {
	rel, err := namer.Path(naming.Request{Show: s.Name, Identifier: s.Identifier, Episodes: eps, Ext: ext,
		Release: release})
	if err != nil {
		return "", err
	}
	return filepath.Join(seriesDir, rel), nil
}

// Preview is FilePath with the naming settings and TV folder in cfg, for showing a name before
// there's a file.
func Preview(cfg config.Root, s *tv.Series, eps []*tv.Episode, ext, release string) (string, error) {
	namer, err := naming.Compile(cfg.Naming.Format())
	if err != nil {
		return "", err
	}
	return FilePath(namer, SeriesDir(cfg, s), s, eps, ext, release)
}

// Roots are the directories a recorded partial download may legitimately be in, whichever
// series it belongs to: misc.tvdir, and the directory of each series whose path is absolute,
// since its partials live beside its files. A series whose path is relative is inside
// misc.tvdir by construction.
func Roots(ctx context.Context, cfg config.Root, st store.Store) []string {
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

// SeriesRoots are the directories a file recorded for the series may be deleted in: misc.tvdir,
// and the series' own directory when its path is absolute and so may be outside it.
func SeriesRoots(cfg config.Root, s *tv.Series) []string {
	roots := []string{cfg.Misc.TVDir}
	if filepath.IsAbs(s.Path) {
		roots = append(roots, s.Path)
	}
	return roots
}

// Within reports whether path is strictly inside dir, lexically: no links are followed, and an
// empty dir holds nothing.
func Within(dir, path string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func withinAny(dirs []string, path string) bool {
	for _, d := range dirs {
		if Within(d, path) {
			return true
		}
	}
	return false
}

// resolveRoots makes roots absolute and follows their links, since the library may itself sit
// behind a link, which is fine. Empty roots are skipped, and so are roots that don't exist,
// since they hold nothing. Anything else that stops a root being resolved is an error: a root
// that can't be checked mustn't quietly drop out of the checking.
func resolveRoots(roots []string) (abs, real []string, err error) {
	for _, r := range roots {
		if r == "" {
			continue
		}
		a, err := filepath.Abs(r)
		if err != nil {
			return nil, nil, err
		}
		abs = append(abs, a)
		switch resolved, err := filepath.EvalSymlinks(a); {
		case err == nil:
			real = append(real, resolved)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, nil, err
		}
	}
	return abs, real, nil
}

// ErrNotOurPartial means a path the database recorded as a partial download was left alone,
// because deleting it wasn't clearly safe.
var ErrNotOurPartial = errors.New("not a partial download of ours")

// RemovePartial deletes a partial download whose path was read from the database, if it's
// safe to: a regular file (not a link, not a directory), named exactly as partials are named,
// that resolves, links followed, to somewhere inside one of roots (see Roots). Anything else
// is left exactly as it is, with a warning, and the error wraps ErrNotOurPartial, so callers
// can tell a refusal from a failure. A path that isn't there is fine and deletes nothing.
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
	_, real, err := resolveRoots(roots)
	if err != nil {
		return err
	}
	// Only the directory is resolved: the file itself was just seen not to be a link.
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	resolved := filepath.Join(dir, filepath.Base(path))
	if !withinAny(real, resolved) {
		return refusePartial(path, "it isn't inside the library")
	}
	if err := os.Remove(resolved); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func refusePartial(path, why string) error {
	log.Warn("not deleting a recorded partial download", "path", path, "why", why)
	return fmt.Errorf("%w: %s: %s", ErrNotOurPartial, path, why)
}

// Resolve resolves a file the database records for a series (relative to the series'
// directory) to the path it's at, refusing anything that isn't a regular file inside one of
// roots: a filename that climbs out of its series directory, a directory outside the roots, a
// link anywhere along the way that leads out of them, or a directory in the file's place. A
// file that's gone (or whose directory is) comes back missing. This is the one place that
// decides whether a recorded library file may be deleted.
func Resolve(seriesDir, filename string, roots ...string) (path string, missing bool, err error) {
	lexical := filepath.Join(seriesDir, filename)
	if !Within(seriesDir, lexical) {
		return "", false, errors.New("the recorded filename leads out of its series directory")
	}
	abs, real, err := resolveRoots(roots)
	if err != nil {
		return "", false, err
	}
	if len(abs) == 0 {
		return "", false, errors.New("misc.tvdir isn't set")
	}
	if !withinAny(abs, lexical) {
		return "", false, errors.New("it isn't inside misc.tvdir or the series' directory")
	}
	// What matters is that the file, every link followed, is still inside wherever the roots'
	// own links lead.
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
	if !withinAny(real, path) {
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
