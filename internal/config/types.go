package config

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/naming"
	"go.urandom.ca/stagehand/internal/tv"
)

// Root is the whole configuration surface.
//
// The struct declares the surface and lets viper validate types by unmarshalling. Fields
// are plain values, never pointers: nothing needs to distinguish "explicitly set in a
// file" from "left at its default", because a stored override outranks the file either
// way.
//
// Only internal/app's bootstrap reads this struct directly, and only for Database.
// Everything else goes through internal/settings, which resolves database overrides on
// top of it.
//
// The plugin sections are deliberately shaped like the option structs the plugin packages
// will declare for themselves, but they are not those structs. Plugin packages never
// import config -- app translates.
type Root struct {
	Database   Database       `mapstructure:"database"`
	Misc       Misc           `mapstructure:"misc"`
	Web        Web            `mapstructure:"web"`
	Defaults   SeriesDefaults `mapstructure:"defaults"`
	Naming     Naming         `mapstructure:"naming"`
	Scoring    Scoring        `mapstructure:"scoring"`
	Providers  Providers      `mapstructure:"providers"`
	Searchers  Searchers      `mapstructure:"searchers"`
	Retrievers Retrievers     `mapstructure:"retrievers"`
	Notifiers  Notifiers      `mapstructure:"notifiers"`
}

// Database selects and locates the store. Every database.* key is a bootstrap setting: it
// determines which database can be opened at all, so none of them can be overridden from
// within that database, and all of them require a restart.
type Database struct {
	Type     string           `mapstructure:"type"`
	SQLite   SQLiteDatabase   `mapstructure:"sqlite"`
	Postgres PostgresDatabase `mapstructure:"postgres"`
}

type SQLiteDatabase struct {
	Path string `mapstructure:"path"`
}

type PostgresDatabase struct {
	// URL carries credentials inline, so the whole value is sensitive.
	URL            string `mapstructure:"url" sensitive:"true"`
	Schema         string `mapstructure:"schema"`
	MaxConnections int    `mapstructure:"max_connections"`
}

type Misc struct {
	TVDir        string   `mapstructure:"tvdir"`
	Language     string   `mapstructure:"language"`
	Audio        []string `mapstructure:"audio"`
	LogDir       string   `mapstructure:"logdir"`
	LogLevel     string   `mapstructure:"loglevel"`
	LogBuffer    int      `mapstructure:"logbuffer"`
	ObsoleteDays int      `mapstructure:"obsolete_days"`
	BindAddress  string   `mapstructure:"bind_address"`
	Proxy        Proxy    `mapstructure:"proxy"`
}

type Proxy struct {
	Use      bool   `mapstructure:"use"`
	Host     string `mapstructure:"host"`
	Port     string `mapstructure:"port"`
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password" sensitive:"true"`
}

// SeriesDefaults are what a new series starts from. They're kept as text lists, in the spellings a
// series' own settings use, and Range turns them into the typed form.
type SeriesDefaults struct {
	Resolutions  []string `mapstructure:"resolutions"`
	DynamicRange []string `mapstructure:"dynamic_range"`
}

// Range parses the defaults the way a series' own lists are parsed, returning them as the
// canonical spellings in the order written. Validation has already run it, so an error here
// is only seen by a caller that didn't load the configuration through the loader.
func (d SeriesDefaults) Range() (tv.Resolutions, tv.DynamicRanges, error) {
	rs, err := tv.ParseResolutions(strings.Join(d.Resolutions, ","))
	if err != nil {
		return nil, nil, fmt.Errorf("defaults.resolutions: %w", err)
	}
	ds, err := tv.ParseDynamicRanges(strings.Join(d.DynamicRange, ","))
	if err != nil {
		return nil, nil, fmt.Errorf("defaults.dynamic_range: %w", err)
	}
	return rs, ds, nil
}

// Web configures the HTTP server. There is no username or password: the rewrite has no
// built-in authentication.
type Web struct {
	BindAddress         string        `mapstructure:"bind_address"`
	Port                int           `mapstructure:"port"`
	Logging             bool          `mapstructure:"logging"`
	BasePrefix          string        `mapstructure:"base_prefix"`
	ShutdownGracePeriod time.Duration `mapstructure:"shutdown_grace_period"`
	// AllowedHosts are the host names the UI answers to, as patterns that [Web.Hosts]
	// parses. IP addresses are always accepted.
	AllowedHosts []string    `mapstructure:"allowed_hosts"`
	Settings     WebSettings `mapstructure:"settings"`
}

// WebSettings controls what the web UI's Settings page exposes.
type WebSettings struct {
	// Enabled turns the Settings page and its endpoints on or off.
	Enabled bool `mapstructure:"enabled"`
	// ExposeSecrets allows the Settings page to reveal stored secrets, such as in the YAML
	// export. Off by default so network access to the UI doesn't imply credential extraction.
	ExposeSecrets bool `mapstructure:"expose_secrets"`
}

