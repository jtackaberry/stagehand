package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/settings"

	_ "modernc.org/sqlite"
)

// Every setting the registry says is editable has a place on the page, once, and the page names
// no setting the registry doesn't have. A key added to the registry and left off the page would
// otherwise be settable only from the command line, with nothing to say so.
func TestSettingsPageCoversRegistry(t *testing.T) {
	var onPage []string
	for _, key := range fieldKeys() {
		if key == rangeKey {
			onPage = append(onPage, rangeKeys...)
			continue
		}
		onPage = append(onPage, key)
	}
	seen := map[string]bool{}
	for _, key := range onPage {
		def, ok := settings.Lookup(key)
		switch {
		case !ok:
			t.Errorf("the page has %s, which isn't in the registry", key)
		case def.ReadOnly:
			t.Errorf("the page has %s as a field, but it's read-only", key)
		case seen[key]:
			t.Errorf("the page has %s twice", key)
		}
		seen[key] = true
	}
	ids := map[string]string{}
	for _, def := range settings.Registry() {
		if def.ReadOnly {
			continue
		}
		if !seen[def.Key] {
			t.Errorf("%s is editable but isn't on the page", def.Key)
		}
		// Ids are made from keys, so two keys must not make the same one.
		if other, dup := ids[fieldID(def.Key, "")]; dup {
			t.Errorf("%s and %s have the same element id", def.Key, other)
		}
		ids[fieldID(def.Key, "")] = def.Key
	}
}

// A setting's field is pushed again when a change touches it: its own key, or either of the two
// defaults for the pair shown together.
func TestSettingEventReachesItsField(t *testing.T) {
	for _, tc := range []struct {
		key, changed string
		want         bool
	}{
		{"retrievers.parallel", "retrievers.parallel", true},
		{"retrievers.parallel", "retrievers.max_attempts", false},
		{rangeKey, "defaults.dynamic_range", true},
		{rangeKey, "defaults.resolutions", true},
		{rangeKey, "misc.language", false},
		{"naming.episode_format", "naming.separator", false},
		{"misc.loglevel", "", true},
	} {
		if got := settingEvent(tc.key)(events.Event{Topic: events.TopicSettings, Setting: tc.changed}); got != tc.want {
			t.Errorf("a change to %q reaching %s = %v, want %v", tc.changed, tc.key, got, tc.want)
		}
	}
}

// settingsServer is the UI over a scratch database, for the requests the Settings page makes.
func settingsServer(t *testing.T, opts ...func(*Web)) http.Handler {
	t.Helper()
	ctx := context.Background()
	loader := config.New()
	if _, err := loader.Load(nil, []string{
		"database.sqlite.path=" + filepath.Join(t.TempDir(), "db.sqlite"),
		"misc.tvdir=" + t.TempDir(), "misc.logdir=", "searchers.enabled=",
	}); err != nil {
		t.Fatal(err)
	}
	a, err := app.Open(ctx, loader, app.Options{Migrate: true})
	if err != nil {
		t.Fatal(err)
	}
	m := manager.New(ctx, a, manager.Options{UserAgent: "test"})
	w := New(m, "")
	for _, opt := range opts {
		opt(w)
	}
	t.Cleanup(func() {
		w.Shutdown()
		m.Close(context.Background())
		a.Close()
	})
	mux := http.NewServeMux()
	w.Routes(mux)
	return mux
}

// post sends a form the way the page does (htmx marks its requests) or the way a script does.
func post(h http.Handler, path string, form url.Values, fromPage bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if fromPage {
		req.Header.Set("HX-Request", "true")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// The page's saves are answered with the setting's field, and 422 with the field showing what
// was typed and why it was refused. Anything else gets JSON with the same statuses.
func TestSavingASettingAnswersWithItsField(t *testing.T) {
	h := settingsServer(t)

	rec := post(h, "/settings/values/retrievers.parallel", url.Values{"value": {"3"}}, true)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `hx-target="#set-retrievers-parallel"`) ||
		!strings.Contains(body, `value="3"`) || !strings.Contains(body, "Saved in database") {
		t.Errorf("a saved value: status %d, body %s", rec.Code, body)
	}

	rec = post(h, "/settings/values/retrievers.parallel", url.Values{"value": {"lots"}}, true)
	body = rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, `value="lots"`) || !strings.Contains(body, `role="alert"`) {
		t.Errorf("a refused value: status %d, want 422 with the field showing %q and why; body %s", rec.Code, "lots", body)
	}

	rec = post(h, "/settings/values/retrievers.parallel", url.Values{"value": {"lots"}}, false)
	if rec.Code != http.StatusUnprocessableEntity || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Errorf("a refused value from a script: status %d, type %q, want 422 and JSON", rec.Code, rec.Header().Get("Content-Type"))
	}
}

