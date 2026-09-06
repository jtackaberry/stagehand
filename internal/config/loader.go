// Package config loads layered YAML configuration into a typed struct.
//
// This file is deliberately application-agnostic so it can be copied between projects
// unchanged. Everything specific to a given program -- the Root struct, the embedded
// defaults, the computed defaults, the decode hooks and the validators -- is registered
// from config.go instead of being wired in here. The only application symbol referenced
// below is the Root type.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.yaml.in/yaml/v3"

	"go.urandom.ca/stagehand/internal/log"
)

// Validator checks a freshly loaded configuration, and may compare it against the
// previously loaded one. Returning an error fails the load, leaving the last good
// configuration in place. Error messages should name the offending key.
type Validator func(cfg *Root, last Root) error

// Defaulter supplies defaults that can't be expressed as literals in the embedded
// defaults file, because they depend on the host: XDG directories, the user's home
// directory, the platform. Keys are dotted, and values win over the embedded file.
type Defaulter func() map[string]any

// OverrideProvider supplies dynamic overrides discovered at load time, such as values
// stored in a database. They outrank the config file and the environment, but yield to
// keys the user named explicitly with a flag or --set. See [ConfigLoader.Overridden].
//
// The callback runs while the loader holds its write lock, so it must not call back into
// the loader.
type OverrideProvider func() map[string]any

type binding struct {
	key  string
	env  string
	flag *pflag.Flag
}

type override struct {
	key   string
	value string
}

type ConfigLoader struct {
	mu sync.RWMutex

	// Registered by the application, before the first Load.
	rawDefaults []byte
	bindings    []binding
	defaulters  []Defaulter
	validators  []Validator
	providers   []OverrideProvider
	hooks       []mapstructure.DecodeHookFunc

	// Current state, replaced wholesale by a successful load.
	v          *viper.Viper
	lastConfig Root
	overridden map[string]bool

	// For Reload()
	loaded          bool
	loadedGlobs     []string
	loadedOverrides []string
}

// newLoader returns a loader whose defaults layer is seeded from the given YAML document,
// which is normally an embedded file. Application wiring lives in config.go -- see [New].
func newLoader(rawDefaults []byte) *ConfigLoader {
	return &ConfigLoader{
		rawDefaults: rawDefaults,
		overridden:  map[string]bool{},
		v:           viper.New(),
	}
}

// BindPFlag binds a pflag.Flag to a configuration key. This is like viper.BindPFlag()
// except that it registers the binding so that the application is deferred until Load().
func (l *ConfigLoader) BindPFlag(key string, flag *pflag.Flag) {
	l.bindings = append(l.bindings, binding{key: key, flag: flag})
}

func (l *ConfigLoader) BindEnv(key, env string) {
	l.bindings = append(l.bindings, binding{key: key, env: env})
}

func (l *ConfigLoader) BindPFlagEnv(key string, flag *pflag.Flag, env string) {
	l.bindings = append(l.bindings, binding{key: key, env: env, flag: flag})
}

func (l *ConfigLoader) AddValidator(fn Validator) {
	l.validators = append(l.validators, fn)
}

func (l *ConfigLoader) AddDefaulter(fn Defaulter) {
	l.defaulters = append(l.defaulters, fn)
}

func (l *ConfigLoader) AddOverrideProvider(fn OverrideProvider) {
	l.providers = append(l.providers, fn)
}

// AddDecodeHook registers an additional mapstructure decode hook, for config fields whose
// type viper can't populate on its own.
func (l *ConfigLoader) AddDecodeHook(fn mapstructure.DecodeHookFunc) {
	l.hooks = append(l.hooks, fn)
}

