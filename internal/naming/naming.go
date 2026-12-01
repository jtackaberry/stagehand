// Package naming turns episodes into library paths: the season directory and the filename,
// from the user's templates.
package naming

import (
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"text/template"
	"time"
	"unicode"
	"unicode/utf8"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

// Vars are the values a naming template can reference.
type Vars struct {
	// Show and Title have Fixsep applied, and nothing more, so they keep punctuation such as
	// apostrophes that a shell needs quoted.
	Show  string
	Title string
	// SafeShow and SafeTitle are reduced to characters a shell never needs quoted.
	SafeShow  string
	SafeTitle string
	// Code is already rendered, with code_style or, for a series identified by date,
	// date_style.
	Code    string
	Season  int
	Episode int
	// EndEpisode is the last episode of a multi-episode file, and zero for a single episode.
	EndEpisode int
	// Date is the air date rendered with date_style, empty when unknown.
	Date string
}

// Format is the user's naming configuration.
type Format struct {
	Rename    bool
	Separator string
	// SeasonDir, Code and Episode are text/template over Vars. An empty SeasonDir means a
	// flat layout, with episodes directly in the series directory.
	SeasonDir string
	Code      string
	// Date is a Go reference-time layout.
	Date    string
	Episode string
}

// Namer renders paths from a compiled Format.
type Namer struct {
	f                        Format
	seasonDir, code, episode *template.Template
}

// Compile parses the templates and executes each against sample values, so a typo fails at
// load rather than producing a badly named file hours later. Parsing alone would let an
// unknown field through: {{.Bogus}} is valid syntax and only fails when evaluated.
func Compile(f Format) (*Namer, error) {
	// The separator is inserted verbatim after unsafe characters are removed, so it mustn't
	// reintroduce one: a "/" separator could turn a title into a path out of the directory.
	if strings.ContainsAny(f.Separator, `/\:?"*<>|`) || strings.ContainsFunc(f.Separator, unicode.IsControl) {
		return nil, fmt.Errorf("separator: %q can't be used in a filename", f.Separator)
	}
	n := &Namer{f: f}
	for _, t := range []struct {
		key  string
		text string
		dst  **template.Template
	}{
		{"season_dir_format", f.SeasonDir, &n.seasonDir},
		{"code_style", f.Code, &n.code},
		{"episode_format", f.Episode, &n.episode},
	} {
		tmpl, err := template.New(t.key).Option("missingkey=error").Parse(t.text)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.key, err)
		}
		// Every shape the values come in, since a template can branch on a field and only fail
		// down one arm: single and multi-episode, with and without a known air date.
		for _, sample := range []Vars{
			{Show: "Example Show", SafeShow: "Example_Show", Title: "Pilot", SafeTitle: "Pilot",
				Code: "s01e01", Season: 1, Episode: 1, Date: time.Now().UTC().Format(f.Date)},
			{Show: "Example Show", SafeShow: "Example_Show", Title: "Pilot", SafeTitle: "Pilot",
				Code: "s01e01-e02", Season: 1, Episode: 1, EndEpisode: 2},
		} {
			if err := tmpl.Execute(io.Discard, sample); err != nil {
				return nil, fmt.Errorf("%s: %w", t.key, err)
			}
		}
		*t.dst = tmpl
	}
	return n, nil
}

// Request is what to name.
type Request struct {
	Show       string
	Identifier tv.Identifier
	// Episodes are those the file holds: one, or a contiguous run within one season.
	Episodes []*tv.Episode
	// Ext is the file extension without the dot.
	Ext string
	// Release is the release's own filename, used as the name when renaming is off.
	Release string
}

