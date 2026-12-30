package manager

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/notify"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/settings"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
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

// Changing misc.tvdir. Series paths are relative to it, so changing it moves where every
// series' files are looked for and new ones go, though nothing on disk moves. A partial
// download records its absolute path under the old directory, and resuming it would finish
// the file there, so the downloads under it are stopped and their partials discarded: while
// the old directory is still the one in effect when the change is made here, and naming the
// old directory as the root they may be deleted from when the change came from elsewhere. The
// episodes download again under the new directory.

// tvdirMove remembers a change to misc.tvdir this process has already dealt with, so the
// change resolving afterwards doesn't deal with it again.
type tvdirMove struct {
	mu       sync.Mutex
	from, to string
	// busy is held for a whole change, so two at once are one after the other.
	busy sync.Mutex
}

// changeTVDir changes misc.tvdir to dir by calling apply, which stores or removes the
// override: first checking the configuration it makes, then stopping the downloads under the
// current directory and discarding their partials, then applying.
func (m *Manager) changeTVDir(ctx context.Context, dir string, apply func() error) error {
	mv := &m.tvdirMove
	mv.busy.Lock()
	defer mv.busy.Unlock()
	from := m.config(ctx).Misc.TVDir
	if filepath.Clean(dir) == filepath.Clean(from) {
		return apply()
	}
	// Checked before anything is stopped, so a refusal stops nothing. Set checks again.
	def, _ := settings.Lookup("misc.tvdir")
	if err := def.Check(dir); err != nil {
		return &SettingError{Key: def.Key, Message: err.Error()}
	}
	if _, err := m.app.Settings.Candidate(ctx, map[string]string{"misc.tvdir": dir}); err != nil {
		return err
	}
	log.Info("changing the TV folder", "from", from, "to", dir)
	mv.mu.Lock()
	mv.from, mv.to = from, dir
	mv.mu.Unlock()
	err := m.moveLibrary(ctx, from, dir, apply)
	if err != nil {
		mv.mu.Lock()
		mv.from, mv.to = "", ""
		mv.mu.Unlock()
	}
	return err
}

// tvdirChanged deals with a change to misc.tvdir that has resolved, unless this process made
// it and dealt with it already.
func (m *Manager) tvdirChanged(ctx context.Context, from, to string) {
	mv := &m.tvdirMove
	mv.mu.Lock()
	done := mv.from == from && mv.to == to
	if done {
		mv.from, mv.to = "", ""
	}
	mv.mu.Unlock()
	if done {
		return
	}
	mv.busy.Lock()
	defer mv.busy.Unlock()
	log.Info("the TV folder changed", "from", from, "to", to)
	if err := m.moveLibrary(ctx, from, to, nil); err != nil {
		log.Warn("couldn't stop the downloads under the old TV folder", "error", err)
	}
}

// stopWait bounds the wait for downloads to stop for a change of misc.tvdir. A download stops
// within a read, so this only matters for one stuck on a dead connection, and the change goes
// ahead without it: its partial is left where it is.
const stopWait = 30 * time.Second

// moveLibrary holds the queue, stops this process's downloads of series under from, discards
// every partial download under from that nothing is writing to, then calls apply (if set) and
// lets the queue start again.
func (m *Manager) moveLibrary(ctx context.Context, from, to string, apply func() error) error {
	st, err := m.store()
	if err != nil {
		if apply != nil {
			return apply()
		}
		return nil
	}
	q := m.queue
	q.mu.Lock()
	q.moving++
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.moving--
		q.mu.Unlock()
		poke(q.wake)
		m.publishQueue()
	}()

	stopping := m.stopDownloadsUnderTVDir(ctx, st)
	if len(stopping) > 0 {
		log.Info("stopping downloads for the TV folder change", "downloads", len(stopping))
		deadline := time.Now().Add(stopWait)
		for m.anyLive(stopping) && time.Now().Before(deadline) && ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
		}
		if m.anyLive(stopping) {
			log.Warn("some downloads didn't stop in time for the TV folder change, leaving their partials", "episodes", stopping)
		}
	}
	m.discardPartialsUnder(ctx, st, from, to)
	if apply != nil {
		if err := apply(); err != nil {
			return err
		}
	}
	return nil
}

