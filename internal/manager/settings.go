package manager

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/settings"
)

// The settings the web UI changes: reading them as the Settings page shows them, saving and
// resetting them one at a time, and acting on every change to them, whoever made it. A change
// is acted on when it's resolved, which for this process's own saves is at once, and for
// another process's (config set) when this one next refreshes its settings: within the
// settings cache's window, or sooner while a page is open, since a live page looks for other
// processes' writes every few seconds.

// redacted stands in for a secret in log lines and error messages.
const redacted = "<redacted>"

// Setting is one setting as the Settings page shows it.
type Setting struct {
	settings.Def
	// Value is the value in effect, typed as the configuration has it (a duration as text such
	// as 4h). It's nil for a secret.
	Value any `json:"value"`
	// Text is the value as a text field holds it and SetSetting takes it, empty for a secret.
	Text string `json:"text"`
	// IsSet says whether a secret has a value, which is all that's ever said about one.
	IsSet bool `json:"is_set"`
	// Source is where the value in effect came from.
	Source settings.Source `json:"source"`
	// Shadows is the source a stored value wins over, when the setting is also written in the
	// config file or the environment, and Shadowed is what that source says (nil for a
	// secret). Resetting brings it back.
	Shadows  settings.Source `json:"shadows,omitempty"`
	Shadowed any             `json:"shadowed,omitempty"`
	// Masked says a value is stored but a command-line flag of this process wins over it.
	Masked bool `json:"masked,omitempty"`
}

// SettingError is a value refused for a setting, with which setting it was refused for. It's
// an ErrInvalid. Key is empty when the refusal isn't about any one setting.
type SettingError struct {
	Key     string
	Message string
}

func (e *SettingError) Error() string {
	if e.Key == "" {
		return e.Message
	}
	return e.Key + ": " + e.Message
}

func (e *SettingError) Is(target error) bool { return target == ErrInvalid }

// ListSettings returns every setting the Settings page shows, in the order it shows them.
func (m *Manager) ListSettings(ctx context.Context) ([]Setting, error) {
	entries, err := m.app.Settings.Provenance(ctx)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]settings.Entry, len(entries))
	for _, e := range entries {
		byKey[e.Key] = e
	}
	cfg := m.config(ctx)
	// The configuration without stored values, which is what a stored value shadows.
	beneath := m.app.Config.Get()
	defs := settings.Registry()
	out := make([]Setting, len(defs))
	for i, def := range defs {
		out[i] = describeSetting(def, byKey[def.Key], cfg, beneath)
	}
	return out, nil
}

// Setting returns one of the settings the Settings page shows.
func (m *Manager) Setting(ctx context.Context, key string) (Setting, error) {
	all, err := m.ListSettings(ctx)
	if err != nil {
		return Setting{}, err
	}
	for _, s := range all {
		if strings.EqualFold(s.Key, key) {
			return s, nil
		}
	}
	return Setting{}, invalidf("%s isn't a setting the Settings page shows", key)
}

func describeSetting(def settings.Def, entry settings.Entry, cfg, beneath config.Root) Setting {
	s := Setting{Def: def, Source: entry.Source, Shadows: entry.Shadows, Masked: entry.Masked}
	if s.Source == "" {
		s.Source = settings.SourceDefault
	}
	v, _ := settings.Value(cfg, def.Key)
	if def.Secret {
		s.IsSet = settings.Text(v) != ""
	} else {
		s.Value, s.Text = settings.Plain(v), settings.Text(v)
	}
	if s.Shadows != "" && !def.Secret {
		if under, ok := settings.Value(beneath, def.Key); ok {
			s.Shadowed = settings.Plain(under)
		}
	}
	return s
}

// editable returns the registry's entry for a key the Settings page may change.
func editable(key string) (settings.Def, error) {
	def, ok := settings.Lookup(key)
	switch {
	case !ok:
		return def, &SettingError{Key: key, Message: "isn't a setting the Settings page changes"}
	case def.ReadOnly:
		return def, &SettingError{Key: def.Key, Message: "is only set in the config file, and takes a restart"}
	}
	return def, nil
}

