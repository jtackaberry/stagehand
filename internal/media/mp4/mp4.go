// Package mp4 reads the track and duration metadata from MP4 (ISO base media) files.
//
// An MP4 is a sequence of boxes, each a 32-bit size and a four-character type, nesting where
// the type is a container. Everything this package wants lives in the moov box. Files written
// for streaming put moov first, but plenty put it after the media data in mdat, and then
// there's nothing to learn until the download is essentially complete. HEVC video is also read
// into its first samples, found through the sample tables, because HDR10+, HLG and Dolby
// Vision without a configuration record are only signalled there.
package mp4

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/tv"
)

// containers maps each box we descend into to the parent it must appear under. Everything
// else is either one of the leaves below or skipped whole, which matters because moov's
// sample tables run to megabytes and none of it is needed.
var containers = map[string]string{
	"trak": "moov", "mdia": "trak", "minf": "mdia", "stbl": "minf",
}

// maxTracks bounds the tracks we'll collect, so a hostile file can't exhaust memory.
const maxTracks = 256

// maxDuration is the longest duration believed. Anything longer is treated as unknown.
const maxDuration = 48 * time.Hour

// Probe is the MP4 probe.
type Probe struct{}

// New returns an MP4 probe.
func New() *Probe { return &Probe{} }

func (*Probe) Name() string { return "mp4" }

// Sniff reports whether the file opens with an ftyp box, as every MP4 written this century
// does.
func (*Probe) Sniff(src media.PartialSource) bool {
	var head [8]byte
	return media.ReadFull(src, head[:], 0) == nil && string(head[4:]) == "ftyp"
}

type track struct {
	handler string // "vide" or "soun"
	codec   string
	colour  media.Colour
	// hvcC is the HEVC configuration from the sample description.
	hvcC []byte
	// sizes, fixedSize, count, chunks and perChunk are the start of the sample tables: each
	// sample's size (or one size for all), how many there are, where each chunk starts, and
	// how many samples the chunks hold from each first chunk on.
	sizes     []int64
	fixedSize int64
	count     int64
	chunks    []int64
	perChunk  []chunkRun
	// width and height come from the sample description, or failing that from tkhd.
	width, height         int
	tkhdWidth, tkhdHeight int
	lang, extendedLang    string
}

// chunkRun is a sample-to-chunk entry: from chunk first on (counting from 1), each chunk holds
// samples samples.
type chunkRun struct {
	first, samples int64
}

type parser struct {
	src               media.PartialSource
	contiguous, total int64

	timescale, duration uint64
	tracks              []*track
}

// box is one box header.
type box struct {
	typ  string
	data int64 // where the content starts
	end  int64
}

// Probe walks the top-level boxes to moov and reads what it needs from there.
func (*Probe) Probe(ctx context.Context, src media.PartialSource) (*media.Info, error) {
	p := &parser{src: src}
	p.contiguous, p.total = src.Available()
	moov, afterMedia, err := p.findMoov()
	if err == nil {
		err = p.walk(ctx, moov)
	}
	// Once the media data is behind us, moov follows it, and running short anywhere from
	// here on means waiting for the download to finish. That holds even when the contiguous
	// region already reaches into moov, as it does when a download resumes.
	if afterMedia && errors.Is(err, media.ErrNeedMoreData) {
		log.Debug("mp4 metadata follows the media data, deferring")
		return nil, media.ErrMetadataDeferred
	}
	if err != nil {
		return nil, err
	}
	if len(p.tracks) == 0 {
		return nil, fmt.Errorf("%w: mp4 without tracks", media.ErrUnrecognized)
	}
	if v := p.video(); v != nil && media.IsHEVC(v.codec) {
		if err := p.stream(ctx, v); err != nil {
			return nil, err
		}
	}
	return p.info(), nil
}

// findMoov walks the top-level boxes, which are linked by their sizes, until it reaches moov.
// It also reports whether it passed the media data on the way.
func (p *parser) findMoov() (moov box, afterMedia bool, err error) {
	for pos := int64(0); pos < p.total; {
		b, err := p.readBox(pos, p.total)
		if err != nil {
			return box{}, afterMedia, err
		}
		if b.typ == "moov" {
			return b, afterMedia, nil
		}
		afterMedia = afterMedia || b.typ == "mdat"
		pos = b.end
	}
	return box{}, afterMedia, fmt.Errorf("%w: mp4 without a moov box", media.ErrUnrecognized)
}

