package cmd

import (
	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/server"
)

var (
	serveCmd = &cobra.Command{
		Use:   "serve",
		Short: "serve one or more reaticulate banks",
		Run:   runServe,
	}

	serveFlags struct {
		port          int
		basePrefix    string
		shutdownGrace int
	}
)

func init() {
	flags := serveCmd.Flags()
	flags.IntVarP(&serveFlags.port, "port", "p", 8081, "port to listen on")
	flags.StringVarP(&serveFlags.basePrefix, "base", "b", "", "base prefix path for resource URLs")
	flags.IntVarP(&serveFlags.shutdownGrace, "shutdown-grace-seconds", "", 0, "continue processing requests for this many seconds after SIGTERM before exiting (necessary for Kubernetes)")
	rootCmd.AddCommand(serveCmd)
}

func runServe(cmd *cobra.Command, args []string) {
	log.SetLevel(log.LevelDebug)
	srv := server.NewServer().
		WithPort(serveFlags.port).
		WithBasePrefix(serveFlags.basePrefix).
		WithShutdownGrace(serveFlags.shutdownGrace)
	srv.Run()
}
