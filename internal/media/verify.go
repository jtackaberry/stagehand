package media

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

// Criteria is what a file must satisfy to be kept.
type Criteria struct {
	// Resolutions are the classes of resolution the file may be. Empty accepts any.
	Resolutions tv.Resolutions
	// DynamicRange is what the file may play as: any one will do. Empty accepts any.
	DynamicRange tv.DynamicRanges
	// Languages are the acceptable audio languages, in any form NormalizeLanguage accepts.
	// Any one of them will do: preference order is the searcher's business, not the gate's.
	// Empty accepts any language.
	Languages []string
	// Original is the series' original language. An untagged track is taken to be in it.
	Original string
	// Filename is the release's filename, consulted when the file says nothing about language.
	Filename string
}

// Gate names one verification check.
type Gate string

const (
	GateVideo      Gate = "video"
	GateAudio      Gate = "audio"
	GateResolution Gate = "resolution"
	GateDynamic    Gate = "dynamic_range"
	GateDuration   Gate = "duration"
	GateLanguage   Gate = "language"
	// GateContainer is a file that can't be read as any container we know.
	GateContainer Gate = "container"
)

// Rejection says which gate a file failed and why. It unwraps to tv.ErrCandidateRejected.
type Rejection struct {
	Gate   Gate
	Reason string
}

func (r *Rejection) Error() string { return fmt.Sprintf("%s: %s", r.Gate, r.Reason) }
func (r *Rejection) Unwrap() error { return tv.ErrCandidateRejected }

func reject(g Gate, format string, args ...any) error {
	return &Rejection{Gate: g, Reason: fmt.Sprintf(format, args...)}
}

// MinDuration is the shortest file taken to be an episode. Anything shorter is a sample or a
// trailer.
const MinDuration = 300 * time.Second

var dubbed = regexp.MustCompile(`(?i)\bdubbed\b`)

// Verify checks info against c, returning nil when the file is acceptable or a *Rejection
// naming the gate it failed.
func Verify(info *Info, c Criteria) error {
	if len(info.Video) == 0 {
		return reject(GateVideo, "no video track")
	}
	// A video file without audio is malformed or isn't an episode.
	if len(info.Audio) == 0 {
		return reject(GateAudio, "no audio track")
	}
	// Take the tallest track: files sometimes carry a thumbnail track beside the real one.
	v := slices.MaxFunc(info.Video, func(a, b VideoTrack) int { return a.Height - b.Height })
	if err := verifyResolution(v, c.Resolutions); err != nil {
		return err
	}
	if err := verifyDynamicRange(v, c.DynamicRange); err != nil {
		return err
	}
	// Some containers, live-muxed Matroska in particular, don't record a duration. Not
	// knowing isn't evidence of a sample, so the gate only applies when there's a number.
	if info.Duration == 0 {
		log.Debug("duration unknown, skipping its check", "file", c.Filename)
	} else if info.Duration < MinDuration {
		return reject(GateDuration, "%s is shorter than %s", info.Duration.Round(time.Second), MinDuration)
	}
	return verifyLanguage(info, c)
}

func verifyResolution(v VideoTrack, rs tv.Resolutions) error {
	if len(rs) == 0 {
		return nil
	}
	class := resolutionClass(v.Width, v.Height)
	if class == "" || !slices.Contains(rs, class) {
		return reject(GateResolution, "%dx%d isn't among %s", v.Width, v.Height, rs)
	}
	return nil
}

// resolutionClass is the class a picture belongs to, empty for one too small to be an episode.
// Whichever of width and height puts it higher decides, so a scope crop (1280x536, 3840x1606)
// is the class it was cropped from.
func resolutionClass(width, height int) tv.Resolution {
	switch {
	case width >= 3200 || height >= 1600:
		return tv.ResolutionUHD
	case width >= 1200 || height >= 600:
		return tv.ResolutionHD
	case height >= 240:
		return tv.ResolutionSD
	}
	return ""
}

func verifyDynamicRange(v VideoTrack, want tv.DynamicRanges) error {
	if len(want) == 0 {
		return nil
	}
	for _, d := range v.DynamicRange {
		if slices.Contains(want, d) {
			return nil
		}
	}
	spaced := func(ds tv.DynamicRanges) string { return strings.ReplaceAll(ds.String(), ",", ", ") }
	return reject(GateDynamic, "%s (plays as %s) isn't among %s", strings.Join(v.Colour.Formats(), ", "),
		spaced(v.DynamicRange), spaced(want))
}

func verifyLanguage(info *Info, c Criteria) error {
	var have []string
	for _, a := range info.Audio {
		if l := tv.NormalizeLanguage(a.Language); !slices.Contains(have, l) {
			have = append(have, l)
		}
	}
	untagged := slices.Contains(have, tv.Undetermined)

	// Most single-language releases don't tag their audio at all, so an untagged file is
	// accepted unless its name admits to being a dub.
	if len(have) == 1 && untagged {
		if dubbed.MatchString(c.Filename) {
			return reject(GateLanguage, "audio is untagged and the filename says dubbed")
		}
		return nil
	}
	if len(c.Languages) == 0 {
		return nil
	}
	want := make([]string, len(c.Languages))
	for i, l := range c.Languages {
		want[i] = tv.NormalizeLanguage(l)
	}
	for _, l := range have {
		if slices.Contains(want, l) {
			return nil
		}
	}
	// Releases commonly tag an added dub but leave the original track untagged, so an
	// untagged track beside tagged ones is taken to be the original language.
	if original := tv.NormalizeLanguage(c.Original); untagged && original != tv.Undetermined && slices.Contains(want, original) {
		log.Debug("taking the untagged audio track as the original language",
			"file", c.Filename, "original", original, "tracks", have)
		return nil
	}
	return reject(GateLanguage, "audio is %s, wanted %s", strings.Join(have, ", "), strings.Join(want, " or "))
}