// SetSetting stores a value for a setting, given as text the way config set takes it, and
// returns the setting as it now stands. The value is checked first, against the configuration
// it would make with everything else stored, so nothing the next startup would refuse is ever
// stored. A refusal is a SettingError.
//
// The change takes effect at once where it can (see applySettings). Changing misc.tvdir stops
// the downloads under the old directory and discards their partials first. A setting saying
// where a stored secret is sent can't be changed this way (see SetSettingWithSecret).
func (m *Manager) SetSetting(ctx context.Context, key, value string) (Setting, error) {
	return m.SetSettingWithSecret(ctx, key, value, "")
}

// SetSettingWithSecret is SetSetting for a setting that says where a secret is sent (a
// mail server, say, which is given the mail password), with the secret to send there.
//
// Anyone who can reach the web UI can save settings, so without this, pointing the mail server
// at a host of their own would hand them the stored password at the next notification, though
// the page never shows it. So a stored secret is only ever sent where it was sent when it was
// entered: a new destination is refused unless the secret comes with it, and the two are saved
// together. With no secret stored there's nothing to protect, and the destination saves alone.
//
// The secret is saved first. Should saving the destination then fail, the new secret is sent
// to the old destination, which is no worse than replacing it on its own.
func (m *Manager) SetSettingWithSecret(ctx context.Context, key, value, secret string) (Setting, error) {
	def, err := editable(key)
	if err != nil {
		return Setting{}, err
	}
	if secret != "" && def.DestinationOf == "" {
		return Setting{}, &SettingError{Key: def.Key, Message: "doesn't say where a secret is sent, so it takes none"}
	}
	if guarded(def) {
		m.credentials.Lock()
		defer m.credentials.Unlock()
	}
	if def.DestinationOf != "" {
		if err := checkDestination(m.config(ctx), def, value, secret != ""); err != nil {
			log.Info("refused a new destination for a stored secret without the secret", "key", def.Key)
			return Setting{}, err
		}
		if secret != "" {
			sdef, _ := settings.Lookup(def.DestinationOf)
			if err := m.app.Settings.Set(ctx, sdef.Key, secret); err != nil {
				return Setting{}, settingError(sdef, secret, err)
			}
			log.Info("setting changed", "key", sdef.Key, "value", redacted)
		}
	}
	if def.Key == "misc.tvdir" {
		err = m.changeTVDir(ctx, value, func() error { return m.app.Settings.Set(ctx, def.Key, value) })
	} else {
		err = m.app.Settings.Set(ctx, def.Key, value)
	}
	if err != nil {
		return Setting{}, settingError(def, value, err)
	}
	log.Info("setting changed", "key", def.Key, "value", logValue(def, value))
	return m.settled(ctx, def)
}

// guarded says whether a setting is a secret with a destination, or a secret's destination,
// whose saves are serialised (see Manager.credentials).
func guarded(def settings.Def) bool {
	if def.DestinationOf != "" {
		return true
	}
	_, ok := settings.DestinationFor(def.Key)
	return ok
}

// reenterMessage is the refusal of a new destination for a secret that didn't come with it,
// worded to follow the secret's label.
const reenterMessage = "has to be entered again when the server changes"

// checkDestination refuses value as the new destination def names, in the configuration cur,
// when a secret is stored for it and isn't given again. An unchanged destination needs nothing:
// how it's written (case, spaces around it) doesn't send the secret anywhere new.
func checkDestination(cur config.Root, def settings.Def, value string, secretGiven bool) error {
	if def.DestinationOf == "" || secretGiven {
		return nil
	}
	if stored, _ := settings.Value(cur, def.DestinationOf); settings.Text(stored) == "" {
		return nil
	}
	was, _ := settings.Value(cur, def.Key)
	if strings.EqualFold(strings.TrimSpace(settings.Text(was)), strings.TrimSpace(value)) {
		return nil
	}
	return &SettingError{Key: def.DestinationOf, Message: reenterMessage}
}

