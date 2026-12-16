package mkv

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/media"
)

func probeFile(t *testing.T, name string, limit int64) (*media.Info, error) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if limit <= 0 {
		limit = int64(len(data))
	}
	return probeBytes(data, limit)
}

func probeBytes(data []byte, limit int64) (*media.Info, error) {
	src := media.NewTruncated(bytes.NewReader(data), limit, int64(len(data)))
	return media.Detect(context.Background(), src, New())
}

func heights(i *media.Info) (h []int) {
	for _, v := range i.Video {
		h = append(h, v.Height)
	}
	return h
}

func languages(i *media.Info) (l []string) {
	for _, a := range i.Audio {
		l = append(l, a.Language)
	}
	return l
}

func TestFixtures(t *testing.T) {
	tests := []struct {
		file    string
		heights []int
		langs   []string
		seconds int
	}{
		{"hd-eng-fre.mkv", []int{1080}, []string{"eng", "fra"}, 360},
		{"fra.mkv", []int{1080}, []string{"fra"}, 360},
		{"fra-und.mkv", []int{1080}, []string{"fra", "und"}, 360},
		{"pt-br.mkv", []int{1080}, []string{"por"}, 360},
		{"two-video.mkv", []int{120, 1080}, []string{"eng"}, 360},
		{"no-audio.mkv", []int{1080}, nil, 360},
		{"short.mkv", []int{1080}, []string{"eng"}, 60},
		// No Language element at all must read as und, not Matroska's default of eng.
		{"sd-untagged.mkv", []int{480}, []string{"und"}, 360},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			info, err := probeFile(t, tt.file, 0)
			if err != nil {
				t.Fatal(err)
			}
			if info.Container != "matroska" || !slices.Equal(heights(info), tt.heights) ||
				!slices.Equal(languages(info), tt.langs) || int(info.Duration.Seconds()) != tt.seconds {
				t.Errorf("got %s %v %v %s", info.Container, heights(info), languages(info), info.Duration)
			}
		})
	}
}

func TestPartial(t *testing.T) {
	if _, err := probeFile(t, "hd-eng-fre.mkv", 4096); !errors.Is(err, media.ErrNeedMoreData) {
		t.Errorf("partial download: got %v, want ErrNeedMoreData", err)
	}
	data, _ := os.ReadFile("testdata/hd-eng-fre.mkv")
	if _, err := probeBytes(data[:4096], 4096); !errors.Is(err, media.ErrUnrecognized) {
		t.Errorf("complete but truncated file: got %v, want ErrUnrecognized", err)
	}
	if _, err := probeBytes([]byte("just some text, long enough to sniff, and then a bit more besides"), 64); !errors.Is(err, media.ErrUnrecognized) {
		t.Errorf("text: got %v, want ErrUnrecognized", err)
	}
}

// el encodes one EBML element around its body.
func el(id uint32, body ...[]byte) []byte {
	return elSized(id, int64(len(bytes.Join(body, nil))), body...)
}

