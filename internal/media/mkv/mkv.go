// Package mkv reads the track and duration metadata from Matroska and WebM files.
//
// Matroska is EBML: a tree of elements, each a variable-length ID, a variable-length size and
// then either child elements or a value. Everything this package wants (Info and Tracks) sits
// at the front of the Segment, ahead of the media data in the Clusters, so the first few KiB
// of a download are usually enough. HEVC video is also read into its first frames, because
// HDR10+, HLG and Dolby Vision without a configuration record are only signalled there.
package mkv

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/tv"
)

// Element IDs, from the Matroska schema. IDs keep their length-marker bits, which is how the
// specification writes them.
const (
	idEBML    = 0x1A45DFA3
	idDocType = 0x4282

	idSegment        = 0x18538067
	idSeekHead       = 0x114D9B74
	idSeek           = 0x4DBB
	idSeekID         = 0x53AB
	idSeekPosition   = 0x53AC
	idInfo           = 0x1549A966
	idTimestampScale = 0x2AD7B1
	idDuration       = 0x4489
	idTracks         = 0x1654AE6B
	idTrackEntry     = 0xAE
	idTrackType      = 0x83
	idFlagEnabled    = 0xB9
	idCodecID        = 0x86
	idLanguage       = 0x22B59C
	idLanguageBCP47  = 0x22B59D
	idVideo          = 0xE0
	idPixelWidth     = 0xB0
	idPixelHeight    = 0xBA
	idCluster        = 0x1F43B675

	idTrackNumber          = 0xD7
	idCodecPrivate         = 0x63A2
	idColour               = 0x55B0
	idTransfer             = 0x55BA
	idPrimaries            = 0x55BB
	idMaxCLL               = 0x55BC
	idMasteringMetadata    = 0x55D0
	idBlockAdditionMapping = 0x41E4
	idBlockAddIDType       = 0x41E7
	idBlockAddIDExtraData  = 0x41ED

	idSimpleBlock = 0xA3
	idBlockGroup  = 0xA0
	idBlock       = 0xA1
)

// Dolby Vision's block addition types: the configuration record under the names the profiles
// use, as four-character codes.
const (
	addDVCC = 0x64766343 // dvcC, profiles up to 7
	addDVVC = 0x64767643 // dvvC, profiles 8 to 10
	addDVWC = 0x64767743 // dvwC, profiles above 10
)

// maxCodecPrivate bounds the codec configuration read. An HEVC one is a few KiB, its size
// mostly the encoder's settings in an SEI, so a bigger one is skipped rather than believed.
const maxCodecPrivate = 256 << 10

const (
	trackVideo = 1
	trackAudio = 2
)

// masters maps each element whose children we read to the parent it must appear under.
// Everything else is a value or is skipped whole. Insisting on the parent bounds the stack's
// depth by the schema, whatever a hostile file nests.
var masters = map[uint32]uint32{
	idSeekHead: idSegment, idSeek: idSeekHead, idInfo: idSegment,
	idTracks: idSegment, idTrackEntry: idTracks, idVideo: idTrackEntry,
	idColour: idVideo, idBlockAdditionMapping: idTrackEntry,
}

// maxTracks bounds the tracks we'll collect. Real files carry a handful, so a file claiming
// thousands is hostile, and the bound keeps it from exhausting memory.
const maxTracks = 256

// maxDuration is the longest duration believed. Anything longer is corruption and is treated
// as unknown.
const maxDuration = 48 * time.Hour

// maxValue bounds the value elements we read into memory. Every one we want is a number or a
// short string, so anything larger is corruption.
const maxValue = 4096

// unknownSize marks an element whose size the muxer didn't know when it wrote the header.
const unknownSize = math.MaxUint64

// Probe is the Matroska probe.
type Probe struct{}

// New returns a Matroska probe.
func New() *Probe { return &Probe{} }

func (*Probe) Name() string { return "mkv" }

// Sniff reports whether the data starts with an EBML header.
func (*Probe) Sniff(src media.PartialSource) bool {
	var magic [4]byte
	return media.ReadFull(src, magic[:], 0) == nil && binary.BigEndian.Uint32(magic[:]) == idEBML
}

