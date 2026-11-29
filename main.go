package main

import (
	// The timezone database, compiled in. Air times are resolved in their broadcaster's zone,
	// and Windows has no zoneinfo files for time.LoadLocation to read. Without this, every
	// zone there would fail to load and fall back, quietly, to the wrong time.
	_ "time/tzdata"

	"go.urandom.ca/stagehand/cmd"
)

func main() {
	cmd.Execute()
}
