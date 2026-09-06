package config

import (
	"bytes"
	_ "embed"
	"fmt"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"sync"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"go.urandom.ca/stagehand/internal/log"
)

//go:embed default.yaml
var defaultConfig []byte

type validator func(*Root, Root) error

type binding struct {
	key  string
	env  string
	flag *pflag.Flag
}

type ConfigLoader struct {
	mu         sync.RWMutex
	bindings   []binding
	validators []validator
	// For Reload()
	lastConfig      Root
	loadedGlobs     []string
	loadedOverrides []string
}

var Loader = &ConfigLoader{}

// BindPFlag binds a pflag.Flag to a configuration key.  This is like viper.BindPFlag()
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

func (l *ConfigLoader) AddValidator(fn validator) {
	l.validators = append(l.validators, fn)
}

func (l *ConfigLoader) expandGlobs(globs []string) ([]string, error) {
	var all []string
	for _, glob := range globs {
		// TODO: support directories
		if paths, err := filepath.Glob(glob); err != nil {
			return nil, fmt.Errorf("config: invalid file pattern: %s", err)
		} else {
			if paths == nil {
				return nil, fmt.Errorf("config: %s was not found", glob)
			}
			all = append(all, paths...)
		}
	}
	return all, nil
}

// load reads the configuration from disk given the globs and list of key=value overrides,
// and returns the parsed configuration, a boolean indicating whether the configuration
// has changed since the last load, and an error if any occurred.
func (l *ConfigLoader) load(raw []byte, globs []string, overrides []string) (*Root, bool, error) {
	paths, err := l.expandGlobs(globs)
	if err != nil {
		return nil, false, fmt.Errorf("config globs failed to expand: %w", err)
	}
	// viper's docs say Reset() is intended for testing, but it's required to ensure
	// default values are applied in case we are reloading the configuration.
	viper.Reset()

	cfg := &Root{}

	if len(raw) > 0 {
		viper.SetConfigType("yaml")
		err := viper.MergeConfig(bytes.NewReader(raw))
		if err != nil {
			return nil, false, fmt.Errorf("failed to load raw config: %w", err)
		}
	}

	for _, path := range paths {
		viper.SetConfigFile(path)
		err := viper.MergeInConfig()
		if err != nil {
			return nil, false, fmt.Errorf("failed to read file %s: %w", path, err)
		}
	}
	for _, override := range overrides {
		parts := strings.Split(override, "=")
		log.Info("apply override", "key", parts[0], "value", parts[1])
		viper.Set(parts[0], parts[1])
	}

	// viper.BindPFlag() needs to be called after config files are merged but before
	// unmarshalling. Config.BindPFlag() queues the binding which is applied now.
	for _, binding := range l.bindings {
		if binding.flag != nil {
			viper.BindPFlag(binding.key, binding.flag)
		}
		if binding.env != "" {
			viper.BindEnv(binding.key, binding.env)
		}
	}

	err = viper.Unmarshal(cfg, viper.DecodeHook(
		mapstructure.ComposeDecodeHookFunc(
			func(f reflect.Type, t reflect.Type, data any) (any, error) {
				if f.Kind() != reflect.String || t != reflect.TypeFor[netip.AddrPort]() {
					return data, nil
				}
				return netip.ParseAddrPort(data.(string))
			},
		),
	))
	if err != nil {
		return nil, false, fmt.Errorf("unable to parse config: %v", err)
	}
	if err := l.validate(cfg, l.lastConfig); err != nil {
		return nil, false, err
	}
	changed := !reflect.DeepEqual(*cfg, l.lastConfig)
	l.lastConfig = *cfg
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

func (l *ConfigLoader) Load(globs []string, overrides []string) (Root, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cfg, _, err := l.load(defaultConfig, globs, overrides)
	if err != nil {
		log.Fatalf("invalid config: %v", err)
	}
	// Remember the last successfully loaded config globs/overrides for Reload()
	l.loadedGlobs = globs
	l.loadedOverrides = overrides
	return *cfg, nil
}

// Reload reads the configuration from disk given the globs and list of key=value
// overrides previously provided to Load(), and returns the parsed configuration, a
// boolean indicating whether the configuration has changed since the last load, and an
// error if any occurred.
// eventbus.
func (l *ConfigLoader) Reload() (Root, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.loadedGlobs) == 0 {
		return Root{}, false, fmt.Errorf("no config was ever loaded, cannot reload")
	}
	cfg, changed, err := l.load(defaultConfig, l.loadedGlobs, l.loadedOverrides)
	if err != nil {
		return Root{}, false, err
	}
	return *cfg, changed, err
}

func (l *ConfigLoader) WriteAs(path string) error {
	return viper.WriteConfigAs(path)
}

func (l *ConfigLoader) Get() Root {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.lastConfig
}
