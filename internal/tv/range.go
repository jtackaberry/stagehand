package tv

import (
	"fmt"
	"slices"
	"strings"
)

// Resolution is a class of picture size a subscription can accept.
//
// Stored as its string value, so these spellings are persisted and must not change.
type Resolution string

const (
	// ResolutionUHD is 2160p.
	ResolutionUHD Resolution = "UHD"
	// ResolutionHD is 1080p and 720p.
	ResolutionHD Resolution = "HD"
	// ResolutionSD is anything smaller.
	ResolutionSD Resolution = "SD"
)

// DynamicRange is a way of encoding brightness and colour a subscription can accept.
//
// Stored as its string value, so these spellings are persisted and must not change.
type DynamicRange string

const (
	// DynamicRangeDV is Dolby Vision.
	DynamicRangeDV DynamicRange = "DV"
	// DynamicRangeHDR10Plus is HDR10+, HDR10 with dynamic metadata.
	DynamicRangeHDR10Plus DynamicRange = "HDR10+"
	// DynamicRangeHDR is the static HDR formats, HDR10 and HLG.
	DynamicRangeHDR DynamicRange = "HDR"
	// DynamicRangeSDR is standard dynamic range.
	DynamicRangeSDR DynamicRange = "SDR"
)

// AllResolutions is every resolution, best first. It's the order a list is written in when
// the user hasn't chosen one.
var AllResolutions = Resolutions{ResolutionUHD, ResolutionHD, ResolutionSD}

// AllDynamicRanges is every dynamic range, most capable first, which is the order a list is
// written in when the user hasn't chosen one.
var AllDynamicRanges = DynamicRanges{DynamicRangeDV, DynamicRangeHDR10Plus, DynamicRangeHDR, DynamicRangeSDR}

// Resolutions is an ordered set of resolutions, most preferred first. A valid one is
// non-empty and has no duplicates.
type Resolutions []Resolution

// DynamicRanges is an ordered set of dynamic ranges, most preferred first. A valid one is
// non-empty and has no duplicates.
type DynamicRanges []DynamicRange

// ParseResolution reads a resolution name, case-insensitively, returning the canonical
// spelling.
func ParseResolution(name string) (Resolution, error) {
	return parseOne(name, AllResolutions, "resolution")
}

// ParseDynamicRange reads a dynamic range name, case-insensitively, returning the canonical
// spelling. "HDR10Plus" is taken for HDR10+, since a plus is awkward in some places a value
// gets typed.
func ParseDynamicRange(name string) (DynamicRange, error) {
	if strings.EqualFold(strings.TrimSpace(name), "HDR10Plus") {
		return DynamicRangeHDR10Plus, nil
	}
	return parseOne(name, AllDynamicRanges, "dynamic range")
}

// ParseResolutions reads a comma-separated list of resolutions ("UHD, HD"), keeping its order.
func ParseResolutions(text string) (Resolutions, error) {
	return parseList(text, ParseResolution, "resolution")
}

// ParseDynamicRanges reads a comma-separated list of dynamic ranges ("DV, HDR, SDR"), keeping
// its order.
func ParseDynamicRanges(text string) (DynamicRanges, error) {
	return parseList(text, ParseDynamicRange, "dynamic range")
}

// Validate checks that the list is non-empty, has no duplicates, and names only resolutions.
func (rs Resolutions) Validate() error { return validateList(rs, AllResolutions, "resolution") }

// Validate checks that the list is non-empty, has no duplicates, and names only dynamic ranges.
func (ds DynamicRanges) Validate() error {
	return validateList(ds, AllDynamicRanges, "dynamic range")
}

// String is the list as it's typed: "UHD,HD".
func (rs Resolutions) String() string { return joinList(rs) }

// String is the list as it's typed: "DV,HDR,SDR".
func (ds DynamicRanges) String() string { return joinList(ds) }

// InDefaultOrder is the same resolutions, best first.
func (rs Resolutions) InDefaultOrder() Resolutions { return inOrder(rs, AllResolutions) }

// InDefaultOrder is the same dynamic ranges, most capable first.
func (ds DynamicRanges) InDefaultOrder() DynamicRanges { return inOrder(ds, AllDynamicRanges) }

func parseOne[T ~string](name string, all []T, what string) (T, error) {
	name = strings.TrimSpace(name)
	for _, v := range all {
		if strings.EqualFold(string(v), name) {
			return v, nil
		}
	}
	return "", fmt.Errorf("%q is not a %s (want %s)", name, what, joinWords(all))
}

func parseList[T ~string](text string, parse func(string) (T, error), what string) ([]T, error) {
	var out []T
	for _, part := range strings.Split(text, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		v, err := parse(part)
		if err != nil {
			return nil, err
		}
		if slices.Contains(out, v) {
			return nil, fmt.Errorf("%s is listed twice", v)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one %s is needed", what)
	}
	return out, nil
}

func validateList[T ~string](list, all []T, what string) error {
	if len(list) == 0 {
		return fmt.Errorf("at least one %s is needed", what)
	}
	for i, v := range list {
		if !slices.Contains(all, v) {
			return fmt.Errorf("%q is not a %s (want %s)", string(v), what, joinWords(all))
		}
		if slices.Contains(list[:i], v) {
			return fmt.Errorf("%s is listed twice", v)
		}
	}
	return nil
}

func inOrder[T ~string](list, all []T) []T {
	var out []T
	for _, v := range all {
		if slices.Contains(list, v) {
			out = append(out, v)
		}
	}
	return out
}

func joinList[T ~string](list []T) string {
	parts := make([]string, len(list))
	for i, v := range list {
		parts[i] = string(v)
	}
	return strings.Join(parts, ",")
}

// joinWords is "UHD, HD or SD".
func joinWords[T ~string](list []T) string {
	parts := strings.Split(joinList(list), ",")
	if len(parts) < 2 {
		return strings.Join(parts, "")
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " or " + parts[len(parts)-1]
}