// Probe parses the EBML header and the front of the Segment.
func (*Probe) Probe(ctx context.Context, src media.PartialSource) (*media.Info, error) {
	p := &parser{src: src, scale: 1_000_000}
	p.contiguous, p.total = src.Available()
	if err := p.header(); err != nil {
		return nil, err
	}
	if err := p.segment(ctx); err != nil {
		// Having followed the SeekHead past the media data, running short means the
		// Tracks are back there somewhere and won't be complete until the download is.
		if p.jumped && errors.Is(err, media.ErrNeedMoreData) {
			log.Debug("matroska tracks follow the media data, deferring")
			return nil, media.ErrMetadataDeferred
		}
		return nil, err
	}
	if !p.sawTracks {
		return nil, fmt.Errorf("%w: matroska without tracks", media.ErrUnrecognized)
	}
	if v := p.video(); v != nil && media.IsHEVC(v.codec) {
		if err := p.stream(ctx, v); err != nil {
			return nil, err
		}
	}
	info := &media.Info{Container: p.docType}
	// Converting a NaN or out-of-range float to an integer is implementation-defined, so check
	// the product while it's still a float.
	if d := p.duration * float64(p.scale); d > 0 && d <= float64(maxDuration) {
		info.Duration = time.Duration(d)
	}
	for _, t := range p.tracks {
		if !t.enabled {
			continue
		}
		switch t.kind {
		case trackVideo:
			v := media.VideoTrack{Width: t.width, Height: t.height, Codec: t.codec, Colour: t.colour}
			v.Resolve()
			info.Video = append(info.Video, v)
		case trackAudio:
			info.Audio = append(info.Audio, media.AudioTrack{Codec: t.codec, Language: t.language()})
		}
	}
	log.Debug("probed matroska", "duration", info.Duration, "video", len(info.Video), "audio", len(info.Audio))
	return info, nil
}

type track struct {
	number        uint64
	kind          uint64
	enabled       bool
	codec         string
	lang, bcp47   string
	width, height int
	private       []byte
	colour        media.Colour
	// addType and addData are the BlockAdditionMapping being read.
	addType uint64
	addData []byte
}

// language deliberately doesn't apply Matroska's default. The specification says an absent
// Language element means English, but verification needs to tell "the muxer said English"
// apart from "the muxer said nothing", because untagged files are both the common case and
// ambiguous. Honouring the default would make every untagged release claim to be English.
func (t *track) language() string {
	if t.bcp47 != "" {
		return tv.NormalizeLanguage(t.bcp47)
	}
	// NormalizeLanguage reads an empty string as und.
	return tv.NormalizeLanguage(t.lang)
}

type parser struct {
	src               media.PartialSource
	contiguous, total int64

	segmentOff int64

	docType   string
	scale     uint64
	duration  float64
	tracks    []*track
	sawInfo   bool
	sawTracks bool
	// jumped records a seek to the Tracks, which may happen only once.
	jumped bool
	// seeks maps a top-level element ID to its absolute offset, from the SeekHead.
	seeks map[uint32]int64
	// resume is where the media data is to be looked for: where the walk stopped, or the
	// first Cluster when the Tracks were found behind it. segEnd is where the Segment ends.
	resume, segEnd int64
}

// element is one element header.
type element struct {
	id   uint32
	off  int64 // where the header starts
	data int64 // where the content starts
	size uint64
}

func (e element) end() int64 { return e.data + int64(e.size) }

func (p *parser) read(off int64, n int) ([]byte, error) {
	buf := make([]byte, n)
	return buf, media.ReadFull(p.src, buf, off)
}

func (p *parser) readElement(off int64) (element, error) {
	first, err := p.read(off, 1)
	if err != nil {
		return element{}, err
	}
	idLen := bits.LeadingZeros8(first[0]) + 1
	if idLen > 4 {
		return element{}, fmt.Errorf("%w: bad element ID at %d", media.ErrUnrecognized, off)
	}
	idBytes, err := p.read(off, idLen)
	if err != nil {
		return element{}, err
	}
	var id uint32
	for _, b := range idBytes {
		id = id<<8 | uint32(b)
	}
	sizeOff := off + int64(idLen)
	first, err = p.read(sizeOff, 1)
	if err != nil {
		return element{}, err
	}
	sizeLen := bits.LeadingZeros8(first[0]) + 1
	if sizeLen > 8 {
		return element{}, fmt.Errorf("%w: bad element size at %d", media.ErrUnrecognized, sizeOff)
	}
	sizeBytes, err := p.read(sizeOff, sizeLen)
	if err != nil {
		return element{}, err
	}
	// Sizes drop the length marker, and all value bits set means unknown.
	size := uint64(sizeBytes[0]) & (0xFF >> sizeLen)
	allOnes := size == 0xFF>>sizeLen
	for _, b := range sizeBytes[1:] {
		size = size<<8 | uint64(b)
		allOnes = allOnes && b == 0xFF
	}
	if allOnes {
		size = unknownSize
	} else if size > uint64(math.MaxInt64/2) {
		return element{}, fmt.Errorf("%w: element size %d at %d", media.ErrUnrecognized, size, sizeOff)
	}
	return element{id: id, off: off, data: sizeOff + int64(sizeLen), size: size}, nil
}

