package log

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Logging configuration is package-global, so these tests can't run in parallel with each
// other. captureStderr swaps os.Stderr for a pipe and returns what was written to it, along
// with a restore function. The swap has to happen before the handlers are built, because
// each one captures its writer at construction.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	saved := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w

	return func() string {
		os.Stderr = saved
		w.Close()
		out, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		return string(out)
	}
}

// reset returns logging to a known state so one test doesn't leak into the next.
func reset(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if err := Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := SetOptions(Options{
			Level:    Option(LevelInfo),
			Colorize: Option(Never),
			Logfmt:   Option(Never),
		}); err != nil {
			t.Fatalf("SetOptions: %v", err)
		}
	})
}

// With a file configured, every line goes to both destinations. With it empty, the console
// is the only one.
func TestFileSinkFanout(t *testing.T) {
	reset(t)
	path := filepath.Join(t.TempDir(), "stagehand.log")

	readStderr := captureStderr(t)
	if err := SetOptions(Options{
		File:     Option(path),
		Level:    Option(LevelInfo),
		Colorize: Option(Never),
		Logfmt:   Option(Never),
	}); err != nil {
		t.Fatalf("SetOptions: %v", err)
	}
	Info("to both sinks", "n", 1)

	// Dropping the file sink must not disturb console logging.
	if err := SetOptions(Options{File: Option("")}); err != nil {
		t.Fatalf("SetOptions: %v", err)
	}
	Info("console only", "n", 2)
	console := readStderr()

	fileBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading log file: %v", err)
	}
	file := string(fileBytes)

	if !strings.Contains(console, "to both sinks") || !strings.Contains(file, "to both sinks") {
		t.Errorf("first line missing from a sink.\nconsole: %q\nfile: %q", console, file)
	}
	if !strings.Contains(console, "console only") {
		t.Errorf("second line missing from console: %q", console)
	}
	if strings.Contains(file, "console only") {
		t.Errorf("second line reached the file after it was switched off: %q", file)
	}
	// A log file with no timestamps is useless, so it gets them even though the console
	// here was told not to colorize.
	if !strings.Contains(file, "T") || strings.Contains(file, "\x1b[") {
		t.Errorf("file line should be timestamped and uncoloured: %q", file)
	}
}

// The whole point of holding a LevelVar: changing the level must not replace the installed
// handlers, because that would mean reopening sinks on every reload.
func TestSetLevelDoesNotRebuild(t *testing.T) {
	reset(t)
	path := filepath.Join(t.TempDir(), "stagehand.log")

	readStderr := captureStderr(t)
	if err := SetOptions(Options{
		File:     Option(path),
		Level:    Option(LevelInfo),
		Colorize: Option(Never),
		Logfmt:   Option(Never),
	}); err != nil {
		t.Fatalf("SetOptions: %v", err)
	}
	before := slog.Default().Handler()
	beforeFile := logFile

	Debug("suppressed at info")
	SetLevel(LevelTrace)
	Debug("visible at trace")
	Trace("trace is plumbed through")

	if after := slog.Default().Handler(); after != before {
		t.Error("SetLevel replaced the handler chain, so the LevelVar isn't doing its job")
	}
	if logFile != beforeFile {
		t.Error("SetLevel reopened the log file")
	}
	if GetLevel() != LevelTrace {
		t.Errorf("GetLevel() = %v, want trace", GetLevel())
	}

	console := readStderr()
	if strings.Contains(console, "suppressed at info") {
		t.Errorf("debug line logged while level was info: %q", console)
	}
	for _, want := range []string{"visible at trace", "trace is plumbed through"} {
		if !strings.Contains(console, want) {
			t.Errorf("missing %q from console: %q", want, console)
		}
	}
	// A level change with the file still attached must keep writing to it.
	fileBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading log file: %v", err)
	}
	if !strings.Contains(string(fileBytes), "visible at trace") {
		t.Errorf("file sink stopped receiving after SetLevel: %q", fileBytes)
	}
}

// A bad log directory is reported rather than swallowed, and console logging survives it.
func TestFileSinkError(t *testing.T) {
	reset(t)
	// A path under a regular file can't be created.
	blocker := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	readStderr := captureStderr(t)
	err := SetOptions(Options{
		File:     Option(filepath.Join(blocker, "sub", "stagehand.log")),
		Colorize: Option(Never),
		Logfmt:   Option(Never),
	})
	Info("console still works")
	console := readStderr()

	if err == nil {
		t.Error("SetOptions accepted an unusable log path, want an error")
	}
	if !strings.Contains(console, "console still works") {
		t.Errorf("console logging broke after a file sink failure: %q", console)
	}
}

// An attribute of the caller's own called "level" is just an attribute. It used to be taken
// for the record's level and crash the logger.
func TestLevelAttribute(t *testing.T) {
	reset(t)
	for _, logfmt := range []Tristate{Always, Never} {
		readStderr := captureStderr(t)
		if err := SetOptions(Options{Level: Option(LevelInfo), Colorize: Option(Never), Logfmt: Option(logfmt)}); err != nil {
			t.Fatal(err)
		}
		Info("logging changing", "level", "debug")
		if out := readStderr(); !strings.Contains(out, "logging changing") || !strings.Contains(out, "debug") {
			t.Errorf("logfmt %v: %q", logfmt, out)
		}
	}
}