// Path returns the file's path relative to the series directory: the season directory, if
// the layout has one, and the filename.
func (n *Namer) Path(r Request) (string, error) {
	if len(r.Episodes) == 0 {
		return "", fmt.Errorf("naming: no episodes")
	}
	first := r.Episodes[0]
	for i, e := range r.Episodes[1:] {
		// Media servers can only express a range, so anything else can't share one file.
		if e.Season != first.Season || e.Episode != r.Episodes[i].Episode+1 {
			return "", fmt.Errorf("naming: %s and %s aren't consecutive episodes of one season",
				r.Episodes[i].Code(), e.Code())
		}
	}
	vars, err := n.vars(r)
	if err != nil {
		return "", err
	}
	dir := ""
	if n.f.SeasonDir != "" {
		s, err := n.exec(n.seasonDir, vars)
		if err != nil {
			return "", err
		}
		dir = Component(s, n.f.Separator)
	}

	var stem string
	if n.f.Rename {
		if stem, err = n.exec(n.episode, vars); err != nil {
			return "", err
		}
	} else {
		stem = strings.TrimSuffix(filepath.Base(r.Release), filepath.Ext(r.Release))
	}
	ext := Fixsep(r.Ext, n.f.Separator)
	file := capComponent(Component(stem, n.f.Separator), ext)
	if ext != "" {
		file += "." + ext
	}
	return filepath.Join(dir, file), nil
}

// vars fills in every template variable, so the season directory template can use the same
// fields as the episode template.
func (n *Namer) vars(r Request) (Vars, error) {
	first, last := r.Episodes[0], r.Episodes[len(r.Episodes)-1]
	vars := Vars{Season: first.Season, Episode: first.Episode}
	if len(r.Episodes) > 1 {
		vars.EndEpisode = last.Episode
	}
	vars.Show = Fixsep(r.Show, n.f.Separator)
	vars.SafeShow = Safe(r.Show, n.f.Separator)
	var titles, safe []string
	for _, t := range partTitles(r.Episodes) {
		// An episode not yet named contributes nothing, rather than a dangling joiner.
		if s := Safe(t, n.f.Separator); s != "" {
			safe = append(safe, s)
		}
		if f := Fixsep(t, n.f.Separator); f != "" {
			titles = append(titles, f)
		}
	}
	// A double hyphen, because & needs quoting and nothing in Kodi, Jellyfin or Plex treats
	// any joiner specially.
	vars.Title = strings.Join(titles, "--")
	vars.SafeTitle = strings.Join(safe, "--")

	if first.Airdate != "" {
		t, err := time.Parse(time.DateOnly, first.Airdate)
		if err != nil {
			return Vars{}, fmt.Errorf("naming: %s air date %q: %w", first.Code(), first.Airdate, err)
		}
		vars.Date = Fixsep(t.Format(n.f.Date), n.f.Separator)
	}
	if r.Identifier == tv.IdentifierDate && vars.Date != "" {
		vars.Code = vars.Date
		return vars, nil
	}
	if r.Identifier == tv.IdentifierDate {
		log.Debug("naming a date-identified episode by code, since its air date is unknown",
			"show", r.Show, "code", first.Code())
	}
	code, err := n.exec(n.code, vars)
	if err != nil {
		return Vars{}, err
	}
	vars.Code = Fixsep(code, n.f.Separator)
	return vars, nil
}

func (n *Namer) exec(t *template.Template, vars Vars) (string, error) {
	var b strings.Builder
	if err := t.Execute(&b, vars); err != nil {
		return "", fmt.Errorf("naming: %s: %w", t.Name(), err)
	}
	return b.String(), nil
}

// partMarker is a trailing part number in an episode title: "Pilot (1)", "Pilot (Part 2)".
var partMarker = regexp.MustCompile(`(?i)\s*\(\s*(?:part\s*)?\d+\s*\)\s*$`)