// A list's empty first value (which makes a form with nothing checked still name its setting)
// mustn't leave a comma at the front of the stored list, and the order sent is the order kept.
func TestListsDropTheEmptyValue(t *testing.T) {
	h := settingsServer(t)
	rec := post(h, "/settings/values/providers.enabled", url.Values{"value": {"", "tvmaze", "thetvdb"}}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("saving the providers: status %d, body %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if i, j := strings.Index(body, `-item-tvmaze"`), strings.Index(body, `-item-thetvdb"`); i < 0 || j < 0 || i > j {
		t.Errorf("TVmaze was saved ahead of TheTVDB, but the field lists them the other way round")
	}
}

// A secret's value goes to the server and never comes back: not in the field that answers its
// save, and not in the page.
func TestSecretsNeverComeBack(t *testing.T) {
	h := settingsServer(t)
	const secret = "hunter2-sentinel"
	rec := post(h, "/settings/values/notifiers.kodi.password", url.Values{"value": {secret}}, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Saved in database") {
		t.Fatalf("saving the secret: status %d, body %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Errorf("the answer to saving a secret has it in it")
	}
	req := httptest.NewRequest("GET", "/settings", nil)
	page := httptest.NewRecorder()
	h.ServeHTTP(page, req)
	if page.Code != http.StatusOK || strings.Contains(page.Body.String(), secret) {
		t.Errorf("the Settings page: status %d, with the secret in it: %v", page.Code, strings.Contains(page.Body.String(), secret))
	}
	if !regexp.MustCompile(`notifiers-kodi-password"[\s\S]*?data-secret-state[^>]*>Configured<`).MatchString(page.Body.String()) {
		t.Errorf("the Settings page doesn't say the Kodi password is set")
	}
}

// Exposing secrets in YAML export is gated behind web.settings.expose_secrets, which defaults
// to off.
func TestSettingsExportSecretsGated(t *testing.T) {
	const secret = "hunter2-export-sentinel"

	t.Run("disabled by default", func(t *testing.T) {
		h := settingsServer(t)
		if rec := post(h, "/settings/values/notifiers.kodi.password", url.Values{"value": {secret}}, false); rec.Code != http.StatusOK {
			t.Fatalf("saving secret: status %d", rec.Code)
		}

		page := httptest.NewRecorder()
		h.ServeHTTP(page, httptest.NewRequest("GET", "/settings", nil))
		if strings.Contains(page.Body.String(), `id="export-secrets"`) {
			t.Errorf("Settings page renders Include secrets checkbox when expose_secrets is false")
		}

		// Plain export still works and omits the secret.
		plain := httptest.NewRecorder()
		h.ServeHTTP(plain, httptest.NewRequest("GET", "/settings/export", nil))
		if plain.Code != http.StatusOK || strings.Contains(plain.Body.String(), secret) {
			t.Errorf("plain export: status %d, leaked secret: %v", plain.Code, strings.Contains(plain.Body.String(), secret))
		}

		// secrets=1 is refused with 403 and never returns the secret.
		withSecrets := httptest.NewRecorder()
		h.ServeHTTP(withSecrets, httptest.NewRequest("GET", "/settings/export?secrets=1", nil))
		if withSecrets.Code != http.StatusForbidden || strings.Contains(withSecrets.Body.String(), secret) {
			t.Errorf("export with secrets=1: status %d (want 403), leaked secret: %v",
				withSecrets.Code, strings.Contains(withSecrets.Body.String(), secret))
		}
	})

	t.Run("enabled", func(t *testing.T) {
		h := settingsServer(t, func(w *Web) {
			w.WithSettings(config.WebSettings{Enabled: true, ExposeSecrets: true})
		})
		if rec := post(h, "/settings/values/notifiers.kodi.password", url.Values{"value": {secret}}, false); rec.Code != http.StatusOK {
			t.Fatalf("saving secret: status %d", rec.Code)
		}

		page := httptest.NewRecorder()
		h.ServeHTTP(page, httptest.NewRequest("GET", "/settings", nil))
		if !strings.Contains(page.Body.String(), `id="export-secrets"`) {
			t.Errorf("Settings page omits Include secrets checkbox when expose_secrets is true")
		}

		withSecrets := httptest.NewRecorder()
		h.ServeHTTP(withSecrets, httptest.NewRequest("GET", "/settings/export?secrets=1", nil))
		if withSecrets.Code != http.StatusOK || !strings.Contains(withSecrets.Body.String(), secret) {
			t.Errorf("export with secrets=1: status %d, contains secret: %v",
				withSecrets.Code, strings.Contains(withSecrets.Body.String(), secret))
		}
	})
}

// Turning web.settings.enabled off refuses /settings and every settings endpoint with 403,
// hides Settings from navigation, and leaves /library/add/defaults working.
func TestSettingsDisabled(t *testing.T) {
	h := settingsServer(t, func(w *Web) {
		w.WithSettings(config.WebSettings{Enabled: false, ExposeSecrets: true})
	})

	for _, tc := range []struct {
		method, path string
	}{
		{"GET", "/settings"},
		{"GET", "/settings/values"},
		{"GET", "/settings/values/retrievers.parallel"},
		{"POST", "/settings/values/retrievers.parallel"},
		{"POST", "/settings/values/retrievers.parallel/reset"},
		{"GET", "/settings/tvdir"},
		{"GET", "/settings/export"},
		{"GET", "/settings/export?secrets=1"},
		{"POST", "/settings/naming/preview"},
		{"POST", "/settings/test/web"},
		{"GET", "/events?page=/settings"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: status %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// Browser navigation to /settings gets an HTML 403 page without a Settings link in the nav.
	page := httptest.NewRecorder()
	h.ServeHTTP(page, httptest.NewRequest("GET", "/settings", nil))
	if !strings.HasPrefix(page.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(page.Body.String(), "web.settings.enabled") {
		t.Errorf("GET /settings: want HTML mentioning web.settings.enabled, got type %q", page.Header().Get("Content-Type"))
	}
	if strings.Contains(page.Body.String(), `href="/settings"`) {
		t.Errorf("nav still links to /settings when web settings are disabled")
	}

	// Add series "Make these my defaults" still works when web settings are disabled.
	rec := post(h, "/library/add/defaults", url.Values{"resolutions": {"HD"}, "dynamic_range": {"SDR"}}, true)
	if rec.Code != http.StatusOK {
		t.Errorf("POST /library/add/defaults: status %d, want 200; body %s", rec.Code, rec.Body.String())
	}
}
