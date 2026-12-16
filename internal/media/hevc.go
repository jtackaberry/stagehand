package media

import (
	"errors"
	"fmt"

	"go.urandom.ca/stagehand/internal/log"
)

// HEVC NAL unit types this package reads (ITU-T H.265 table 7-1, and Dolby Vision's use of
// the unspecified 62).
const (
	nalIRAPFirst = 16 // BLA, IDR and CRA pictures run 16 to 23
	nalIRAPLast  = 23
	nalVCLLast   = 31
	nalSPS       = 33
	nalPrefixSEI = 39
	nalSuffixSEI = 40
	nalDolbyRPU  = 62
)

// nalHeaderLength is an HEVC NAL unit header's size.
const nalHeaderLength = 2

// maxNALPayload bounds the NAL units read whole. Parameter sets and SEI are small, so a bigger
// one is skipped.
const maxNALPayload = 64 << 10

// MaxFrames bounds the frames read when no random access point turns up among them.
const MaxFrames = 8

// SEI payload types we read, and the T.35 identifiers that mark HDR10+ (ST 2094-40).
const (
	seiUserDataT35         = 4
	seiMasteringDisplay    = 137
	seiContentLightLevel   = 144
	seiAlternativeTransfer = 147

	hdr10PlusCountry       = 0xB5   // United States
	hdr10PlusProvider      = 0x003C // Samsung
	hdr10PlusOrientedCode  = 0x0001
	hdr10PlusApplicationID = 4
)

// hvcC's fixed fields: the NAL length size is in the low bits of byte 21, and the count of
// NAL unit arrays follows it.
const (
	hvccLengthSize = 21
	hvccArrays     = 22
)

// errBitstream is a parameter set or SEI that ends before it should.
var errBitstream = errors.New("bitstream ends early")

// IsHEVC says whether a container's codec name is HEVC, Dolby Vision's HEVC sample entries
// included.
func IsHEVC(codec string) bool {
	switch codec {
	case "V_MPEGH/ISO/HEVC", "hvc1", "hev1", "dvh1", "dvhe":
		return true
	}
	return false
}

// HEVCConfig reads an HEVC decoder configuration record (hvcC, which Matroska carries as the
// track's CodecPrivate): the NAL length size its frames use, and its parameter sets and SEI,
// which say as much as a frame's would.
func HEVCConfig(c *Colour, b []byte) (lengthSize int, err error) {
	if len(b) <= hvccArrays {
		return 0, fmt.Errorf("%w: hvcC of %d bytes", ErrUnrecognized, len(b))
	}
	lengthSize = int(b[hvccLengthSize]&3) + 1
	arrays, pos := int(b[hvccArrays]), hvccArrays+1
	for range arrays {
		if pos+3 > len(b) {
			return lengthSize, fmt.Errorf("%w: hvcC arrays overrun it", ErrUnrecognized)
		}
		count := int(b[pos+1])<<8 | int(b[pos+2])
		pos += 3
		for range count {
			if pos+2 > len(b) {
				return lengthSize, fmt.Errorf("%w: hvcC arrays overrun it", ErrUnrecognized)
			}
			n := int(b[pos])<<8 | int(b[pos+1])
			pos += 2
			if pos+n > len(b) {
				return lengthSize, fmt.Errorf("%w: hvcC NAL unit overruns it", ErrUnrecognized)
			}
			nalUnit(c, b[pos:pos+n])
			pos += n
		}
	}
	return lengthSize, nil
}

// AccessUnit reads the NAL units of one HEVC frame of size bytes at off, each prefixed by a
// big-endian length of lengthSize bytes. Only the headers of slice data are read, and the
// payloads of parameter sets, SEI and RPUs. It reports whether the frame was a random access
// point, after which the caller can stop. It returns ErrNeedMoreData when the frame hasn't
// all arrived: a Dolby Vision RPU comes last in its frame.
func AccessUnit(c *Colour, src PartialSource, off, size int64, lengthSize int) (irap bool, err error) {
	if lengthSize < 1 || lengthSize > 4 {
		return false, fmt.Errorf("%w: NAL length size %d", ErrUnrecognized, lengthSize)
	}
	end := off + size
	var head [6]byte
	for pos := off; pos < end; {
		if pos+int64(lengthSize)+nalHeaderLength > end {
			break // trailing padding
		}
		if err := ReadFull(src, head[:lengthSize+nalHeaderLength], pos); err != nil {
			return irap, err
		}
		var n int64
		for _, b := range head[:lengthSize] {
			n = n<<8 | int64(b)
		}
		start := pos + int64(lengthSize)
		if n < nalHeaderLength || start+n > end {
			return irap, fmt.Errorf("%w: NAL unit overruns its frame", ErrUnrecognized)
		}
		typ := int(head[lengthSize] >> 1 & 0x3F)
		switch {
		case typ >= nalIRAPFirst && typ <= nalIRAPLast:
			irap = true
		case typ <= nalVCLLast:
		case n <= maxNALPayload && (typ == nalSPS || typ == nalPrefixSEI ||
			typ == nalSuffixSEI || typ == nalDolbyRPU):
			buf := make([]byte, n)
			if err := ReadFull(src, buf, start); err != nil {
				return irap, err
			}
			nalUnit(c, buf)
		}
		pos = start + n
	}
	// The frame's last byte must have arrived for its NAL units to be known complete.
	var last [1]byte
	if err := ReadFull(src, last[:], end-1); err != nil {
		return irap, err
	}
	c.Frames++
	c.ReadTo = max(c.ReadTo, end)
	return irap, nil
}

