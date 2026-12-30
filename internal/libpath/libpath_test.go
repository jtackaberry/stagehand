package libpath

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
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

	// The library reached through a link of its own, as a mount often is.
	viaLink := filepath.Join(t.TempDir(), "tv")
	if err := os.Symlink(library, viaLink); err != nil {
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
		{"a partial in a library behind a link", func() string {
			write(filepath.Join(library, "Show", ".stagehand-10.part"))
			return filepath.Join(viaLink, "Show", ".stagehand-10.part")
		}, false, true},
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