// elSized encodes an element with a declared size that needn't match its body, or an
// unknown size when size is -1.
func elSized(id uint32, size int64, body ...[]byte) []byte {
	var b []byte
	for shift := 24; shift >= 0; shift -= 8 {
		if c := byte(id >> shift); c != 0 || len(b) > 0 {
			b = append(b, c)
		}
	}
	if size < 0 {
		b = append(b, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
	} else {
		// An 8-byte size: the 0x01 length marker, then seven bytes of value.
		b = binary.BigEndian.AppendUint64(b, uint64(size)|1<<56)
	}
	return append(b, bytes.Join(body, nil)...)
}

func u(id uint32, v uint64) []byte { return el(id, binary.BigEndian.AppendUint64(nil, v)) }
func s(id uint32, v string) []byte { return el(id, []byte(v)) }
func f(id uint32, v float64) []byte {
	return el(id, binary.BigEndian.AppendUint64(nil, math.Float64bits(v)))
}

func header() []byte { return el(idEBML, s(idDocType, "matroska")) }

func trackEntry(kind uint64, height uint64, extra ...[]byte) []byte {
	body := [][]byte{u(idTrackType, kind)}
	if kind == trackVideo {
		body = append(body, el(idVideo, u(idPixelWidth, height*16/9), u(idPixelHeight, height)))
	}
	return el(idTrackEntry, append(body, extra...)...)
}

func TestSynthetic(t *testing.T) {
	info := el(idInfo, u(idTimestampScale, 1_000_000_000), f(idDuration, 1500))
	tracks := el(idTracks, trackEntry(trackVideo, 720), trackEntry(trackAudio, 0, s(idLanguage, "jpn")))
	cluster := el(idCluster, make([]byte, 1000))

	t.Run("live-muxed segment of unknown size, no info", func(t *testing.T) {
		data := slices.Concat(header(), elSized(idSegment, -1, tracks, cluster, cluster))
		got, err := probeBytes(data, int64(len(data)))
		if err != nil || got.Duration != 0 || !slices.Equal(heights(got), []int{720}) {
			t.Fatalf("got %+v, %v", got, err)
		}
	})

	t.Run("one-byte unknown size", func(t *testing.T) {
		// Live muxers write the shortest unknown size, a lone 0xFF.
		data := slices.Concat(header(), []byte{0x18, 0x53, 0x80, 0x67, 0xFF}, info, tracks, cluster)
		if _, err := probeBytes(data, int64(len(data))); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("too many tracks", func(t *testing.T) {
		entries := slices.Repeat([][]byte{el(idTrackEntry)}, maxTracks+1)
		data := slices.Concat(header(), el(idSegment, info, el(idTracks, entries...)))
		if _, err := probeBytes(data, int64(len(data))); !errors.Is(err, media.ErrUnrecognized) {
			t.Fatalf("got %v, want ErrUnrecognized", err)
		}
	})

	t.Run("nonsense duration is unknown", func(t *testing.T) {
		data := slices.Concat(header(), el(idSegment, el(idInfo, f(idDuration, math.NaN())), tracks))
		if got, err := probeBytes(data, int64(len(data))); err != nil || got.Duration != 0 {
			t.Fatalf("got %+v, %v", got, err)
		}
	})

	t.Run("masters out of place are skipped", func(t *testing.T) {
		data := slices.Concat(header(), el(idSegment, el(idInfo, tracks), cluster))
		if _, err := probeBytes(data, int64(len(data))); !errors.Is(err, media.ErrUnrecognized) {
			t.Fatalf("got %v, want ErrUnrecognized", err)
		}
	})

	t.Run("disabled tracks are ignored", func(t *testing.T) {
		tr := el(idTracks, trackEntry(trackVideo, 720),
			trackEntry(trackAudio, 0, s(idLanguage, "fre"), u(idFlagEnabled, 0)),
			trackEntry(trackAudio, 0, s(idLanguage, "jpn")))
		data := slices.Concat(header(), el(idSegment, info, tr, cluster))
		got, err := probeBytes(data, int64(len(data)))
		if err != nil || !slices.Equal(languages(got), []string{"jpn"}) {
			t.Fatalf("got %+v, %v", got, err)
		}
	})

	t.Run("stops once info and tracks are in", func(t *testing.T) {
		// Fonts attached ahead of the media can run to megabytes. Only their header has
		// arrived, and that mustn't matter.
		attachments := elSized(0x1941A469, 5<<20)
		data := slices.Concat(header(), elSized(idSegment, -1, info, tracks, attachments))
		got, err := probeBytes(data, int64(len(data)))
		if err != nil || got.Duration != 1500*time.Second {
			t.Fatalf("got %+v, %v", got, err)
		}
	})

	t.Run("tracks after the media", func(t *testing.T) {
		// SeekHead positions are relative to the Segment's data, which starts after its
		// 4-byte ID and 8-byte size.
		build := func(pos uint64) []byte {
			seek := el(idSeekHead, el(idSeek, el(idSeekID, []byte{0x16, 0x54, 0xAE, 0x6B}), u(idSeekPosition, pos)))
			return slices.Concat(header(), el(idSegment, seek, info, cluster, tracks))
		}
		probe := build(0)
		tracksAt := uint64(len(probe) - len(tracks) - len(header()) - 12)
		data := build(tracksAt)

		if _, err := probeBytes(data, int64(len(data))-int64(len(tracks))); !errors.Is(err, media.ErrMetadataDeferred) {
			t.Errorf("tracks not yet arrived: got %v, want ErrMetadataDeferred", err)
		}
		// A resumed download can have the Tracks partly in hand on its first probe.
		if _, err := probeBytes(data, int64(len(data))-int64(len(tracks))/2); !errors.Is(err, media.ErrMetadataDeferred) {
			t.Errorf("tracks partly arrived: got %v, want ErrMetadataDeferred", err)
		}
		got, err := probeBytes(data, int64(len(data)))
		if err != nil || !slices.Equal(languages(got), []string{"jpn"}) {
			t.Errorf("complete: got %+v, %v", got, err)
		}
	})

	t.Run("no tracks before the media and no seek head", func(t *testing.T) {
		data := slices.Concat(header(), el(idSegment, info, cluster, tracks))
		if _, err := probeBytes(data, int64(len(data))-int64(len(tracks))); !errors.Is(err, media.ErrUnrecognized) {
			t.Errorf("got %v, want ErrUnrecognized", err)
		}
	})
}

// FuzzProbe checks that no input, truncated anywhere, panics or returns anything but a result
// or one of the media sentinels. These files come from strangers.
func FuzzProbe(f *testing.F) {
	for _, name := range []string{"hd-eng-fre.mkv", "two-video.mkv", "sd-untagged.mkv"} {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			f.Fatal(err)
		}
		// Only the front matters, and short seeds fuzz faster.
		f.Add(data[:min(len(data), 6000)], uint16(5000))
	}
	// The HEVC ones whole, since the frames they carry are what's parsed beyond the front.
	for _, name := range []string{"hdr10plus.mkv", "dv81.mkv", "hlg.mkv"} {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data, uint16(len(data)))
	}
	f.Fuzz(func(t *testing.T, data []byte, limit uint16) {
		_, err := probeBytes(data, int64(limit))
		if err != nil && !errors.Is(err, media.ErrNeedMoreData) && !errors.Is(err, media.ErrUnrecognized) &&
			!errors.Is(err, media.ErrMetadataDeferred) {
			t.Fatalf("unexpected error %v", err)
		}
	})
}

// dynamicFixtures are gen-dynamic.sh's files and what each plays as. The MP4 tests use the
// same table.
var dynamicFixtures = []struct {
	file, want, formats string
}{
	{"sdr.mkv", "SDR", "SDR"},
	{"hlg.mkv", "HDR,SDR", "HLG"},
	{"hdr10.mkv", "HDR", "HDR10"},
	{"hdr10plus.mkv", "HDR10+,HDR", "HDR10+"},
	{"dv5.mkv", "DV", "Dolby Vision 5"},
	{"dv81.mkv", "DV,HDR", "Dolby Vision 8.1, HDR10"},
	{"dv81-norecord.mkv", "DV,HDR", "Dolby Vision (no record), HDR10"},
}

func TestDynamicRange(t *testing.T) {
	for _, tt := range dynamicFixtures {
		info, err := probeFile(t, tt.file, 0)
		if err != nil {
			t.Errorf("%s: %v", tt.file, err)
			continue
		}
		v := info.Video[0]
		if got, formats := v.DynamicRange.String(), strings.Join(v.Colour.Formats(), ", "); got != tt.want || formats != tt.formats {
			t.Errorf("%s: plays as %s (%s), want %s (%s)", tt.file, got, formats, tt.want, tt.formats)
		}
		if v.Colour.Frames == 0 || !v.Colour.StreamRead {
			t.Errorf("%s: stream not read: %+v", tt.file, v.Colour)
		}
	}
}

// HLG labelled for SDR players: the container says BT.2020's SDR transfer, and only the
// stream's alternative transfer SEI says HLG. Reading the container alone would call it SDR.
func TestHLGFromTheStream(t *testing.T) {
	info, err := probeFile(t, "hlg.mkv", 0)
	if err != nil {
		t.Fatal(err)
	}
	c := info.Video[0].Colour
	if c.ContainerTransfer != 14 || c.AlternativeTransfer != media.TransferHLG {
		t.Errorf("container transfer %d, alternative %d; want 14 and 18", c.ContainerTransfer, c.AlternativeTransfer)
	}
	c.AlternativeTransfer, c.StreamTransfer = 0, 0
	if got := c.Satisfies().String(); got != "SDR" {
		t.Errorf("from the container alone it plays as %s; the fixture no longer tests the stream", got)
	}
}

// A Dolby Vision RPU comes last in its frame, so a frame that's only partly arrived is waited
// for rather than judged without it.
func TestPartialFrame(t *testing.T) {
	full, err := probeFile(t, "dv81-norecord.mkv", 0)
	if err != nil {
		t.Fatal(err)
	}
	end := full.Video[0].Colour.ReadTo
	if _, err := probeFile(t, "dv81-norecord.mkv", end-1); !errors.Is(err, media.ErrNeedMoreData) {
		t.Errorf("frame short by a byte: %v, want ErrNeedMoreData", err)
	}
	info, err := probeFile(t, "dv81-norecord.mkv", end)
	if err != nil || info.Video[0].DynamicRange.String() != "DV,HDR" {
		t.Errorf("frame complete: %v, %v; want DV,HDR", info, err)
	}
}
