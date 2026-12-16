package media

import (
	"fmt"
	"slices"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

// Transfer characteristics, from ITU-T H.273, as both containers and the HEVC VUI code them.
const (
	TransferPQ  = 16 // SMPTE ST 2084, the HDR10 curve
	TransferHLG = 18 // ARIB STD-B67, hybrid log-gamma
)

// StreamWait is how far into a file the first video frame is waited for. Frames can sit
// behind large attachments such as subtitle fonts, and past this the file is judged from its
// container and Dolby Vision record alone. That's a decision, never a give-up: a file whose
// frames are late is no more suspect than one whose frames are early.
const StreamWait = 4 << 20

// Colour is what was found about a video track's dynamic range, and where. Zero values mean
// nothing said so.
type Colour struct {
	// ContainerTransfer and ContainerPrimaries are the container's colour fields (Matroska
	// Colour, MP4 colr), as H.273 codes.
	ContainerTransfer  int `json:"container_transfer,omitempty"`
	ContainerPrimaries int `json:"container_primaries,omitempty"`
	// StreamTransfer and StreamPrimaries are the HEVC sequence parameter set's VUI.
	StreamTransfer  int `json:"stream_transfer,omitempty"`
	StreamPrimaries int `json:"stream_primaries,omitempty"`
	// AlternativeTransfer is the alternative transfer characteristics SEI's preferred value,
	// which is where HLG streams labelled BT.2020 for compatibility say what they are.
	AlternativeTransfer int `json:"alternative_transfer,omitempty"`
	// Mastering and LightLevel say static HDR metadata was present: mastering display colour
	// volume and content light level, in the container or the stream.
	Mastering  bool `json:"mastering"`
	LightLevel bool `json:"light_level"`
	// HDR10Plus is an ST 2094-40 dynamic metadata SEI.
	HDR10Plus bool `json:"hdr10plus"`
	// DolbyVision is the configuration record, when the container carries one.
	DolbyVision *DolbyVision `json:"dolby_vision,omitempty"`
	// DolbyVisionRPU says the stream carries Dolby Vision RPU NAL units.
	DolbyVisionRPU bool `json:"dolby_vision_rpu"`
	// Frames is how many of the stream's frames were read, and ReadTo the offset just past
	// the last one: how much of the file it took. Both are zero when the stream wasn't read,
	// because it isn't HEVC or no frame arrived in time.
	Frames int   `json:"frames"`
	ReadTo int64 `json:"read_to,omitempty"`
	// StreamRead says the parameter sets were read, from the codec configuration or a frame.
	StreamRead bool `json:"stream_read"`
}

// DolbyVision is a Dolby Vision decoder configuration record (dvcC, dvvC or dvwC).
type DolbyVision struct {
	Profile int `json:"profile"`
	Level   int `json:"level"`
	// Compatibility is the base layer's signal compatibility id: 0 none, 1 HDR10, 2 SDR,
	// 4 HLG, and a few rarer ones.
	Compatibility int  `json:"compatibility"`
	RPU           bool `json:"rpu"`
	EL            bool `json:"el"`
	BL            bool `json:"bl"`
}

// ParseDolbyVision reads a configuration record. The layout is the same in every container:
// version major and minor, then profile (7 bits), level (6), and the RPU, EL and BL present
// flags, then the compatibility id in the top four bits of the next byte.
func ParseDolbyVision(b []byte) (*DolbyVision, error) {
	if len(b) < 5 {
		return nil, fmt.Errorf("%w: dolby vision record of %d bytes", ErrUnrecognized, len(b))
	}
	v := uint16(b[2])<<8 | uint16(b[3])
	return &DolbyVision{
		Profile:       int(v >> 9),
		Level:         int(v >> 3 & 0x3F),
		RPU:           v&4 != 0,
		EL:            v&2 != 0,
		BL:            v&1 != 0,
		Compatibility: int(b[4] >> 4),
	}, nil
}

// String names the profile as it's usually written: 8.1, 5, 7.6.
func (d *DolbyVision) String() string {
	if d.Compatibility == 0 {
		return fmt.Sprintf("%d", d.Profile)
	}
	return fmt.Sprintf("%d.%d", d.Profile, d.Compatibility)
}

// base is what the base layer plays as without Dolby Vision, by the compatibility id, the
// profile settling it where the id doesn't. Profile 7's base is HDR10 whatever its id says.
// An id we don't know is no fallback at all, which is the cautious reading.
func (d *DolbyVision) base() []tv.DynamicRange {
	if d.Profile == 7 {
		return []tv.DynamicRange{tv.DynamicRangeHDR}
	}
	switch d.Compatibility {
	case 1:
		return []tv.DynamicRange{tv.DynamicRangeHDR}
	case 2:
		return []tv.DynamicRange{tv.DynamicRangeSDR}
	case 4:
		return []tv.DynamicRange{tv.DynamicRangeHDR, tv.DynamicRangeSDR}
	}
	return nil
}

// transfer is the transfer the track's colour says, container first, then the stream's VUI.
// An alternative transfer SEI saying HLG wins, since that's the point of it.
func (c *Colour) transfer() int {
	if c.AlternativeTransfer == TransferHLG {
		return TransferHLG
	}
	for _, t := range []int{c.ContainerTransfer, c.StreamTransfer} {
		if t == TransferPQ || t == TransferHLG {
			return t
		}
	}
	return 0
}

// Satisfies is every dynamic range the track can play as, most capable first. The strongest
// evidence decides the base: a Dolby Vision record, then RPUs with the stream's colour, then
// the transfer. HDR10+ metadata adds to whatever that is.
func (c *Colour) Satisfies() tv.DynamicRanges {
	var got []tv.DynamicRange
	transfer := c.transfer()
	fromTransfer := func() []tv.DynamicRange {
		switch transfer {
		case TransferPQ:
			return []tv.DynamicRange{tv.DynamicRangeHDR}
		case TransferHLG:
			return []tv.DynamicRange{tv.DynamicRangeHDR, tv.DynamicRangeSDR}
		}
		return nil
	}
	switch {
	case c.DolbyVision != nil:
		got = append([]tv.DynamicRange{tv.DynamicRangeDV}, c.DolbyVision.base()...)
	case c.DolbyVisionRPU:
		// Without a record, the base layer can only be what its own colour says, and
		// anything else (profile 5's IPT, most likely) has no fallback.
		got = append([]tv.DynamicRange{tv.DynamicRangeDV}, fromTransfer()...)
		log.Debug("dolby vision RPUs without a configuration record", "transfer", transfer)
	default:
		got = fromTransfer()
		if got == nil {
			got = []tv.DynamicRange{tv.DynamicRangeSDR}
		}
	}
	if c.HDR10Plus {
		got = append(got, tv.DynamicRangeHDR10Plus, tv.DynamicRangeHDR)
	}
	var out tv.DynamicRanges
	for _, d := range tv.AllDynamicRanges {
		if slices.Contains(got, d) {
			out = append(out, d)
		}
	}
	return out
}

// Formats names the formats found, for showing: "Dolby Vision 8.1", "HDR10+", "HDR10", "HLG",
// or "SDR" for none.
func (c *Colour) Formats() []string {
	var out []string
	switch {
	case c.DolbyVision != nil:
		out = append(out, "Dolby Vision "+c.DolbyVision.String())
	case c.DolbyVisionRPU:
		out = append(out, "Dolby Vision (no record)")
	}
	if c.HDR10Plus {
		out = append(out, "HDR10+")
	}
	switch c.transfer() {
	case TransferPQ:
		if !c.HDR10Plus {
			out = append(out, "HDR10")
		}
	case TransferHLG:
		out = append(out, "HLG")
	}
	if len(out) == 0 {
		out = append(out, "SDR")
	}
	return out
}
