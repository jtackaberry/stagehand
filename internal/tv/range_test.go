package tv

import (
	"slices"
	"testing"
)

func TestParseRangeLists(t *testing.T) {
	for _, tc := range []struct {
		in, want string // want empty means an error
	}{
		{"UHD,HD", "UHD,HD"},
		{" hd , uhd ", "HD,UHD"}, // order kept, spelling canonical
		{"SD", "SD"},
		{"", ""},
		{" , ", ""},
		{"HD,hd", ""},
		{"HD,4K", ""},
		{"Any", ""},
	} {
		got, err := ParseResolutions(tc.in)
		if tc.want == "" {
			if err == nil {
				t.Errorf("resolutions %q = %v, want an error", tc.in, got)
			}
			continue
		}
		if err != nil || got.String() != tc.want || got.Validate() != nil {
			t.Errorf("resolutions %q = %v, %v, want %s", tc.in, got, err, tc.want)
		}
	}

	for _, tc := range []struct {
		in, want string
	}{
		{"DV,HDR10+,HDR,SDR", "DV,HDR10+,HDR,SDR"},
		{"sdr, hdr10plus", "SDR,HDR10+"},
		{"hdr10+", "HDR10+"},
		{"HDR10", ""}, // HDR10 is HDR's, not a value of its own
		{"SDR,sdr", ""},
		{"", ""},
	} {
		got, err := ParseDynamicRanges(tc.in)
		if tc.want == "" {
			if err == nil {
				t.Errorf("dynamic range %q = %v, want an error", tc.in, got)
			}
			continue
		}
		if err != nil || got.String() != tc.want {
			t.Errorf("dynamic range %q = %v, %v, want %s", tc.in, got, err, tc.want)
		}
	}

	for _, bad := range []Resolutions{nil, {}, {ResolutionHD, ResolutionHD}, {"hd"}} {
		if bad.Validate() == nil {
			t.Errorf("%#v validated", bad)
		}
	}
	if got := (DynamicRanges{DynamicRangeSDR, DynamicRangeDV}).InDefaultOrder(); !slices.Equal(got, DynamicRanges{DynamicRangeDV, DynamicRangeSDR}) {
		t.Errorf("default order %v", got)
	}
}
