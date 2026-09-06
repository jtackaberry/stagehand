package config

import (
	_ "embed"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"

	"github.com/adrg/xdg"

	"go.urandom.ca/stagehand/internal/log"
)

// default.yaml holds every default that can be written down as a literal. Defaults that
// depend on the host are computed in computedDefaults() below.
//
//go:embed default.yaml
var defaultConfig []byte

// Loader is the default loader instance. Tests, and anything else that needs isolation,
// should call New() instead of using it.
var Loader = New()

// New returns a loader wired up for this application: embedded defaults, host-dependent
// defaults, decode hooks, and validators.
func New() *ConfigLoader {
	l := newLoader(defaultConfig)
	l.AddDefaulter(computedDefaults)
	l.AddDecodeHook(stringToAddrPort)
	l.AddValidator(validate)
	return l
}

// DefaultConfigGlobs returns the config file patterns used when the user names none. The
// pattern form matters: a glob that matches nothing is not an error, so a fresh install
// with no config file still starts.
func DefaultConfigGlobs() []string {
	return []string{filepath.Join(xdg.ConfigHome, "stagehand", "*.yaml")}
}

// computedDefaults supplies the defaults that can't be literals in default.yaml because
// they depend on the host: XDG directories, the user's home directory, and the platform's
// path conventions.
//
// TODO: on Windows these belong under %AppData%\Stagehand, but adrg/xdg maps ConfigHome to
// %LOCALAPPDATA%. Revisit if the tray support ever happens.
func computedDefaults() map[string]any {
	defaults := map[string]any{
		"misc.logdir":          filepath.Join(xdg.CacheHome, "stagehand"),
		"database.sqlite.path": filepath.Join(xdg.ConfigHome, "stagehand", "tv.db"),
		"httpcache.dir":        filepath.Join(xdg.CacheHome, "stagehand", "httpcache"),
		"naming.separator":     separator(),
	}
	if home, err := os.UserHomeDir(); err == nil {
		defaults["misc.tvdir"] = filepath.Join(home, "tv")
	}
	return defaults
}

// separator is the character spaces are replaced with in path components. Windows users
// expect spaces in filenames, Unix users mostly don't.
func separator() string {
	if runtime.GOOS == "windows" {
		return " "
	}
	return "_"
}

// validate checks the values viper can't check for us. Type errors are caught by
// unmarshalling. This covers enums and, later, format strings.
//
// Every message names the offending key, because "invalid value" in a startup failure
// tells the operator nothing about which of eighty keys to go and look at.
func validate(cfg *Root, last Root) error {
	if log.GetLevelFromString(cfg.Misc.LogLevel) == log.LevelUnknown {
		return fmt.Errorf("config: misc.loglevel: %q is not a valid log level (warn, info, debug, trace, error, fatal, http)",
			cfg.Misc.LogLevel)
	}
	if !slices.Contains([]string{"sqlite", "postgres"}, cfg.Database.Type) {
		return fmt.Errorf("config: database.type: %q is not a supported backend (sqlite, postgres)",
			cfg.Database.Type)
	}
	if !slices.Contains([]string{"off", "read", "record"}, cfg.HTTPCache.Mode) {
		return fmt.Errorf("config: httpcache.mode: %q is not a valid mode (off, read, record)",
			cfg.HTTPCache.Mode)
	}
	// TODO: naming.{season_dir_format,code_style,date_style,episode_format} must be
	// validated here rather than at first use, so a typo fails startup instead of
	// producing a badly named file hours later. Needs the placeholder expander and the
	// strftime subset from internal/naming, which doesn't exist yet.
	//
	// TODO: searchers.hours needs the same treatment once internal/settings owns the
	// parse, and the *.enabled lists want checking against the known plugin names once
	// those packages exist.
	return nil
}

// stringToAddrPort lets a config field be a netip.AddrPort written as "host:port".
// Nothing in the surface uses it yet, but it costs nothing to keep registered.
func stringToAddrPort(f reflect.Type, t reflect.Type, data any) (any, error) {
	if f.Kind() != reflect.String || t != reflect.TypeFor[netip.AddrPort]() {
		return data, nil
	}
	return netip.ParseAddrPort(data.(string))
}
