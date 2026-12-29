package config

import (
	"fmt"
	"slices"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/naming"
	"go.urandom.ca/stagehand/internal/tv"
)

// validate checks the values viper can't check for us. Type errors are caught by
// unmarshalling; this covers enums, ranges, and format strings.
//
// Every message names the offending key, because "invalid value" in a startup failure tells
// the operator nothing about which of eighty keys to go and look at.
func validate(cfg *Root, last Root) error {
	if log.GetLevelFromString(cfg.Misc.LogLevel) == log.LevelUnknown {
		return fmt.Errorf("config: misc.loglevel: %q is not a valid log level (warn, info, debug, trace, error, fatal, http)",
			cfg.Misc.LogLevel)
	}
	if cfg.Misc.LogBuffer < 0 {
		return fmt.Errorf("config: misc.logbuffer: %d is negative", cfg.Misc.LogBuffer)
	}
	if !slices.Contains([]string{"sqlite", "postgres"}, cfg.Database.Type) {
		return fmt.Errorf("config: database.type: %q is not a supported backend (sqlite, postgres)",
			cfg.Database.Type)
	}
	for _, hour := range cfg.Searchers.Hours {
		if hour < 0 || hour > 23 {
			return fmt.Errorf("config: searchers.hours: %d is not an hour of the day (0-23)", hour)
		}
	}
	if t := cfg.Notifiers.Kodi.Transport; t != "tcp" && t != "http" {
		return fmt.Errorf("config: notifiers.kodi.transport: %q is neither tcp nor http", t)
	}
	if cfg.Searchers.ResultsTTL < 0 {
		return fmt.Errorf("config: searchers.results_ttl: %s is negative", cfg.Searchers.ResultsTTL)
	}
	if len(cfg.Misc.Audio) == 0 {
		return fmt.Errorf("config: misc.audio: empty, so no audio would ever be acceptable (want e.g. [original])")
	}
	if err := tv.ValidateAudio(cfg.Misc.Audio); err != nil {
		return fmt.Errorf("config: misc.audio: %w", err)
	}
	// The lists a new series starts from follow the series' own rules, so a bad one fails here
	// and not when the first series is added.
	if _, _, err := cfg.Defaults.Range(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if cfg.Retrievers.MaxAttempts < 1 {
		return fmt.Errorf("config: retrievers.max_attempts: %d would never try anything (want 1 or more)",
			cfg.Retrievers.MaxAttempts)
	}
	if _, err := cfg.Web.Hosts(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if _, err := cfg.Scoring.Bands(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// Compile's errors start with the bare key, such as "episode_format: ...".
	if _, err := naming.Compile(cfg.Naming.Format()); err != nil {
		return fmt.Errorf("config: naming.%w", err)
	}
	// naming.date_style is deliberately unchecked. Any string is a syntactically valid Go
	// time layout, so there is nothing to reject: a layout that doesn't do what the user
	// meant still formats without error.
	return nil
}
