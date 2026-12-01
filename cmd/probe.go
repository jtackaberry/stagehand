package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/media/mkv"
	"go.urandom.ca/stagehand/internal/media/mp4"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	probeCmd = &cobra.Command{
		Use:   "probe <file>",
		Short: "Show what a video file contains, and optionally whether it passes verification",
		Long: "Reads the container metadata: duration, video tracks and audio languages.\n\n" +
			"--bytes shows the probe only the first N bytes, as though the file were still " +
			"downloading, to exercise early abort. --verify applies the gates a download must " +
			"pass and names the one that fails.",
		Args: cobra.ExactArgs(1),
		RunE: runProbe,
	}

	probeFlags struct {
		bytes     int64
		verify    bool
		quality   string
		languages []string
		original  string
		name      string
	}
)

func init() {
	f := probeCmd.Flags()
	f.Int64Var(&probeFlags.bytes, "bytes", 0, `pretend only the first N bytes have arrived`)
	f.BoolVar(&probeFlags.verify, "verify", false, `apply the verification gates`)
	f.StringVar(&probeFlags.quality, "quality", "Any", `quality to verify against: UHD, HD, SD or Any`)
	f.StringSliceVar(&probeFlags.languages, "lang", nil, `acceptable audio languages, comma-separated`)
	f.StringVar(&probeFlags.original, "original", "", `the series' original language, which untagged audio is taken to be`)
	f.StringVar(&probeFlags.name, "name", "", `release filename for the dubbed check (default: the file's name)`)
	rootCmd.AddCommand(probeCmd)
}

// probes are the container parsers, in the order they're tried.
func probes() []media.Probe {
	return []media.Probe{mkv.New(), mp4.New()}
}

func runProbe(cmd *cobra.Command, args []string) error {
	quality, err := tv.ParseQuality(probeFlags.quality)
	if err != nil {
		return usageErrorf("%v", err)
	}
	src, f, err := media.OpenFile(args[0], probeFlags.bytes)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := media.Detect(context.Background(), src, probes()...)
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
			Quality: quality, Languages: probeFlags.languages, Original: probeFlags.original, Filename: name,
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
		var r *media.Rejection
		if errors.As(verdict, &r) {
			v, out.Gate = r.Reason, string(r.Gate)
		}
		out.Verdict = &v
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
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
