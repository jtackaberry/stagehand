package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
)

// Label is how a provider is named to people, as its owners write it, where its name is what
// configuration calls it.
func Label(name string) string {
	switch name {
	case "thetvdb":
		return "TheTVDB"
	case "tvmaze":
		return "TVmaze"
	}
	return name
}

// Options describe which providers to build and how.
//
// Configuration is not read here. The caller resolves its own settings and hands over the
// results, which keeps this package free of any particular program's configuration shape and
// means a test can construct a registry without one.
type Options struct {
	// Enabled names the providers to build, in preference order. A name that means nothing is
	// reported rather than ignored, since silently dropping it would leave someone wondering
	// why their provider never gets consulted.
	Enabled []string

	// Client is what every provider makes its requests with. Caching, rate limiting and
	// retries live in its transport.
	Client *http.Client

	TheTVDB TheTVDBOptions
	TVmaze  TVmazeOptions
}

// Registry holds the built providers in preference order.
//
// The order matters and is the caller's: it decides which provider is authoritative when two
// disagree about a series.
type Registry struct {
	providers []Provider
}

// NewRegistry builds the enabled providers.
func NewRegistry(opts Options) (*Registry, error) {
	registry := &Registry{}
	for _, name := range opts.Enabled {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case theTVDBName:
			registry.providers = append(registry.providers, NewTheTVDB(TheTVDBOptions{
				Client:   opts.Client,
				PIN:      opts.TheTVDB.PIN,
				Language: opts.TheTVDB.Language,
			}))
		case "":
			continue
		case tvmazeName:
			registry.providers = append(registry.providers, NewTVmaze(TVmazeOptions{
				Client: opts.Client,
			}))
		default:
			return nil, fmt.Errorf("provider: %q is not a provider this build knows about", name)
		}
	}
	log.Debug("providers enabled", "order", registry.Names())
	return registry, nil
}

// Enabled returns the providers in preference order.
func (r *Registry) Enabled() []Provider {
	return slices.Clone(r.providers)
}

// Names returns the enabled provider names, in the same order.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.providers))
	for _, p := range r.providers {
		names = append(names, p.Name())
	}
	return names
}

// ByName returns one provider. A name that is known but not enabled is worth distinguishing
// from one that means nothing at all, because the fix differs.
func (r *Registry) ByName(name string) (Provider, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, p := range r.providers {
		if p.Name() == name {
			return p, nil
		}
	}
	if slices.Contains(Known(), name) {
		return nil, fmt.Errorf("provider: %s is not enabled", name)
	}
	return nil, fmt.Errorf("provider: %q is not a provider this build knows about", name)
}

// Known lists every provider this build can construct, enabled or not.
func Known() []string {
	return []string{theTVDBName, tvmazeName}
}
