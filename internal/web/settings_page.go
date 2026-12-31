package web

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/settings"
)

// The Settings page is a list of fields, one per setting in the registry, in sections. Each
// field is a region of its own, so a change made anywhere (another tab, config set) re-renders
// just the fields it touched, and a field being edited is left alone.

// settingsTest is the button under a block of settings that tries them out.
type settingsTest struct {
	// Name is the action, as POST /settings/test/{name} takes it.
	Name string
	// Label is what the button says.
	Label string
	// Prefix picks the settings whose unsaved values the test is sent with: those whose keys
	// begin with it. Empty sends none.
	Prefix string
}

// settingsBlock is a run of settings under a small heading, with the test that goes with them.
type settingsBlock struct {
	Title string
	Keys  []string
	Test  *settingsTest
	// Examples puts the naming examples under the block's fields, once for all of them, and has
	// them follow what's typed in any.
	Examples bool
	// Chooser is the key of a choice in the block that decides which of its other fields
	// apply, and ShownFor says which choice each of those is for. A field it doesn't name
	// always shows.
	Chooser  string
	ShownFor map[string]string
	// Notifier is the choice in notifiers.enabled whose settings these are. The block is
	// hidden while that box is unchecked (see globals.css).
	Notifier string
}

type settingsSection struct {
	ID, Title string
	Blocks    []settingsBlock
}

// rangeKey stands in a block's keys for the two defaults that are shown together, because the
// warnings under them depend on both.
const rangeKey = "defaults.range"

// rangeKeys are the settings rangeKey stands for.
var rangeKeys = []string{"defaults.resolutions", "defaults.dynamic_range"}

// settingsLayout says where each setting goes. The startup values that can't be edited are
// listed under System without being named here.
var settingsLayout = []settingsSection{
	{ID: "downloads", Title: "Downloads", Blocks: []settingsBlock{
		{Title: "New series", Keys: []string{rangeKey}},
		{Title: "Downloading", Keys: []string{"retrievers.parallel", "retrievers.max_attempts", "misc.tvdir"}},
	}},
	{ID: "searching", Title: "Searching", Blocks: []settingsBlock{
		{Keys: []string{"searchers.hours", "searchers.results_ttl", "searchers.enabled"}},
		{Title: "Easynews", Keys: []string{"searchers.easynews.username", "searchers.easynews.password"},
			Test: &settingsTest{Name: "easynews", Label: "Test login", Prefix: "searchers.easynews."}},
	}},
	{ID: "metadata", Title: "Metadata", Blocks: []settingsBlock{
		{Keys: []string{"providers.enabled", "misc.language", "misc.audio", "misc.obsolete_days"}},
		{Title: "TheTVDB", Keys: []string{"providers.thetvdb.pin"},
			Test: &settingsTest{Name: "thetvdb", Label: "Test login", Prefix: "providers.thetvdb."}},
	}},
	{ID: "notifications", Title: "Notifications", Blocks: []settingsBlock{
		{Keys: []string{"notifiers.enabled"}},
		{Title: "In the browser", Keys: []string{"notifiers.web.enabled"},
			Test: &settingsTest{Name: "web", Label: "Send a test toast"}},
		// The connection comes first, since it decides which port applies and whether there's a
		// login. The host is next to the login, whose password has to be entered again when the
		// host changes.
		{Title: "Kodi", Notifier: "kodi", Keys: []string{
			"notifiers.kodi.transport", "notifiers.kodi.tcp_port", "notifiers.kodi.http_port",
			"notifiers.kodi.host", "notifiers.kodi.username", "notifiers.kodi.password",
			"notifiers.kodi.notify", "notifiers.kodi.individual", "notifiers.kodi.tvdir"},
			Chooser: "notifiers.kodi.transport",
			ShownFor: map[string]string{
				"notifiers.kodi.tcp_port": "tcp", "notifiers.kodi.http_port": "http",
				"notifiers.kodi.username": "http", "notifiers.kodi.password": "http",
			},
			Test: &settingsTest{Name: "kodi", Label: "Send a test to Kodi", Prefix: "notifiers.kodi."}},
		{Title: "Jellyfin", Notifier: "jellyfin", Keys: []string{
			"notifiers.jellyfin.url", "notifiers.jellyfin.api_key", "notifiers.jellyfin.tvdir"},
			Test: &settingsTest{Name: "jellyfin", Label: "Test connection", Prefix: "notifiers.jellyfin."}},
		// The port and its security come first, as mail clients have them, so the server is
		// next to the login.
		{Title: "Email", Notifier: "email", Keys: []string{
			"notifiers.email.port", "notifiers.email.tls", "notifiers.email.tls_verify", "notifiers.email.host",
			"notifiers.email.username", "notifiers.email.password", "notifiers.email.from", "notifiers.email.to"},
			Test: &settingsTest{Name: "email", Label: "Send a test email", Prefix: "notifiers.email."}},
	}},
	{ID: "naming", Title: "Naming", Blocks: []settingsBlock{
		{Keys: []string{
			"naming.rename", "naming.separator", "naming.season_dir_format", "naming.code_style",
			"naming.date_style", "naming.episode_format"}, Examples: true},
	}},
	{ID: "system", Title: "System", Blocks: []settingsBlock{
		{Keys: []string{"misc.loglevel", "misc.logbuffer"}},
	}},
}

