// Package loader layers YAML files, environment variables, command-line flags and
// caller-supplied overrides into a typed configuration struct.
//
// It carries no knowledge of any particular program. The configuration struct arrives as a
// type parameter, and everything program-specific -- the embedded defaults, host-dependent
// defaults, extra decode hooks and validators -- is registered by the caller before the
// first Load.
package loader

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
type Validator[T any] func(cfg *T, last T) error

// Defaulter supplies defaults that can't be expressed as literals in the embedded
// defaults file, because they depend on the host: XDG directories, the user's home
// directory, the platform. Keys are dotted, and values win over the embedded file.
type Defaulter func() map[string]any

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
	hooks       []mapstructure.DecodeHookFunc

	// Derived from T alone, so computed once. See collectSensitive.
	sensitive func() map[string]bool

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
		sensitive:   sync.OnceValue(collectSensitive[T]),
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

// envKeyReplacer maps a configuration key onto the environment variable spelling.
//
// Declared once and used in both directions: viper is handed this to find a variable, and
// EnvName uses it to work out what viper would have looked for. Two copies of the rule would
// disagree silently, and the symptom would be a value that resolves correctly but gets
// reported as coming from somewhere else.
var envKeyReplacer = strings.NewReplacer(".", "_")

// EnvName returns the environment variable a configuration key is read from.
//
// The order of operations mirrors viper's: the prefix is joined on and the whole thing
// uppercased, and only then is the key rewritten.
func (l *Loader[T]) EnvName(key string) string {
	if l.envPrefix != "" {
		key = l.envPrefix + "_" + key
	}
	return envKeyReplacer.Replace(strings.ToUpper(key))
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
		v.SetEnvKeyReplacer(envKeyReplacer)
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

	for _, o := range parsedOverrides {
		// --set is a normal way to pass a password, so keep secrets out of the log.
		value := o.value
		if l.IsSensitive(o.key) {
			value = "<redacted>"
		}
		log.Debug("apply config override", "key", o.key, "value", value)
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

// Decode resolves a settings map into the configuration struct and validates the result,
// without touching any of the loader's own state.
//
// It exists for callers that layer a further source on top of what was loaded -- values
// held in a database, say -- and need them to convert exactly as they would have if they
// had arrived in a config file or on the command line. Anything else means a value
// resolving differently depending on where it came from.
//
// The decoder configuration must stay in step with viper's, which is why it is set here
// rather than left to the caller. WeaklyTypedInput is the load-bearing part: a value that
// arrives as a string, as everything from a flag or an environment variable does, only
// reaches an int, a slice or a bool through weak typing. Without it, "7", "4,11,16,21" and
// "off" all fail to decode.
func (l *Loader[T]) Decode(settings map[string]any) (T, error) {
	// Copied under the lock, then used outside it: a validator is caller-supplied code and
	// holding a read lock across it invites a deadlock if it touches the loader.
	l.mu.RLock()
	last := l.lastConfig
	hook := l.decodeHook()
	validators := make([]Validator[T], len(l.validators))
	copy(validators, l.validators)
	l.mu.RUnlock()

	var zero T
	cfg := new(T)
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Metadata:         nil,
		WeaklyTypedInput: true,
		DecodeHook:       hook,
		Result:           cfg,
	})
	if err != nil {
		return zero, fmt.Errorf("config: cannot build decoder: %w", err)
	}
	if err := decoder.Decode(settings); err != nil {
		return zero, fmt.Errorf("config: unable to parse: %w", err)
	}
	for _, validator := range validators {
		if err := validator(cfg, last); err != nil {
			return zero, err
		}
	}
	return *cfg, nil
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
