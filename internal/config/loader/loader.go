// Package config loads layered YAML configuration into a typed struct.
// Package loader layers YAML files, environment variables, command-line flags and
// caller-supplied overrides into a typed configuration struct.
//
// It carries no knowledge of any particular program. The configuration struct arrives as a
// type parameter, and everything program-specific -- the embedded defaults, host-dependent
// defaults, extra decode hooks, validators, and dynamic override sources -- is registered
// by the caller before the first Load.
package loader

import (
	"fmt"
	"net/netip"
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
type Validator[T any] func(cfg *T, last T) error

// Defaulter supplies defaults that can't be expressed as literals in the embedded
// defaults file, because they depend on the host: XDG directories, the user's home
// directory, the platform. Keys are dotted, and values win over the embedded file.
type Defaulter func() map[string]any

// OverrideProvider supplies dynamic overrides discovered at load time, such as values
// stored in a database. They outrank the config file and the environment, but yield to
// keys the user named explicitly with a flag or --set. See [Loader.Overridden].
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

type Loader[T any] struct {
	mu sync.RWMutex

	// Registered by the application, before the first Load.
	rawDefaults []byte
	envPrefix   string
	bindings    []binding
	defaulters  []Defaulter
	validators  []Validator[T]
	providers   []OverrideProvider
	hooks       []mapstructure.DecodeHookFunc

	// Current state, replaced wholesale by a successful load.
	v          *viper.Viper
	lastConfig T
	overridden map[string]bool

	// For Reload()
	loaded          bool
	loadedGlobs     []string
	loadedOverrides []string
}

// New returns a loader whose defaults layer is seeded from the given YAML document, which
// is normally embedded in the calling package.
func New[T any](rawDefaults []byte) *Loader[T] {
	return &Loader[T]{
		rawDefaults: rawDefaults,
		overridden:  map[string]bool{},
		v:           viper.New(),
	}
}

// BindPFlag binds a pflag.Flag to a configuration key. This is like viper.BindPFlag()
// except that it registers the binding so that the application is deferred until Load().
func (l *Loader[T]) BindPFlag(key string, flag *pflag.Flag) {
	l.bindings = append(l.bindings, binding{key: key, flag: flag})
}

func (l *Loader[T]) BindEnv(key, env string) {
	l.bindings = append(l.bindings, binding{key: key, env: env})
}

func (l *Loader[T]) BindPFlagEnv(key string, flag *pflag.Flag, env string) {
	l.bindings = append(l.bindings, binding{key: key, env: env, flag: flag})
}

func (l *Loader[T]) AddValidator(fn Validator[T]) {
	l.validators = append(l.validators, fn)
}

func (l *Loader[T]) AddDefaulter(fn Defaulter) {
	l.defaulters = append(l.defaulters, fn)
}

func (l *Loader[T]) AddOverrideProvider(fn OverrideProvider) {
	l.providers = append(l.providers, fn)
}

// AddDecodeHook registers an additional mapstructure decode hook, for config fields whose
// type viper can't populate on its own.
func (l *Loader[T]) AddDecodeHook(fn mapstructure.DecodeHookFunc) {
	l.hooks = append(l.hooks, fn)
}

// SetEnvPrefix makes every configuration key readable from an environment variable, named
// by upper-casing the prefix and the key and replacing dots with underscores. With prefix
// "MYAPP", logging.level comes from MYAPP_LOGGING_LEVEL.
//
// This works because every key in the surface has a default, which is what puts it in
// viper's key list. Viper resolves environment variables lazily and cannot enumerate them,
// so a key that existed only in the environment would be invisible when unmarshalling.
// [Loader.BindEnv] remains for binding a single key to a name of its own choosing.
func (l *Loader[T]) SetEnvPrefix(prefix string) {
	l.envPrefix = prefix
}

// expandGlobs turns the given path patterns into a list of files to merge, in order.
//
// A pattern containing glob metacharacters that matches nothing is not an error, on the
// theory that the caller is pointing at a conventional location that need not exist. A
// literal path is: the user named that file, so failing to find it is worth complaining
// about. A directory expands to the *.yaml files directly inside it.
func (l *Loader[T]) expandGlobs(globs []string) ([]string, error) {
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
func (l *Loader[T]) applyDefaults(v *viper.Viper) error {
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

// decodeHook composes the hooks used to unmarshal the configuration struct.
//
// viper.DecodeHook() replaces viper's built-in hook rather than adding to it, so the
// duration and comma-separated-slice hooks have to be re-supplied here or values like
// "24h" and "a,b" quietly stop working.
func (l *Loader[T]) decodeHook() mapstructure.DecodeHookFunc {
	hooks := []mapstructure.DecodeHookFunc{
		mapstructure.StringToTimeDurationHookFunc(),
		stringToSlice,
		stringToAddrPort,
		stringToBool,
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
func (l *Loader[T]) load(globs []string, overrides []string) (*T, bool, error) {
	paths, err := l.expandGlobs(globs)
	if err != nil {
		return nil, false, err
	}
	parsedOverrides, err := parseOverrides(overrides)
	if err != nil {
		return nil, false, err
	}

	v := viper.New()
	if l.envPrefix != "" {
		v.SetEnvPrefix(l.envPrefix)
		v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		v.AutomaticEnv()
	}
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

	cfg := new(T)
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

func (l *Loader[T]) validate(cfg *T, last T) error {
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
func (l *Loader[T]) Load(globs []string, overrides []string) (T, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cfg, _, err := l.load(globs, overrides)
	if err != nil {
		var zero T
		return zero, err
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
func (l *Loader[T]) Reload() (T, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.loaded {
		var zero T
		return zero, false, fmt.Errorf("config: nothing has been loaded yet, cannot reload")
	}
	cfg, changed, err := l.load(l.loadedGlobs, l.loadedOverrides)
	if err != nil {
		return l.lastConfig, false, err
	}
	return *cfg, changed, nil
}

// Get returns the most recently loaded configuration.
func (l *Loader[T]) Get() T {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.lastConfig
}

// Viper returns the viper instance backing the current configuration, for callers that
// need to enumerate keys or report provenance. The instance is replaced on every load, so
// call this each time rather than holding onto the result.
func (l *Loader[T]) Viper() *viper.Viper {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.v
}

// Overridden reports the keys supplied by --set or by a changed bound flag. Keys are
// lowercased to match viper's normalization.
func (l *Loader[T]) Overridden() map[string]bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make(map[string]bool, len(l.overridden))
	for key := range l.overridden {
		out[key] = true
	}
	return out
}

func (l *Loader[T]) WriteAs(path string) error {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.v.WriteConfigAs(path)
}

// stringToAddrPort lets a configuration field be a netip.AddrPort written as "host:port".
// Built in rather than left to each caller, because the type is from the standard library
// and costs nothing to support.
func stringToAddrPort(f reflect.Type, t reflect.Type, data any) (any, error) {
	if f.Kind() != reflect.String || t != reflect.TypeFor[netip.AddrPort]() {
		return data, nil
	}
	return netip.ParseAddrPort(data.(string))
}

// stringToSlice splits a comma-separated string when the target is a slice of anything.
//
// mapstructure's own StringToSliceHookFunc only fires when the target is exactly []string: it
// requires the destination to be reflect.SliceOf(source). So a value arriving from a flag or
// an environment variable and destined for, say, []int is handed over whole and then fails to
// parse as a single element. Viper carries an unexported hook of its own for the same reason.
//
// Elements are trimmed, so "4, 11, 16" works as well as "4,11,16".
func stringToSlice(f reflect.Type, t reflect.Type, data any) (any, error) {
	if f.Kind() != reflect.String || t.Kind() != reflect.Slice {
		return data, nil
	}
	// A string converts to []byte directly and must not be split on commas.
	if t.Elem().Kind() == reflect.Uint8 {
		return data, nil
	}
	raw := data.(string)
	if raw == "" {
		return []string{}, nil
	}
	parts := strings.Split(raw, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts, nil
}

// stringToBool accepts the on/off/yes/no spellings people write in config files.
//
// YAML 1.1 treated them as booleans and YAML 1.2 doesn't, so a modern parser hands them over
// as plain strings, and strconv.ParseBool rejects them. Without this, "enabled: off" fails
// with a type error that reads like a bug in the program rather than a spelling the parser
// doesn't accept.
func stringToBool(f reflect.Type, t reflect.Type, data any) (any, error) {
	if f.Kind() != reflect.String || t.Kind() != reflect.Bool {
		return data, nil
	}
	switch strings.ToLower(strings.TrimSpace(data.(string))) {
	case "on", "yes", "y":
		return true, nil
	case "off", "no", "n":
		return false, nil
	}
	// Anything else is left to the ordinary conversion, so "true", "1" and genuine
	// nonsense all behave as they did.
	return data, nil
}
