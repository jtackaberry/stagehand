package config

import (
	"os"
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
	// The null device isn't a directory, but naming it is a natural way to say "no log file".
	// Empty is checked first because Clean turns it into ".".
	if m.LogDir == "" || filepath.Clean(m.LogDir) == os.DevNull {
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