// stopDownloadsUnderTVDir stops the downloads running in this process of series whose
// directory is under misc.tvdir (a relative path), keeping their partials for
// discardPartialsUnder to find. It returns their episodes. A series with an absolute path
// stays where it is, and so does its download.
func (m *Manager) stopDownloadsUnderTVDir(ctx context.Context, st store.Store) []int64 {
	q := m.queue
	q.mu.Lock()
	live := make(map[int64]*liveDownload, len(q.live))
	for id, l := range q.live {
		live[id] = l
	}
	q.mu.Unlock()
	var stopping []int64
	for id, l := range live {
		ep, err := st.Episode(ctx, id)
		if err != nil {
			continue
		}
		s, err := st.Series(ctx, ep.SeriesID)
		if err != nil || filepath.IsAbs(s.Path) {
			continue
		}
		q.mu.Lock()
		l.preempting = true
		q.mu.Unlock()
		l.preempt(download.ErrLibraryMoved)
		stopping = append(stopping, id)
	}
	if len(stopping) > 0 {
		m.publishQueue()
	}
	return stopping
}

// anyLive says whether any of the episodes is still downloading in this process.
func (m *Manager) anyLive(episodeIDs []int64) bool {
	q := m.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range episodeIDs {
		if q.live[id] != nil {
			return true
		}
	}
	return false
}

// discardPartialsUnder deletes the partial downloads recorded under from (and not under to,
// should one directory be inside the other) and forgets them: those kept for resuming, and
// those of claims nobody is renewing (a process that died, or one paused on its way out),
// which are taken over and let go first. A claim another process is still renewing is left
// alone, and that download finishes under from.
func (m *Manager) discardPartialsUnder(ctx context.Context, st store.Store, from, to string) {
	under := func(p string) bool { return p != "" && within(from, p) && !within(to, p) }
	d, err := m.Downloader(ctx)
	if err != nil {
		log.Info("not discarding partial downloads", "error", err)
		return
	}
	before := time.Now().Add(-download.StaleAfter)
	claims, err := st.StaleClaims(ctx, before)
	if err != nil {
		log.Info("couldn't look for interrupted downloads under the old TV folder", "error", err)
	}
	for _, claim := range claims {
		c := claim.Primary()
		if !under(c.TempPath) {
			continue
		}
		if _, err := st.TakeOverClaim(ctx, c.ID, d.Owner(), before); err != nil {
			continue
		}
		// Kept, for the sweep below to delete with the rest.
		if err := st.ReleaseCandidate(ctx, c.ID, d.Owner(), store.Release{Disposition: tv.DispositionPending,
			Reason: "the TV folder changed", Refund: true, KeepTemp: true}); err != nil {
			log.Info("couldn't let go of an interrupted download", "candidate_id", c.ID, "error", err)
		}
	}
	paths, err := st.KeptPartials(ctx)
	if err != nil {
		log.Info("couldn't look for partial downloads under the old TV folder", "error", err)
		return
	}
	discarded := 0
	for _, p := range paths {
		if !under(p) {
			continue
		}
		// The old directory is named as the root explicitly: by now it may no longer be
		// misc.tvdir, which is what the deletion guard would otherwise insist on.
		if err := download.RemovePartial(p, from); err != nil {
			if !errors.Is(err, download.ErrNotOurPartial) {
				log.Info("couldn't delete a partial download", "path", p, "error", err)
			}
			continue
		}
		if err := st.ForgetTempPath(ctx, p); err != nil {
			log.Info("couldn't forget a partial download", "path", p, "error", err)
			continue
		}
		log.Debug("discarded a partial download under the old TV folder", "path", p)
		discarded++
	}
	if active := m.activeElsewhereUnder(ctx, st, d.Owner(), under); active > 0 {
		log.Info("downloads in another process carry on under the old TV folder", "downloads", active)
	}
	log.Info("discarded partial downloads under the old TV folder", "partials", discarded, "folder", from)
}

