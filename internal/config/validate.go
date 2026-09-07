package config

import (
	"fmt"
	"slices"

	"go.urandom.ca/stagehand/internal/log"
)

// validate checks the values viper can't check for us. Type errors are caught by
// unmarshalling; this covers enums and, later, format strings.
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
