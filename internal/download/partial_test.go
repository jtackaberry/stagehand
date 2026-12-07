package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// RemovePartial deletes only a regular file named like a partial that resolves inside a root,
// and says so when it refuses.
func TestRemovePartial(t *testing.T) {
	library, elsewhere := t.TempDir(), t.TempDir()
	write := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// A link inside the library whose target is outside it.
	if err := os.Symlink(elsewhere, filepath.Join(library, "link")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		make   func() string
		refuse bool
		gone   bool
	}{
		{"a partial in the library", func() string { return write(filepath.Join(library, "Show", "s1", ".stagehand-4.part")) }, false, true},
		{"a partial outside the library", func() string { return write(filepath.Join(elsewhere, ".stagehand-5.part")) }, true, false},
		{"a partial reached through a link out of the library", func() string {
			write(filepath.Join(elsewhere, ".stagehand-6.part"))
			return filepath.Join(library, "link", ".stagehand-6.part")
		}, true, false},
		{"a file not named like a partial", func() string { return write(filepath.Join(library, "Show", "s1", "Show-s01e01.mkv")) }, true, false},
		{"a partial that's a link", func() string {
			target := write(filepath.Join(elsewhere, "precious.mkv"))
			p := filepath.Join(library, "Show", ".stagehand-7.part")
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			return p
		}, true, false},
		{"a partial that's a directory", func() string {
			p := filepath.Join(library, "Show", ".stagehand-8.part")
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			return p
		}, true, false},
		{"a partial already gone", func() string { return filepath.Join(library, "Show", ".stagehand-9.part") }, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.make()
			err := RemovePartial(path, library)
			if refused := errors.Is(err, ErrNotOurPartial); refused != tc.refuse || (err != nil && !refused) {
				t.Fatalf("got %v, want refused=%t", err, tc.refuse)
			}
			if _, err := os.Lstat(path); os.IsNotExist(err) != tc.gone {
				t.Errorf("gone=%t, want %t", os.IsNotExist(err), tc.gone)
			}
		})
	}
}

// A database copied from another library records partials where this one doesn't live. Claiming
// a candidate abandons the partial it recorded, which mustn't delete a file there.
func TestClaimLeavesForeignPartialAlone(t *testing.T) {
	e := newEnv(t, 1)
	body := fixture(t, "hd-eng-fre.mkv")
	e.offer("hd", 10, body, e.eps[0])
	ctx := context.Background()

	// A claim made against another library, as a copied database holds.
	foreign := filepath.Join(t.TempDir(), "Some_Show", "s1")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	claim, err := e.st.ClaimCandidate(ctx, e.eps[0], store.ClaimOptions{Owner: "dead", Dir: foreign, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	stranger := claim.Primary().TempPath
	if err := os.WriteFile(stranger, body[:1000], 0o644); err != nil {
		t.Fatal(err)
	}
	// Paused, with the partial kept, as a download preempted for another leaves it. Not a
	// stale claim, which would be resumed in place instead.
	err = e.st.ReleaseCandidate(ctx, claim.Primary().ID, "dead", store.Release{
		Disposition: tv.DispositionPending, Refund: true, KeepTemp: true})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := e.d.Episode(ctx, Request{EpisodeID: e.eps[0]}); err != nil {
		t.Fatal(err)
	}
	if !exists(stranger) {
		t.Error("deleted a partial that isn't in this library")
	}
}

// A recorded library file goes only when it's inside misc.tvdir, or the series' own directory
// when that's elsewhere. A path recorded for another library, as a copied database holds, is
// left alone.
func TestRemoveRecordedFile(t *testing.T) {
	tvdir, elsewhere, foreign := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(dir string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "Show-s01e01.mkv")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := config.Root{}
	cfg.Misc.TVDir = tvdir
	d := &Downloader{}
	job := func(path string) *job {
		s := &tv.Series{Subscription: tv.Subscription{Path: path}}
		return &job{series: s, seriesDir: SeriesDir(cfg, s), cfg: cfg}
	}

	inLibrary := write(filepath.Join(tvdir, "Show", "s1"))
	d.removeLibraryFile(job("Show"), inLibrary)
	if exists(inLibrary) {
		t.Error("a file in the library wasn't deleted")
	}

	own := write(filepath.Join(elsewhere, "Show", "s1"))
	d.removeLibraryFile(job(filepath.Join(elsewhere, "Show")), own)
	if exists(own) {
		t.Error("a file in a series' own directory wasn't deleted")
	}

	// Recorded as an absolute destination in another library, for a series that lives here.
	stranger := write(filepath.Join(foreign, "Show", "s1"))
	d.removeLibraryFile(job("Show"), stranger)
	if !exists(stranger) {
		t.Error("deleted a file outside the library")
	}
	// And as a filename that climbs out of the series' directory.
	rel, err := filepath.Rel(filepath.Join(tvdir, "Show"), stranger)
	if err != nil {
		t.Fatal(err)
	}
	d.removeRecorded(job("Show"), rel)
	if !exists(stranger) {
		t.Error("deleted a file a recorded filename climbed to")
	}

	// A relative series path that climbs out of the library isn't the series' "own directory".
	climbing := write(filepath.Join(foreign, "Other", "s1"))
	relPath, err := filepath.Rel(tvdir, filepath.Join(foreign, "Other"))
	if err != nil {
		t.Fatal(err)
	}
	d.removeLibraryFile(job(relPath), climbing)
	if !exists(climbing) {
		t.Error("deleted a file in a series directory that climbs out of the library")
	}

	// A link inside the series' directory that leads out of the library.
	linked := write(filepath.Join(foreign, "Linked"))
	if err := os.MkdirAll(filepath.Join(tvdir, "Show2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(foreign, "Linked"), filepath.Join(tvdir, "Show2", "s1")); err != nil {
		t.Fatal(err)
	}
	d.removeRecorded(job("Show2"), filepath.Join("s1", "Show-s01e01.mkv"))
	if !exists(linked) {
		t.Error("deleted a file through a link out of the library")
	}
}
