package config

import (
	"path/filepath"
	"time"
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
	Database   Database   `mapstructure:"database"`
	Misc       Misc       `mapstructure:"misc"`
	Web        Web        `mapstructure:"web"`
	Naming     Naming     `mapstructure:"naming"`
	Scoring    Scoring    `mapstructure:"scoring"`
	Providers  Providers  `mapstructure:"providers"`
	Searchers  Searchers  `mapstructure:"searchers"`
	Retrievers Retrievers `mapstructure:"retrievers"`
	Notifiers  Notifiers  `mapstructure:"notifiers"`
	HTTPCache  HTTPCache  `mapstructure:"httpcache"`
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
	URL            string `mapstructure:"url"`
	Schema         string `mapstructure:"schema"`
	MaxConnections int    `mapstructure:"max_connections"`
}

type Misc struct {
	TVDir        string `mapstructure:"tvdir"`
	Language     string `mapstructure:"language"`
	LogDir       string `mapstructure:"logdir"`
	LogLevel     string `mapstructure:"loglevel"`
	ObsoleteDays int    `mapstructure:"obsolete_days"`
	BindAddress  string `mapstructure:"bind_address"`
	Proxy        Proxy  `mapstructure:"proxy"`
}

// logFileName is the file created inside misc.logdir. The directory is configurable and the
// name isn't, because a fixed name is what makes the file findable without asking.
const logFileName = "stagehand.log"

// LogFile returns the path to log to, or empty when file logging is switched off.
func (m Misc) LogFile() string {
	if m.LogDir == "" {
		return ""
	}
	return filepath.Join(m.LogDir, logFileName)
}

type Proxy struct {
	Use      bool   `mapstructure:"use"`
	Host     string `mapstructure:"host"`
	Port     string `mapstructure:"port"`
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
}

// Web configures the HTTP server. There is no username or password: the rewrite has no
// built-in authentication.
type Web struct {
	BindAddress string `mapstructure:"bind_address"`
	Port        int    `mapstructure:"port"`
	Logging     bool   `mapstructure:"logging"`
	// ProxiedRoot is the URL prefix to serve under when behind a reverse proxy. It applies
	// unconditionally whenever it's set, rather than switching on the presence of an
	// X-Forwarded-Host header, which is both simpler and more predictable.
	ProxiedRoot string `mapstructure:"proxied_root"`
}

// Naming controls episode filename and directory formatting. The format strings use
// {name} and {name:NN} placeholders, except DateStyle which uses strftime tokens.
//
// TODO: all four format strings must be validated at load time by internal/naming, which
// doesn't exist yet. See validate() in config.go.
type Naming struct {
	Rename    bool   `mapstructure:"rename"`
	Separator string `mapstructure:"separator"`
	// TODO: these four are format strings, not opaque values. Placeholders are {show},
	// {code}, {title}, {season}, {episode}, {date}.
	SeasonDirFormat string `mapstructure:"season_dir_format"`
	CodeStyle       string `mapstructure:"code_style"`
	DateStyle       string `mapstructure:"date_style"`
	EpisodeFormat   string `mapstructure:"episode_format"`
}

type Scoring struct {
	// Modifiers is merged over the built-in modifier table, user values winning.
	Modifiers map[string]int `mapstructure:"modifiers"`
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
	PIN string `mapstructure:"pin"`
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
	// Hours is a comma-separated list of hours to search at. Minutes are randomized per
	// run and deliberately not configurable: staggering requests across users is polite,
	// and a configurable minute invites everyone to pick zero.
	Hours string `mapstructure:"hours"`
	// BindAddress overrides misc.bind_address for search traffic only. The special value
	// "*" disables the global bind address rather than overriding it, so search traffic
	// uses the OS default route.
	BindAddress string           `mapstructure:"bind_address"`
	Enabled     []string         `mapstructure:"enabled"`
	Easynews    EasynewsSearcher `mapstructure:"easynews"`
}

type EasynewsSearcher struct {
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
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
	Enabled []string        `mapstructure:"enabled"`
	Email   EmailNotifier   `mapstructure:"email"`
	Kodi    KodiNotifier    `mapstructure:"kodi"`
	Webhook WebhookNotifier `mapstructure:"webhook"`
}

type EmailNotifier struct {
	Host     string   `mapstructure:"host"`
	Port     int      `mapstructure:"port"`
	TLS      bool     `mapstructure:"tls"`
	Username string   `mapstructure:"username"`
	Password string   `mapstructure:"password"`
	From     string   `mapstructure:"from"`
	To       []string `mapstructure:"to"`
}

type KodiNotifier struct {
	Hostname string `mapstructure:"hostname"`
	HTTPPort int    `mapstructure:"http_port"`
	// TCPPort is unused: we reach Kodi over its JSON-RPC HTTP endpoint instead. The key is
	// still accepted so that a config setting it doesn't fail validation.
	TCPPort    int  `mapstructure:"tcp_port"`
	Notify     bool `mapstructure:"notify"`
	Individual bool `mapstructure:"individual"`
	// TVDir is Kodi's view of misc.tvdir, for path remapping when Kodi runs elsewhere.
	TVDir string `mapstructure:"tvdir"`
}

type WebhookNotifier struct {
	URL    string `mapstructure:"url"`
	Method string `mapstructure:"method"`
	// Headers keys arrive lowercased: viper case-insensitivises map values it reads from a
	// config file, and there's no way to opt out. Harmless for HTTP headers, which are
	// case-insensitive on the wire.
	Headers map[string]string `mapstructure:"headers"`
}

// HTTPCache is development-focused: it lets provider and searcher work be iterated on
// without hammering the upstream APIs, and records fixtures for tests.
type HTTPCache struct {
	Mode string        `mapstructure:"mode"`
	Dir  string        `mapstructure:"dir"`
	TTL  time.Duration `mapstructure:"ttl"`
}