func (p *parser) value(e element) ([]byte, error) {
	return p.bytes(e, maxValue)
}

func (p *parser) bytes(e element, limit uint64) ([]byte, error) {
	if e.size == unknownSize || e.size > limit {
		return nil, fmt.Errorf("%w: element %#x has implausible size %d", media.ErrUnrecognized, e.id, e.size)
	}
	return p.read(e.data, int(e.size))
}

func (p *parser) uint(e element) (uint64, error) {
	b, err := p.value(e)
	if err != nil {
		return 0, err
	}
	if len(b) > 8 {
		return 0, fmt.Errorf("%w: bad unsigned integer in %#x", media.ErrUnrecognized, e.id)
	}
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v, nil
}

func (p *parser) float(e element) (float64, error) {
	b, err := p.value(e)
	if err != nil {
		return 0, err
	}
	switch len(b) {
	case 0:
		return 0, nil
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b))), nil
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(b)), nil
	}
	return 0, fmt.Errorf("%w: %d-byte float in %#x", media.ErrUnrecognized, len(b), e.id)
}

func (p *parser) string(e element) (string, error) {
	b, err := p.value(e)
	// Strings may be padded with trailing NULs, which aren't part of the value.
	return string(bytes.TrimRight(b, "\x00")), err
}

// header reads the EBML header for the DocType.
func (p *parser) header() error {
	ebml, err := p.readElement(0)
	if err != nil {
		return err
	}
	if ebml.id != idEBML || ebml.size == unknownSize {
		return fmt.Errorf("%w: no EBML header", media.ErrUnrecognized)
	}
	for off := ebml.data; off < ebml.end(); {
		e, err := p.readElement(off)
		if err != nil {
			return err
		}
		if e.size == unknownSize || e.end() > ebml.end() {
			return fmt.Errorf("%w: malformed EBML header", media.ErrUnrecognized)
		}
		if e.id == idDocType {
			if p.docType, err = p.string(e); err != nil {
				return err
			}
		}
		off = e.end()
	}
	if p.docType != "matroska" && p.docType != "webm" {
		return fmt.Errorf("%w: EBML document type %q", media.ErrUnrecognized, p.docType)
	}
	p.segmentOff = ebml.end()
	return nil
}

// frame is an open master element on the parse stack.
type frame struct {
	id  uint32
	end int64
}

