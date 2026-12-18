package manager

import (
	"context"
	"testing"

	"go.urandom.ca/stagehand/internal/tv"
)

// Saved defaults are what the next series starts from, and a refused pair changes nothing.
func TestSaveRangeDefaults(t *testing.T) {
	e := newEnv(t, 1, "providers.enabled=")
	ctx := context.Background()
	if err := e.m.SaveRangeDefaults(ctx, tv.Resolutions{tv.ResolutionHD, tv.ResolutionSD}, tv.DynamicRanges{tv.DynamicRangeHDR, tv.DynamicRangeSDR}); err != nil {
		t.Fatal(err)
	}
	got := e.m.rangeDefaults(ctx)
	if got.Resolutions.String() != "HD,SD" || got.DynamicRange.String() != "HDR,SDR" {
		t.Errorf("after saving: %s and %s, want HD,SD and HDR,SDR", got.Resolutions, got.DynamicRange)
	}
	if err := e.m.SaveRangeDefaults(ctx, tv.Resolutions{tv.ResolutionUHD}, nil); err == nil {
		t.Error("saved an empty dynamic range, want a refusal")
	}
	got = e.m.rangeDefaults(ctx)
	if got.Resolutions.String() != "HD,SD" || got.DynamicRange.String() != "HDR,SDR" {
		t.Errorf("after a refusal: %s and %s, want HD,SD and HDR,SDR unchanged", got.Resolutions, got.DynamicRange)
	}
}
