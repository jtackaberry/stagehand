package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/settings"
)

// The Settings page's endpoints. Saving and resetting take one setting at a time, named in the
// path, and answer with the setting as it now stands, or 422 with what's wrong with the value.
// The rest serve the page's dialogs and buttons: what changing misc.tvdir would affect, the
// stored settings as YAML, a naming preview of values not saved yet, and the test buttons.
//
// The page's requests (htmx sends HX-Request) are answered with HTML for it to put in place: the
// setting's field, the preview's examples, a test's result. Anything else gets JSON, which is
// what a script or curl wants. The statuses are the same either way.
//
// A secret's value only ever travels towards the server. Nothing here answers with one, except
// the YAML export when it's asked to include them, and nothing here logs one.

// requireSettings gates the Settings page and its endpoints behind web.settings.enabled.
// Direct browser visits to /settings get an HTML 403 page; API and HTMX calls get plain text.
func (w *Web) requireSettings(next http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if w.settings.Enabled {
			next(rw, r)
			return
		}
		if r.URL.Path == "/settings" && !fromPage(r) {
			w.render(rw, r, http.StatusForbidden, settingsDisabledPage())
			return
		}
		http.Error(rw, "web settings are disabled (web.settings.enabled)", http.StatusForbidden)
	}
}

// settingValueField is the form field a save sends the value in.
const settingValueField = "value"

// settingSecretField is the form field a save of a secret's destination (a mail server, say)
// sends the secret in, which has to come with a new destination when one is stored.
const settingSecretField = "secret"

// fromPage says whether the request is one the page made, which wants HTML back.
func fromPage(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }

// writeField answers with the field a setting is shown in, as it is in d, for the page to put
// in place of the one it has.
func (w *Web) writeField(rw http.ResponseWriter, r *http.Request, status int, key string, d *pageSettings) {
	ctx := withBase(r.Context(), w.base)
	fragment(rw)
	rw.WriteHeader(status)
	partial("#"+slotID(key), "innerMorph").Render(templ.WithChildren(ctx, settingContent(d, slotKey(key))), rw)
}

// answerPref answers a save or reset that ended in err (nil for success) for the setting
// key. The page gets its field, with the refusal beside it if the value was turned down.
// entered is what was sent, to show again.
func (w *Web) answerPref(rw http.ResponseWriter, r *http.Request, title, key string, entered []string, s manager.Setting, err error) {
	var se *manager.SettingError
	refused := errors.As(err, &se)
	if err != nil && !refused {
		actionError(rw, title, err)
		return
	}
	if !fromPage(r) {
		if refused {
			settingFailed(rw, title, err)
			return
		}
		writeJSON(rw, http.StatusOK, s)
		return
	}
	d, lerr := loadSettings(r.Context(), w.manager)
	if lerr != nil {
		actionError(rw, title, lerr)
		return
	}
	status := http.StatusOK
	if refused {
		status = http.StatusUnprocessableEntity
		d.refuse(key, entered, refusalText(key, se))
	}
	w.writeField(rw, r, status, key, d)
}

// refusalText is a refusal worded to stand beside the field it's shown at. When the value is
// refused for what another setting holds, that setting is named.
func refusalText(key string, se *manager.SettingError) string {
	if se.Key == "" || strings.EqualFold(se.Key, key) {
		return se.Message
	}
	if def, ok := settings.Lookup(se.Key); ok {
		return def.Label + " " + se.Message
	}
	return se.Key + " " + se.Message
}

// writeJSON answers with v as JSON.
func writeJSON(rw http.ResponseWriter, status int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(status)
	if err := json.NewEncoder(rw).Encode(v); err != nil {
		log.Debug("couldn't write a JSON response", "error", err)
	}
}

// settingRefusal is a 422's body: the setting the value was refused for, and why.
type settingRefusal struct {
	Key   string `json:"key,omitempty"`
	Error string `json:"error"`
}

// settingFailed answers a save, reset or preview that failed: 422 for a value refused, with
// which setting it was refused for, and anything else as any action's failure.
func settingFailed(rw http.ResponseWriter, title string, err error) {
	var se *manager.SettingError
	if errors.As(err, &se) {
		writeJSON(rw, http.StatusUnprocessableEntity, settingRefusal{Key: se.Key, Error: se.Message})
		return
	}
	actionError(rw, title, err)
}

