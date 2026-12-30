package settings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/config"
)

// The registry is the list of settings the web UI shows, with what it needs to show each one:
// where it goes, what control edits it, and when a change to it is felt. A key not listed here
// is still configurable, in a file or with config set, but the UI doesn't offer it.

// Kind is the control a setting is edited with.
type Kind string

const (
	KindText     Kind = "text"
	KindNumber   Kind = "number"
	KindDuration Kind = "duration"
	KindSwitch   Kind = "switch"
	// KindOrderedList is several of Choices, most preferred first.
	KindOrderedList Kind = "ordered-list"
	// KindChoiceList is one of Choices, or several when Multiple is set, in no particular
	// order.
	KindChoiceList Kind = "choice-list"
	// KindTemplate is a naming template, previewed against real episodes as it's typed.
	KindTemplate Kind = "template"
	// KindSecret is write-only: the UI says whether it's set, and never shows it.
	KindSecret Kind = "secret"
	// KindLanguage is one language code, picked from the languages the UI knows.
	KindLanguage Kind = "language"
	// KindAudio is the audio picker: language codes and "original", most preferred first.
	KindAudio Kind = "audio"
)

// Effect says when a change to a setting is felt by the running process.
type Effect string

const (
	// EffectNow is felt at once, or by the next operation that uses the setting.
	EffectNow Effect = "now"
	// EffectNextCheck is only consulted by an episode check, so it's felt at the next one.
	EffectNextCheck Effect = "next-check"
	// EffectRestart is read once at startup.
	EffectRestart Effect = "restart"
)

// Group is the section of the Settings page a setting is shown in.
type Group string

const (
	GroupDownloads     Group = "downloads"
	GroupSearching     Group = "searching"
	GroupMetadata      Group = "metadata"
	GroupNotifications Group = "notifications"
	GroupNaming        Group = "naming"
	GroupSystem        Group = "system"
)

// Choice is one value a list or choice control offers.
type Choice struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// Def describes one setting the UI shows.
type Def struct {
	Key   string `json:"key"`
	Group Group  `json:"group"`
	Label string `json:"label"`
	Kind  Kind   `json:"kind"`
	// Choices are the values a list or choice control offers, in the order to offer them.
	Choices []Choice `json:"choices,omitempty"`
	// Multiple lets a choice list take several values.
	Multiple bool   `json:"multiple,omitempty"`
	Help     string `json:"help,omitempty"`
	Secret   bool   `json:"secret,omitempty"`
	Effect   Effect `json:"effect"`
	// ReadOnly settings are shown but only set in the config file, because they're read once
	// at startup, before the database holding overrides is open, or because a wrong value set
	// from the browser could cut the browser off.
	ReadOnly bool `json:"read_only,omitempty"`
	// DestinationOf names the secret this setting says where to send, such as the password a
	// mail server is given. A stored secret only goes where it went when it was entered, so a
	// change here from the web UI has to come with the secret again (see the manager).
	DestinationOf string `json:"destination_of,omitempty"`

	// check, when set, tests a value against the world rather than the configuration, which
	// validation can't do: validation runs at every startup, and a directory that's missing
	// for a moment (a share not mounted yet) mustn't stop the program starting.
	check func(value string) error
}

func choices(values ...string) []Choice {
	out := make([]Choice, len(values))
	for i, v := range values {
		out[i] = Choice{Value: v, Label: v}
	}
	return out
}

func labelled(pairs ...string) []Choice {
	out := make([]Choice, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, Choice{Value: pairs[i], Label: pairs[i+1]})
	}
	return out
}

func hourChoices() []Choice {
	out := make([]Choice, 24)
	for h := range out {
		out[h] = Choice{Value: strconv.Itoa(h), Label: fmt.Sprintf("%02d:00", h)}
	}
	return out
}

