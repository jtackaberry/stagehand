package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/media"
)

func probeBytes(data []byte, limit int64) (*media.Info, error) {
	src := media.NewTruncated(bytes.NewReader(data), limit, int64(len(data)))
	return media.Detect(context.Background(), src, New())
}

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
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
	}{
		// The French track is an alternate with track_enabled clear, and must still count.
		{"faststart.mp4", []int{1080}, []string{"eng", "fra"}},
		{"moov-at-end.mp4", []int{720}, []string{"und"}},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			data := fixture(t, tt.file)
			info, err := probeBytes(data, int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			if info.Container != "mp4" || !slices.Equal(heights(info), tt.heights) ||
				!slices.Equal(languages(info), tt.langs) || info.Duration != 360*time.Second {
				t.Errorf("got %s %v %v %s", info.Container, heights(info), languages(info), info.Duration)
			}
		})
	}
}

func TestPartial(t *testing.T) {
	front, end := fixture(t, "faststart.mp4"), fixture(t, "moov-at-end.mp4")

	// moov after mdat must say "wait for completion", never "need more data": the latter
	// would hit the give-up limit and reject every file written without faststart.
	for _, limit := range []int64{64, 1024, int64(len(end)) / 3, int64(len(end)) - 200} {
		if _, err := probeBytes(end, limit); !errors.Is(err, media.ErrMetadataDeferred) {
			t.Errorf("moov at end, %d bytes: got %v, want ErrMetadataDeferred", limit, err)
		}
	}
	if _, err := probeBytes(front, 2048); !errors.Is(err, media.ErrNeedMoreData) {
		t.Errorf("faststart, partial: got %v, want ErrNeedMoreData", err)
	}
	if _, err := probeBytes(front[:2048], 2048); !errors.Is(err, media.ErrUnrecognized) {
		t.Errorf("faststart, complete but truncated: got %v, want ErrUnrecognized", err)
	}
}

// bx encodes a box around its body.
func bx(typ string, body ...[]byte) []byte {
	b := slices.Concat(body...)
	return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(8+len(b))), []byte(typ), b)
}

// full prefixes a full box's version and flags.
func full(version byte, fields ...[]byte) []byte {
	return slices.Concat([]byte{version, 0, 0, 0}, slices.Concat(fields...))
}

func u16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }
func zero(n int) []byte   { return make([]byte, n) }

var ftyp = bx("ftyp", []byte("isom"), u32(0), []byte("isom"))

func mvhd(timescale, duration uint32) []byte {
	return bx("mvhd", full(0, zero(8), u32(timescale), u32(duration), zero(80)))
}

// tkhd gives display dimensions as 16.16 fixed point.
func tkhd(w, h uint32) []byte {
	return bx("tkhd", full(0, zero(8+4+4+4+8+2+2+2+2+36), u32(w<<16), u32(h<<16)))
}

func mdhd(lang uint16) []byte { return bx("mdhd", full(0, zero(8+4+4), u16(lang), zero(2))) }
func hdlr(h string) []byte    { return bx("hdlr", full(0, zero(4), []byte(h), zero(12), []byte{0})) }

func stsd(codec string, w, h uint16) []byte {
	entry := bx(codec, zero(6+2+2+2+12), u16(w), u16(h), zero(50))
	return bx("stsd", full(0, u32(1), entry))
}

func trak(handler string, tk []byte, mdia ...[]byte) []byte {
	return bx("trak", tk, bx("mdia", slices.Concat(append([][]byte{hdlr(handler)}, mdia...)...)))
}

func stbl(sd []byte) []byte { return bx("minf", bx("stbl", sd)) }

// pack encodes a language code the way mdhd stores it.
func pack(code string) uint16 {
	return uint16(code[0]-0x60)<<10 | uint16(code[1]-0x60)<<5 | uint16(code[2]-0x60)
}

