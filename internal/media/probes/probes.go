// Package probes lists the container parsers. It's separate from media because the parsers
// import media, so media can't import them.
package probes

import (
	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/media/mkv"
	"go.urandom.ca/stagehand/internal/media/mp4"
)

// All returns every container parser, in the order they're tried.
func All() []media.Probe {
	return []media.Probe{mkv.New(), mp4.New()}
}