// registry is in the order the page shows the settings, group by group.
var registry = []Def{
	// Downloads.
	{Key: "defaults.resolutions", Group: GroupDownloads, Label: "Resolutions for new series", Kind: KindOrderedList,
		Choices: labelled("UHD", "UHD (2160p)", "HD", "HD (720p and 1080p)", "SD", "SD"),
		Help:    "New series prefer these resolutions. Can be overridden per series as needed.",
		Effect:  EffectNow},
	{Key: "defaults.dynamic_range", Group: GroupDownloads, Label: "Dynamic range for new series", Kind: KindOrderedList,
		Choices: labelled("DV", "Dolby Vision", "HDR10+", "HDR10+", "HDR", "HDR", "SDR", "SDR"),
		Help:    "Set to what your display supports. Disabling will skip downloads in that format.",
		Effect:  EffectNow},
	{Key: "retrievers.parallel", Group: GroupDownloads, Label: "Downloads at once", Kind: KindNumber,
		Help: "How many episodes download concurrently.", Effect: EffectNow, check: atLeast(1)},
	{Key: "retrievers.max_attempts", Group: GroupDownloads, Label: "Attempts per release", Kind: KindNumber,
		Help: "How many times one release is tried before moving on to the next.", Effect: EffectNow},
	{Key: "misc.tvdir", Group: GroupDownloads, Label: "TV folder", Kind: KindText,
		Help:   "Where to put series folders. Changing it doesn't move existing files, and will restart any downloads in progress.",
		Effect: EffectNow, check: writableDir},

	// Searching.
	{Key: "searchers.hours", Group: GroupSearching, Label: "Check at", Kind: KindChoiceList, Multiple: true,
		Choices: hourChoices(), Help: "Hours of the day to check for new episodes. The minute is chosen at random.",
		Effect: EffectNow},
	{Key: "searchers.results_ttl", Group: GroupSearching, Label: "Keep search results for", Kind: KindDuration,
		Help:   "A check won't search again for an episode searched within this time. 0 always searches.",
		Effect: EffectNextCheck},
	{Key: "searchers.enabled", Group: GroupSearching, Label: "Searchers", Kind: KindOrderedList,
		Choices: labelled("easynews", "Easynews"), Help: "Where to search for files. None disabes searching, which is probably not what you want.",
		Effect: EffectNow},
	{Key: "searchers.easynews.username", Group: GroupSearching, Label: "Easynews username", Kind: KindText,
		Effect: EffectNow},
	{Key: "searchers.easynews.password", Group: GroupSearching, Label: "Easynews password", Kind: KindSecret,
		Secret: true, Effect: EffectNow},

	// Metadata.
	{Key: "providers.enabled", Group: GroupMetadata, Label: "Metadata providers", Kind: KindOrderedList,
		Choices: labelled("thetvdb", "TheTVDB", "tvmaze", "TVmaze"),
		Help:    "Where series and episode details come from, preferred first.", Effect: EffectNow,
		check: nonEmpty("at least one provider is needed")},
	{Key: "providers.thetvdb.pin", Group: GroupMetadata, Label: "TheTVDB subscriber PIN", Kind: KindSecret,
		Secret: true, Help: "Only for TheTVDB's user-supported licence.", Effect: EffectNow},
	{Key: "misc.language", Group: GroupMetadata, Label: "Language", Kind: KindLanguage,
		Help: "The language that names and overviews are shown in, if the provider has a translation. " +
			"Existing series change at their next refresh.",
		Effect: EffectNow},
	{Key: "misc.audio", Group: GroupMetadata, Label: "Audio", Kind: KindAudio,
		Help:   "Audio track languages, most preferred first. Each series can override this.",
		Effect: EffectNow},
	{Key: "misc.obsolete_days", Group: GroupMetadata, Label: "New episode window (days)", Kind: KindNumber,
		Help: "Episodes older than this aren't automatically marked as wanted, so adding a series doesn't download its back catalogue.", Effect: EffectNow,
		check: atLeast(0)},

	// Notifications.
	{Key: "notifiers.web.enabled", Group: GroupNotifications, Label: "Announce downloads in the browser", Kind: KindSwitch,
		Help: "Display a toast on all pages open in Stagehand when new episodes are downloaded.", Effect: EffectNow},
	{Key: "notifiers.enabled", Group: GroupNotifications, Label: "Notifiers", Kind: KindChoiceList, Multiple: true,
		Choices: labelled("kodi", "Kodi", "jellyfin", "Jellyfin", "email", "Email"), Effect: EffectNow},
	{Key: "notifiers.kodi.host", Group: GroupNotifications, Label: "Kodi host", Kind: KindText, Effect: EffectNow,
		DestinationOf: "notifiers.kodi.password"},
	{Key: "notifiers.kodi.transport", Group: GroupNotifications, Label: "Kodi connection", Kind: KindChoiceList,
		Choices: labelled("tcp", "JSON-RPC over TCP", "http", "Web server (HTTP)"),
		Help:    "TCP needs no credentials. HTTP usually wants a username and password.", Effect: EffectNow},
	{Key: "notifiers.kodi.tcp_port", Group: GroupNotifications, Label: "Kodi TCP port", Kind: KindNumber, Effect: EffectNow},
	{Key: "notifiers.kodi.http_port", Group: GroupNotifications, Label: "Kodi HTTP port", Kind: KindNumber, Effect: EffectNow},
	{Key: "notifiers.kodi.username", Group: GroupNotifications, Label: "Kodi username", Kind: KindText, Effect: EffectNow},
	{Key: "notifiers.kodi.password", Group: GroupNotifications, Label: "Kodi password", Kind: KindSecret, Secret: true,
		Effect: EffectNow},
	{Key: "notifiers.kodi.notify", Group: GroupNotifications, Label: "Show a notification in Kodi", Kind: KindSwitch,
		Effect: EffectNow},
	{Key: "notifiers.kodi.individual", Group: GroupNotifications, Label: "Scan only the series folders that changed", Kind: KindSwitch,
		Help: "Off rescans the whole library.", Effect: EffectNow},
	{Key: "notifiers.kodi.tvdir", Group: GroupNotifications, Label: "TV folder as Kodi sees it", Kind: KindText,
		Help: "Only when Kodi runs elsewhere and sees the TV folder under another path.", Effect: EffectNow},
	{Key: "notifiers.jellyfin.url", Group: GroupNotifications, Label: "Jellyfin URL", Kind: KindText, Effect: EffectNow,
		DestinationOf: "notifiers.jellyfin.api_key"},
	{Key: "notifiers.jellyfin.api_key", Group: GroupNotifications, Label: "Jellyfin API key", Kind: KindSecret, Secret: true,
		Help: "Made in Jellyfin's dashboard, under API Keys.", Effect: EffectNow},
	{Key: "notifiers.jellyfin.tvdir", Group: GroupNotifications, Label: "TV folder as Jellyfin sees it", Kind: KindText,
		Help: "Only when Jellyfin runs elsewhere and sees the TV folder under another path.", Effect: EffectNow},
	{Key: "notifiers.email.host", Group: GroupNotifications, Label: "Mail server", Kind: KindText, Effect: EffectNow,
		DestinationOf: "notifiers.email.password"},
	{Key: "notifiers.email.port", Group: GroupNotifications, Label: "Mail server port", Kind: KindNumber, Effect: EffectNow},
	{Key: "notifiers.email.tls", Group: GroupNotifications, Label: "TLS from the start", Kind: KindSwitch,
		Help: "As on port 465. Off uses STARTTLS when the server offers it.", Effect: EffectNow},
	{Key: "notifiers.email.tls_verify", Group: GroupNotifications, Label: "Check the server's certificate", Kind: KindSwitch,
		Effect: EffectNow},
	{Key: "notifiers.email.username", Group: GroupNotifications, Label: "Mail username", Kind: KindText, Effect: EffectNow},
	{Key: "notifiers.email.password", Group: GroupNotifications, Label: "Mail password", Kind: KindSecret, Secret: true,
		Effect: EffectNow},
	{Key: "notifiers.email.from", Group: GroupNotifications, Label: "From", Kind: KindText, Effect: EffectNow},
	{Key: "notifiers.email.to", Group: GroupNotifications, Label: "To", Kind: KindText,
		Help: "Addresses separated by commas.", Effect: EffectNow},

	// Naming.
	{Key: "naming.rename", Group: GroupNaming, Label: "Rename downloads", Kind: KindSwitch,
		Help: "Off keeps each release's original filename.", Effect: EffectNow},
	{Key: "naming.separator", Group: GroupNaming, Label: "Separator", Kind: KindText,
		Help: "What spaces become in folder and file names.", Effect: EffectNow},
	{Key: "naming.season_dir_format", Group: GroupNaming, Label: "Season folder", Kind: KindTemplate,
		Help: "Empty puts episodes straight in the series folder.", Effect: EffectNow},
	{Key: "naming.code_style", Group: GroupNaming, Label: "Episode code", Kind: KindTemplate, Effect: EffectNow},
	{Key: "naming.date_style", Group: GroupNaming, Label: "Date style", Kind: KindTemplate,
		Help: "A Go time layout, such as 2006.01.02, for series named by air date.", Effect: EffectNow},
	{Key: "naming.episode_format", Group: GroupNaming, Label: "Episode file", Kind: KindTemplate, Effect: EffectNow},

	// System.
	{Key: "misc.loglevel", Group: GroupSystem, Label: "Log level", Kind: KindChoiceList,
		Choices: choices("error", "warn", "info", "debug", "trace"), Effect: EffectNow},
	{Key: "misc.logbuffer", Group: GroupSystem, Label: "Log page lines", Kind: KindNumber,
		Help: "How many recent lines are kept in memory. 0 keeps none.", Effect: EffectNow},

	// Read-only, shown so the page can say what they are.
	readOnly("misc.logdir", "Log folder", KindText),
	readOnly("web.bind_address", "Web address", KindText),
	readOnly("web.port", "Web port", KindNumber),
	readOnly("web.base_prefix", "Web base path", KindText),
	readOnly("web.logging", "Request logging", KindSwitch),
	readOnly("web.shutdown_grace_period", "Shutdown grace period", KindDuration),
	readOnly("web.allowed_hosts", "Allowed host names", KindText),
	readOnly("web.settings.enabled", "Web settings", KindSwitch),
	readOnly("web.settings.expose_secrets", "Expose secrets in web UI", KindSwitch),
	readOnly("misc.bind_address", "Outgoing address", KindText),
	readOnly("searchers.bind_address", "Outgoing address for searches", KindText),
	readOnly("misc.proxy.use", "Use a proxy", KindSwitch),
	readOnly("misc.proxy.host", "Proxy host", KindText),
	readOnly("misc.proxy.port", "Proxy port", KindText),
	readOnly("misc.proxy.username", "Proxy username", KindText),
	readOnly("misc.proxy.password", "Proxy password", KindSecret),
	readOnly("database.type", "Database", KindText),
	readOnly("database.sqlite.path", "Database file", KindText),
}