// segment walks the Segment iteratively, descending only into the masters we want and
// skipping everything else by its declared size. The explicit stack makes running out of
// data mid-parse a plain return, and closing a master is where its contents are taken in.
func (p *parser) segment(ctx context.Context) error {
	seg, err := p.readElement(p.segmentOff)
	if err != nil {
		return err
	}
	if seg.id != idSegment {
		return fmt.Errorf("%w: expected a Segment, found %#x", media.ErrUnrecognized, seg.id)
	}
	segEnd := p.total // live-muxed files don't know their size, so it runs to the end
	if seg.size != unknownSize {
		segEnd = seg.end()
	}
	p.segEnd = segEnd
	segData := seg.data
	stack := []frame{{idSegment, segEnd}}
	var (
		cur     *track
		seekID  uint32
		seekPos int64
		pos     = seg.data
	)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		for len(stack) > 0 && pos >= stack[len(stack)-1].end {
			switch stack[len(stack)-1].id {
			case idTrackEntry:
				cur = nil
			case idBlockAdditionMapping:
				cur.mapping()
			case idTracks:
				p.sawTracks = true
			case idInfo:
				p.sawInfo = true
			case idSeek:
				if seekID != 0 {
					if p.seeks == nil {
						p.seeks = map[uint32]int64{}
					}
					p.seeks[seekID] = segData + seekPos
				}
				seekID, seekPos = 0, 0
			}
			stack = stack[:len(stack)-1]
			// Everything wanted is in hand. Stopping here, not at the first Cluster,
			// matters when large attachments such as subtitle fonts sit in between.
			if p.sawTracks && p.sawInfo {
				p.stopped(pos)
				return nil
			}
		}
		if len(stack) == 0 {
			p.stopped(pos)
			return nil
		}
		parent := stack[len(stack)-1]
		e, err := p.readElement(pos)
		if err != nil {
			return err
		}
		if e.id == idCluster && parent.id == idSegment {
			if p.sawTracks {
				p.stopped(pos)
				return nil
			}
			// Tracks normally precede the media, but nothing requires it. The SeekHead
			// says where they went.
			off, ok := p.seeks[idTracks]
			if !ok || p.jumped || off < pos {
				return fmt.Errorf("%w: no Tracks before the first Cluster", media.ErrUnrecognized)
			}
			if off >= p.contiguous && p.contiguous < p.total {
				log.Debug("matroska tracks follow the media data, deferring", "offset", off)
				return media.ErrMetadataDeferred
			}
			p.jumped, p.resume, pos = true, pos, off
			continue
		}
		if e.size == unknownSize {
			return fmt.Errorf("%w: element %#x of unknown size", media.ErrUnrecognized, e.id)
		}
		if e.end() > parent.end {
			return fmt.Errorf("%w: element %#x overruns its parent", media.ErrUnrecognized, e.id)
		}
		if masters[e.id] == parent.id {
			if e.id == idTrackEntry {
				if len(p.tracks) == maxTracks {
					return fmt.Errorf("%w: more than %d tracks", media.ErrUnrecognized, maxTracks)
				}
				cur = &track{enabled: true}
				p.tracks = append(p.tracks, cur)
			}
			stack = append(stack, frame{e.id, e.end()})
			pos = e.data
			continue
		}
		if err := p.leaf(parent.id, e, cur, &seekID, &seekPos); err != nil {
			return err
		}
		pos = e.end()
	}
}

// leaf reads one value element we care about, by its parent.
func (p *parser) leaf(parent uint32, e element, cur *track, seekID *uint32, seekPos *int64) error {
	var err error
	var v uint64
	switch {
	case parent == idInfo && e.id == idTimestampScale:
		if v, err = p.uint(e); err == nil && v > 0 {
			p.scale = v
		}
	case parent == idInfo && e.id == idDuration:
		p.duration, err = p.float(e)
	case parent == idSeek && e.id == idSeekID:
		var b []byte
		if b, err = p.value(e); err == nil && len(b) <= 4 {
			*seekID = 0
			for _, c := range b {
				*seekID = *seekID<<8 | uint32(c)
			}
		}
	case parent == idSeek && e.id == idSeekPosition:
		v, err = p.uint(e)
		*seekPos = int64(v)
	case cur == nil:
	case parent == idTrackEntry && e.id == idTrackType:
		cur.kind, err = p.uint(e)
	case parent == idTrackEntry && e.id == idFlagEnabled:
		v, err = p.uint(e)
		cur.enabled = v != 0
	case parent == idTrackEntry && e.id == idCodecID:
		cur.codec, err = p.string(e)
	case parent == idTrackEntry && e.id == idLanguage:
		cur.lang, err = p.string(e)
	case parent == idTrackEntry && e.id == idLanguageBCP47:
		cur.bcp47, err = p.string(e)
	case parent == idVideo && e.id == idPixelWidth:
		v, err = p.uint(e)
		cur.width = int(v)
	case parent == idVideo && e.id == idPixelHeight:
		v, err = p.uint(e)
		cur.height = int(v)
	case parent == idTrackEntry && e.id == idTrackNumber:
		cur.number, err = p.uint(e)
	case parent == idTrackEntry && e.id == idCodecPrivate:
		if e.size > maxCodecPrivate {
			log.Debug("skipping an implausibly large codec configuration", "size", e.size)
			break
		}
		cur.private, err = p.bytes(e, maxCodecPrivate)
	case parent == idColour && e.id == idTransfer:
		v, err = p.uint(e)
		cur.colour.ContainerTransfer = int(v)
	case parent == idColour && e.id == idPrimaries:
		v, err = p.uint(e)
		cur.colour.ContainerPrimaries = int(v)
	case parent == idColour && e.id == idMaxCLL:
		v, err = p.uint(e)
		cur.colour.LightLevel = cur.colour.LightLevel || v > 0
	case parent == idColour && e.id == idMasteringMetadata:
		// Its presence is what matters, and its values are the mastering display's.
		cur.colour.Mastering = true
	case parent == idBlockAdditionMapping && e.id == idBlockAddIDType:
		cur.addType, err = p.uint(e)
	case parent == idBlockAdditionMapping && e.id == idBlockAddIDExtraData:
		cur.addData, err = p.value(e)
	}
	return err
}

