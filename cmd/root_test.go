package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/store"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The bootstrap runs in two passes, and the interesting question is which one wins. A
// verbosity flag has to beat the config file, and the config file has to actually take
// effect rather than being stranded behind the level set before the load.
func TestLogLevelResolution(t *testing.T) {
	// cmd holds its flags and the loader in package state, so these can't run in parallel.
	saved := rootFlags
	t.Cleanup(func() {
		rootFlags = saved
		log.SetLevel(log.LevelInfo)
		_ = log.Close()
	})

	for _, tc := range []struct {
		name      string
		body      string
		verbosity int
		want      log.Level
	}{
		{"default", "misc:\n  logdir: \"\"\n", 0, log.LevelInfo},
		{"from file", "misc:\n  logdir: \"\"\n  loglevel: debug\n", 0, log.LevelDebug},
		{"file can lower it", "misc:\n  logdir: \"\"\n  loglevel: warn\n", 0, log.LevelWarn},
		{"-v beats the file", "misc:\n  logdir: \"\"\n  loglevel: warn\n", 1, log.LevelDebug},
		{"-vv is trace", "misc:\n  logdir: \"\"\n  loglevel: warn\n", 2, log.LevelTrace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootFlags = saved
			rootFlags.verbosity = tc.verbosity
			rootFlags.cfgFiles = []string{writeConfig(t, tc.body)}
			rootFlags.overrides = nil

			if err := loadConfig(nil, nil); err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if got := log.GetLevel(); got != tc.want {
				t.Errorf("level = %v, want %v", got, tc.want)
			}
		})
	}
}

// misc.logdir decides whether the file sink exists at all, and the file is named for us.
func TestLogFileFromConfig(t *testing.T) {
	saved := rootFlags
	t.Cleanup(func() {
		rootFlags = saved
		log.SetLevel(log.LevelInfo)
		_ = log.Close()
	})

	dir := t.TempDir()
	rootFlags = saved
	rootFlags.verbosity = 0
	rootFlags.overrides = nil
	rootFlags.cfgFiles = []string{writeConfig(t, "misc:\n  logdir: "+dir+"\n")}

	if err := loadConfig(nil, nil); err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	log.Info("after configuration")

	want := filepath.Join(dir, "stagehand.log")
	body, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("expected a log file at %s: %v", want, err)
	}
	if len(body) == 0 {
		t.Error("log file is empty")
	}
}

// An unusable config file is the invocation being wrong, so it must carry the usage code
// rather than the generic failure code.
func TestBadConfigIsAUsageError(t *testing.T) {
	saved := rootFlags
	t.Cleanup(func() { rootFlags = saved })

	rootFlags = saved
	rootFlags.verbosity = 0
	rootFlags.overrides = nil
	rootFlags.cfgFiles = []string{writeConfig(t, "misc:\n  loglevel: chatty\n")}

	err := loadConfig(nil, nil)
	if err == nil {
		t.Fatal("loadConfig accepted an invalid log level")
	}
	if got := exitCode(err); got != exitUsage {
		t.Errorf("exit code = %d, want %d", got, exitUsage)
	}
}

func TestExitCodeMapping(t *testing.T) {
	if got := exitCode(nil); got != exitOK {
		t.Errorf("nil -> %d, want %d", got, exitOK)
	}
	if got := exitCode(os.ErrNotExist); got != exitFailure {
		t.Errorf("plain error -> %d, want %d", got, exitFailure)
	}
	if got := exitCode(exitWith(exitLocked, os.ErrNotExist)); got != exitLocked {
		t.Errorf("wrapped -> %d, want %d", got, exitLocked)
	}
	if got := exitCode(usageErrorf("bad %s", "thing")); got != exitUsage {
		t.Errorf("usageErrorf -> %d, want %d", got, exitUsage)
	}
}

// Sanity: the flag defaults advertised in --help are the real configuration defaults, not
// literals that can drift away from default.yaml.
func TestRunFlagDefaultsMatchConfig(t *testing.T) {
	web := config.Defaults().Web
	flags := runCmd.Flags()
	if got := flags.Lookup("port").DefValue; got != "8088" {
		t.Errorf("--port default = %q, want 8088", got)
	}
	if got := flags.Lookup("addr").DefValue; got != web.BindAddress {
		t.Errorf("--addr default = %q, want %q", got, web.BindAddress)
	}
	// Loopback by default, because nothing authenticates this listener.
	if web.BindAddress != "127.0.0.1" {
		t.Errorf("web.bind_address default = %q, want 127.0.0.1", web.BindAddress)
	}
}

// A download's failures arrive joined and wrapped per episode, and a configuration problem in
// the search it falls back on has to come out as a usage error, not a plain failure.
func TestDownloadExitCodes(t *testing.T) {
	cfgErr := fmt.Errorf("s02e05: %w", manager.ErrConfig)
	none := fmt.Errorf("s02e06: %w", store.ErrNoCandidate)
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"config", cfgErr, exitUsage},
		{"nothing to download", none, exitNotFound},
		{"config wins over nothing", errors.Join(none, cfgErr), exitUsage},
		{"other", errors.New("boom"), exitFailure},
	} {
		if got := exitCode(downloadExit(tc.err)); got != tc.want {
			t.Errorf("%s: exit code = %d, want %d", tc.name, got, tc.want)
		}
	}
}
