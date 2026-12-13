package retrieve

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/tv"
)

// fakeProbe answers with whatever the test says, and counts how often it's asked.
type fakeProbe struct {
	answer func(contiguous, total int64) (*media.Info, error)
	calls  int
}

func (p *fakeProbe) Name() string                   { return "fake" }
func (p *fakeProbe) Sniff(media.PartialSource) bool { return true }
func (p *fakeProbe) Probe(_ context.Context, src media.PartialSource) (*media.Info, error) {
	p.calls++
	return p.answer(src.Available())
}

var hd = &media.Info{Container: "matroska", Video: []media.VideoTrack{{Width: 1920, Height: 1080}},
	Audio: []media.AudioTrack{{Language: "eng"}}}

func at(contiguous, total int64) media.PartialSource {
	return media.NewTruncated(bytes.NewReader(make([]byte, contiguous)), contiguous, total)
}

func TestMediaVerifier(t *testing.T) {
	ctx := context.Background()
	criteria := media.Criteria{Resolutions: tv.Resolutions{tv.ResolutionHD}}
	const total = 100 << 20
	rejected := func(err error) bool { return errors.Is(err, tv.ErrCandidateRejected) }

	t.Run("passes once and isn't asked again", func(t *testing.T) {
		p := &fakeProbe{answer: func(int64, int64) (*media.Info, error) { return hd, nil }}
		v := NewMediaVerifier(criteria, []media.Probe{p})
		for range 2 {
			if err := v.Verify(ctx, at(VerifyFrom, total)); err != nil {
				t.Fatal(err)
			}
		}
		if p.calls != 1 {
			t.Errorf("probed %d times", p.calls)
		}
	})
	t.Run("fails a gate", func(t *testing.T) {
		sd := &media.Info{Container: "matroska", Video: []media.VideoTrack{{Width: 640, Height: 480}},
			Audio: []media.AudioTrack{{Language: "eng"}}}
		p := &fakeProbe{answer: func(int64, int64) (*media.Info, error) { return sd, nil }}
		if err := NewMediaVerifier(criteria, []media.Probe{p}).Verify(ctx, at(VerifyFrom, total)); !rejected(err) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("gives up on a file that won't parse", func(t *testing.T) {
		p := &fakeProbe{answer: func(int64, int64) (*media.Info, error) { return nil, media.ErrNeedMoreData }}
		v := NewMediaVerifier(criteria, []media.Probe{p})
		if err := v.Verify(ctx, at(GiveUpBytes-1, total)); !errors.Is(err, media.ErrNeedMoreData) {
			t.Errorf("just under the limit: %v", err)
		}
		if err := v.Verify(ctx, at(GiveUpBytes, total)); !rejected(err) {
			t.Errorf("at the limit: %v", err)
		}
	})
	// Metadata at the end isn't a broken file, however much arrives before it.
	t.Run("deferred waits for completion", func(t *testing.T) {
		p := &fakeProbe{answer: func(c, t int64) (*media.Info, error) {
			if c < t {
				return nil, media.ErrMetadataDeferred
			}
			return hd, nil
		}}
		v := NewMediaVerifier(criteria, []media.Probe{p})
		for _, c := range []int64{VerifyFrom, GiveUpBytes * 2} {
			if err := v.Verify(ctx, at(c, total)); !errors.Is(err, media.ErrNeedMoreData) {
				t.Fatalf("at %d: %v", c, err)
			}
		}
		if p.calls != 1 {
			t.Errorf("probed %d times before completion, want once", p.calls)
		}
		if err := v.Verify(ctx, at(total, total)); err != nil {
			t.Errorf("complete: %v", err)
		}
	})
	t.Run("unrecognized", func(t *testing.T) {
		p := &fakeProbe{answer: func(int64, int64) (*media.Info, error) { return nil, media.ErrUnrecognized }}
		if err := NewMediaVerifier(criteria, []media.Probe{p}).Verify(ctx, at(VerifyFrom, total)); !rejected(err) {
			t.Errorf("got %v", err)
		}
	})
}
