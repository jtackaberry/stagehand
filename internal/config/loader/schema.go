// What the configuration struct declares: which keys exist, and which of them hold values
// that must not be printed. Both are answered by reflecting over the type parameter and
// reading struct tags, so they live together.

package loader

import (
	"reflect"
	"strings"
)

// IsKnownKey reports whether a dotted key names something in the configuration struct.
//
// This is what separates a typo from a real setting. Unmarshalling ignores a key it doesn't
// recognise, so without an explicit check a misspelled key can be accepted, written down,
// and then quietly do nothing for the rest of its life.
//
// A key that descends into a map-valued field is known however deep it goes, because the
// entries of a map are named by whoever writes the configuration rather than declared in the
// struct.
func (l *Loader[T]) IsKnownKey(key string) bool {
	typ := reflect.TypeFor[T]()
	for _, part := range strings.Split(strings.ToLower(key), ".") {
		switch typ.Kind() {
		case reflect.Map:
			// Below a map, the names are the caller's to choose.
			return true
		case reflect.Struct:
			field, ok := fieldByTag(typ, part)
			if !ok {
				return false
			}
			typ = field.Type
		default:
			// A scalar with path still to consume, so the key reaches past a leaf.
			return false
		}
	}
	return true
}

// fieldByTag finds a struct field by the name mapstructure would match it under.
func fieldByTag(typ reflect.Type, name string) (reflect.StructField, bool) {
	for i := range typ.NumField() {
		field := typ.Field(i)
		if strings.ToLower(field.Tag.Get("mapstructure")) == name {
			return field, true
		}
	}
	return reflect.StructField{}, false
}

// sensitiveTag marks a configuration field whose value must never be printed.
//
// Marking it on the field keeps the decision next to the thing it describes, rather than in a
// list somewhere else that drifts as the configuration grows.
const sensitiveTag = "sensitive"

// IsSensitive reports whether a key's value must be kept out of output.
//
// A tag on a struct or a map covers everything beneath it. That is what makes a header map
// work: the sensitive part is an Authorization value rather than any particular key name, so
// no rule based on how the key is spelled could catch it.
func (l *Loader[T]) IsSensitive(key string) bool {
	key = strings.ToLower(key)
	keys := l.sensitive()
	if keys[key] {
		return true
	}
	for prefix := range keys {
		if strings.HasPrefix(key, prefix+".") {
			return true
		}
	}
	return false
}

// SensitiveKeys returns every key marked sensitive, for callers that want the whole set
// rather than a single answer.
func (l *Loader[T]) SensitiveKeys() []string {
	keys := l.sensitive()
	out := make([]string, 0, len(keys))
	for key := range keys {
		out = append(out, key)
	}
	return out
}

// collectSensitive walks the configuration struct and collects the dotted keys marked
// sensitive. The result depends only on the type, so a loader computes it once.
func collectSensitive[T any]() map[string]bool {
	out := map[string]bool{}
	walkSensitive(reflect.TypeFor[T](), "", out)
	return out
}

func walkSensitive(typ reflect.Type, prefix string, out map[string]bool) {
	if typ.Kind() != reflect.Struct {
		return
	}
	for i := range typ.NumField() {
		field := typ.Field(i)
		key := strings.ToLower(field.Tag.Get("mapstructure"))
		if key == "" {
			continue
		}
		if prefix != "" {
			key = prefix + "." + key
		}
		if field.Tag.Get(sensitiveTag) == "true" {
			// Marked, so stop here: everything below inherits it.
			out[key] = true
			continue
		}
		walkSensitive(field.Type, key, out)
	}
}