// fieldKeys are the keys of every field the page lets the user edit, in the order it shows
// them, with the two shown together as one.
func fieldKeys() []string {
	var keys []string
	for _, s := range settingsLayout {
		for _, b := range s.Blocks {
			keys = append(keys, b.Keys...)
		}
	}
	return keys
}

// slotKey is the key of the field a setting is shown in: its own, or the pair's for the two
// defaults.
func slotKey(key string) string {
	if slices.Contains(rangeKeys, key) {
		return rangeKey
	}
	return key
}

// slotID is the element a field renders into, which a save's answer and the live stream both
// name. It's made of the key, which is safe in a selector where the key itself isn't.
func slotID(key string) string {
	return "set-" + strings.NewReplacer(".", "-", "_", "-").Replace(slotKey(key))
}

// fieldID prefixes an id for part of a setting's field with the field's own.
func fieldID(key, part string) string {
	id := "set-" + strings.NewReplacer(".", "-", "_", "-").Replace(key)
	if part == "" {
		return id
	}
	return id + "-" + part
}

// readOnlyDefs are the settings shown under System as set in the config file.
func readOnlyDefs() []settings.Def {
	var out []settings.Def
	for _, d := range settings.Registry() {
		if d.ReadOnly {
			out = append(out, d)
		}
	}
	return out
}

// pageSettings is what the page renders from: the settings as they stand, and the naming
// examples that go with them. A refused save adds what was entered and why it was refused.
type pageSettings struct {
	byKey  map[string]manager.Setting
	naming namingView
	// refused are the values the server turned down, by key, shown in place of the saved ones.
	refused map[string]refusal
	build   buildInfo
}

// refusal is a value the server wouldn't save, as the user entered it, and what was wrong.
type refusal struct {
	entered []string
	message string
}

// buildInfo is which build is running.
type buildInfo struct{ Version, Built string }

// namingView is the examples the naming templates make, or why they can't.
type namingView struct {
	Examples []manager.NamingExample
	Err      string
	// Broken says an entry that isn't saved yet has a template that doesn't work, which the
	// field it's in says, so there are no examples to show.
	Broken bool
}

// loadSettings reads the settings and the naming examples for the page or a push of one of its
// fields.
func loadSettings(ctx context.Context, m *manager.Manager) (*pageSettings, error) {
	all, err := m.ListSettings(ctx)
	if err != nil {
		return nil, err
	}
	d := &pageSettings{byKey: make(map[string]manager.Setting, len(all))}
	for _, s := range all {
		d.byKey[s.Key] = s
	}
	d.naming = namingExamples(ctx, m, nil)
	return d, nil
}

// namingExamples names the library's example episodes with the settings as saved, and any
// unsaved values over them.
func namingExamples(ctx context.Context, m *manager.Manager, values map[string]string) namingView {
	ex, err := m.PreviewNaming(ctx, values)
	if err != nil {
		if se, ok := errors.AsType[*manager.SettingError](err); ok {
			return namingView{Err: se.Message}
		}
		// Not the user's template, so there's nothing for them to fix. The fields still work.
		log.Debug("couldn't preview the naming", "error", err)
		return namingView{}
	}
	return namingView{Examples: ex}
}

// refuse records that a save of key was turned down.
func (d *pageSettings) refuse(key string, entered []string, message string) {
	if d.refused == nil {
		d.refused = map[string]refusal{}
	}
	d.refused[key] = refusal{entered: entered, message: message}
}