// mapping takes in a finished BlockAdditionMapping, which is where Matroska keeps a Dolby
// Vision configuration record.
func (t *track) mapping() {
	if t.addType == addDVCC || t.addType == addDVVC || t.addType == addDVWC {
		if dv, err := media.ParseDolbyVision(t.addData); err != nil {
			log.Debug("skipping an unreadable dolby vision record", "error", err)
		} else {
			t.colour.DolbyVision = dv
		}
	}
	t.addType, t.addData = 0, nil
}

// stopped records where the walk of the Segment's front ended, which is where the media data
// is looked for, unless the Tracks were found behind it.
func (p *parser) stopped(pos int64) {
	if !p.jumped {
		p.resume = pos
	}
}

// video is the enabled video track with the greatest height, the one verification judges.
func (p *parser) video() *track {
	var best *track
	for _, t := range p.tracks {
		if t.kind == trackVideo && t.enabled && (best == nil || t.height > best.height) {
			best = t
		}
	}
	return best
}

// stream reads the track's codec configuration and its first frames into its colour. See
// media.StreamRead for what becomes of a failure.
func (p *parser) stream(ctx context.Context, t *track) error {
	lengthSize := 4
	if t.private != nil {
		var err error
		if lengthSize, err = media.HEVCConfig(&t.colour, t.private); err != nil {
			log.Debug("couldn't read the HEVC configuration", "error", err)
			lengthSize = 4
		}
	}
	return media.StreamRead(ctx, p.src, &t.colour, p.frames(ctx, t, lengthSize))
}

// frames reads the video track's first frames, from where the walk stopped. Clusters and
// BlockGroups are entered and everything else skipped by its size, so the walk is flat: a
// Cluster's end is simply where the next top-level element starts. It stops at the first
// random access point, or after MaxFrames.
func (p *parser) frames(ctx context.Context, t *track, lengthSize int) error {
	for pos := p.resume; pos < p.segEnd && t.colour.Frames < media.MaxFrames; {
		if err := ctx.Err(); err != nil {
			return err
		}
		e, err := p.readElement(pos)
		if err != nil {
			return err
		}
		switch {
		case e.id == idCluster || e.id == idBlockGroup:
			// A live-muxed Cluster's size is unknown, which entering it doesn't need.
			pos = e.data
			continue
		case e.size == unknownSize:
			return fmt.Errorf("%w: element %#x of unknown size among the media", media.ErrUnrecognized, e.id)
		case e.id == idSimpleBlock || e.id == idBlock:
			irap, err := p.block(e, t, lengthSize)
			if err != nil || irap {
				return err
			}
		}
		pos = e.end()
	}
	return nil
}

// block reads one block's frame when it belongs to the track. A block's header is the track
// number as an EBML variable-length integer, a 16-bit timestamp and a flags byte.
func (p *parser) block(e element, t *track, lengthSize int) (irap bool, err error) {
	head, err := p.read(e.data, int(min(e.size, 11)))
	if err != nil {
		return false, err
	}
	n := bits.LeadingZeros8(head[0]) + 1
	if n > 8 || len(head) < n+3 {
		return false, fmt.Errorf("%w: malformed block at %d", media.ErrUnrecognized, e.off)
	}
	number := uint64(head[0]) & (0xFF >> n)
	for _, b := range head[1:n] {
		number = number<<8 | uint64(b)
	}
	if number != t.number {
		return false, nil
	}
	// Laced blocks pack several frames, which video practically never does. Skipping one
	// costs a frame, not the stream.
	if flags := head[n+2]; flags&0x06 != 0 {
		log.Trace("skipping a laced video block", "offset", e.off)
		return false, nil
	}
	start := e.data + int64(n) + 3
	return media.AccessUnit(&t.colour, p.src, start, e.end()-start, lengthSize)
}