func TestSynthetic(t *testing.T) {
	video := trak("vide", tkhd(1920, 1080), mdhd(pack("und")), stbl(stsd("avc1", 1440, 1080)))

	probe := func(t *testing.T, moov []byte) *media.Info {
		t.Helper()
		data := slices.Concat(ftyp, moov, bx("mdat", zero(100)))
		info, err := probeBytes(data, int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		return info
	}

	t.Run("coded dimensions win over display", func(t *testing.T) {
		info := probe(t, bx("moov", mvhd(1000, 1_500_000), video))
		if v := info.Video[0]; v.Width != 1440 || v.Height != 1080 || v.Codec != "avc1" {
			t.Errorf("got %+v", v)
		}
		if info.Duration != 1500*time.Second {
			t.Errorf("duration %s", info.Duration)
		}
	})

	t.Run("display dimensions when the sample entry has none", func(t *testing.T) {
		v := trak("vide", tkhd(1280, 720), stbl(stsd("avc1", 0, 0)))
		if h := heights(probe(t, bx("moov", mvhd(1000, 1), v))); !slices.Equal(h, []int{720}) {
			t.Errorf("got %v", h)
		}
	})

	t.Run("languages", func(t *testing.T) {
		moov := bx("moov", mvhd(1000, 1), video,
			trak("soun", tkhd(0, 0), mdhd(pack("jpn"))),
			// Macintosh language code 0 is English by default, which isn't an assertion.
			trak("soun", tkhd(0, 0), mdhd(0)),
			// The extended language, when present, is the more precise answer.
			trak("soun", tkhd(0, 0), mdhd(pack("eng")), bx("elng", full(0, []byte("pt-BR\x00")))))
		if l := languages(probe(t, moov)); !slices.Equal(l, []string{"jpn", "und", "por"}) {
			t.Errorf("got %v", l)
		}
	})

	t.Run("version 1 track boxes", func(t *testing.T) {
		tk := bx("tkhd", full(1, zero(16+4+4+8+8+2+2+2+2+36), u32(640<<16), u32(480<<16)))
		md := bx("mdhd", full(1, zero(16+4+8), u16(pack("fra")), zero(2)))
		moov := bx("moov", mvhd(1000, 1), trak("vide", tk), trak("soun", tkhd(0, 0), md))
		info := probe(t, moov)
		if !slices.Equal(heights(info), []int{480}) || !slices.Equal(languages(info), []string{"fra"}) {
			t.Errorf("got %v %v", heights(info), languages(info))
		}
	})

	t.Run("unknown duration", func(t *testing.T) {
		if d := probe(t, bx("moov", mvhd(90000, 0xFFFFFFFF), video)).Duration; d != 0 {
			t.Errorf("got %s", d)
		}
	})

	t.Run("version 1 and 64-bit sizes", func(t *testing.T) {
		mv := bx("mvhd", full(1, zero(16), u32(1000), u64(2_000_000), zero(80)))
		body := slices.Concat(mv, video)
		large := slices.Concat(u32(1), []byte("moov"), u64(uint64(16+len(body))), body)
		if d := probe(t, large).Duration; d != 2000*time.Second {
			t.Errorf("got %s", d)
		}
	})

	t.Run("containers out of place are skipped", func(t *testing.T) {
		nested := trak("soun", tkhd(0, 0), mdhd(pack("jpn")), video)
		data := slices.Concat(ftyp, bx("moov", mvhd(1000, 1), bx("udta", video), nested))
		info, err := probeBytes(data, int64(len(data)))
		if err != nil || len(info.Video) != 0 || len(info.Audio) != 1 {
			t.Errorf("got %+v, %v", info, err)
		}
	})

	t.Run("too many tracks", func(t *testing.T) {
		moov := bx("moov", slices.Repeat(bx("trak"), maxTracks+1))
		data := slices.Concat(ftyp, moov)
		if _, err := probeBytes(data, int64(len(data))); !errors.Is(err, media.ErrUnrecognized) {
			t.Errorf("got %v, want ErrUnrecognized", err)
		}
	})

	t.Run("moov not yet arrived, no media data passed", func(t *testing.T) {
		data := slices.Concat(ftyp, bx("free", zero(5000)), bx("moov", mvhd(1000, 1), video))
		if _, err := probeBytes(data, 1000); !errors.Is(err, media.ErrNeedMoreData) {
			t.Errorf("got %v, want ErrNeedMoreData", err)
		}
	})

	t.Run("moov without tracks", func(t *testing.T) {
		data := slices.Concat(ftyp, bx("moov", mvhd(1000, 1)))
		if _, err := probeBytes(data, int64(len(data))); !errors.Is(err, media.ErrUnrecognized) {
			t.Errorf("got %v, want ErrUnrecognized", err)
		}
	})

	t.Run("no moov at all", func(t *testing.T) {
		data := slices.Concat(ftyp, bx("mdat", zero(100)))
		if _, err := probeBytes(data, int64(len(data))); !errors.Is(err, media.ErrUnrecognized) {
			t.Errorf("got %v, want ErrUnrecognized", err)
		}
	})
}

// FuzzProbe checks that no input, truncated anywhere, panics or returns anything but a result
// or one of the media sentinels. These files come from strangers.
func FuzzProbe(f *testing.F) {
	for _, name := range []string{"faststart.mp4", "moov-at-end.mp4"} {
		data := fixture(f, name)
		f.Add(data[:min(len(data), 8000)], uint16(6000))
	}
	// The HEVC ones whole, since their samples are read through the sample tables.
	for _, name := range []string{"dv81-front.mp4", "hdr10plus-end.mp4"} {
		data := fixture(f, name)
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

func TestDynamicRange(t *testing.T) {
	tests := []struct{ name, want, formats string }{
		{"sdr", "SDR", "SDR"},
		{"hlg", "HDR,SDR", "HLG"},
		{"hdr10", "HDR", "HDR10"},
		{"hdr10plus", "HDR10+,HDR", "HDR10+"},
		{"dv5", "DV", "Dolby Vision 5"},
		{"dv81", "DV,HDR", "Dolby Vision 8.1, HDR10"},
	}
	for _, tt := range tests {
		for _, where := range []string{"front", "end"} {
			file := tt.name + "-" + where + ".mp4"
			data := fixture(t, file)
			info, err := probeBytes(data, int64(len(data)))
			if err != nil {
				t.Errorf("%s: %v", file, err)
				continue
			}
			v := info.Video[0]
			if got, formats := v.DynamicRange.String(), strings.Join(v.Colour.Formats(), ", "); got != tt.want || formats != tt.formats {
				t.Errorf("%s: plays as %s (%s), want %s (%s)", file, got, formats, tt.want, tt.formats)
			}
			if v.Colour.Frames == 0 {
				t.Errorf("%s: no samples read", file)
			}
			// With moov at the end, nothing is known until the download completes.
			if where == "end" {
				if _, err := probeBytes(data, int64(len(data))/2); !errors.Is(err, media.ErrMetadataDeferred) {
					t.Errorf("%s, partial: %v, want ErrMetadataDeferred", file, err)
				}
			}
		}
	}
}