// ResetSetting removes the stored value for a setting, so the config file's, the
// environment's or the default applies again, and returns the setting as it now stands.
func (m *Manager) ResetSetting(ctx context.Context, key string) (Setting, error) {
	def, err := editable(key)
	if err != nil {
		return Setting{}, err
	}
	// A reset brings back the config file's value, the environment's or the default, all of
	// which the operator wrote, so a destination can be reset without the secret.
	if guarded(def) {
		m.credentials.Lock()
		defer m.credentials.Unlock()
	}
	unset := func() error { return m.app.Settings.Unset(ctx, def.Key) }
	if def.Key == "misc.tvdir" {
		err = m.changeTVDir(ctx, m.app.Config.Get().Misc.TVDir, unset)
	} else {
		err = unset()
	}
	if err != nil {
		return Setting{}, settingError(def, "", err)
	}
	log.Info("setting reset", "key", def.Key)
	return m.settled(ctx, def)
}

// settled reads a setting back after changing it. Reading resolves the change, which is what
// sets it to work at once rather than whenever something next reads the settings.
func (m *Manager) settled(ctx context.Context, def settings.Def) (Setting, error) {
	m.config(ctx)
	s, err := m.Setting(ctx, def.Key)
	if err == nil && s.Masked {
		log.Info("a command-line flag wins over the stored setting in this process", "key", def.Key)
	}
	return s, err
}

// settingError turns a refusal from the settings layer into a SettingError for the key it's
// about, worded to stand beside the field: without the "config:" and the key the field
// already names, and never containing a secret's value.
func settingError(def settings.Def, value string, err error) error {
	if !errors.Is(err, settings.ErrInvalid) {
		return err
	}
	key, msg := splitConfigError(err.Error())
	if key == "" {
		key = def.Key
	}
	if def.Secret && value != "" {
		msg = strings.ReplaceAll(msg, value, redacted)
	}
	return &SettingError{Key: key, Message: msg}
}

// splitConfigError takes a validation message, "config: misc.loglevel: ...", apart into the
// key it names and the rest. A message that names no key comes back whole.
func splitConfigError(msg string) (key, rest string) {
	msg = strings.TrimPrefix(msg, "config: ")
	if k, r, ok := strings.Cut(msg, ": "); ok && !strings.ContainsAny(k, " \t") && strings.Contains(k, ".") {
		return strings.ToLower(k), r
	}
	return "", msg
}

func logValue(def settings.Def, value string) string {
	if def.Secret {
		return redacted
	}
	return value
}

// ExportSettings returns the stored settings as a config file fragment, leaving secrets out
// unless secrets is set.
func (m *Manager) ExportSettings(ctx context.Context, secrets bool) (string, error) {
	return m.app.Settings.Export(ctx, secrets)
}

// candidate is the configuration as it would be with values saved, for trying them out. Only
// settings the Settings page changes may be given, and a configuration that doesn't hold up is
// a SettingError.
func (m *Manager) candidate(ctx context.Context, values map[string]string) (config.Root, error) {
	clean := make(map[string]string, len(values))
	var def settings.Def
	for key, val := range values {
		d, err := editable(key)
		if err != nil {
			return config.Root{}, err
		}
		if err := d.Check(val); err != nil {
			return config.Root{}, &SettingError{Key: d.Key, Message: err.Error()}
		}
		clean[d.Key], def = val, d
	}
	// A test with a new destination would send the stored secret there, which a save refuses
	// for the same reason (see SetSettingWithSecret).
	cur := m.config(ctx)
	for key, val := range clean {
		d, _ := settings.Lookup(key)
		if err := checkDestination(cur, d, val, clean[d.DestinationOf] != ""); err != nil {
			log.Info("refused to try a new destination for a stored secret without the secret", "key", key)
			return config.Root{}, err
		}
	}
	cfg, err := m.app.Settings.Candidate(ctx, clean)
	if err != nil {
		if len(clean) == 1 {
			return cfg, settingError(def, clean[def.Key], err)
		}
		// Which value is at fault is named by the message, if it names one. None of the
		// values is shown, whatever it was.
		key, msg := splitConfigError(err.Error())
		for k, v := range clean {
			if d, _ := settings.Lookup(k); d.Secret && v != "" {
				msg = strings.ReplaceAll(msg, v, redacted)
			}
		}
		if errors.Is(err, settings.ErrInvalid) {
			return cfg, &SettingError{Key: key, Message: msg}
		}
		return cfg, err
	}
	return cfg, nil
}

