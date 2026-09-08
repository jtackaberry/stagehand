package config

import (
	"path/filepath"
	"runtime"

	"github.com/adrg/xdg"
)

// logFileName is the file created inside misc.logdir. The directory is configurable and the
// name isn't, because a fixed name is what makes the file findable without asking.
const logFileName = "stagehand.log"

// DefaultConfigGlobs returns the config file patterns used when the user names none. The
// pattern form matters: a glob that matches nothing is not an error, so a fresh install
// with no config file still starts.
func DefaultConfigGlobs() []string {
	return []string{filepath.Join(xdg.ConfigHome, "stagehand", "*.yaml")}
}

// LogFile returns the path to log to, or empty when file logging is switched off.
func (m Misc) LogFile() string {
	if m.LogDir == "" {
		return ""
	}
	return filepath.Join(m.LogDir, logFileName)
}

// separator is the character spaces are replaced with in path components. Windows users
// expect spaces in filenames, Unix users mostly don't.
func separator() string {
	if runtime.GOOS == "windows" {
		return " "
	}
	return "_"
}
