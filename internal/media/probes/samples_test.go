package probes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/tv"
)

// TestSamples checks real files against mediainfo. They can't be committed, so the test runs
// only when STAGEHAND_SAMPLES lists them (separated like PATH), and mediainfo is installed.
// Each is probed whole and as its first 512 KiB, which is what a download first verifies.
func TestSamples(t *testing.T) {
	list := os.Getenv("STAGEHAND_SAMPLES")
	if list == "" {
		t.Skip("STAGEHAND_SAMPLES isn't set")
	}
	if _, err := exec.LookPath("mediainfo"); err != nil {
		t.Skip("mediainfo isn't installed")
	}
	for _, path := range filepath.SplitList(list) {
		t.Run(filepath.Base(path), func(t *testing.T) {
			want := fromMediainfo(t, path)
			for _, limit := range []int64{0, 512 << 10} {
				what := "whole file"
				if limit > 0 {
					what = fmt.Sprintf("first %d bytes", limit)
				}
				src, f, err := media.OpenFile(path, limit)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				info, err := media.Detect(context.Background(), src, All()...)
				if limit > 0 && errors.Is(err, media.ErrMetadataDeferred) {
					t.Logf("%s: deferred to completion", what)
					continue
				}
				if err != nil {
					t.Fatalf("%s: %v", what, err)
				}
				v := info.Video[0]
				if got := v.DynamicRange.String(); got != want {
					t.Errorf("%s: plays as %s, mediainfo says %s", what, got, want)
				}
				t.Logf("%s: %s (%s), %d frame(s) read to byte %d", what, v.DynamicRange,
					strings.Join(v.Colour.Formats(), ", "), v.Colour.Frames, v.Colour.ReadTo)
			}
		})
	}
}

// fromMediainfo is what mediainfo's reading of the file plays as, by the same rules.
func fromMediainfo(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("mediainfo",
		"--Inform=Video;%HDR_Format%|%HDR_Format_Profile%|%HDR_Format_Compatibility%|%transfer_characteristics%|%transfer_characteristics_Original%",
		path).Output()
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(fields) != 5 {
		t.Fatalf("mediainfo said %q", out)
	}
	format, profile, compat, transfer, original := fields[0], fields[1], fields[2], fields[3], fields[4]
	t.Logf("mediainfo: %s", strings.TrimSpace(string(out)))
	var got []tv.DynamicRange
	if strings.Contains(format, "Dolby Vision") {
		got = append(got, tv.DynamicRangeDV)
		// Profiles 7 and 8 with an HDR10 base report it as their compatibility.
		if strings.Contains(compat, "HDR10") && !strings.Contains(profile, "dvhe.05") {
			got = append(got, tv.DynamicRangeHDR)
		}
	}
	if strings.Contains(compat, "HDR10+") {
		got = append(got, tv.DynamicRangeHDR10Plus, tv.DynamicRangeHDR)
	}
	switch {
	case strings.Contains(transfer, "HLG") || strings.Contains(original, "HLG"):
		got = append(got, tv.DynamicRangeHDR, tv.DynamicRangeSDR)
	case transfer == "PQ" && len(got) == 0:
		got = append(got, tv.DynamicRangeHDR)
	case len(got) == 0:
		got = append(got, tv.DynamicRangeSDR)
	}
	var ds tv.DynamicRanges
	for _, d := range tv.AllDynamicRanges {
		for _, g := range got {
			if g == d {
				ds = append(ds, d)
				break
			}
		}
	}
	return ds.String()
}
