package retrieve

import (
	"context"
	"errors"
	"fmt"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/media"
)

// GiveUpBytes is how much of a file may arrive without a probe making sense of it before it's
// rejected as corrupt or not a video at all. Every container we read puts what we need near
// the front, unless it says the metadata is at the end, which is a different answer.
const GiveUpBytes = 10 << 20

// MediaVerifier checks a download against verification criteria as it arrives. It keeps state
// across calls, so use one per download.
type MediaVerifier struct {
	criteria media.Criteria
	probes   []media.Probe
	// deferred is set once a probe has said the metadata is at the end of the file, after
	// which there's nothing to learn until the download completes.
	deferred bool
	verified bool
}

// NewMediaVerifier builds a verifier for one download.
func NewMediaVerifier(c media.Criteria, probes []media.Probe) *MediaVerifier {
	return &MediaVerifier{criteria: c, probes: probes}
}

// Verify implements Verifier. A file that passes once isn't probed again, and the call on the
// complete file is the last chance: anything still undecided then is rejected.
func (v *MediaVerifier) Verify(ctx context.Context, src media.PartialSource) error {
	if v.verified {
		return nil
	}
	contiguous, total := src.Available()
	complete := total > 0 && contiguous >= total
	if v.deferred && !complete {
		return media.ErrNeedMoreData
	}
	info, err := media.Detect(ctx, src, v.probes...)
	switch {
	case errors.Is(err, media.ErrMetadataDeferred):
		if complete {
			return &media.Rejection{Gate: media.GateContainer, Reason: "metadata missing from the complete file"}
		}
		log.Debug("metadata is at the end of the file, verifying on completion", "at", contiguous)
		v.deferred = true
		return media.ErrNeedMoreData
	case errors.Is(err, media.ErrNeedMoreData):
		// This is a file that should have parsed by now, unlike the deferred case above,
		// which is a file whose metadata is simply elsewhere.
		if complete || contiguous >= GiveUpBytes {
			return &media.Rejection{Gate: media.GateContainer,
				Reason: fmt.Sprintf("unrecognized or corrupt after %d bytes", contiguous)}
		}
		return media.ErrNeedMoreData
	case errors.Is(err, media.ErrUnrecognized):
		return &media.Rejection{Gate: media.GateContainer, Reason: "not a container we recognize"}
	case err != nil:
		return err
	}
	if err := media.Verify(info, v.criteria); err != nil {
		return err
	}
	log.Debug("download verified", "at", contiguous, "container", info.Container)
	v.verified = true
	return nil
}