// expandGlobs turns the given path patterns into a list of files to merge, in order.
//
// A pattern containing glob metacharacters that matches nothing is not an error, on the
// theory that the caller is pointing at a conventional location that need not exist. A
// literal path is: the user named that file, so failing to find it is worth complaining
// about. A directory expands to the *.yaml files directly inside it.
func (l *ConfigLoader) expandGlobs(globs []string) ([]string, error) {
	var all []string
	for _, glob := range globs {
		if fi, err := os.Stat(glob); err == nil && fi.IsDir() {
			glob = filepath.Join(glob, "*.yaml")
		}
		paths, err := filepath.Glob(glob)
		if err != nil {
			return nil, fmt.Errorf("config: invalid file pattern %q: %w", glob, err)
		}
		if len(paths) == 0 && !strings.ContainsAny(glob, "*?[") {
			return nil, fmt.Errorf("config: %s was not found", glob)
		}
		sort.Strings(paths)
		all = append(all, paths...)
	}
	return all, nil
}

// parseOverrides parses key=value pairs as supplied by --set. The value may itself
// contain '=' -- postgres URLs and webhook headers both do -- so only the first one
// separates.
func parseOverrides(overrides []string) ([]override, error) {
	parsed := make([]override, 0, len(overrides))
	for _, raw := range overrides {
		key, value, found := strings.Cut(raw, "=")
		if !found || key == "" {
			return nil, fmt.Errorf("config: override %q is not in key=value form", raw)
		}
		parsed = append(parsed, override{key: key, value: value})
	}
	return parsed, nil
}

// applyDefaults populates viper's defaults layer. The embedded file goes in first and
// registered Defaulters override it, so a host-dependent default can replace a
// placeholder.
//
// These go through SetDefault rather than being merged as config, which keeps
// viper.InConfig() meaningful: it stays an answer to "did an operator write this down?"
//
// Sections are handed to SetDefault whole. Viper stores a nested map default in the same
// tree a dotted key would reach, so layering still resolves per key -- a config file that
// supplies part of a section does not wipe the defaults for the rest of it.
func (l *ConfigLoader) applyDefaults(v *viper.Viper) error {
	if len(l.rawDefaults) > 0 {
		var raw map[string]any
		if err := yaml.Unmarshal(l.rawDefaults, &raw); err != nil {
			return fmt.Errorf("config: embedded defaults are invalid: %w", err)
		}
		for key, val := range raw {
			v.SetDefault(strings.ToLower(key), val)
		}
	}
	for _, fn := range l.defaulters {
		for key, val := range fn() {
			v.SetDefault(strings.ToLower(key), val)
		}
	}
	return nil
}

// decodeHook composes the hooks used to unmarshal into Root.
//
// viper.DecodeHook() replaces viper's built-in hook rather than adding to it, so the
// duration and comma-separated-slice hooks have to be re-supplied here or values like
// "24h" and "a,b" quietly stop working.
func (l *ConfigLoader) decodeHook() mapstructure.DecodeHookFunc {
	hooks := []mapstructure.DecodeHookFunc{
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
	}
	return mapstructure.ComposeDecodeHookFunc(append(hooks, l.hooks...)...)
}

