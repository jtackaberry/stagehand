package config

import (
	"reflect"
	"strings"
	"sync"
)

// sensitiveTag marks a configuration field whose value must never be printed. Marking it on
// the field keeps the decision next to the thing it describes, rather than in a list
// somewhere else that drifts as the surface changes.
const sensitiveTag = "sensitive"

// IsSecret reports whether a configuration key's value must be redacted when displayed.
//
// A tag on a map or a section covers everything beneath it, which is what makes
// notifiers.webhook.headers work: the sensitive part is an Authorization value rather than
// any particular key name, so no rule based on the key's spelling could catch it.
func IsSecret(key string) bool {
	key = strings.ToLower(key)
	secrets := secretKeys()
	if secrets[key] {
		return true
	}
	for prefix := range secrets {
		if strings.HasPrefix(key, prefix+".") {
			return true
		}
	}
	return false
}

// SecretKeys returns every key marked sensitive, for callers that need the whole set rather
// than a single answer.
func SecretKeys() []string {
	keys := make([]string, 0, len(secretKeys()))
	for key := range secretKeys() {
		keys = append(keys, key)
	}
	return keys
}

// secretKeys walks Root once and collects the dotted keys marked sensitive.
var secretKeys = sync.OnceValue(func() map[string]bool {
	out := map[string]bool{}
	collectSecrets(reflect.TypeFor[Root](), "", out)
	return out
})

func collectSecrets(typ reflect.Type, prefix string, out map[string]bool) {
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
		if field.Type.Kind() == reflect.Struct {
			collectSecrets(field.Type, key, out)
		}
	}
}
