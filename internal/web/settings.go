package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/settings"
)

// The Settings page's endpoints. Saving and resetting take one setting at a time, named in the
// path, and answer with the setting as it now stands, or 422 with what's wrong with the value.
// The rest serve the page's dialogs and buttons: what changing misc.tvdir would affect, the
// stored settings as YAML, a naming preview of values not saved yet, and the test buttons.
//
// A secret's value only ever travels towards the server. Nothing here answers with one, except
// the YAML export when it's asked to include them, and nothing here logs one.

// settingValueField is the form field a save sends the value in.
const settingValueField = "value"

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
			value = strings.Join(vals, ",")
		}
	}
	log.Debug("setting from the web UI", "key", key)
	s, err := w.manager.SetSetting(r.Context(), key, value)
	if err != nil {
		settingFailed(rw, "Couldn't save the setting", err)
		return
	}
	writeJSON(rw, http.StatusOK, s)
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
	s, err := w.manager.ResetSetting(r.Context(), r.PathValue("key"))
	if err != nil {
		settingFailed(rw, "Couldn't reset the setting", err)
		return
	}
	writeJSON(rw, http.StatusOK, s)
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
// included only with secrets=1.
func (w *Web) handleSettingsExport(rw http.ResponseWriter, r *http.Request) {
	secrets := r.URL.Query().Get("secrets") == "1"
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
	if err != nil {
		settingFailed(rw, "Couldn't preview the naming", err)
		return
	}
	writeJSON(rw, http.StatusOK, namingPreview{Examples: examples})
}

// testResult is a test's answer when it went well.
type testResult struct {
	Message string `json:"message"`
}

// handleSettingsTest tests a notifier (kodi, email, web) or a login (easynews, thetvdb), with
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
			settingFailed(rw, "Test failed", err)
			return
		}
		actionError(rw, "Test failed", testFailure{err})
		return
	}
	writeJSON(rw, http.StatusOK, testResult{Message: msg})
}

// testFailure is a login or notification that failed when tested. That's the answer to the
// question asked rather than a fault of ours, so it answers 409 like a configuration problem
// rather than 500, with the failure as the message.
type testFailure struct{ err error }

func (e testFailure) Error() string        { return e.err.Error() }
func (e testFailure) Unwrap() error        { return e.err }
func (e testFailure) Is(target error) bool { return target == manager.ErrConfig }