// Naming controls episode filename and directory formatting.
//
// The formats are text/template rather than a bespoke placeholder syntax. That costs some
// verbosity where zero padding is wanted, and buys a syntax users may already know, no parser
// of our own, and validation at load time from parsing and executing the template against a
// sample. DateStyle is a Go time layout for the same reason: translating strftime tokens
// would be a translation layer over something a user writes once.
type Naming struct {
	Rename    bool   `mapstructure:"rename"`
	Separator string `mapstructure:"separator"`
	// Templates over naming.Vars. Executed once per path component.
	SeasonDirFormat string `mapstructure:"season_dir_format"`
	CodeStyle       string `mapstructure:"code_style"`
	// A Go reference-time layout, e.g. 2006.01.02.
	DateStyle     string `mapstructure:"date_style"`
	EpisodeFormat string `mapstructure:"episode_format"`
}

// Format converts to the naming package's form of the same settings.
func (n Naming) Format() naming.Format {
	return naming.Format{Rename: n.Rename, Separator: n.Separator, SeasonDir: n.SeasonDirFormat,
		Code: n.CodeStyle, Date: n.DateStyle, Episode: n.EpisodeFormat}
}

type Scoring struct {
	// Modifiers is merged over the built-in modifier table, user values winning.
	Modifiers map[string]int `mapstructure:"modifiers"`
	// Sizes overrides the built-in size expectations per resolution (2160p, 1080p, 720p, sd).
	// A zero field keeps the built-in value.
	Sizes map[string]SizeBand `mapstructure:"sizes"`
}

// SizeBand is what a file of one resolution should weigh, in MB per minute of runtime.
type SizeBand struct {
	Min   float64 `mapstructure:"min"`
	Ideal float64 `mapstructure:"ideal"`
	Max   float64 `mapstructure:"max"`
}

// DefaultSizes are the built-in size expectations, which scoring.sizes overrides field by
// field. They're in H.264 terms: more efficient codecs are scaled up before comparing. The
// 720p and 1080p ideals sit a little under the median of live H.264 WEB-DL and Blu-ray
// releases (24 and 48 MB/min), and max leaves room for Blu-ray encodes while putting remuxes
// out of band. They drift as encoders do, which is why they're configurable at all.
var DefaultSizes = map[string]SizeBand{
	"sd":    {Min: 2, Ideal: 8, Max: 30},
	"720p":  {Min: 4, Ideal: 20, Max: 80},
	"1080p": {Min: 8, Ideal: 40, Max: 160},
	"2160p": {Min: 20, Ideal: 80, Max: 400},
}

// Bands merges scoring.sizes over DefaultSizes and checks the result, keyed by resolution.
func (s Scoring) Bands() (map[string]SizeBand, error) {
	bands := maps.Clone(DefaultSizes)
	for res, over := range s.Sizes {
		b, ok := bands[res]
		if !ok {
			return nil, fmt.Errorf("scoring.sizes: %q is not a resolution (2160p, 1080p, 720p, sd)", res)
		}
		if over.Min < 0 || over.Ideal < 0 || over.Max < 0 {
			return nil, fmt.Errorf("scoring.sizes.%s: sizes can't be negative", res)
		}
		if over.Min > 0 {
			b.Min = over.Min
		}
		if over.Ideal > 0 {
			b.Ideal = over.Ideal
		}
		if over.Max > 0 {
			b.Max = over.Max
		}
		// Merged with the defaults, so raising ideal past the built-in max needs max too.
		if !(b.Min <= b.Ideal && b.Ideal <= b.Max) {
			return nil, fmt.Errorf("scoring.sizes.%s: need min <= ideal <= max, but with defaults filled in that's %g, %g, %g",
				res, b.Min, b.Ideal, b.Max)
		}
		bands[res] = b
	}
	return bands, nil
}

type Providers struct {
	// Enabled is the global default preference order. A subscription's preferred provider
	// decides which one is authoritative for that series, but a provider missing from here
	// is never consulted at all.
	Enabled []string        `mapstructure:"enabled"`
	TheTVDB TheTVDBProvider `mapstructure:"thetvdb"`
	TVmaze  TVmazeProvider  `mapstructure:"tvmaze"`
}

// TheTVDBProvider holds only user-supplied values. The project API key that every TheTVDB
// v4 request needs is a constant in the provider itself rather than a setting, because it
// identifies this application and not the person running it. There's nothing for an
// operator to decide, so offering the choice would only invite confusion about whose key
// it is.
type TheTVDBProvider struct {
	// PIN is the subscriber PIN for users on TheTVDB's user-supported licence model, sent
	// alongside the project API key at login.
	PIN string `mapstructure:"pin" sensitive:"true"`
	// Ordering names an alternate episode numbering scheme to request instead of the
	// series default: TheTVDB offers default, official, dvd, absolute, alternate, and
	// regional. Reserved, and we always request the default for now. Which orderings exist
	// is a property of the individual series rather than of the provider, so the real
	// choice belongs on the subscription, not here.
	Ordering string `mapstructure:"ordering"`
}