// nalUnit takes in one NAL unit, header included. A malformed one is skipped after logging:
// it's a hint about colour, and a broken hint shouldn't fail a file that plays.
func nalUnit(c *Colour, nal []byte) {
	if len(nal) < nalHeaderLength {
		return
	}
	rbsp := unescape(nal[nalHeaderLength:])
	var err error
	switch nal[0] >> 1 & 0x3F {
	case nalSPS:
		if err = sps(c, rbsp); err == nil {
			c.StreamRead = true
		}
	case nalPrefixSEI, nalSuffixSEI:
		err = sei(c, rbsp)
	case nalDolbyRPU:
		c.DolbyVisionRPU = true
	}
	if err != nil {
		log.Debug("skipping a malformed NAL unit", "type", nal[0]>>1&0x3F, "error", err)
	}
}

// unescape removes emulation prevention: the 3 in each 00 00 03, which encoders insert so the
// payload never looks like a start code.
func unescape(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, c)
	}
	return out
}

// sei reads the messages of one SEI NAL unit.
func sei(c *Colour, b []byte) error {
	for pos := 0; pos < len(b) && !(len(b)-pos == 1 && b[pos] == 0x80); {
		typ, size := 0, 0
		for pos < len(b) && b[pos] == 0xFF {
			typ += 255
			pos++
		}
		if pos >= len(b) {
			return errBitstream
		}
		typ += int(b[pos])
		pos++
		for pos < len(b) && b[pos] == 0xFF {
			size += 255
			pos++
		}
		if pos >= len(b) {
			return errBitstream
		}
		size += int(b[pos])
		pos++
		if pos+size > len(b) {
			return errBitstream
		}
		payload := b[pos : pos+size]
		pos += size
		switch typ {
		case seiMasteringDisplay:
			c.Mastering = true
		case seiContentLightLevel:
			c.LightLevel = true
		case seiAlternativeTransfer:
			if len(payload) >= 1 {
				c.AlternativeTransfer = int(payload[0])
			}
		case seiUserDataT35:
			if hdr10Plus(payload) {
				c.HDR10Plus = true
			}
		}
	}
	return nil
}

// hdr10Plus recognizes ST 2094-40 metadata in ITU-T T.35 user data by its registered
// identifiers.
func hdr10Plus(p []byte) bool {
	return len(p) >= 6 && p[0] == hdr10PlusCountry &&
		int(p[1])<<8|int(p[2]) == hdr10PlusProvider &&
		int(p[3])<<8|int(p[4]) == hdr10PlusOrientedCode &&
		p[5] == hdr10PlusApplicationID
}

// bitReader reads an RBSP's bits, most significant first, including Exp-Golomb codes.
type bitReader struct {
	b   []byte
	pos int // in bits
	err error
}

func (r *bitReader) u(n int) int {
	v := 0
	for range n {
		if r.pos >= len(r.b)*8 {
			r.err = errBitstream
			return 0
		}
		v = v<<1 | int(r.b[r.pos/8]>>(7-r.pos%8)&1)
		r.pos++
	}
	return v
}

func (r *bitReader) flag() bool { return r.u(1) == 1 }
func (r *bitReader) skip(n int) { r.u(n) }

// ue reads an unsigned Exp-Golomb code. Real values fit in 32 bits, so a longer prefix is
// corruption.
func (r *bitReader) ue() int {
	zeros := 0
	for r.u(1) == 0 {
		if zeros++; zeros > 31 || r.err != nil {
			r.err = errBitstream
			return 0
		}
	}
	return 1<<zeros - 1 + r.u(zeros)
}

func (r *bitReader) se() { r.ue() }