// readBox reads the header at off, inside a parent ending at limit.
func (p *parser) readBox(off, limit int64) (box, error) {
	var h [16]byte
	if err := media.ReadFull(p.src, h[:8], off); err != nil {
		return box{}, err
	}
	size := int64(binary.BigEndian.Uint32(h[:4]))
	b := box{typ: string(h[4:8]), data: off + 8}
	switch size {
	case 0:
		// Zero means the box runs to the end of its parent, which for mdat is the file.
		b.end = limit
	case 1:
		// One means a 64-bit size follows the type.
		if err := media.ReadFull(p.src, h[8:16], off+8); err != nil {
			return box{}, err
		}
		large := binary.BigEndian.Uint64(h[8:16])
		if large > math.MaxInt64/2 {
			return box{}, fmt.Errorf("%w: box %q of size %d", media.ErrUnrecognized, b.typ, large)
		}
		b.data, b.end = off+16, off+int64(large)
	default:
		b.end = off + size
	}
	if b.end < b.data || b.end > limit {
		return box{}, fmt.Errorf("%w: box %q at %d overruns its parent", media.ErrUnrecognized, b.typ, off)
	}
	return b, nil
}

// frame is an open container on the walk's stack.
type frame struct {
	typ string
	end int64
}

// walk reads moov iteratively, skipping every box it doesn't want by its declared size. Each
// track's header follows the previous track's sample tables, which are the bulk of moov, so in
// practice the whole of moov must have arrived. Real ones run to a few MiB.
func (p *parser) walk(ctx context.Context, moov box) error {
	stack := []frame{{"moov", moov.end}}
	var cur *track
	for pos := moov.data; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		for len(stack) > 0 && pos >= stack[len(stack)-1].end {
			if stack[len(stack)-1].typ == "trak" {
				cur = nil
			}
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			return nil
		}
		parent := stack[len(stack)-1]
		b, err := p.readBox(pos, parent.end)
		if err != nil {
			return err
		}
		if want, ok := containers[b.typ]; ok && want == parent.typ {
			if b.typ == "trak" {
				if len(p.tracks) == maxTracks {
					return fmt.Errorf("%w: more than %d tracks", media.ErrUnrecognized, maxTracks)
				}
				cur = &track{}
				p.tracks = append(p.tracks, cur)
			}
			stack = append(stack, frame{b.typ, b.end})
			pos = b.data
			continue
		}
		if err := p.leaf(parent.typ, b, cur); err != nil {
			return err
		}
		pos = b.end
	}
}

// leafMax bounds how much of a leaf box we read. Every field we want sits in the first few
// dozen bytes, and the start of a sample table is all the first few samples need.
const leafMax = 128

// stsdMax bounds how much of a sample description we read. Its first entry carries the codec
// and colour configuration, a few KiB for HEVC.
const stsdMax = 64 << 10

