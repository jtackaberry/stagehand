package components

import (
	"strings"

	"go.urandom.ca/stagehand/assets"
)

// Bundle is the component JS bundle's name within the embedded assets, such as
// js/shadcn-templ-15eb254beca92d06.js. scripts_bundle.go is regenerated with a new URL whenever
// the bundle changes, and components.json puts that URL under the asset URL prefix, so trimming
// the prefix leaves the asset name.
var Bundle = strings.TrimPrefix(bundleSrc, assets.URLPrefix)
