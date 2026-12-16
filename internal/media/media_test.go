package media

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/tv"
)

func info(height int, dur time.Duration, langs ...string) *Info {
	i := &Info{Container: "matroska", Duration: dur}
	if height > 0 {
		i.Video = []VideoTrack{{Width: height * 16 / 9, Height: height}}
	}
	for _, l := range langs {
		i.Audio = append(i.Audio, AudioTrack{Language: l})
	}
	return i
}

func sized(w, h int, dur time.Duration) *Info {
	return &Info{Duration: dur, Video: []VideoTrack{{Width: w, Height: h}}, Audio: []AudioTrack{{Language: "und"}}}
}

func ranged(ds tv.DynamicRanges) *Info {
	i := sized(3840, 2160, 40*time.Minute)
	i.Video[0].DynamicRange = ds
	return i
}

func TestVerify(t *testing.T) {
	const ep = 40 * time.Minute
	en := []string{"en"}
	tests := []struct {
		name string
		info *Info
		c    Criteria
		gate Gate // empty means accepted
	}{
		{"no video", info(0, ep, "eng"), Criteria{}, GateVideo},
		{"no audio", info(1080, ep), Criteria{}, GateAudio},
		{"thumbnail track ignored", &Info{Video: []VideoTrack{{Height: 120}, {Height: 1080}}, Audio: []AudioTrack{{Language: "und"}}, Duration: ep}, Criteria{Resolutions: tv.Resolutions{tv.ResolutionHD}}, ""},
		{"HD rejects 480p", info(480, ep, "und"), Criteria{Resolutions: tv.Resolutions{tv.ResolutionHD}}, GateResolution},
		{"HD accepts 720p", info(720, ep, "und"), Criteria{Resolutions: tv.Resolutions{tv.ResolutionHD}}, ""},
		{"SD rejects 1080p", info(1080, ep, "und"), Criteria{Resolutions: tv.Resolutions{tv.ResolutionSD}}, GateResolution},
		{"SD accepts 540", info(540, ep, "und"), Criteria{Resolutions: tv.Resolutions{tv.ResolutionSD}}, ""},
		{"SD rejects below 240", info(200, ep, "und"), Criteria{Resolutions: tv.Resolutions{tv.ResolutionSD}}, GateResolution},
		{"UHD rejects 1080p", info(1080, ep, "und"), Criteria{Resolutions: tv.Resolutions{tv.ResolutionUHD}}, GateResolution},
		{"UHD accepts 2160p", info(2160, ep, "und"), Criteria{Resolutions: tv.Resolutions{tv.ResolutionUHD}}, ""},
		{"Any accepts anything", info(144, ep, "und"), Criteria{}, ""},
		{"short is a sample", info(1080, 90*time.Second, "und"), Criteria{}, GateDuration},
		{"unknown duration passes", info(1080, 0, "und"), Criteria{}, ""},
		{"untagged accepted", info(1080, ep, "und"), Criteria{Languages: en}, ""},
		{"untagged dubbed rejected", info(1080, ep, "", "und"), Criteria{Languages: en, Filename: "Show.S01E01.DUBBED.mkv"}, GateLanguage},
		{"dubbed needs a word boundary", info(1080, ep, "und"), Criteria{Languages: en, Filename: "Show.S01E01.undubbed.mkv"}, ""},
		{"tagged wanted", info(1080, ep, "eng"), Criteria{Languages: en}, ""},
		{"tagged foreign only", info(1080, ep, "fra"), Criteria{Languages: en}, GateLanguage},
		{"original wanted but absent", info(1080, ep, "fra"), Criteria{Languages: en, Original: "en"}, GateLanguage},
		{"bibliographic code matches", info(1080, ep, "ger"), Criteria{Languages: []string{"de"}}, ""},
		{"any listed language will do", info(1080, ep, "jpn"), Criteria{Languages: []string{"en", "ja"}}, ""},
		{"untagged taken as original", info(1080, ep, "fra", "und"), Criteria{Languages: en, Original: "en"}, ""},
		{"untagged original for anime", info(1080, ep, "eng", "und"), Criteria{Languages: []string{"ja"}, Original: "jpn"}, ""},
		{"untagged original not wanted", info(1080, ep, "eng", "und"), Criteria{Languages: []string{"de"}, Original: "ja"}, GateLanguage},
		{"untagged with no original known", info(1080, ep, "fra", "und"), Criteria{Languages: en}, GateLanguage},
		{"no wanted languages accepts", info(1080, ep, "fra"), Criteria{}, ""},
		// Scope crops lose height, not width, and are the class they were cropped from.
		{"1280x536 is HD", sized(1280, 536, ep), Criteria{Resolutions: tv.Resolutions{tv.ResolutionHD}}, ""},
		{"3840x1606 is UHD", sized(3840, 1606, ep), Criteria{Resolutions: tv.Resolutions{tv.ResolutionUHD}}, ""},
		{"720x480 is SD", sized(720, 480, ep), Criteria{Resolutions: tv.Resolutions{tv.ResolutionSD}}, ""},
		{"720x480 isn't HD", sized(720, 480, ep), Criteria{Resolutions: tv.Resolutions{tv.ResolutionHD}}, GateResolution},
		{"HDR accepted", ranged(tv.DynamicRanges{tv.DynamicRangeHDR}), Criteria{DynamicRange: tv.DynamicRanges{tv.DynamicRangeHDR, tv.DynamicRangeSDR}}, ""},
		{"HDR refused", ranged(tv.DynamicRanges{tv.DynamicRangeHDR}), Criteria{DynamicRange: tv.DynamicRanges{tv.DynamicRangeSDR}}, GateDynamic},
		{"HLG plays as SDR", ranged(tv.DynamicRanges{tv.DynamicRangeHDR, tv.DynamicRangeSDR}), Criteria{DynamicRange: tv.DynamicRanges{tv.DynamicRangeSDR}}, ""},
		{"any dynamic range", ranged(tv.DynamicRanges{tv.DynamicRangeDV}), Criteria{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Verify(tt.info, tt.c)
			if tt.gate == "" {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				return
			}
			var r *Rejection
			if !errors.As(err, &r) || r.Gate != tt.gate || !errors.Is(err, tv.ErrCandidateRejected) {
				t.Fatalf("got %v, want a %s rejection", err, tt.gate)
			}
		})
	}
}