// activeElsewhereUnder counts the downloads other processes are running whose partials are
// where under says.
func (m *Manager) activeElsewhereUnder(ctx context.Context, st store.Store, owner string, under func(string) bool) int {
	items, err := st.Queue(ctx, m.config(ctx).Retrievers.MaxAttempts, time.Now().Add(-download.StaleAfter))
	if err != nil {
		return 0
	}
	n := 0
	for _, it := range items {
		if !it.Active || it.Resume || it.Owner == owner {
			continue
		}
		cands, err := st.ListCandidates(ctx, it.EpisodeID)
		if err != nil {
			continue
		}
		for _, c := range cands {
			if c.Disposition == tv.DispositionActive && under(c.TempPath) {
				n++
				break
			}
		}
	}
	return n
}

// within says whether path is inside dir, lexically.
func within(dir, path string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// TVDirImpact is what changing misc.tvdir affects, for the warning before it's changed.
type TVDirImpact struct {
	// Dir is misc.tvdir as it is.
	Dir string `json:"dir"`
	// Series are those whose folders are under it, and Files the downloaded files recorded
	// for them, which stay where they are and stop being found.
	Series int `json:"series"`
	Files  int `json:"files"`
	// Downloads are those running in this process that would stop and start over.
	Downloads int `json:"downloads"`
}

// TVDirImpact says what changing misc.tvdir now would affect. Files are counted from the
// database, not the disk.
func (m *Manager) TVDirImpact(ctx context.Context) (TVDirImpact, error) {
	out := TVDirImpact{Dir: m.config(ctx).Misc.TVDir}
	st, err := m.store()
	if err != nil {
		return out, err
	}
	all, err := st.ListSeries(ctx)
	if err != nil {
		return out, err
	}
	under := map[int64]bool{}
	for _, s := range all {
		if !filepath.IsAbs(s.Path) {
			under[s.ID] = true
		}
	}
	out.Series = len(under)
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{})
	if err != nil {
		return out, err
	}
	type file struct {
		series int64
		name   string
	}
	files := map[file]bool{}
	for _, ep := range eps {
		if ep.Filename != "" && under[ep.SeriesID] {
			files[file{ep.SeriesID, ep.Filename}] = true
		}
	}
	out.Files = len(files)
	q := m.queue
	q.mu.Lock()
	ids := make([]int64, 0, len(q.live))
	for id := range q.live {
		ids = append(ids, id)
	}
	q.mu.Unlock()
	for _, id := range ids {
		if ep, err := st.Episode(ctx, id); err == nil && under[ep.SeriesID] {
			out.Downloads++
		}
	}
	return out, nil
}

// NamingExample is one episode, or one multi-episode file, named by the naming settings.
type NamingExample struct {
	// Kind says what the example shows: single, multi (a multi-episode file) or date (a
	// series named by air date). Example is set when the library has nothing to show, and the
	// episode is made up.
	Kind    string   `json:"kind"`
	Example bool     `json:"example,omitempty"`
	Series  string   `json:"series"`
	Codes   []string `json:"codes"`
	Path    string   `json:"path"`
}

