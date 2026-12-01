package media

import (
	"bytes"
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
		{"thumbnail track ignored", &Info{Video: []VideoTrack{{Height: 120}, {Height: 1080}}, Audio: []AudioTrack{{Language: "und"}}, Duration: ep}, Criteria{Quality: tv.QualityHD}, ""},
		{"HD rejects 480p", info(480, ep, "und"), Criteria{Quality: tv.QualityHD}, GateResolution},
		{"HD accepts 720p", info(720, ep, "und"), Criteria{Quality: tv.QualityHD}, ""},
		{"SD rejects 1080p", info(1080, ep, "und"), Criteria{Quality: tv.QualitySD}, GateResolution},
		{"SD accepts 540", info(540, ep, "und"), Criteria{Quality: tv.QualitySD}, ""},
		{"SD rejects below 240", info(200, ep, "und"), Criteria{Quality: tv.QualitySD}, GateResolution},
		{"UHD rejects 1080p", info(1080, ep, "und"), Criteria{Quality: tv.QualityUHD}, GateResolution},
		{"UHD accepts 2160p", info(2160, ep, "und"), Criteria{Quality: tv.QualityUHD}, ""},
		{"Any accepts anything", info(144, ep, "und"), Criteria{Quality: tv.QualityAny}, ""},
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

func TestNormalizeLanguage(t *testing.T) {
	for in, want := range map[string]string{
		"en": "eng", "eng": "eng", "fre": "fra", "FRA": "fra", "chi": "zho",
		"pt-BR": "por", "": "und", "und": "und", "not a language": "und",
	} {
		if got := NormalizeLanguage(in); got != want {
			t.Errorf("NormalizeLanguage(%q) = %q, want %q", in, got, want)
		}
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