// fieldView is one setting as its field shows it.
type fieldView struct {
	manager.Setting
	// Entered is what was typed, when it was refused, which the field shows in place of the
	// saved value. A secret's is never kept.
	Entered    []string
	HasEntered bool
	// Error is why the entry was refused.
	Error string
	// SecretLabel and SecretSet are, for a setting saying where a secret is sent, the
	// secret's label and whether one is stored.
	SecretLabel string
	SecretSet   bool
	// DestinationLabel is, for a secret, the label of the setting saying where it's sent.
	DestinationLabel string
}

// field returns the view of one setting.
func (d *pageSettings) field(key string) fieldView {
	v := fieldView{Setting: d.byKey[key]}
	if v.DestinationOf != "" {
		sec := d.byKey[v.DestinationOf]
		v.SecretLabel, v.SecretSet = sec.Label, sec.IsSet
	}
	if dest, ok := settings.DestinationFor(key); ok {
		v.DestinationLabel = dest.Label
	}
	if r, ok := d.refused[key]; ok {
		v.Error = r.message
		if !v.Secret {
			v.Entered, v.HasEntered = r.entered, true
		}
	}
	return v
}

// Current is the value the field shows: what was entered if that was refused, or the saved
// value.
func (s fieldView) Current() string {
	if s.HasEntered {
		return strings.Join(s.Entered, ",")
	}
	return s.Text
}

// Items is Current as a list.
func (s fieldView) Items() []string {
	if s.HasEntered {
		return s.Entered
	}
	var out []string
	for it := range strings.SplitSeq(s.Text, ",") {
		if it = strings.TrimSpace(it); it != "" {
			out = append(out, it)
		}
	}
	return out
}

// On is whether a switch is on.
func (s fieldView) On() bool {
	v := strings.ToLower(s.Current())
	return v == "true" || v == "on" || v == "yes" || v == "1"
}

// SourceLabel says where the value comes from.
func (s fieldView) SourceLabel() string {
	switch s.Source {
	case settings.SourceDatabase:
		return "Saved in database"
	case settings.SourceFile:
		return "Config file"
	case settings.SourceEnv:
		return "Environment"
	case settings.SourceFlag:
		return "Command line"
	}
	return "Default"
}

// EffectLabel says when a change is felt.
func (s fieldView) EffectLabel() string {
	switch s.Effect {
	case settings.EffectNextCheck:
		return "Applies at the next check"
	case settings.EffectRestart:
		return "Applies after a restart"
	}
	return "Applies now"
}

// CanReset says whether there's a stored value to take away: the value in effect is it, or a
// command-line option is hiding it.
func (s fieldView) CanReset() bool {
	return !s.ReadOnly && (s.Source == settings.SourceDatabase || s.Masked)
}

// ResetLabel says what taking the stored value away brings back.
func (s fieldView) ResetLabel() string {
	switch s.Shadows {
	case settings.SourceFile:
		return "Reset to file value"
	case settings.SourceEnv:
		return "Reset to environment value"
	}
	return "Reset to default"
}

// ShadowNote says that a stored value hides one the config file or environment gives, and what
// it is, which is what a reset would bring back. A secret's isn't said. Empty when it hides
// nothing.
func (s fieldView) ShadowNote() (before, value, after string) {
	if s.Source != settings.SourceDatabase || (s.Shadows != settings.SourceFile && s.Shadows != settings.SourceEnv) {
		return "", "", ""
	}
	where := "in the config file"
	if s.Shadows == settings.SourceEnv {
		where = "in the environment"
	}
	if s.Secret {
		return "Overrides the value " + where + ".", "", ""
	}
	return "Overrides ", shadowText(s.Shadowed), " " + where + "."
}

// shadowText writes the value a stored one hides, the way a person reads it.
func shadowText(v any) string {
	switch x := v.(type) {
	case nil:
		return "(empty)"
	case bool:
		if x {
			return "on"
		}
		return "off"
	case []string:
		if len(x) == 0 {
			return "(none)"
		}
		return strings.Join(x, ", ")
	case []int:
		parts := make([]string, len(x))
		for i, n := range x {
			parts[i] = fmt.Sprint(n)
		}
		return strings.Join(parts, ", ")
	case string:
		if x == "" {
			return "(empty)"
		}
		return x
	}
	return fmt.Sprint(v)
}

// describedBy names the field's help and error, for the control's aria-describedby.
func (s fieldView) describedBy() string {
	var ids []string
	if s.Help != "" {
		ids = append(ids, fieldID(s.Key, "help"))
	}
	if s.Error != "" {
		ids = append(ids, fieldID(s.Key, "error"))
	}
	return strings.Join(ids, " ")
}

