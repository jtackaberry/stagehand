package cmd

import (
	"fmt"
	"os"

	"go.urandom.ca/stagehand/internal/log"

	"github.com/spf13/cobra"
)

var (

	// Set in Makefile via ldflags
	versionString    = "0.0.0"
	versionBuildDate = "1970-01-01T00:00:00+00:00"

	// rootCmd represents the base command when called without any subcommands
	rootCmd = &cobra.Command{
		Use:     "stagehand",
		Version: fmt.Sprintf("%s (built %s)", versionString, versionBuildDate),
		Short:   "My go app",
		Run: func(cmd *cobra.Command, args []string) {
			log.Info("Hello, World!")
		},
	}
)

func Execute() {
	err := rootCmd.Execute()
	if err != nil {
		os.Exit(1)
	}
}

func init() {
	rootCmd.Flags().BoolP("toggle", "t", false, "Help message for toggle")
}