func (w *Web) handleSettingsList(rw http.ResponseWriter, r *http.Request) {
	all, err := w.manager.ListSettings(r.Context())
	if err != nil {
		actionError(rw, "Couldn't read the settings", err)
		return
	}
	writeJSON(rw, http.StatusOK, all)
}

func (w *Web) handleSettingGet(rw http.ResponseWriter, r *http.Request) {
	s, err := w.manager.Setting(r.Context(), r.PathValue("key"))
	if err != nil {
		actionError(rw, "Couldn't read the setting", err)
		return
	}
	writeJSON(rw, http.StatusOK, s)
}

func (w *Web) handleSettingSet(rw http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		actionError(rw, "Couldn't save the setting", badRequestError{"couldn't read the form: " + err.Error()})
		return
	}
	if !r.PostForm.Has(settingValueField) {
		actionError(rw, "Couldn't save the setting", badRequestError{"no value given"})
		return
	}
	key := r.PathValue("key")
	// The last, since a switch sends a hidden false ahead of the checkbox's true. A list sends
	// one value per item, which is joined in the order sent.
	vals := r.PostForm[settingValueField]
	value := vals[len(vals)-1]
	if def, ok := settings.Lookup(key); ok {
		switch {
		case def.Kind == settings.KindChoiceList && def.Multiple:
			// Order doesn't mean anything here, so it's stored in the order the choices are
			// offered, and reads back the same however the boxes were ticked.
			value = strings.Join(inChoiceOrder(def, vals), ",")
		case def.Kind == settings.KindOrderedList || def.Kind == settings.KindAudio:
			// A list sends an empty value ahead of its boxes, so choosing none still says
			// which setting it's for.
			value = strings.Join(nonEmpty(vals), ",")
		}
	}
	log.Debug("setting from the web UI", "key", key, "with_secret", r.PostForm.Get(settingSecretField) != "")
	s, err := w.manager.SetSettingWithSecret(r.Context(), key, value, r.PostForm.Get(settingSecretField))
	w.answerPref(rw, r, "Couldn't save the setting", key, vals, s, err)
}

// inChoiceOrder sorts values into the order def offers them in, leaving any it doesn't offer at
// the end for the save to refuse.
func inChoiceOrder(def settings.Def, vals []string) []string {
	index := func(v string) int {
		for i, c := range def.Choices {
			if strings.EqualFold(c.Value, strings.TrimSpace(v)) {
				return i
			}
		}
		return len(def.Choices)
	}
	out := slices.Clone(vals)
	slices.SortStableFunc(out, func(a, b string) int { return index(a) - index(b) })
	return slices.DeleteFunc(out, func(v string) bool { return strings.TrimSpace(v) == "" })
}

func (w *Web) handleSettingReset(rw http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	s, err := w.manager.ResetSetting(r.Context(), key)
	w.answerPref(rw, r, "Couldn't reset the setting", key, nil, s, err)
}

func (w *Web) handleTVDirImpact(rw http.ResponseWriter, r *http.Request) {
	impact, err := w.manager.TVDirImpact(r.Context())
	if err != nil {
		actionError(rw, "Couldn't look at the TV folder", err)
		return
	}
	writeJSON(rw, http.StatusOK, impact)
}

// handleSettingsExport answers with the stored settings as a config file fragment, secrets
// included only with secrets=1 when web.settings.expose_secrets is enabled.
func (w *Web) handleSettingsExport(rw http.ResponseWriter, r *http.Request) {
	secrets := r.URL.Query().Get("secrets") == "1"
	if secrets && !w.settings.ExposeSecrets {
		http.Error(rw, "exposing secrets in the web UI is disabled (web.settings.expose_secrets)", http.StatusForbidden)
		return
	}
	out, err := w.manager.ExportSettings(r.Context(), secrets)
	if err != nil {
		actionError(rw, "Couldn't export the settings", err)
		return
	}
	log.Debug("settings exported", "secrets", secrets)
	rw.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	rw.Write([]byte(out))
}

// settingValues reads the unsaved values a preview or a test sends: each form field named for
// a setting, such as naming.episode_format=...
func settingValues(r *http.Request) (map[string]string, error) {
	if err := r.ParseForm(); err != nil {
		return nil, badRequestError{"couldn't read the form: " + err.Error()}
	}
	values := map[string]string{}
	for key, vals := range r.PostForm {
		if len(vals) > 0 {
			values[strings.ToLower(key)] = vals[len(vals)-1]
		}
	}
	return values, nil
}

