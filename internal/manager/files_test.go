package manager

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.urandom.ca/stagehand/internal/tv"
)

// giveFile records filename as the episode's file, had, and writes it under the series'
// directory unless absent is set.
func (e *env) giveFile(ep int64, filename string, absent bool) string {
	e.t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite", e.m.config(ctx).Database.SQLite.Path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE episodes SET status = ?, filename = ?, file_size = 3 WHERE id = ?`,
		int(tv.StatusHave), filename, ep); err != nil {
		e.t.Fatal(err)
	}
	path := filepath.Join(e.tvdir, "Some_Show", filename)
	if !absent {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			e.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("mkv"), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
	return path
}

func (e *env) episode(id int64) *tv.Episode {
	e.t.Helper()
	ep, err := e.st.Episode(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return ep
}

// Episodes share a file when they're in one series under one filename. The same filename in
// another series is another file, and an episode alone in its file shares it with nobody.
func TestFileSharers(t *testing.T) {
	ep := func(id, series int64, episode int, filename string) *tv.Episode {
		return &tv.Episode{ID: id, SeriesID: series, Season: 1, Episode: episode, Filename: filename}
	}
	got := FileSharers([]*tv.Episode{
		ep(3, 1, 3, "s1/e2-4.mkv"), ep(1, 1, 1, "s1/e1.mkv"), ep(2, 1, 2, "s1/e2-4.mkv"),
		ep(4, 1, 4, "s1/e2-4.mkv"), ep(5, 2, 2, "s1/e2-4.mkv"), ep(6, 1, 6, ""), ep(7, 1, 7, ""),
	})
	ids := func(eps []*tv.Episode) []int64 {
		var out []int64
		for _, e := range eps {
			out = append(out, e.ID)
		}
		return out
	}
	for id, want := range map[int64][]int64{2: {3, 4}, 3: {2, 4}, 4: {2, 3}, 1: nil, 5: nil, 6: nil, 7: nil} {
		if g := ids(got[id]); !slices.Equal(g, want) {
			t.Errorf("episode %d shares with %v, want %v", id, g, want)
		}
	}
}

// Deleting one episode of a multi-episode file deletes the file for both, ignores both and
// forgets the file, and tells Kodi to rescan the series.
func TestDeleteFilesMultiEpisode(t *testing.T) {
	e := newEnv(t, 3, withKodi...)
	ctx := context.Background()
	path := e.giveFile(e.eps[0], "s1/Some_Show-s01e01-e02.mkv", false)
	e.giveFile(e.eps[1], "s1/Some_Show-s01e01-e02.mkv", false)
	other := e.giveFile(e.eps[2], "s1/Some_Show-s01e03.mkv", false)

	plan, err := e.m.PlanDeleteFiles(ctx, e.eps[:1])
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 1 || len(plan[0].Episodes) != 2 || plan[0].Missing {
		t.Fatalf("plan %+v, want one file holding two episodes", plan)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("planning touched the file: %v", err)
	}

	if _, err := e.m.DeleteFiles(ctx, e.eps[:1]); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file still there: %v", err)
	}
	for _, id := range e.eps[:2] {
		if ep := e.episode(id); ep.Status != tv.StatusIgnore || ep.Filename != "" || ep.File != nil {
			t.Errorf("episode %d: %s, file %q %+v, want ignored with no file", id, ep.Status, ep.Filename, ep.File)
		}
	}
	if _, err := os.Stat(other); err != nil || e.status(e.eps[2]) != tv.StatusHave {
		t.Errorf("the other episode's file was touched: %v, %s", err, e.status(e.eps[2]))
	}
	e.waitFor("a Kodi rescan", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return slices.ContainsFunc(e.kodi, func(c string) bool {
			return strings.HasPrefix(c, "VideoLibrary.Scan") && strings.Contains(c, "Some_Show")
		})
	})
}

// A file that's already gone isn't an error: the record is cleared and the episode ignored.
func TestDeleteFilesMissing(t *testing.T) {
	e := newEnv(t, 1)
	e.giveFile(e.eps[0], "s1/gone.mkv", true)
	got, err := e.m.DeleteFiles(context.Background(), e.eps)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].Missing {
		t.Errorf("deleted %+v, want the one file, missing", got)
	}
	if ep := e.episode(e.eps[0]); ep.Status != tv.StatusIgnore || ep.Filename != "" {
		t.Errorf("episode %s, file %q, want ignored with no file", ep.Status, ep.Filename)
	}
}

// A recorded file that leads outside the library, by a climbing filename or a symlinked
// directory, is refused, and nothing changes: not the file, and not any other episode asked
// for alongside.
func TestDeleteFilesRefusesOutsideLibrary(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.mkv")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(e *env) string{
		"climbing filename": func(e *env) string {
			rel, err := filepath.Rel(filepath.Join(e.tvdir, "Some_Show"), victim)
			if err != nil {
				t.Fatal(err)
			}
			return rel
		},
		"symlinked directory": func(e *env) string {
			if err := os.MkdirAll(filepath.Join(e.tvdir, "Some_Show"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(e.tvdir, "Some_Show", "s1")); err != nil {
				t.Fatal(err)
			}
			return "s1/victim.mkv"
		},
		"directory": func(e *env) string {
			if err := os.MkdirAll(filepath.Join(e.tvdir, "Some_Show", "s1", "dir.mkv"), 0o755); err != nil {
				t.Fatal(err)
			}
			return "s1/dir.mkv"
		},
	}
	for name, filename := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, 2)
			bad := filename(e)
			e.giveFile(e.eps[0], bad, true)
			fine := e.giveFile(e.eps[1], "s1/fine.mkv", false)
			if _, err := e.m.DeleteFiles(context.Background(), e.eps); !errors.Is(err, ErrInvalid) {
				t.Fatalf("DeleteFiles = %v, want ErrInvalid", err)
			}
			if _, err := os.Stat(victim); err != nil {
				t.Errorf("the file outside the library is gone: %v", err)
			}
			if _, err := os.Stat(fine); err != nil {
				t.Errorf("the other episode's file is gone: %v", err)
			}
			for _, id := range e.eps {
				if ep := e.episode(id); ep.Status != tv.StatusHave || ep.Filename == "" {
					t.Errorf("episode %d: %s, file %q, want it left alone", id, ep.Status, ep.Filename)
				}
			}
		})
	}
}
