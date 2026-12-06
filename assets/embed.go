// Package assets embeds the web UI's static files and gives each one a URL path carrying a hash
// of its content. A file's URL changes whenever its content does, so browsers can cache every
// asset indefinitely and still never run a stale one after an upgrade.
package assets

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"path"
	"slices"
	"strings"
)

// URLPrefix is where assets are served, relative to the web UI's base path.
const URLPrefix = "/static/"

// Only the compiled stylesheet is embedded from css/. The rest of that directory is Tailwind's
// input, which browsers never ask for.
//
//go:embed css/output.css js img vendor
var FS embed.FS

// Asset is one embedded file, along with what's needed to serve it.
type Asset struct {
	// Name is the file's path within FS, such as css/output.css.
	Name string
	// Hashed is Name with a content hash inserted before the extension, such as
	// css/output.0123456789ab.css. It's what URLs use.
	Hashed string
	// ETag is the content hash, quoted as an HTTP entity tag.
	ETag string
	Data []byte
}

var (
	byName   = map[string]*Asset{}
	byHashed = map[string]*Asset{}
)

// The manifest is built once at startup. Hashing a few hundred KiB costs a millisecond or two,
// and building it from the embedded files means it can't fall out of step with them, which a
// manifest generated at build time could.
func init() {
	err := fs.WalkDir(FS, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := FS.ReadFile(name)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		// 48 bits is plenty to tell one version of a file from another.
		hash := hex.EncodeToString(sum[:6])
		ext := path.Ext(name)
		a := &Asset{
			Name:   name,
			Hashed: strings.TrimSuffix(name, ext) + "." + hash + ext,
			ETag:   `"` + hash + `"`,
			Data:   data,
		}
		byName[a.Name] = a
		byHashed[a.Hashed] = a
		return nil
	})
	if err != nil {
		// Only reachable if the embedded filesystem is broken, which is a build defect.
		panic("assets: reading embedded files: " + err.Error())
	}
}

// Path returns the URL path (under the web UI's base path) of the named asset, such as
// /static/css/output.0123456789ab.css for css/output.css. It panics for a name that isn't
// embedded: templates name assets with literals, so a typo is a programming error, and failing
// loudly the first time the page renders beats a page that quietly loads without its script.
func Path(name string) string {
	a, ok := byName[name]
	if !ok {
		panic("assets: no embedded asset " + name)
	}
	return URLPrefix + a.Hashed
}

// Lookup returns the asset whose hashed name is given, as it appears in a URL after URLPrefix.
func Lookup(hashed string) (*Asset, bool) {
	a, ok := byHashed[hashed]
	return a, ok
}

// Glob returns the names of the embedded assets matching pattern, as path.Match sees it,
// sorted.
func Glob(pattern string) []string {
	var out []string
	for name := range byName {
		if ok, _ := path.Match(pattern, name); ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}