// namingPreview is a preview's answer.
type namingPreview struct {
	Examples []manager.NamingExample `json:"examples"`
}

func (w *Web) handleNamingPreview(rw http.ResponseWriter, r *http.Request) {
	values, err := settingValues(r)
	if err != nil {
		actionError(rw, "Couldn't preview the naming", err)
		return
	}
	examples, err := w.manager.PreviewNaming(r.Context(), values)
	var se *manager.SettingError
	switch {
	case errors.As(err, &se) && fromPage(r):
		w.writePreviews(rw, r, http.StatusUnprocessableEntity, values, namingView{Err: se.Message, Broken: true}, se.Key)
	case err != nil:
		settingFailed(rw, "Couldn't preview the naming", err)
	case fromPage(r):
		w.writePreviews(rw, r, http.StatusOK, values, namingView{Examples: examples}, "")
	default:
		writeJSON(rw, http.StatusOK, namingPreview{Examples: examples})
	}
}

// writePreviews answers a preview for the page: the examples in the one place they're shown,
// and under each template field, what's wrong with its template, if anything. A field that
// isn't the one at fault is cleared, since its own template was found to work as far as the
// preview got.
func (w *Web) writePreviews(rw http.ResponseWriter, r *http.Request, status int, values map[string]string, n namingView, errKey string) {
	ctx := withBase(r.Context(), w.base)
	fragment(rw)
	rw.WriteHeader(status)
	partial("#"+namingExamplesID, "innerMorph").Render(templ.WithChildren(ctx, namingExamplesView(n)), rw)
	for key := range values {
		if def, ok := settings.Lookup(key); !ok || def.Kind != settings.KindTemplate {
			continue
		}
		msg := ""
		if errKey != "" && strings.EqualFold(key, errKey) {
			msg = n.Err
		}
		partial("#"+fieldID(key, "preview"), "innerMorph").Render(templ.WithChildren(ctx, templateError(msg)), rw)
	}
}

// testResult is a test's answer when it went well.
type testResult struct {
	Message string `json:"message"`
}

// handleSettingsTest tests a notifier (kodi, jellyfin, email, web) or a login (easynews, thetvdb), with
// any unsaved values the form sends in place of the saved ones. A failure answers as any
// action's does, with the reason as the body.
func (w *Web) handleSettingsTest(rw http.ResponseWriter, r *http.Request) {
	values, err := settingValues(r)
	if err != nil {
		actionError(rw, "Test failed", err)
		return
	}
	name := r.PathValue("name")
	var msg string
	switch name {
	case "easynews", "thetvdb":
		err = w.manager.TestLogin(r.Context(), name, values)
		msg = "Logged in"
	default:
		msg, err = w.manager.TestNotifier(r.Context(), name, values)
	}
	if err != nil {
		var se *manager.SettingError
		if errors.As(err, &se) {
			if fromPage(r) {
				w.writeTestResult(rw, r, http.StatusUnprocessableEntity, name, refusalText("", se), true)
				return
			}
			settingFailed(rw, "Test failed", err)
			return
		}
		actionError(rw, "Test failed", testFailure{err})
		return
	}
	if fromPage(r) {
		w.writeTestResult(rw, r, http.StatusOK, name, msg, false)
		return
	}
	writeJSON(rw, http.StatusOK, testResult{Message: msg})
}

// writeTestResult answers a test for the page: what it said, beside the button. A test that
// went wrong for a reason of its own (the login was refused, the host didn't answer) is shown
// as an error toast instead, like any action that fails.
func (w *Web) writeTestResult(rw http.ResponseWriter, r *http.Request, status int, name, text string, failed bool) {
	ctx := withBase(r.Context(), w.base)
	fragment(rw)
	rw.WriteHeader(status)
	partial("#test-"+name+"-result", "innerMorph").Render(templ.WithChildren(ctx, testResultView(text, failed)), rw)
}

// testFailure is a login or notification that failed when tested. That's the answer to the
// question asked rather than a fault of ours, so it answers 409 like a configuration problem
// rather than 500, with the failure as the message.
type testFailure struct{ err error }

func (e testFailure) Error() string        { return e.err.Error() }
func (e testFailure) Unwrap() error        { return e.err }
func (e testFailure) Is(target error) bool { return target == manager.ErrConfig }