type TVmazeProvider struct {
	// Ordering names one of TVmaze's alternate episode lists to use instead of the main
	// one. Reserved on the same terms as the TheTVDB key above.
	Ordering string `mapstructure:"ordering"`
}

type Searchers struct {
	// Hours are the hours of the day to search at. Minutes are randomized per run and
	// deliberately not configurable: staggering requests across users is polite, and a
	// configurable minute invites everyone to pick zero.
	Hours []int `mapstructure:"hours"`
	// BindAddress overrides misc.bind_address for search traffic only. The special value
	// "*" disables the global bind address rather than overriding it, so search traffic
	// uses the OS default route.
	BindAddress string   `mapstructure:"bind_address"`
	Enabled     []string `mapstructure:"enabled"`
	// ResultsTTL is how long an episode's saved candidates are trusted before a check searches
	// for it again, so a check that runs soon after another doesn't repeat its searches.
	// Explicit searches ignore it. Zero searches every time.
	ResultsTTL time.Duration    `mapstructure:"results_ttl"`
	Easynews   EasynewsSearcher `mapstructure:"easynews"`
}

type EasynewsSearcher struct {
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password" sensitive:"true"`
	// URL empty means the built-in default endpoint.
	URL     string `mapstructure:"url"`
	Retries int    `mapstructure:"retries"`
}

type Retrievers struct {
	Parallel int `mapstructure:"parallel"`
	// MaxAttempts bounds retrieval attempts per candidate, not per episode, so an episode
	// with five candidates gets up to five times this many attempts before it runs dry.
	MaxAttempts int      `mapstructure:"max_attempts"`
	Enabled     []string `mapstructure:"enabled"`
}

type Notifiers struct {
	Enabled  []string         `mapstructure:"enabled"`
	Email    EmailNotifier    `mapstructure:"email"`
	Jellyfin JellyfinNotifier `mapstructure:"jellyfin"`
	Kodi     KodiNotifier     `mapstructure:"kodi"`
	Webhook  WebhookNotifier  `mapstructure:"webhook"`
	Web      WebNotifier      `mapstructure:"web"`
}

// WebNotifier shows a toast in every open web UI page when episodes arrive. It's switched on
// and off here rather than by naming it in Enabled, so that a user who lists only kodi there
// doesn't lose the toasts without meaning to.
type WebNotifier struct {
	Enabled bool `mapstructure:"enabled"`
}

type EmailNotifier struct {
	Host string `mapstructure:"host"`
	Port int    `mapstructure:"port"`
	// TLS speaks TLS from the start, as on port 465. Without it, STARTTLS is used when the
	// server offers it, and the connection carries on in the clear when it doesn't.
	TLS bool `mapstructure:"tls"`
	// TLSVerify checks the server's certificate, for TLS and STARTTLS alike.
	TLSVerify bool     `mapstructure:"tls_verify"`
	Username  string   `mapstructure:"username"`
	Password  string   `mapstructure:"password" sensitive:"true"`
	From      string   `mapstructure:"from"`
	To        []string `mapstructure:"to"`
}

type KodiNotifier struct {
	Host string `mapstructure:"host"`
	// Transport is tcp, JSON-RPC on TCPPort, which needs no credentials, or http, on Kodi's
	// web server at HTTPPort, which usually wants Username and Password.
	Transport  string `mapstructure:"transport"`
	HTTPPort   int    `mapstructure:"http_port"`
	TCPPort    int    `mapstructure:"tcp_port"`
	Username   string `mapstructure:"username"`
	Password   string `mapstructure:"password" sensitive:"true"`
	Notify     bool   `mapstructure:"notify"`
	Individual bool   `mapstructure:"individual"`
	// TVDir is Kodi's view of misc.tvdir, for path remapping when Kodi runs elsewhere.
	TVDir string `mapstructure:"tvdir"`
}

type JellyfinNotifier struct {
	URL    string `mapstructure:"url"`
	APIKey string `mapstructure:"api_key" sensitive:"true"`
	// TVDir is Jellyfin's view of misc.tvdir, for path remapping when Jellyfin runs elsewhere.
	TVDir string `mapstructure:"tvdir"`
}

type WebhookNotifier struct {
	URL    string `mapstructure:"url"`
	Method string `mapstructure:"method"`
	// Headers keys arrive lowercased: viper case-insensitivises map values it reads from a
	// config file, and there's no way to opt out. Harmless for HTTP headers, which are
	// case-insensitive on the wire.
	//
	// Marked sensitive as a whole, because an Authorization header is the obvious thing to
	// put here and the secret is a value rather than a key name.
	Headers map[string]string `mapstructure:"headers" sensitive:"true"`
}
