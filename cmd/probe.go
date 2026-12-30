package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/media/probes"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	probeCmd = &cobra.Command{
		Use:   "probe <file>",
		Short: "Show what a video file contains, and optionally whether it passes verification",
		Long: "Reads the container metadata: duration, video tracks and audio languages, and for " +
			"video what dynamic range it can play as, with the evidence: container colour, the HEVC " +
			"stream's VUI and SEI, and a Dolby Vision record.\n\n" +
			"--bytes shows the probe only the first N bytes, as though the file were still " +
			"downloading, to exercise early abort. --verify applies the gates a download must " +
			"pass and names the one that fails.",
		Args: cobra.ExactArgs(1),
		RunE: runProbe,
	}

	probeFlags struct {
		bytes       int64
		verify      bool
		resolutions string
		dynamic     string
		languages   []string
		original    string
		name        string
	}
)

func init() {
	f := probeCmd.Flags()
	f.Int64Var(&probeFlags.bytes, "bytes", 0, `pretend only the first N bytes have arrived`)
	f.BoolVar(&probeFlags.verify, "verify", false, `apply the verification gates`)
	f.StringVar(&probeFlags.resolutions, "resolutions", "", `resolutions to verify against, comma-separated: UHD, HD, SD (default: any)`)
	f.StringVar(&probeFlags.dynamic, "dynamic-range", "", `dynamic ranges to verify against, comma-separated: DV, HDR10+, HDR, SDR (default: any)`)
	f.StringSliceVar(&probeFlags.languages, "lang", nil, `acceptable audio languages, comma-separated`)
	f.StringVar(&probeFlags.original, "original", "", `the series' original language, which untagged audio is taken to be`)
	f.StringVar(&probeFlags.name, "name", "", `release filename for the dubbed check (default: the file's name)`)
	rootCmd.AddCommand(probeCmd)
}

func runProbe(cmd *cobra.Command, args []string) error {
	var resolutions tv.Resolutions
	if probeFlags.resolutions != "" {
		var err error
		if resolutions, err = tv.ParseResolutions(probeFlags.resolutions); err != nil {
			return usageErrorf("--resolutions: %v", err)
		}
	}
	var dynamic tv.DynamicRanges
	if probeFlags.dynamic != "" {
		var err error
		if dynamic, err = tv.ParseDynamicRanges(probeFlags.dynamic); err != nil {
			return usageErrorf("--dynamic-range: %v", err)
		}
	}
	src, f, err := media.OpenFile(args[0], probeFlags.bytes)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := media.Detect(context.Background(), src, probes.All()...)
	if err != nil {
		contiguous, total := src.Available()
		return fmt.Errorf("probing %d of %d bytes: %w", contiguous, total, err)
	}
	var verdict error
	if probeFlags.verify {
		name := probeFlags.name
		if name == "" {
			name = filepath.Base(args[0])
		}
		verdict = media.Verify(info, media.Criteria{
			Resolutions: resolutions, DynamicRange: dynamic, Languages: probeFlags.languages, Original: probeFlags.original, Filename: name,
		})
	}

	w := cmd.OutOrStdout()
	if rootFlags.json {
		err = writeProbeJSON(w, info, verdict)
	} else {
		writeProbeText(w, info, verdict)
	}
	if err != nil {
		return err
	}
	return exitWith(exitRejected, verdict)
}

func writeProbeJSON(w io.Writer, info *media.Info, verdict error) error {
	out := struct {
		*media.Info
		// Duration is in seconds, which reads better than nanoseconds.
		Duration float64 `json:"duration"`
		Verdict  *string `json:"verdict,omitempty"`
		Gate     string  `json:"gate,omitempty"`
	}{Info: info, Duration: info.Duration.Seconds()}
	if probeFlags.verify {
		v := "accepted"
		if r, ok := errors.AsType[*media.Rejection](verdict); ok {
			v, out.Gate = r.Reason, string(r.Gate)
		}
		out.Verdict = &v
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// colourEvidence lists what was found about a track's dynamic range, and says what wasn't
// read, so a surprising verdict can be traced.
func colourEvidence(c media.Colour) string {
	var parts []string
	if c.ContainerTransfer != 0 || c.ContainerPrimaries != 0 {
		parts = append(parts, fmt.Sprintf("container transfer %d primaries %d", c.ContainerTransfer, c.ContainerPrimaries))
	}
	if c.StreamRead {
		parts = append(parts, fmt.Sprintf("stream transfer %d primaries %d", c.StreamTransfer, c.StreamPrimaries))
	}
	if c.AlternativeTransfer != 0 {
		parts = append(parts, fmt.Sprintf("alternative transfer %d", c.AlternativeTransfer))
	}
	yes := map[bool]string{true: "yes", false: "no"}
	parts = append(parts, "mastering metadata "+yes[c.Mastering], "light level "+yes[c.LightLevel])
	if c.HDR10Plus {
		parts = append(parts, "HDR10+ metadata")
	}
	if dv := c.DolbyVision; dv != nil {
		parts = append(parts, fmt.Sprintf("dolby vision record profile %d level %d compatibility %d", dv.Profile, dv.Level,
			dv.Compatibility))
	}
	if c.DolbyVisionRPU {
		parts = append(parts, "dolby vision RPUs")
	}
	if c.Frames > 0 {
		parts = append(parts, fmt.Sprintf("%d frame(s) read, to byte %d", c.Frames, c.ReadTo))
	} else {
		parts = append(parts, "no frames read")
	}
	return strings.Join(parts, "; ")
}

func writeProbeText(w io.Writer, info *media.Info, verdict error) {
	fmt.Fprintf(w, "container: %s\n", info.Container)
	if info.Duration == 0 {
		fmt.Fprintln(w, "duration:  unknown")
	} else {
		fmt.Fprintf(w, "duration:  %s\n", info.Duration.Round(time.Second))
	}
	for i, v := range info.Video {
		fmt.Fprintf(w, "video %d:   %dx%d %s\n", i, v.Width, v.Height, v.Codec)
		fmt.Fprintf(w, "  plays as:  %s (%s)\n", strings.ReplaceAll(v.DynamicRange.String(), ",", ", "), strings.Join(v.Colour.Formats(), ", "))
		fmt.Fprintf(w, "  evidence:  %s\n", colourEvidence(v.Colour))
	}
	for i, a := range info.Audio {
		fmt.Fprintf(w, "audio %d:   %s %s\n", i, a.Language, a.Codec)
	}
	if probeFlags.verify {
		if verdict == nil {
			fmt.Fprintln(w, "verdict:   accepted")
		} else {
			fmt.Fprintf(w, "verdict:   rejected (%s)\n", verdict)
		}
	}
}
