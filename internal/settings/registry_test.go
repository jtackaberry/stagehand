package settings_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/settings"
)

// Every setting the page can change has to be one config set can store and the configuration
// can read back as stored, or the page would offer a control that silently does nothing. And
// none of the database keys can be among them.
func TestRegistryKeysRoundTrip(t *testing.T) {
	ctx := context.Background()
	loader := config.New()
	if _, err := loader.Load(nil, nil); err != nil {
		t.Fatal(err)
	}
	defaults := loader.Get()
	dir := t.TempDir()
	for _, def := range settings.Registry() {
		t.Run(def.Key, func(t *testing.T) {
			if def.Secret != loader.IsSensitive(def.Key) {
				t.Errorf("secret is %t, but the configuration says sensitive is %t", def.Secret, loader.IsSensitive(def.Key))
			}
			if strings.HasPrefix(def.Key, "database.") && !def.ReadOnly {
				t.Fatal("a database key is editable")
			}
			if !loader.IsKnownKey(def.Key) {
				t.Fatal("not a configuration key")
			}
			if def.ReadOnly {
				return
			}
			// A value other than the default where there's an obvious one, so the read back
			// shows the stored value won.
			v, ok := settings.Value(defaults, def.Key)
			if !ok {
				t.Fatal("no field to read the value from")
			}
			text := settings.Text(v)
			switch def.Kind {
			case settings.KindSecret, settings.KindText:
				text = "changed"
			case settings.KindSwitch:
				text = map[string]string{"true": "off", "false": "on"}[text]
			case settings.KindNumber:
				text = "7"
			case settings.KindDuration:
				text = "30m"
			}
			if def.Key == "misc.tvdir" {
				text = dir
			}
			if def.Key == "notifiers.kodi.tvdir" {
				text = "/mnt/tv"
			}
			s := settings.New(loader, newStore(nil), 0)
			if err := s.Set(ctx, def.Key, text); err != nil {
				t.Fatalf("Set(%q): %v", text, err)
			}
			got, _ := settings.Value(s.Config(ctx), def.Key)
			if settings.Text(got) != text && !(def.Kind == settings.KindSwitch) {
				t.Errorf("read back %q, want %q", settings.Text(got), text)
			}
			if def.Kind == settings.KindSwitch && settings.Text(got) == settings.Text(v) {
				t.Errorf("switch still %v after setting %q", got, text)
			}
		})
	}
}

// A value is judged against the configuration it would make with everything else stored, not
// with the config file alone: the next startup applies them all.
func TestSetValidatesAgainstStoredValues(t *testing.T) {
	ctx := context.Background()
	st := newStore(map[string]string{"scoring.sizes.1080p.max": "100"})
	s := newSettings(t, "", nil, st)

	// 150 is inside the built-in band, so the file alone would allow it. With the stored max
	// it's past the maximum.
	err := s.Set(ctx, "scoring.sizes.1080p.ideal", "150")
	if !errors.Is(err, settings.ErrInvalid) {
		t.Fatalf("Set = %v, want ErrInvalid", err)
	}
	if st.writes != 0 {
		t.Error("stored a value that makes the configuration invalid")
	}
	if err := s.Set(ctx, "scoring.sizes.1080p.ideal", "90"); err != nil {
		t.Errorf("refused a value that fits: %v", err)
	}
}

// The export is a config file fragment: pasted into a file, it resolves to what the stored
// values did. Secrets stay out of it unless asked for.
func TestExport(t *testing.T) {
	ctx := context.Background()
	stored := map[string]string{
		"searchers.hours":             "4, 16",
		"searchers.results_ttl":       "2h",
		"retrievers.parallel":         "3",
		"notifiers.web.enabled":       "off",
		"defaults.resolutions":        "HD,SD",
		"searchers.easynews.password": "hunter2",
	}
	s := newSettings(t, "", nil, newStore(stored))
	want := s.Config(ctx)

	without, err := s.Export(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(without, "hunter2") {
		t.Errorf("a secret is in the export:\n%s", without)
	}
	if !strings.Contains(without, "searchers.easynews.password is set") {
		t.Errorf("the export doesn't say a secret was left out:\n%s", without)
	}
	with, err := s.Export(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(with, "hunter2") {
		t.Errorf("asked for secrets, and the export has none:\n%s", with)
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(with), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := config.New()
	got, err := fresh.Load([]string{path}, nil)
	if err != nil {
		t.Fatalf("the export doesn't load as a config file: %v\n%s", err, with)
	}
	for key := range stored {
		a, _ := settings.Value(want, key)
		b, _ := settings.Value(got, key)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s: %v from the file, want %v as stored", key, b, a)
		}
	}
}