func (p *parser) leaf(parent string, b box, cur *track) error {
	switch {
	case parent == "moov" && b.typ == "mvhd":
	case cur == nil:
		return nil
	case parent == "trak" && b.typ == "tkhd",
		parent == "mdia" && (b.typ == "mdhd" || b.typ == "hdlr" || b.typ == "elng"),
		parent == "stbl" && (b.typ == "stsd" || b.typ == "stsz" || b.typ == "stsc" || b.typ == "stco" || b.typ == "co64"):
	default:
		return nil
	}
	limit := int64(leafMax)
	if b.typ == "stsd" {
		limit = stsdMax
	}
	buf := make([]byte, min(b.end-b.data, limit))
	if err := media.ReadFull(p.src, buf, b.data); err != nil {
		return err
	}
	if len(buf) < 4 {
		return fmt.Errorf("%w: %q box too short", media.ErrUnrecognized, b.typ)
	}
	r := reader{buf: buf, pos: 4} // after the full box's version and flags
	version := buf[0]
	// Version 1 boxes widen the creation and modification times and the duration to 64
	// bits.
	wide := version == 1
	switch b.typ {
	case "mvhd":
		r.skip(times(wide))
		p.timescale = uint64(r.u32())
		p.duration = r.uN(wide)
		// All ones means the duration isn't known.
		if p.duration == math.MaxUint64 || !wide && p.duration == math.MaxUint32 {
			p.duration = 0
		}
	case "tkhd":
		// tkhd's track_enabled flag is deliberately ignored. Muxers clear it on every track
		// in an alternate group but the first, so a dub and the original audio arrive as one
		// enabled track and one disabled, and both are real.
		r.skip(times(wide) + 4 + 4) // times, track_ID, reserved
		r.uN(wide)                  // duration
		r.skip(8 + 2 + 2 + 2 + 2 + 36)
		// Display dimensions in 16.16 fixed point, used only when stsd has none.
		cur.tkhdWidth, cur.tkhdHeight = int(r.u32()>>16), int(r.u32()>>16)
	case "mdhd":
		r.skip(times(wide) + 4) // times, timescale
		r.uN(wide)              // duration
		cur.lang = packedLanguage(r.u16())
	case "hdlr":
		r.skip(4) // pre_defined
		cur.handler = r.str(4)
	case "elng":
		cur.extendedLang = r.cstr()
	case "stsd":
		if r.u32() == 0 { // entry_count
			break
		}
		r.u32() // the first entry's size
		cur.codec = r.str(4)
		// For a visual sample entry: reserved, data_reference_index, pre_defined and
		// reserved fields, then the coded width and height. hdlr needn't have come first,
		// so read them regardless and let the handler decide later whether they mean
		// anything. Other entries can be shorter, which is no error: a short read gives
		// zeros, and zeros mean "use tkhd's".
		entry := r
		entry.skip(6 + 2 + 2 + 2 + 12)
		cur.width, cur.height = int(entry.u16()), int(entry.u16())
		sampleEntry(cur, buf[min(8, len(buf)):])
	case "stsz":
		cur.fixedSize, cur.count = int64(r.u32()), int64(r.u32())
		if cur.fixedSize == 0 {
			for i := int64(0); i < min(cur.count, media.MaxFrames) && r.left() >= 4; i++ {
				cur.sizes = append(cur.sizes, int64(r.u32()))
			}
		}
	case "stsc":
		for n := r.u32(); n > 0 && r.left() >= 12 && len(cur.perChunk) < media.MaxFrames; n-- {
			first, samples := int64(r.u32()), int64(r.u32())
			r.skip(4) // sample_description_index
			cur.perChunk = append(cur.perChunk, chunkRun{first, samples})
		}
	case "stco", "co64":
		for n := r.u32(); n > 0 && len(cur.chunks) < media.MaxFrames; n-- {
			if b.typ == "co64" && r.left() >= 8 {
				cur.chunks = append(cur.chunks, int64(r.u64()))
			} else if b.typ == "stco" && r.left() >= 4 {
				cur.chunks = append(cur.chunks, int64(r.u32()))
			} else {
				break
			}
		}
	}
	if r.short {
		return fmt.Errorf("%w: %q box too short", media.ErrUnrecognized, b.typ)
	}
	return nil
}

// visualEntry is the size of a visual sample entry's fields, from its reserved bytes to its
// depth and pre_defined, after which its child boxes start.
const visualEntry = 78

// sampleEntry reads the child boxes of the first sample description entry, b starting at the
// entry's own header: the codec configuration and colour. An entry that isn't visual reads
// as garbage here and is harmless, since its track isn't video.
func sampleEntry(t *track, b []byte) {
	if len(b) < 8 {
		return
	}
	size := int(binary.BigEndian.Uint32(b))
	b = b[:min(max(size, 8), len(b))]
	for pos := 8 + visualEntry; pos+8 <= len(b); {
		n := int(binary.BigEndian.Uint32(b[pos:]))
		if n < 8 || pos+n > len(b) {
			return
		}
		body := b[pos+8 : pos+n]
		switch string(b[pos+4 : pos+8]) {
		case "hvcC":
			t.hvcC = body
		case "colr":
			// nclx (ISO) and nclc (QuickTime) both open with primaries and transfer. Other
			// colour types carry an ICC profile, which says nothing about HDR.
			if len(body) >= 8 && (string(body[:4]) == "nclx" || string(body[:4]) == "nclc") {
				t.colour.ContainerPrimaries = int(binary.BigEndian.Uint16(body[4:]))
				t.colour.ContainerTransfer = int(binary.BigEndian.Uint16(body[6:]))
			}
		case "mdcv", "SmDm":
			t.colour.Mastering = true
		case "clli", "CoLL":
			t.colour.LightLevel = true
		case "dvcC", "dvvC", "dvwC":
			if dv, err := media.ParseDolbyVision(body); err != nil {
				log.Debug("skipping an unreadable dolby vision record", "error", err)
			} else {
				t.colour.DolbyVision = dv
			}
		}
		pos += n
	}
}

// video is the video track with the greatest height, the one verification judges.
func (p *parser) video() *track {
	var best *track
	for _, t := range p.tracks {
		if t.handler == "vide" && (best == nil || t.height > best.height) {
			best = t
		}
	}
	return best
}

// stream reads the track's codec configuration and its first samples into its colour. See
// media.StreamRead for what becomes of a failure.
func (p *parser) stream(ctx context.Context, t *track) error {
	lengthSize := 4
	if t.hvcC != nil {
		var err error
		if lengthSize, err = media.HEVCConfig(&t.colour, t.hvcC); err != nil {
			log.Debug("couldn't read the HEVC configuration", "error", err)
			lengthSize = 4
		}
	}
	return media.StreamRead(ctx, p.src, &t.colour, p.samples(ctx, t, lengthSize))
}

