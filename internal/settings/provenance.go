package settings

import (
	"context"
	"os"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
)

// redacted stands in for a secret in this package's own log output. It is deliberately not
// exported: what a display should show is the presenter's decision, and Entry.Secret is how
// this package says there is a decision to make.
const redacted = "<redacted>"

// Source names where a resolved value came from.
type Source string

const (
	SourceFlag     Source = "flag"
	SourceDatabase Source = "database"
	SourceEnv      Source = "env"
	SourceFile     Source = "file"
	SourceDefault  Source = "default"
)

// Entry describes one configuration key as it resolved.
//
// Provenance is for display and diagnosis only. Nothing branches on it, which is what makes
// it safe for it to be best-effort.
type Entry struct {
	Key    string
	Value  any
	Source Source

	// Shadows names the explicitly-set source a stored value beat, empty when it beat
	// nothing. This is the condition that makes a rotated credential appear to have no
	// effect, so it is worth reporting wherever a value is shown.
	Shadows Source

	// Masked reports a stored value that lost to a flag, which is the opposite direction
	// to Shadows and equally worth saying out loud.
	Masked bool

	Secret bool
}

// Provenance reports every key with its value and where that value came from.
//
// It reads through the cache like any other read. Forcing a refresh here would mean startup
// querying the settings table twice, once to resolve and again to check for shadowed values,
// and every config command doing the same.
func (s *Settings) Provenance(ctx context.Context) ([]Entry, error) {
	s.mu.Lock()
	defer s.notify()
	defer s.mu.Unlock()

	if err := s.ensure(ctx); err != nil {
		return nil, err
	}

	viper := s.loader.Viper()
	overridden := s.loader.Overridden()
	inFile := func(key string) bool { return viper.InConfig(key) }
	inEnv := func(key string) bool { _, ok := os.LookupEnv(s.loader.EnvName(key)); return ok }

	// A stored entry for a map-valued key may name something viper has never seen, so the
	// stored keys are unioned in rather than assumed to be a subset.
	keys := viper.AllKeys()
	for key := range s.applied {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)

	entries := make([]Entry, 0, len(keys))
	for _, key := range keys {
		value, ok := valueAt(s.merged, key)
		if !ok {
			continue
		}
		entry := Entry{Key: key, Value: value, Secret: s.loader.IsSensitive(key)}
		_, isStored := s.stored[key]
		_, isApplied := s.applied[key]

		// The order here is the resolution order. A flag or --set beats everything, a
		// stored value beats the environment and the file, and a key nobody has touched
		// falls through to the embedded default.
		switch {
		case overridden[key]:
			entry.Source = SourceFlag
			// Only a row that would otherwise have been applied counts as masked. A row
			// for a key that must come from a file was never in the running, so blaming
			// the flag for it would send someone looking in the wrong place.
			entry.Masked = isStored && Overridable(key)
		case isApplied:
			entry.Source = SourceDatabase
			switch {
			case inFile(key):
				entry.Shadows = SourceFile
			case inEnv(key):
				entry.Shadows = SourceEnv
			}
		case inEnv(key):
			entry.Source = SourceEnv
		case inFile(key):
			entry.Source = SourceFile
		default:
			entry.Source = SourceDefault
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// WarnShadowed logs one line per stored value that masks something set explicitly elsewhere.
//
// Called once at startup rather than on every refresh. The trap it guards against is a
// rotated credential having no effect because a stale stored override still wins, which is
// silent and genuinely confusing. Repeating the warning every time the cache expired would
// only teach people to ignore it.
func (s *Settings) WarnShadowed(ctx context.Context) {
	entries, err := s.Provenance(ctx)
	if err != nil {
		log.Debug("cannot check for shadowed settings", "error", err)
		return
	}
	for _, entry := range entries {
		if entry.Shadows == "" {
			continue
		}
		log.Warn("database override shadows a configured value",
			"key", entry.Key,
			"database", logValue(entry),
			string(entry.Shadows), configuredValue(entry, s.frozen),
		)
	}
}

// logValue keeps a secret out of this package's log output.
func logValue(entry Entry) any {
	if entry.Secret {
		return redacted
	}
	return entry.Value
}

// configuredValue returns the value that would have been in effect without the stored
// override, for the warning to show both sides.
func configuredValue(entry Entry, frozen map[string]any) any {
	if entry.Secret {
		return redacted
	}
	if value, ok := valueAt(frozen, entry.Key); ok {
		return value
	}
	return nil
}

// valueAt reads a dotted path out of a settings tree.
func valueAt(tree map[string]any, key string) (any, bool) {
	var cur any = tree
	for _, part := range strings.Split(key, ".") {
		nested, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = nested[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}