// load builds a fresh viper instance, layers every source into it, and unmarshals.
//
// The instance is rebuilt from scratch on every load rather than being reset in place,
// because viper offers no way to retract a value: MergeInConfig() merges and Set() is
// permanent. Reusing an instance would mean a key deleted from a config file, or an
// override that has gone away, keeps its old value forever.
//
// Callers must hold l.mu.
func (l *ConfigLoader) load(globs []string, overrides []string) (*Root, bool, error) {
	paths, err := l.expandGlobs(globs)
	if err != nil {
		return nil, false, err
	}
	parsedOverrides, err := parseOverrides(overrides)
	if err != nil {
		return nil, false, err
	}

	v := viper.New()
	if err := l.applyDefaults(v); err != nil {
		return nil, false, err
	}

	for _, path := range paths {
		log.Debug("reading config file", "path", path)
		v.SetConfigFile(path)
		if err := v.MergeInConfig(); err != nil {
			return nil, false, fmt.Errorf("config: failed to read %s: %w", path, err)
		}
	}

	// viper.BindPFlag() needs to be called after config files are merged but before
	// unmarshalling. ConfigLoader.BindPFlag() queues the binding, which is applied now.
	for _, b := range l.bindings {
		if b.flag != nil {
			if err := v.BindPFlag(b.key, b.flag); err != nil {
				return nil, false, fmt.Errorf("config: cannot bind flag for %s: %w", b.key, err)
			}
		}
		if b.env != "" {
			if err := v.BindEnv(b.key, b.env); err != nil {
				return nil, false, fmt.Errorf("config: cannot bind env for %s: %w", b.key, err)
			}
		}
	}

	overridden := make(map[string]bool)
	for _, b := range l.bindings {
		if b.flag != nil && b.flag.Changed {
			overridden[strings.ToLower(b.key)] = true
		}
	}
	for _, o := range parsedOverrides {
		overridden[strings.ToLower(o.key)] = true
	}

	// Dynamic overrides go into viper's override layer, which outranks the config file
	// and the environment. Keys the user named explicitly are skipped: the override layer
	// also outranks bound flags, so without the skip a stored value would beat the flag
	// the user just typed.
	for _, provider := range l.providers {
		for key, val := range provider() {
			if overridden[strings.ToLower(key)] {
				log.Debug("dynamic override masked by flag", "key", key)
				continue
			}
			v.Set(key, val)
		}
	}
	for _, o := range parsedOverrides {
		log.Debug("apply config override", "key", o.key, "value", o.value)
		v.Set(o.key, o.value)
	}

	cfg := &Root{}
	if err := v.Unmarshal(cfg, viper.DecodeHook(l.decodeHook())); err != nil {
		return nil, false, fmt.Errorf("config: unable to parse: %w", err)
	}
	if err := l.validate(cfg, l.lastConfig); err != nil {
		return nil, false, err
	}

	changed := !reflect.DeepEqual(*cfg, l.lastConfig)
	l.v = v
	l.lastConfig = *cfg
	l.overridden = overridden
	return cfg, changed, nil
}

func (l *ConfigLoader) validate(cfg *Root, last Root) error {
	for _, validator := range l.validators {
		if err := validator(cfg, last); err != nil {
			return err
		}
	}
	return nil
}

// Load reads the configuration from the given file patterns, applying the given
// key=value overrides on top. Unlike the rest of the loader's errors, a failure here is
// fatal to the caller: there is no previous configuration to fall back on.
func (l *ConfigLoader) Load(globs []string, overrides []string) (Root, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cfg, _, err := l.load(globs, overrides)
	if err != nil {
		return Root{}, err
	}
	// Remember what we loaded so Reload() can repeat it.
	l.loaded = true
	l.loadedGlobs = globs
	l.loadedOverrides = overrides
	return *cfg, nil
}

// Reload repeats the last Load, and reports whether the resolved configuration changed.
// On failure the last good configuration is returned unchanged, so a caller that reloads
// on a timer can log the error and carry on.
func (l *ConfigLoader) Reload() (Root, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.loaded {
		return Root{}, false, fmt.Errorf("config: nothing has been loaded yet, cannot reload")
	}
	cfg, changed, err := l.load(l.loadedGlobs, l.loadedOverrides)
	if err != nil {
		return l.lastConfig, false, err
	}
	return *cfg, changed, nil
}

// Get returns the most recently loaded configuration.
func (l *ConfigLoader) Get() Root {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.lastConfig
}

// Viper returns the viper instance backing the current configuration, for callers that
// need to enumerate keys or report provenance. The instance is replaced on every load, so
// call this each time rather than holding onto the result.
func (l *ConfigLoader) Viper() *viper.Viper {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.v
}

// Overridden reports the keys supplied by --set or by a changed bound flag. Keys are
// lowercased to match viper's normalization.
func (l *ConfigLoader) Overridden() map[string]bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make(map[string]bool, len(l.overridden))
	for key := range l.overridden {
		out[key] = true
	}
	return out
}

func (l *ConfigLoader) WriteAs(path string) error {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.v.WriteConfigAs(path)
}