// samples reads the track's first samples, finding them through the sample tables: chunks
// hold runs of consecutive samples, so each sample follows the one before it in its chunk.
// It stops at the first random access point, or when the tables read run out. A fragmented
// file keeps its samples elsewhere and has none here, which leaves its container colour.
func (p *parser) samples(ctx context.Context, t *track, lengthSize int) error {
	read := int64(0)
	for chunk := int64(1); chunk <= int64(len(t.chunks)) && read < min(t.count, media.MaxFrames); chunk++ {
		run := int64(0)
		for _, r := range t.perChunk {
			if r.first <= chunk {
				run = r.samples
			}
		}
		off := t.chunks[chunk-1]
		for range run {
			if read >= min(t.count, media.MaxFrames) {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			size := t.fixedSize
			if size == 0 {
				if read >= int64(len(t.sizes)) {
					return nil
				}
				size = t.sizes[read]
			}
			irap, err := media.AccessUnit(&t.colour, p.src, off, size, lengthSize)
			if err != nil || irap {
				return err
			}
			off += size
			read++
		}
	}
	return nil
}

// times is the size of a full box's creation and modification times.
func times(wide bool) int {
	if wide {
		return 16
	}
	return 8
}

// packedLanguage decodes mdhd's language: three five-bit letters, each offset from 0x60,
// giving an ISO 639-2/T code.
func packedLanguage(v uint16) string {
	// Values below 0x400 are QuickTime's Macintosh language codes, where 0 is English. Like
	// an absent Matroska language, that's a default, not an assertion, so it reads as und.
	if v < 0x400 {
		return tv.Undetermined
	}
	return string([]byte{byte(v>>10&0x1F) + 0x60, byte(v>>5&0x1F) + 0x60, byte(v&0x1F) + 0x60})
}

func (p *parser) info() *media.Info {
	info := &media.Info{Container: "mp4"}
	// Check in floating point, since converting an out-of-range float to an integer is
	// implementation-defined.
	if p.timescale > 0 {
		if d := float64(p.duration) / float64(p.timescale) * float64(time.Second); d <= float64(maxDuration) {
			info.Duration = time.Duration(d)
		}
	}
	for _, t := range p.tracks {
		switch t.handler {
		case "vide":
			// The sample description carries the coded size. tkhd's is the display size,
			// which aspect-ratio scaling can make anything.
			w, h := t.width, t.height
			if w == 0 || h == 0 {
				w, h = t.tkhdWidth, t.tkhdHeight
			}
			v := media.VideoTrack{Width: w, Height: h, Codec: t.codec, Colour: t.colour}
			v.Resolve()
			info.Video = append(info.Video, v)
		case "soun":
			lang := t.lang
			if t.extendedLang != "" {
				lang = t.extendedLang
			}
			info.Audio = append(info.Audio, media.AudioTrack{Codec: t.codec, Language: tv.NormalizeLanguage(lang)})
		}
	}
	log.Debug("probed mp4", "duration", info.Duration, "video", len(info.Video), "audio", len(info.Audio))
	return info
}

// reader reads big-endian fields from a box's content. Running short sets short rather than
// failing each read, and the caller checks once at the end.
type reader struct {
	buf   []byte
	pos   int
	short bool
}

func (r *reader) take(n int) []byte {
	if r.short || r.pos+n > len(r.buf) {
		r.short = true
		return make([]byte, n)
	}
	b := r.buf[r.pos : r.pos+n]
	r.pos += n
	return b
}

func (r *reader) skip(n int)       { r.take(n) }
func (r *reader) left() int        { return len(r.buf) - r.pos }
func (r *reader) u16() uint16      { return binary.BigEndian.Uint16(r.take(2)) }
func (r *reader) u32() uint32      { return binary.BigEndian.Uint32(r.take(4)) }
func (r *reader) u64() uint64      { return binary.BigEndian.Uint64(r.take(8)) }
func (r *reader) str(n int) string { return string(r.take(n)) }

// uN reads a 64-bit field in a version 1 box and a 32-bit one otherwise.
func (r *reader) uN(wide bool) uint64 {
	if wide {
		return r.u64()
	}
	return uint64(r.u32())
}

// cstr reads a NUL-terminated string to the end of the buffer.
func (r *reader) cstr() string {
	rest := r.buf[min(r.pos, len(r.buf)):]
	for i, c := range rest {
		if c == 0 {
			rest = rest[:i]
			break
		}
	}
	r.pos = len(r.buf)
	return string(rest)
}