func readOnly(key, label string, kind Kind) Def {
	return Def{Key: key, Group: GroupSystem, Label: label, Kind: kind, Secret: kind == KindSecret,
		Effect: EffectRestart, ReadOnly: true}
}

// Registry returns every setting the UI shows, in the order it shows them.
func Registry() []Def { return slices.Clone(registry) }

// Lookup returns the registry's entry for a key.
func Lookup(key string) (Def, bool) {
	key = strings.ToLower(key)
	for _, d := range registry {
		if d.Key == key {
			return d, true
		}
	}
	return Def{}, false
}

// DestinationFor returns the setting that says where the secret with this key is sent, if
// there is one.
func DestinationFor(secret string) (Def, bool) {
	secret = strings.ToLower(secret)
	for _, d := range registry {
		if d.DestinationOf != "" && d.DestinationOf == secret {
			return d, true
		}
	}
	return Def{}, false
}

// Check tests a value as text, as the UI or config set sends it, for what the control
// promises and what the configuration's validation can't see. It's no substitute for
// validation, which still runs on the configuration the value would make.
func (d Def) Check(value string) error {
	value = strings.TrimSpace(value)
	switch d.Kind {
	case KindNumber:
		if _, err := strconv.Atoi(value); err != nil {
			return fmt.Errorf("%q isn't a whole number", value)
		}
	case KindDuration:
		if _, err := time.ParseDuration(value); err != nil {
			return fmt.Errorf("%q isn't a length of time (such as 4h or 30m)", value)
		}
	case KindSwitch:
		if _, ok := parseSwitch(value); !ok {
			return fmt.Errorf("%q is neither on nor off", value)
		}
	case KindOrderedList, KindChoiceList:
		if err := d.checkChoices(value); err != nil {
			return err
		}
	}
	if d.check != nil {
		return d.check(value)
	}
	return nil
}

