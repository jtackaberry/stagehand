// Package media looks inside video files to learn what they really contain, and decides
// whether that's what was asked for. Release names are often wrong about resolution, language
// and even whether the file is an episode at all, and finding out from the first few hundred
// KiB of a download saves fetching the rest.
//
// The container parsers live in subpackages (media/mkv, media/mp4) and implement Probe. This
// package owns the shared vocabulary, the partial-data plumbing and the verification gates.
package media

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrNeedMoreData means the data available so far is insufficient but not known to be
	// wrong. Try again once more has arrived.
	ErrNeedMoreData = errors.New("insufficient data")

	// ErrUnrecognized means the data isn't a container we understand, or is one that's
	// malformed or truncated beyond repair.
	ErrUnrecognized = errors.New("unrecognized container")

	// ErrMetadataDeferred means the container was recognized but its metadata lies outside
	// the contiguous region, behind the media data, so it won't arrive until the download
	// completes. Stop polling and verify on completion.
	ErrMetadataDeferred = errors.New("metadata not available until download completes")
)

// Info is what a probe learned about a file.
type Info struct {
	Container string `json:"container"` // "matroska", "webm" or "mp4"
	// Duration is zero when the container doesn't record it.
	Duration time.Duration `json:"duration"`
	Video    []VideoTrack  `json:"video"`
	Audio    []AudioTrack  `json:"audio"`
}

// VideoTrack is one video track's coded dimensions.
type VideoTrack struct {
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Codec  string `json:"codec"`
}

// AudioTrack is one audio track.
type AudioTrack struct {
	Codec string `json:"codec"`
	// Language is an ISO 639-2/T code such as "jpn", or "und" when the container didn't say.
	Language string `json:"language"`
}

// Probe extracts an Info from one container format.
type Probe interface {
	// Name identifies the probe in logs.
	Name() string
	// Sniff reports whether the data looks like this probe's container. It only needs the
	// first few bytes.
	Sniff(src PartialSource) bool
	// Probe parses the container. It returns ErrNeedMoreData rather than a parse error when
	// the data runs out before it's known to be wrong.
	Probe(ctx context.Context, src PartialSource) (*Info, error)
}

// sniffBytes is how much data Detect insists on before asking probes to sniff, so that a
// probe never says no merely because the file has barely started.
const sniffBytes = 64

// Detect runs the first probe that recognizes the data. It returns ErrUnrecognized when none
// do.
func Detect(ctx context.Context, src PartialSource, probes ...Probe) (*Info, error) {
	contiguous, total := src.Available()
	if contiguous < sniffBytes && contiguous < total {
		return nil, ErrNeedMoreData
	}
	for _, p := range probes {
		if p.Sniff(src) {
			return p.Probe(ctx, src)
		}
	}
	return nil, ErrUnrecognized
}
