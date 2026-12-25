package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/tv"
)

// Raising retrievers.parallel from the Settings page starts another download straight away,
// without a restart.
func TestParallelChangeApplies(t *testing.T) {
	e := newEnv(t, 2)
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e1", hd, e.eps[0])
	e.offer("e2", hd, e.eps[1])
	e.mu.Lock()
	e.stall["/e1"], e.stall["/e2"] = true, true
	e.mu.Unlock()
	e.serveInBackground()
	e.waitFor("the first episode downloading", func() bool { return e.state(e.eps[0]) == QueueDownloading })
	if s := e.state(e.eps[1]); s != QueueWaiting {
		t.Fatalf("second episode %q, want waiting for the one slot", s)
	}

	if _, err := e.m.SetSetting(context.Background(), "retrievers.parallel", "2"); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the second episode downloading too", func() bool { return e.state(e.eps[1]) == QueueDownloading })
}

// A value the configuration refuses is a SettingError for its key, and isn't stored.
func TestSetSettingRefuses(t *testing.T) {
	e := newEnv(t, 0)
	ctx := context.Background()
	_, err := e.m.SetSetting(ctx, "misc.loglevel", "chatty")
	var se *SettingError
	if !errors.As(err, &se) || !errors.Is(err, ErrInvalid) || se.Key != "misc.loglevel" {
		t.Fatalf("SetSetting = %v, want a SettingError for misc.loglevel", err)
	}
	if _, err := e.m.SetSetting(ctx, "database.sqlite.path", "/tmp/x.db"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a database key = %v, want refused", err)
	}
	if got := e.m.config(ctx).Misc.LogLevel; got != "info" {
		t.Errorf("log level %q, want unchanged", got)
	}
}

// Changing misc.tvdir with a download running stops it and deletes its partial, which is under
// the old directory, and the episode downloads again under the new one.
func TestTVDirChangeStopsDownloads(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e1", hd, e.eps[0])
	e.mu.Lock()
	e.stall["/e1"] = true
	e.mu.Unlock()
	e.serveInBackground()
	var partial string
	e.waitFor("the download writing its partial", func() bool {
		cands, err := e.st.ListCandidates(ctx, e.eps[0])
		if err != nil || len(cands) == 0 || cands[0].TempPath == "" {
			return false
		}
		partial = cands[0].TempPath
		_, err = os.Stat(partial)
		return err == nil
	})
	if !strings.HasPrefix(partial, e.tvdir) {
		t.Fatalf("partial %s isn't under the TV folder %s", partial, e.tvdir)
	}

	moved := t.TempDir()
	if _, err := e.m.SetSetting(ctx, "misc.tvdir", moved); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Errorf("the partial under the old folder is still there (%v)", err)
	}
	e.waitFor("the download started again under the new folder", func() bool {
		cands, err := e.st.ListCandidates(ctx, e.eps[0])
		return err == nil && len(cands) > 0 && cands[0].Disposition == tv.DispositionActive &&
			strings.HasPrefix(cands[0].TempPath, moved)
	})
	if got := e.m.config(ctx).Misc.TVDir; got != moved {
		t.Errorf("misc.tvdir is %s, want %s", got, moved)
	}
	if _, err := e.m.SetSetting(ctx, "misc.tvdir", filepath.Join(moved, "missing")); !errors.Is(err, ErrInvalid) {
		t.Errorf("a folder that doesn't exist = %v, want refused", err)
	}
}

// A setting stored with the value it already has, and then taken away again, changes where its
// value comes from and nothing else. Pages showing the source still have to hear of both, or a
// page that wasn't the one to click keeps saying it's saved.
func TestSettingAnnouncedWhenOnlyItsSourceChanges(t *testing.T) {
	e := newEnv(t, 0)
	ctx := context.Background()
	cur, err := e.m.Setting(ctx, "misc.obsolete_days")
	if err != nil {
		t.Fatal(err)
	}
	sub := e.m.Events().Subscribe(16, events.TopicSettings)
	defer sub.Close()
	heard := func(what string) {
		t.Helper()
		select {
		case ev := <-sub.Events():
			if ev.Setting != "misc.obsolete_days" {
				t.Errorf("%s announced %q, want misc.obsolete_days", what, ev.Setting)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s wasn't announced", what)
		}
	}

	if _, err := e.m.SetSetting(ctx, "misc.obsolete_days", cur.Text); err != nil {
		t.Fatal(err)
	}
	heard("storing the value it already had")
	if _, err := e.m.ResetSetting(ctx, "misc.obsolete_days"); err != nil {
		t.Fatal(err)
	}
	heard("taking it away again")
}