func (s fieldView) invalid() string {
	if s.Error != "" {
		return "true"
	}
	return "false"
}

// secretState says whether a secret has a value.
func (s fieldView) secretState() string {
	if s.IsSet {
		return "Configured"
	}
	return "Not configured"
}

// readOnlyText is a startup value as the list of them shows it.
func (s fieldView) readOnlyText() string {
	switch {
	case s.Secret:
		return s.secretState()
	case s.Kind == settings.KindSwitch:
		if s.On() {
			return "On"
		}
		return "Off"
	case s.Text == "":
		return "(empty)"
	}
	return s.Text
}

// choiceOptions are a setting's choices as cards, with those in values checked.
func (s fieldView) choiceOptions(values []string) []choice {
	out := make([]choice, len(s.Choices))
	for i, c := range s.Choices {
		out[i] = choice{Value: c.Value, Label: c.Label,
			Checked: slices.ContainsFunc(values, func(v string) bool { return strings.EqualFold(v, c.Value) })}
	}
	return out
}

// orderedChoices are an ordered list's choices as it shows them: those chosen first, in their
// order, then the rest in the order they're offered.
func (s fieldView) orderedChoices() []choice {
	chosen := s.Items()
	var out []choice
	for _, v := range chosen {
		for _, c := range s.Choices {
			if strings.EqualFold(c.Value, v) {
				out = append(out, choice{Value: c.Value, Label: c.Label, Checked: true})
			}
		}
	}
	for _, c := range s.Choices {
		if !slices.ContainsFunc(out, func(o choice) bool { return o.Value == c.Value }) {
			out = append(out, choice{Value: c.Value, Label: c.Label})
		}
	}
	return out
}

// languageOptions are the languages a language setting offers, with the one it has chosen. A
// language the list doesn't have, which can only have come from a file, is added so the field
// doesn't misreport it.
func (s fieldView) languageOptions() []settingOption {
	current := strings.ToLower(s.Current())
	var out []settingOption
	found := false
	for _, c := range languageChoices() {
		out = append(out, settingOption{Value: c.Value, Label: c.Name + " " + c.Detail})
		found = found || c.Value == current
	}
	if !found && current != "" {
		out = append([]settingOption{{Value: current, Label: current}}, out...)
	}
	return out
}

// settingEvent says whether a settings event concerns the field of key.
func settingEvent(key string) func(events.Event) bool {
	return func(ev events.Event) bool {
		switch {
		case ev.Setting == "":
			// Not said which, so any of them may have.
			return true
		case key == rangeKey:
			return slices.Contains(rangeKeys, ev.Setting)
		}
		// A secret's destination says whether there's a secret to enter again with it.
		if def, ok := settings.Lookup(key); ok && def.DestinationOf != "" && ev.Setting == def.DestinationOf {
			return true
		}
		return ev.Setting == key
	}
}

func init() {
	var rs []region
	for _, key := range fieldKeys() {
		rs = append(rs, region{
			id:      slotID(key),
			topics:  []events.Topic{events.TopicSettings},
			accepts: settingEvent(key),
			render: func(ctx context.Context, v *view) (templ.Component, error) {
				d, err := v.Settings(ctx)
				if err != nil {
					return nil, err
				}
				return settingContent(d, key), nil
			},
		})
	}
	// The naming examples are made from every naming setting, so any of them changing
	// re-renders them.
	rs = append(rs, region{
		id:     namingExamplesID,
		topics: []events.Topic{events.TopicSettings},
		accepts: func(ev events.Event) bool {
			return ev.Setting == "" || strings.HasPrefix(ev.Setting, "naming.")
		},
		render: func(ctx context.Context, v *view) (templ.Component, error) {
			d, err := v.Settings(ctx)
			if err != nil {
				return nil, err
			}
			return namingExamplesView(d.naming), nil
		},
	})
	pageRegions["/settings"] = rs
}

// namingExamplesID is the element the naming examples render into.
const namingExamplesID = "naming-examples"

// exampleLabel says what a naming example is an example of.
func exampleLabel(e manager.NamingExample) string {
	kind := "Episode"
	switch e.Kind {
	case "multi":
		kind = "Multi-episode file"
	case "date":
		kind = "Series named by air date"
	}
	label := kind + ": " + e.Series
	if len(e.Codes) > 0 {
		label += " " + strings.Join(e.Codes, ", ")
	}
	if e.Example {
		label += " (made up)"
	}
	return label
}
