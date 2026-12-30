package download

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"go.urandom.ca/stagehand/internal/libpath"
	"go.urandom.ca/stagehand/internal/log"
)

// removePartial deletes a recorded partial download if libpath.RemovePartial allows. A
// refusal has been logged already, and anything else is only logged: the callers have nothing
// more to do about a partial they can't delete.
func (d *Downloader) removePartial(ctx context.Context, path string) {
	if path == "" {
		return
	}
	roots := libpath.Roots(ctx, d.opts.Config(ctx), d.opts.Store)
	if err := libpath.RemovePartial(path, roots...); err != nil && !errors.Is(err, libpath.ErrNotOurPartial) {
		log.Info("couldn't delete a partial download", "path", path, "error", err)
	}
}

// removeLibraryFile deletes a file the database records inside a series' directory, if
// libpath.Resolve allows. A refusal is warned about and leaves the file. path is absolute, as
// a recorded destination is.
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
	p, missing, err := libpath.Resolve(j.seriesDir, filename, libpath.SeriesRoots(j.cfg, j.series)...)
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