// sps reads a sequence parameter set as far as the VUI's colour description, which is all
// it's wanted for (H.265 7.3.2.2). Everything ahead of it has to be parsed to find it.
func sps(c *Colour, b []byte) error {
	r := &bitReader{b: b}
	r.skip(4) // sps_video_parameter_set_id
	maxSubLayers := r.u(3)
	r.skip(1) // sps_temporal_id_nesting_flag
	profileTierLevel(r, maxSubLayers)
	r.ue() // sps_seq_parameter_set_id
	if r.ue() == 3 {
		r.skip(1) // separate_colour_plane_flag
	}
	r.ue()        // pic_width_in_luma_samples
	r.ue()        // pic_height_in_luma_samples
	if r.flag() { // conformance_window_flag
		r.ue()
		r.ue()
		r.ue()
		r.ue()
	}
	r.ue() // bit_depth_luma_minus8
	r.ue() // bit_depth_chroma_minus8
	pocBits := r.ue() + 4
	first := maxSubLayers
	if r.flag() { // sps_sub_layer_ordering_info_present_flag
		first = 0
	}
	for i := first; i <= maxSubLayers; i++ {
		r.ue()
		r.ue()
		r.ue()
	}
	for range 6 { // block size and transform hierarchy depths
		r.ue()
	}
	if r.flag() && r.flag() { // scaling_list_enabled_flag, sps_scaling_list_data_present_flag
		scalingListData(r)
	}
	r.skip(2)     // amp_enabled_flag, sample_adaptive_offset_enabled_flag
	if r.flag() { // pcm_enabled_flag
		r.skip(8)
		r.ue()
		r.ue()
		r.skip(1)
	}
	sets := r.ue()
	if sets > 64 {
		return errBitstream
	}
	deltas := make([]int, sets)
	for i := range sets {
		deltas[i] = shortTermRefPicSet(r, i, deltas)
	}
	if r.flag() { // long_term_ref_pics_present_flag
		n := r.ue()
		if n > 32 {
			return errBitstream
		}
		for range n {
			r.skip(pocBits + 1)
		}
	}
	r.skip(2)      // sps_temporal_mvp_enabled_flag, strong_intra_smoothing_enabled_flag
	if !r.flag() { // vui_parameters_present_flag
		return r.err
	}
	if r.flag() && r.u(8) == 255 { // aspect_ratio_info_present_flag, aspect_ratio_idc
		r.skip(32)
	}
	if r.flag() { // overscan_info_present_flag
		r.skip(1)
	}
	if r.flag() { // video_signal_type_present_flag
		r.skip(4)     // video_format, video_full_range_flag
		if r.flag() { // colour_description_present_flag
			primaries, transfer := r.u(8), r.u(8)
			if r.err == nil {
				c.StreamPrimaries, c.StreamTransfer = primaries, transfer
			}
		}
	}
	return r.err
}

func profileTierLevel(r *bitReader, maxSubLayers int) {
	r.skip(88) // general profile space, tier, idc, compatibility and constraint flags
	r.skip(8)  // general_level_idc
	profile, level := make([]bool, maxSubLayers), make([]bool, maxSubLayers)
	for i := range maxSubLayers {
		profile[i], level[i] = r.flag(), r.flag()
	}
	if maxSubLayers > 0 {
		r.skip(2 * (8 - maxSubLayers))
	}
	for i := range maxSubLayers {
		if profile[i] {
			r.skip(88)
		}
		if level[i] {
			r.skip(8)
		}
	}
}

func scalingListData(r *bitReader) {
	for size := range 4 {
		step := 1
		if size == 3 {
			step = 3
		}
		for matrix := 0; matrix < 6; matrix += step {
			if !r.flag() { // scaling_list_pred_mode_flag
				r.ue()
				continue
			}
			coefs := min(64, 1<<(4+size<<1))
			if size > 1 {
				r.se()
			}
			for range coefs {
				r.se()
			}
		}
	}
}

// shortTermRefPicSet reads one st_ref_pic_set and returns its NumDeltaPocs, which a later
// set predicted from it needs.
func shortTermRefPicSet(r *bitReader, idx int, deltas []int) int {
	if idx > 0 && r.flag() { // inter_ref_pic_set_prediction_flag
		r.skip(1) // delta_rps_sign
		r.ue()    // abs_delta_rps_minus1
		n := 0
		for range deltas[idx-1] + 1 {
			used := r.flag()
			if used || r.flag() { // use_delta_flag, inferred set when used
				n++
			}
		}
		return n
	}
	neg, pos := r.ue(), r.ue()
	if neg > 16 || pos > 16 {
		r.err = errBitstream
		return 0
	}
	for range neg + pos {
		r.ue()
		r.skip(1)
	}
	return neg + pos
}
