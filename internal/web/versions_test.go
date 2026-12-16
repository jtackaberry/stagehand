package web

import (
	"net/url"
	"testing"

	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/tv"
)

// What becomes of a version decides its label, whichever of several things it is at once, so
// the order the rules apply in is what's pinned here.
func TestVersionStatus(t *testing.T) {
	v := func(mod func(*manager.Version)) manager.Version {
		x := manager.Version{Candidate: &tv.Candidate{Available: true, Disposition: tv.DispositionPending}}
		mod(&x)
		return x
	}
	cases := []struct {
		name   string
		v      manager.Version
		label  string
		usable bool
	}{
		{"plain", v(func(*manager.Version) {}), "Available", true},
		{"downloading", v(func(x *manager.Version) { x.Disposition = tv.DispositionActive; x.Current = true }), "Downloading", true},
		{"current", v(func(x *manager.Version) { x.Current = true }), "Current", true},
		{"file you have", v(func(x *manager.Version) { x.Disposition = tv.DispositionRetrieved; x.HaveFile = true }), "Downloaded", true},
		// Its file stays until the replacement arrives, so it isn't "rejected" in the sense
		// that matters to someone looking at what they have.
		{"file being replaced", v(func(x *manager.Version) { x.Disposition = tv.DispositionExcluded; x.HaveFile = true }), "Downloaded", true},
		{"rejected by you", v(func(x *manager.Version) { x.Disposition = tv.DispositionExcluded }), "Rejected by you", false},
		{"rejected by verification", v(func(x *manager.Version) { x.Disposition = tv.DispositionRejected }), "Rejected by verification", false},
		{"replaced", v(func(x *manager.Version) { x.Disposition = tv.DispositionSuperseded }), "Replaced", false},
		{"downloaded before", v(func(x *manager.Version) { x.Disposition = tv.DispositionRetrieved }), "Downloaded before", false},
		{"out of attempts", v(func(x *manager.Version) { x.Disposition = tv.DispositionFailed; x.Exhausted = true; x.Attempts = 3 }), "Failed", false},
		{"failed, will retry", v(func(x *manager.Version) { x.Disposition = tv.DispositionFailed; x.Attempts = 1 }), "Failed", true},
		{"disqualified", v(func(x *manager.Version) { x.Disqualified = true }), "Disqualified", false},
		{"unavailable", v(func(x *manager.Version) { x.Available = false }), "Unavailable", false},
		// Unavailable and disqualified at once reads as disqualified, as the store counts it.
		{"both", v(func(x *manager.Version) { x.Available = false; x.Disqualified = true }), "Disqualified", false},
		// A version that's current wins over its own failure, which is shown as its detail.
		{"current but failed", v(func(x *manager.Version) { x.Disposition = tv.DispositionFailed; x.Current = true; x.Attempts = 1 }), "Current", true},
		// A possible match the user hasn't chosen has its own section, even having failed
		// once, since it won't be tried again unless chosen. Pinned, it's an ordinary version.
		{"possible match", v(func(x *manager.Version) { x.Possible = true }), "Possible match", false},
		{"possible match, failed", v(func(x *manager.Version) { x.Possible = true; x.Disposition = tv.DispositionFailed; x.Attempts = 1 }),
			"Possible match", false},
		{"possible match, chosen", v(func(x *manager.Version) { x.Possible = true; x.Pinned = true; x.Current = true }), "Current", true},
		{"possible match, rejected", v(func(x *manager.Version) { x.Possible = true; x.Disposition = tv.DispositionRejected }),
			"Rejected by verification", false},
	}
	for _, c := range cases {
		got := statusOf(c.v)
		if got.Label != c.label || got.Usable != c.usable || got.Possible != (c.label == "Possible match") {
			t.Errorf("%s: %q (usable %v), want %q (usable %v)", c.name, got.Label, got.Usable, c.label, c.usable)
		}
	}
	// Choosing a possible match is asked first, quoting why it's only possible.
	possible := v(func(x *manager.Version) {
		x.Possible = true
		x.ScoreDetail = []byte(`{"strict":false,"extra_words":"der zeitenlaeufer"}`)
	})
	ev := &manager.EpisodeVersions{Versions: []manager.Version{possible}}
	if c := confirmFor(ev, possible); c.Text != "The name has extra words between the title and the code: der zeitenlaeufer. "+
		"Download it anyway?" {
		t.Errorf("confirming a possible match: %+v", c)
	}
	// A refused version says what the series doesn't accept, and one that's also a possible
	// match says both, under possible matches.
	refused := v(func(x *manager.Version) {
		x.Refused = "720p isn't among this series' resolutions"
		x.ScoreDetail = []byte(`{"strict":true,"resolution_name":"720p","refused_resolution":true}`)
	})
	if s := statusOf(refused); !s.Refused || s.Possible || s.Usable {
		t.Errorf("refused status %+v, want its own section", s)
	}
	if c := confirmFor(ev, refused); c.Text != "This is 720p, which this series doesn't accept. Download it anyway?" {
		t.Errorf("confirming a refused version: %+v", c)
	}
	both := v(func(x *manager.Version) {
		x.Possible = true
		x.Refused = "SDR isn't among this series' dynamic ranges"
		x.ScoreDetail = []byte(`{"strict":false,"extra_words":"uncut","refused_dynamic_range":true}`)
	})
	if s := statusOf(both); !s.Possible || s.Refused {
		t.Errorf("possible and refused status %+v, want it under possible matches", s)
	}
	if c := confirmFor(ev, both); c.Text != "The name has extra words between the title and the code: uncut. "+
		"This is SDR, which this series doesn't accept. Download it anyway?" {
		t.Errorf("confirming a possible, refused version: %+v", c)
	}
	if d := statusOf(v(func(x *manager.Version) {
		x.Disposition = tv.DispositionFailed
		x.Current = true
		x.Attempts = 2
		x.Reason = "timed out"
	})).Detail; d != "failed 2 times: timed out" {
		t.Errorf("failure detail %q, want how often and why", d)
	}
}

// The dialog's episode comes from the stream's query, and a page's own stream URL never
// carries one, whatever its query says, or a dialog couldn't be closed.
func TestVersionsStreamURL(t *testing.T) {
	if id, ok := versionsEpisode(url.Values{"versions": {"42"}}); !ok || id != 42 {
		t.Errorf("versionsEpisode = %d, %v, want 42", id, ok)
	}
	for _, bad := range []string{"", "0", "-3", "x"} {
		if _, ok := versionsEpisode(url.Values{"versions": {bad}}); ok {
			t.Errorf("versionsEpisode accepted %q", bad)
		}
	}
	q := url.Values{"completed": {"2w"}, "versions": {"7"}, "page": {"/other"}}
	if got, want := liveURLWith(withBase(t.Context(), "/sh"), "/", q, 0), "/sh/events?completed=2w&page=%2F"; got != want {
		t.Errorf("closed stream %q, want %q", got, want)
	}
	if got, want := liveURLWith(withBase(t.Context(), ""), "/", q, 9), "/events?completed=2w&page=%2F&versions=9"; got != want {
		t.Errorf("open stream %q, want %q", got, want)
	}
}