// PreviewNaming names a few episodes from the library with the naming settings as they'd be
// with values saved (unsaved naming.* values, as text): a single episode, a multi-episode file
// and an episode of a series named by date, whichever the library has. Invalid templates fail
// with a SettingError naming the template at fault.
func (m *Manager) PreviewNaming(ctx context.Context, values map[string]string) ([]NamingExample, error) {
	for key := range values {
		if def, ok := settings.Lookup(key); !ok || def.Group != settings.GroupNaming {
			return nil, &SettingError{Key: key, Message: "isn't a naming setting"}
		}
	}
	cfg, err := m.candidate(ctx, values)
	if err != nil {
		return nil, err
	}
	var examples []namingCase
	if st, err := m.store(); err == nil {
		examples, err = namingCases(ctx, st)
		if err != nil {
			return nil, err
		}
	}
	if len(examples) == 0 {
		examples = madeUpNamingCases()
	}
	out := make([]NamingExample, 0, len(examples))
	for _, ex := range examples {
		path, err := download.LibraryPath(cfg, ex.series, ex.episodes, "mkv", ex.release)
		if err != nil {
			return nil, &SettingError{Message: err.Error()}
		}
		codes := make([]string, len(ex.episodes))
		for i, e := range ex.episodes {
			codes[i] = e.Code()
		}
		out = append(out, NamingExample{Kind: ex.kind, Example: ex.madeUp, Series: ex.series.Name, Codes: codes, Path: path})
	}
	return out, nil
}

type namingCase struct {
	kind     string
	madeUp   bool
	series   *tv.Series
	episodes []*tv.Episode
	release  string
}

// namingCases picks the episodes to preview naming with from the library: the most recent
// episode with a file of a series named by code, the most recent file holding several
// episodes, and the most recent episode of a series named by date. Episodes with files come
// first because their names are the ones the user knows.
func namingCases(ctx context.Context, st store.Store) ([]namingCase, error) {
	all, err := st.ListSeries(ctx)
	if err != nil {
		return nil, err
	}
	series := make(map[int64]*tv.Series, len(all))
	for _, s := range all {
		series[s.ID] = s
	}
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{})
	if err != nil {
		return nil, err
	}
	// Later air dates win, and an episode with a file beats one without.
	better := func(a, b *tv.Episode) bool {
		if (a.Filename != "") != (b.Filename != "") {
			return a.Filename != ""
		}
		return a.Airdate > b.Airdate
	}
	var single, dated *tv.Episode
	type file struct {
		series int64
		name   string
	}
	files := map[file][]*tv.Episode{}
	for _, ep := range eps {
		s := series[ep.SeriesID]
		if s == nil || ep.Season == 0 || ep.Episode == 0 {
			continue
		}
		if s.Identifier == tv.IdentifierDate {
			if ep.Airdate != "" && (dated == nil || better(ep, dated)) {
				dated = ep
			}
			continue
		}
		if single == nil || better(ep, single) {
			single = ep
		}
		if ep.Filename != "" {
			k := file{ep.SeriesID, ep.Filename}
			files[k] = append(files[k], ep)
		}
	}
	var multi []*tv.Episode
	for _, group := range files {
		if len(group) < 2 {
			continue
		}
		slices.SortFunc(group, func(a, b *tv.Episode) int { return a.Episode - b.Episode })
		if multi == nil || group[0].Airdate > multi[0].Airdate {
			multi = group
		}
	}
	release := func(ep *tv.Episode) string {
		if ep.Filename != "" {
			return filepath.Base(ep.Filename)
		}
		return "release.mkv"
	}
	var out []namingCase
	if single != nil {
		out = append(out, namingCase{kind: "single", series: series[single.SeriesID], episodes: []*tv.Episode{single},
			release: release(single)})
	}
	if multi != nil {
		out = append(out, namingCase{kind: "multi", series: series[multi[0].SeriesID], episodes: multi,
			release: release(multi[0])})
	}
	if dated != nil {
		out = append(out, namingCase{kind: "date", series: series[dated.SeriesID], episodes: []*tv.Episode{dated},
			release: release(dated)})
	}
	return out, nil
}