// observeSettings hears every change the settings layer resolves, and applies it. It's called
// on whatever goroutine's read noticed the change, which may hold the manager's own locks
// (building the providers reads the settings, say), so nothing it does waits on a lock or on
// anything slow: what has to wait runs in the background.
func (m *Manager) observeSettings(old, new config.Root) {
	m.applySettings(m.ctx, old, new)
}

// applySettings puts a change to the settings to work in this process. Most settings need
// nothing, being read whenever they're used: credentials and notifiers per use, the queue's
// limits and the schedule's hours on the next look, which a poke brings forward. What's built
// once and kept (the providers, and the library, which holds the language and the separator)
// is marked stale, to be built again on next use. A change to misc.tvdir stops the downloads
// under the old directory and discards their partials, in the background.
func (m *Manager) applySettings(ctx context.Context, old, new config.Root) {
	var changed []string
	for _, def := range settings.Registry() {
		a, _ := settings.Value(old, def.Key)
		b, _ := settings.Value(new, def.Key)
		if !reflect.DeepEqual(a, b) {
			changed = append(changed, def.Key)
		}
	}
	log.Debug("applying changed settings", "keys", changed)

	if l := loggingOf(new); l != loggingOf(old) {
		// Said before it takes effect, so lowering the level doesn't hide its own news.
		log.Info("logging changing", "loglevel", new.Misc.LogLevel, "file", l.file, "logbuffer", l.buffer)
		m.app.ApplyLogging(ctx)
	}
	if !slices.Equal(old.Searchers.Hours, new.Searchers.Hours) {
		// The loop schedules from the hours each time it looks.
		poke(m.loop.wake)
	}
	if old.Retrievers.Parallel != new.Retrievers.Parallel || old.Retrievers.MaxAttempts != new.Retrievers.MaxAttempts {
		// The queue processor takes its slots and attempt limit from each look, so this
		// starts or pauses downloads to fit.
		log.Debug("download limits changed", "parallel", new.Retrievers.Parallel, "max_attempts", new.Retrievers.MaxAttempts)
		poke(m.queue.wake)
		m.publishQueue()
	}
	if !slices.Equal(old.Providers.Enabled, new.Providers.Enabled) || old.Providers.TheTVDB != new.Providers.TheTVDB ||
		old.Misc.Language != new.Misc.Language || old.Naming.Separator != new.Naming.Separator {
		// Marked rather than dropped here, since the read that noticed the change may be
		// building them, under the lock dropping them would take.
		m.stale.Store(true)
		log.Debug("providers and library will be rebuilt for the changed settings")
	}
	if from, to := old.Misc.TVDir, new.Misc.TVDir; from != to && ctx.Err() == nil {
		m.inBackground(func(ctx context.Context) { m.tvdirChanged(ctx, from, to) })
	}
}

// observeStoredSettings announces each stored setting that was added, removed or changed, so
// pages showing it re-render. That's every setting whose value changed, and also one stored
// with the value it already had, or taken away again: its value is as it was, but not where
// the value comes from. The value is never in the event.
func (m *Manager) observeStoredSettings(keys []string) {
	for _, key := range keys {
		m.events.Publish(events.Event{Topic: events.TopicSettings, Setting: key})
	}
}