// checkChoices checks that a list names only the values it offers, and each once.
func (d Def) checkChoices(value string) error {
	if len(d.Choices) == 0 {
		return nil
	}
	var items []string
	if value != "" {
		items = strings.Split(value, ",")
	}
	if d.Kind == KindChoiceList && !d.Multiple && len(items) != 1 {
		return fmt.Errorf("choose one of %s", d.choiceValues())
	}
	var seen []string
	for _, it := range items {
		it = strings.TrimSpace(it)
		if !slices.ContainsFunc(d.Choices, func(c Choice) bool { return strings.EqualFold(c.Value, it) }) {
			return fmt.Errorf("%q isn't one of %s", it, d.choiceValues())
		}
		if slices.ContainsFunc(seen, func(s string) bool { return strings.EqualFold(s, it) }) {
			return fmt.Errorf("%q is listed twice", it)
		}
		seen = append(seen, it)
	}
	return nil
}

func (d Def) choiceValues() string {
	vals := make([]string, len(d.Choices))
	for i, c := range d.Choices {
		vals[i] = c.Value
	}
	return strings.Join(vals, ", ")
}

// parseSwitch reads the spellings of on and off the configuration accepts.
func parseSwitch(s string) (bool, bool) {
	switch strings.ToLower(s) {
	case "true", "on", "yes", "1":
		return true, true
	case "false", "off", "no", "0":
		return false, true
	}
	return false, false
}