// madeUpNamingCases are what the preview shows of an empty library.
func madeUpNamingCases() []namingCase {
	s := &tv.Series{Name: "Example Show", Path: "Example_Show", Identifier: tv.IdentifierEpcode}
	e1 := &tv.Episode{Season: 1, Episode: 1, Name: "Pilot", Airdate: "2024-01-08"}
	e2 := &tv.Episode{Season: 1, Episode: 2, Name: "The Second One", Airdate: "2024-01-15"}
	news := &tv.Series{Name: "Example News", Path: "Example_News", Identifier: tv.IdentifierDate}
	n := &tv.Episode{Season: 2024, Episode: 12, Name: "Episode 12", Airdate: "2024-03-21"}
	return []namingCase{
		{kind: "single", madeUp: true, series: s, episodes: []*tv.Episode{e1}, release: "release.mkv"},
		{kind: "multi", madeUp: true, series: s, episodes: []*tv.Episode{e1, e2}, release: "release.mkv"},
		{kind: "date", madeUp: true, series: news, episodes: []*tv.Episode{n}, release: "release.mkv"},
	}
}

// testTimeout bounds a test of a notifier or a login. Kodi in the middle of a scan can take
// a while to answer, but someone is waiting on a button.
const testTimeout = 30 * time.Second

// TestNotifier sends a test notification through one notifier (kodi, jellyfin, email or web) with its
// settings as they'd be with values saved, such as a replacement password not saved yet. It
// needn't be enabled: the point is to try it before relying on it. Kodi is asked to show the
// notification even when notifiers.kodi.notify is off, since showing it is the test. It returns
// what was done.
func (m *Manager) TestNotifier(ctx context.Context, name string, values map[string]string) (string, error) {
	cfg, err := m.candidate(ctx, values)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	ev := notify.Event{Kind: notify.KindTest, Message: "Test notification from Stagehand at " + time.Now().Format("15:04")}
	var n notify.Notifier
	switch name {
	case notify.WebName:
		n = notify.NewWeb(m.events)
	case notify.KodiName:
		cfg.Notifiers.Kodi.Notify = true
		n, err = newKodi(cfg)
	case notify.JellyfinName:
		n, err = newJellyfin(cfg)
	case notify.EmailName:
		n, err = newEmail(cfg)
	default:
		return "", invalidf("%q isn't a notifier (want kodi, jellyfin, email or web)", name)
	}
	if err != nil {
		return "", configErrorf("%v", err)
	}
	log.Info("sending a test notification", "notifier", name)
	if err := n.Notify(ctx, ev); err != nil {
		log.Info("test notification failed", "notifier", name, "error", err)
		return "", err
	}
	if name == notify.JellyfinName {
		return "Jellyfin accepted the API key", nil
	}
	return "Sent a test notification", nil
}

// TestLogin checks that a service (easynews or thetvdb) accepts the credentials it would be
// given with values saved, such as a replacement password not saved yet.
func (m *Manager) TestLogin(ctx context.Context, name string, values map[string]string) error {
	cfg, err := m.candidate(ctx, values)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	log.Info("testing a login", "service", name)
	switch name {
	case search.EasynewsName:
		client, err := m.client(cfg, purposeSearch)
		if err != nil {
			return err
		}
		e, err := search.NewEasynews(client, cfg.Searchers.Easynews)
		if err != nil {
			return configErrorf("%v", err)
		}
		err = e.Login(ctx)
		if err != nil {
			log.Info("login test failed", "service", name, "error", err)
		}
		return err
	case "thetvdb":
		client, err := m.client(cfg, purposeProviders)
		if err != nil {
			return err
		}
		err = provider.NewTheTVDB(provider.TheTVDBOptions{Client: client, PIN: cfg.Providers.TheTVDB.PIN}).Login(ctx)
		if err != nil {
			log.Info("login test failed", "service", name, "error", err)
		}
		return err
	default:
		return invalidf("%q has no login to test (want easynews or thetvdb)", name)
	}
}
