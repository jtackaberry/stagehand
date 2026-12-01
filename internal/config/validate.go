package config

import (
	"fmt"
	"io"
	"slices"
	"text/template"
	"time"

	"go.urandom.ca/stagehand/internal/log"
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
	if !slices.Contains([]string{"sqlite", "postgres"}, cfg.Database.Type) {
		return fmt.Errorf("config: database.type: %q is not a supported backend (sqlite, postgres)",
			cfg.Database.Type)
	}
	for _, hour := range cfg.Searchers.Hours {
		if hour < 0 || hour > 23 {
			return fmt.Errorf("config: searchers.hours: %d is not an hour of the day (0-23)", hour)
		}
	}
	if len(cfg.Misc.Audio) == 0 {
		return fmt.Errorf("config: misc.audio: empty, so no audio would ever be acceptable (want e.g. [original])")
	}
	if err := tv.ValidateAudio(cfg.Misc.Audio); err != nil {
		return fmt.Errorf("config: misc.audio: %w", err)
	}
	if cfg.Retrievers.MaxAttempts < 1 {
		return fmt.Errorf("config: retrievers.max_attempts: %d would never try anything (want 1 or more)",
			cfg.Retrievers.MaxAttempts)
	}
	if _, err := cfg.Scoring.Bands(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	for key, format := range map[string]string{
		"naming.season_dir_format": cfg.Naming.SeasonDirFormat,
		"naming.code_style":        cfg.Naming.CodeStyle,
		"naming.episode_format":    cfg.Naming.EpisodeFormat,
	} {
		if err := validateNamingTemplate(format); err != nil {
			return fmt.Errorf("config: %s: %w", key, err)
		}
	}
	// naming.date_style is deliberately unchecked. Any string is a syntactically valid Go
	// time layout, so there is nothing to reject: a layout that doesn't do what the user
	// meant still formats without error.
	return nil
}

// validateNamingTemplate checks a naming format at load time rather than at first use, so a
// typo fails startup instead of producing a badly named file three hours later.
//
// Parsing catches malformed syntax and executing against a sample catches a field that
// doesn't exist, which parsing alone would let through: {{.Bogus}} is valid template syntax
// and only fails when something tries to evaluate it.
func validateNamingTemplate(format string) error {
	tmpl, err := template.New("naming").Option("missingkey=error").Parse(format)
	if err != nil {
		return err
	}
	sample := NamingVars{
		Show:    "Example Show",
		Code:    "s01e01",
		Title:   "Pilot",
		Season:  1,
		Episode: 1,
		Date:    time.Now().UTC().Format("2006.01.02"),
	}
	if err := tmpl.Execute(io.Discard, sample); err != nil {
		return err
	}
	return nil
}