// partTitles returns the titles to name a file by. When every title is the same story split
// into parts, the parts collapse into the one title, since the file holds them all.
func partTitles(eps []*tv.Episode) []string {
	titles := make([]string, 0, len(eps))
	for _, e := range eps {
		titles = append(titles, e.Name)
	}
	if len(titles) < 2 {
		return titles
	}
	stem := partMarker.ReplaceAllString(titles[0], "")
	for _, t := range titles {
		if !partMarker.MatchString(t) || partMarker.ReplaceAllString(t, "") != stem {
			return titles
		}
	}
	return []string{stem}
}

var (
	// Path separators and colons become spaces. A colon is legal on most Unix filesystems,
	// but a name containing one can't be read over SMB or from Windows, and libraries get
	// shared and copied between machines. For the same reason the characters Windows forbids
	// are dropped everywhere, not only on Windows.
	pathSpaced  = regexp.MustCompile(`[/\\:]`)
	pathDropped = regexp.MustCompile(`[?"*<>|\x00-\x1f\x7f]`)
	spaces      = regexp.MustCompile(`\s+`)
)

// Fixsep makes s usable as one path component on any filesystem a library is likely to be
// shared over, and replaces spaces with separator.
func Fixsep(s, separator string) string {
	s = pathSpaced.ReplaceAllString(s, " ")
	s = pathDropped.ReplaceAllString(s, "")
	s = strings.TrimSpace(spaces.ReplaceAllString(s, " "))
	return strings.ReplaceAll(s, " ", separator)
}

// Component finishes a rendered path component, or makes one from a name. Windows silently
// strips trailing dots and spaces, which would let two distinct names collide there, a
// leading dot hides the file from media servers, and an empty, "." or ".." component would
// name the wrong directory entirely.
func Component(s, separator string) string {
	s = strings.Trim(Fixsep(s, separator), ". ")
	if s == "" {
		return "_"
	}
	return s
}

// maxComponent is the byte limit for one name on ext4, NTFS (in practice) and most others.
const maxComponent = 255

// capComponent shortens stem so the stem, a dot and ext fit in one component, cutting at a
// rune boundary.
func capComponent(stem, ext string) string {
	limit := maxComponent
	if ext != "" {
		limit = max(maxComponent-len(ext)-1, 1)
	}
	if len(stem) <= limit {
		return stem
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(stem[cut]) {
		cut--
	}
	return strings.TrimRight(stem[:cut], ". ")
}

// Safe reduces s to characters a POSIX shell never needs quoted: letters and digits, Unicode
// included, and . _ - + , = @. Apostrophes are dropped, so "Don't" becomes "Dont" rather than
// "Don_t". Anything else becomes the separator, or _ if the separator itself would need
// quoting, and runs of it collapse. On Windows a space separator is kept (see
// spaceSeparatorOK).
func Safe(s, separator string) string {
	sep := separator
	if sep == "" || !isSafe(sep) {
		sep = "_"
	}
	var b strings.Builder
	pending := false
	for _, r := range s {
		switch {
		case r == '\'' || r == '\u2019' || r == '\u2018' || r == '`':
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) ||
			strings.ContainsRune("._-+,=@", r):
			if pending && b.Len() > 0 {
				b.WriteString(sep)
			}
			pending = false
			b.WriteRune(r)
		default:
			pending = true
		}
	}
	out := b.String()
	for double := sep + sep; strings.Contains(out, double); {
		out = strings.ReplaceAll(out, double, sep)
	}
	// A leading hyphen reads as an option to whatever command the name is handed to, and a
	// leading separator is left over from punctuation that was dropped.
	return strings.TrimLeft(out, "-"+sep)
}

// spaceSeparatorOK lets a space separator through Safe. Spaces in filenames are idiomatic on
// Windows, where the default separator is a space, and the shells there are a different
// conversation. Elsewhere a space is exactly what Safe exists to avoid.
var spaceSeparatorOK = runtime.GOOS == "windows"

func isSafe(s string) bool {
	for _, r := range s {
		if r == ' ' && spaceSeparatorOK {
			continue
		}
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._-+,=@", r)) {
			return false
		}
	}
	return true
}
