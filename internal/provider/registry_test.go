package provider

import (
	"strings"
	"testing"
)

// A name that means nothing has to be refused rather than dropped: a provider silently missing
// from the order would never be consulted and never explain why.
func TestRegistryRejectsUnknownProviders(t *testing.T) {
	t.Parallel()

	registry, err := NewRegistry(Options{Enabled: []string{"thetvdb", "tvmaze", ""}})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	// Order is the caller's preference order and decides which provider is authoritative, so
	// it has to survive.
	if got := strings.Join(registry.Names(), ","); got != "thetvdb,tvmaze" {
		t.Errorf("enabled = %s, want thetvdb,tvmaze in that order", got)
	}

	if _, err := NewRegistry(Options{Enabled: []string{"thetvdbb"}}); err == nil {
		t.Error("a misspelled provider was accepted")
	}

	if _, err := registry.ByName("nonsense"); err == nil || !strings.Contains(err.Error(), "knows about") {
		t.Errorf("ByName(nonsense) = %v, want it reported as unknown", err)
	}

	// A provider that exists but is switched off is a different problem with a different fix.
	off, err := NewRegistry(Options{Enabled: []string{"thetvdb"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := off.ByName("tvmaze"); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Errorf("ByName(tvmaze) = %v, want it reported as not enabled", err)
	}
}
