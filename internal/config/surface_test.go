package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// structKeys walks Root and returns the dotted config key for every leaf field, so the
// struct can be compared against what viper actually knows about.
func structKeys(t *testing.T, typ reflect.Type, prefix string) (leaves, maps []string) {
	t.Helper()
	for i := range typ.NumField() {
		field := typ.Field(i)
		tag := field.Tag.Get("mapstructure")
		if tag == "" {
			t.Errorf("%s.%s has no mapstructure tag", typ.Name(), field.Name)
			continue
		}
		key := tag
		if prefix != "" {
			key = prefix + "." + tag
		}
		switch field.Type.Kind() {
		case reflect.Struct:
			subLeaves, subMaps := structKeys(t, field.Type, key)
			leaves = append(leaves, subLeaves...)
			maps = append(maps, subMaps...)
		case reflect.Map:
			// A map-valued key defaults to empty, and viper reports one key per entry
			// rather than the key itself, so it legitimately won't appear in AllKeys.
			maps = append(maps, key)
		default:
			leaves = append(leaves, key)
		}
	}
	return leaves, maps
}

// TestSurfaceIsComplete is the guard for a mechanical transcription: the failure mode of
// typing out eighty keys is a mapstructure tag that doesn't match default.yaml, which is
// silent -- the field just keeps its zero value forever. Comparing the struct against the
// keys viper resolved catches it in both directions.
func TestSurfaceIsComplete(t *testing.T) {
	t.Parallel()
	l := New()
	if _, err := l.Load(nil, nil); err != nil {
		t.Fatalf("Load: %v", err)
	}

	viperKeys := l.Viper().AllKeys()
	leaves, mapKeys := structKeys(t, reflect.TypeFor[Root](), "")

	for _, key := range leaves {
		if !slices.Contains(viperKeys, key) {
			t.Errorf("%s is in the struct but has no default; add it to default.yaml or computedDefaults()", key)
		}
	}
	for _, key := range viperKeys {
		if slices.Contains(leaves, key) {
			continue
		}
		// An entry inside a map-valued key, e.g. scoring.modifiers.bluray.
		if slices.ContainsFunc(mapKeys, func(m string) bool { return strings.HasPrefix(key, m+".") }) {
			continue
		}
		t.Errorf("%s has a default but no struct field; check its mapstructure tag", key)
	}
}

// Two keys mangling to the same environment variable would make one of them unsettable and
// would make provenance misreport the other, because reporting a value's source means
// reversing the mapping. Nothing in the surface may collide.
func TestEnvNamesDoNotCollide(t *testing.T) {
	loader := New()
	leaves, maps := structKeys(t, reflect.TypeFor[Root](), "")
	seen := map[string]string{}
	for _, key := range append(leaves, maps...) {
		name := loader.EnvName(key)
		if other, dup := seen[name]; dup {
			t.Errorf("%s and %s both map to %s", other, key, name)
		}
		seen[name] = key
	}
}
