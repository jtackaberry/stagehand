package settings

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Export writes the stored overrides as a config file fragment, so they can be moved into a
// file: pasted into one, the fragment resolves to the same values. Secrets are left out unless
// secrets is set, and a comment names each one left out, so it's clear the fragment isn't the
// whole story.
//
// Values are written typed, as a config file would have them (a list as a list, a duration as
// 4h), rather than as the text they were stored as, which would only resolve the same by way
// of the conversions a file doesn't need.
func (s *Settings) Export(ctx context.Context, secrets bool) (string, error) {
	if s.store == nil {
		return "", ErrNoStore
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	stored, err := s.fetch(ctx)
	if err != nil {
		return "", err
	}
	// Every stored row applied over the file, flags aside, which is what the rows say
	// whatever this invocation happens to be masking.
	cfg, err := s.candidate(ctx, nil)
	if err != nil {
		return "", err
	}
	keys := make([]string, 0, len(stored))
	for key := range stored {
		if Overridable(key) && s.loader.IsKnownKey(key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)

	tree := map[string]any{}
	var omitted []string
	for _, key := range keys {
		if s.loader.IsSensitive(key) && !secrets {
			omitted = append(omitted, key)
			continue
		}
		val, ok := Value(cfg, key)
		if !ok {
			// A key inside a map, such as a webhook header, has no field to read typed.
			val = stored[key]
		}
		setPath(tree, key, Plain(val))
	}

	var b strings.Builder
	b.WriteString("# Settings stored in Stagehand's database, as a config file fragment.\n")
	for _, key := range omitted {
		fmt.Fprintf(&b, "# %s is set, and left out because it's a secret.\n", key)
	}
	if len(tree) == 0 {
		if len(omitted) == 0 {
			b.WriteString("# Nothing is stored.\n")
		}
		return b.String(), nil
	}
	// Indented by two, as config files usually are, so the fragment pastes in without looking
	// out of place.
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(tree); err != nil {
		return "", fmt.Errorf("settings: cannot write the overrides as YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("settings: cannot write the overrides as YAML: %w", err)
	}
	return b.String(), nil
}
