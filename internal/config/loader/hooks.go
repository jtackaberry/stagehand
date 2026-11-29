// Decode hooks: the conversions that turn a string from a file, a flag or the environment
// into the type a configuration field actually has.

package loader

import (
	"net/netip"
	"reflect"
	"strconv"
	"strings"

	"github.com/go-viper/mapstructure/v2"
)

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
	if b, ok := boolWord(data.(string)); ok {
		return b, nil
	}
	// Anything else is left to the ordinary conversion, so "true", "1" and genuine
	// nonsense all behave as they did.
	return data, nil
}

// boolWord recognizes the on/off/yes/no spellings.
func boolWord(s string) (value, ok bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "on", "yes", "y":
		return true, true
	case "off", "no", "n":
		return false, true
	}
	return false, false
}

// ParseBool reads a boolean the way configuration does: on, off, yes and no as well as
// everything strconv.ParseBool accepts. Anything taking a boolean from a person should use it,
// so a spelling that works in a config file also works on the command line.
func ParseBool(s string) (bool, error) {
	if b, ok := boolWord(s); ok {
		return b, nil
	}
	return strconv.ParseBool(strings.TrimSpace(s))
}