// A short read must mean "wait" while the file is arriving and "broken" once it's complete.
// Confusing the two either stalls on truncated files or rejects every partial download.
func TestReadFull(t *testing.T) {
	data := bytes.Repeat([]byte{1}, 100)
	buf := make([]byte, 20)
	if err := ReadFull(NewTruncated(bytes.NewReader(data), 50, 100), buf, 40); !errors.Is(err, ErrNeedMoreData) {
		t.Errorf("partial file: got %v, want ErrNeedMoreData", err)
	}
	if err := ReadFull(NewTruncated(bytes.NewReader(data), 50, 100), buf, 30); err != nil {
		t.Errorf("within the contiguous region: %v", err)
	}
	if err := ReadFull(NewTruncated(bytes.NewReader(data), 100, 100), buf, 90); !errors.Is(err, ErrUnrecognized) {
		t.Errorf("complete file: got %v, want ErrUnrecognized", err)
	}
}

// What a track plays as, by the strongest evidence it has.
func TestSatisfies(t *testing.T) {
	dv := func(profile, compat int) *DolbyVision { return &DolbyVision{Profile: profile, Compatibility: compat} }
	tests := []struct {
		name string
		c    Colour
		want string
	}{
		{"nothing", Colour{}, "SDR"},
		{"BT.709", Colour{ContainerTransfer: 1, StreamTransfer: 1}, "SDR"},
		{"PQ in the container", Colour{ContainerTransfer: TransferPQ}, "HDR"},
		{"PQ without mastering metadata", Colour{StreamTransfer: TransferPQ}, "HDR"},
		{"HLG in the VUI", Colour{StreamTransfer: TransferHLG}, "HDR,SDR"},
		// The container and VUI say BT.2020 for SDR players, and only the SEI says HLG.
		{"HLG by the alternative transfer", Colour{ContainerTransfer: 14, StreamTransfer: 14, AlternativeTransfer: TransferHLG}, "HDR,SDR"},
		{"HDR10+", Colour{StreamTransfer: TransferPQ, HDR10Plus: true}, "HDR10+,HDR"},
		{"DV 5", Colour{DolbyVision: dv(5, 0), DolbyVisionRPU: true}, "DV"},
		{"DV 8.1", Colour{DolbyVision: dv(8, 1), StreamTransfer: TransferPQ}, "DV,HDR"},
		{"DV 8.1 with HDR10+", Colour{DolbyVision: dv(8, 1), StreamTransfer: TransferPQ, HDR10Plus: true}, "DV,HDR10+,HDR"},
		{"DV 8.2", Colour{DolbyVision: dv(8, 2)}, "DV,SDR"},
		{"DV 8.4", Colour{DolbyVision: dv(8, 4), StreamTransfer: TransferHLG}, "DV,HDR,SDR"},
		{"DV 7", Colour{DolbyVision: dv(7, 6)}, "DV,HDR"},
		// The record decides, so a profile 5 stream whose VUI claims PQ has no fallback.
		{"record beats the transfer", Colour{DolbyVision: dv(5, 0), StreamTransfer: TransferPQ}, "DV"},
		{"unknown compatibility", Colour{DolbyVision: dv(8, 9), StreamTransfer: TransferPQ}, "DV"},
		{"RPUs alone over PQ", Colour{DolbyVisionRPU: true, StreamTransfer: TransferPQ}, "DV,HDR"},
		{"RPUs alone over HLG", Colour{DolbyVisionRPU: true, StreamTransfer: TransferHLG}, "DV,HDR,SDR"},
		{"RPUs alone otherwise", Colour{DolbyVisionRPU: true, StreamTransfer: 2}, "DV"},
	}
	for _, tt := range tests {
		if got := tt.c.Satisfies().String(); got != tt.want {
			t.Errorf("%s: plays as %s, want %s", tt.name, got, tt.want)
		}
	}
}

// waiting is a source that has the first n of total bytes.
type waiting struct{ n, total int64 }

func (w waiting) ReadAt([]byte, int64) (int, error) { return 0, ErrNeedMoreData }
func (w waiting) Available() (int64, int64)         { return w.n, w.total }

// Frames late in the file are waited for up to StreamWait, and after that the track is judged
// without them. Waiting longer would let the give-up limit reject a file whose only fault is
// attachments ahead of its video.
func TestStreamWait(t *testing.T) {
	ctx := context.Background()
	if err := StreamRead(ctx, waiting{StreamWait - 1, 1 << 30}, &Colour{}, ErrNeedMoreData); !errors.Is(err, ErrNeedMoreData) {
		t.Errorf("before StreamWait: %v, want ErrNeedMoreData", err)
	}
	if err := StreamRead(ctx, waiting{StreamWait, 1 << 30}, &Colour{}, ErrNeedMoreData); err != nil {
		t.Errorf("at StreamWait: %v, want to go on without the stream", err)
	}
	if err := StreamRead(ctx, waiting{1 << 10, 1 << 10}, &Colour{}, ErrUnrecognized); err != nil {
		t.Errorf("unreadable stream: %v, want to go on without it", err)
	}
}
