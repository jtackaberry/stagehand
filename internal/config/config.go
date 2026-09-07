// Package config declares this application's configuration surface and wires up the
// loader that populates it.
//
// The layering mechanism lives in the loader subpackage and knows nothing about Stagehand.
// This package supplies the three things that are ours: the Root struct, the embedded
// defaults, and the callbacks registered below.
package config

import (
	_ "embed"
	"sync"

	"go.urandom.ca/stagehand/internal/config/loader"
)

// default.yaml holds every default that can be written down as a literal. Defaults that
// depend on the host are computed in computedDefaults instead.
//
//go:embed default.yaml
var defaultConfig []byte

// EnvPrefix names the environment variables that map onto configuration keys, so
// misc.loglevel is also STAGEHAND_MISC_LOGLEVEL.
const EnvPrefix = "STAGEHAND"

// Loader and Validator save callers from naming the generic instantiation, and mean nothing
// outside this package has to import the loader subpackage.
type Loader = loader.Loader[Root]
type Validator = loader.Validator[Root]

// Global is the loader the running program uses. Tests, and anything else that needs
// isolation, should call New instead.
var Global = New()

// New returns a loader wired up for this application.
func New() *Loader {
	l := loader.New[Root](defaultConfig)
	l.SetEnvPrefix(EnvPrefix)
	l.AddDefaulter(computedDefaults)
	l.AddValidator(validate)
	return l
}

// Defaults returns the configuration as it stands with no config file, environment, or
// flags in play. It exists so a command-line flag can advertise the real default in its
// help text instead of repeating a literal that would drift.
//
// Computed once: nothing here depends on anything that changes while the process runs.
var Defaults = sync.OnceValue(func() Root {
	cfg, err := New().Load(nil, nil)
	if err != nil {
		// The embedded defaults failing to load or validate is a build-time mistake, not
		// something an operator can cause or fix.
		panic("config: embedded defaults are invalid: " + err.Error())
	}
	return cfg
})