func atLeast(n int) func(string) error {
	return func(value string) error {
		if v, _ := strconv.Atoi(value); v < n {
			return fmt.Errorf("%s is too few (want %d or more)", value, n)
		}
		return nil
	}
}

func nonEmpty(msg string) func(string) error {
	return func(value string) error {
		if strings.Trim(value, ", ") == "" {
			return errors.New(msg)
		}
		return nil
	}
}

// writableDir checks that a directory exists and can be written to, by writing to it.
// Permission bits alone can't say: ACLs, read-only mounts and root squashing on a network
// share all decide otherwise.
func writableDir(value string) error {
	if value == "" {
		return errors.New("a folder is needed")
	}
	if !filepath.IsAbs(value) {
		return fmt.Errorf("%s isn't an absolute path", value)
	}
	fi, err := os.Stat(value)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%s doesn't exist", value)
	case err != nil:
		return fmt.Errorf("can't look at %s: %w", value, err)
	case !fi.IsDir():
		return fmt.Errorf("%s isn't a folder", value)
	}
	f, err := os.CreateTemp(value, ".stagehand-write-check-*")
	if err != nil {
		return fmt.Errorf("can't write to %s", value)
	}
	f.Close()
	os.Remove(f.Name())
	return nil
}

// Value reads a key's value out of a configuration, typed as the configuration holds it. It
// fails for a key that isn't a field, such as one inside a map.
func Value(cfg config.Root, key string) (any, bool) {
	v := reflect.ValueOf(cfg)
	for part := range strings.SplitSeq(strings.ToLower(key), ".") {
		if v.Kind() != reflect.Struct {
			return nil, false
		}
		found := false
		for i := range v.NumField() {
			name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("mapstructure"), ",")
			if name == part {
				v, found = v.Field(i), true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return v.Interface(), true
}

// Text writes a value the way config set and the UI's text fields take it: lists joined with
// commas, lengths of time as short as they go (4h rather than 4h0m0s).
func Text(v any) string {
	switch x := v.(type) {
	case time.Duration:
		return FormatDuration(x)
	case []string:
		return strings.Join(x, ",")
	case []int:
		parts := make([]string, len(x))
		for i, n := range x {
			parts[i] = strconv.Itoa(n)
		}
		return strings.Join(parts, ",")
	case nil:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

// FormatDuration writes a duration without the zero units time.Duration.String leaves on the
// end, so four hours reads 4h and not 4h0m0s.
func FormatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// Plain is a value as JSON or YAML should carry it: a duration as text, since encoded as it
// stands it would be a count of nanoseconds, and anything else as it is.
func Plain(v any) any {
	if d, ok := v.(time.Duration); ok {
		return FormatDuration(d)
	}
	return v
}
