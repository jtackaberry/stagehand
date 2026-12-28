// Package app constructs what a command needs and takes it down again in order.
//
// It exists for two reasons. Backend selection happens here and nowhere else, so the rest of
// the program depends on the store interfaces rather than on any particular database. And no
// command has to remember the sequence that brings the store, the settings layer and logging
// up correctly.
package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/settings"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/store/sqlite"
)

// Options say what a command needs from the database.
type Options struct {
	// Exclusive takes the process lock, for a command that has to be the only one running.
	Exclusive bool

	// Migrate creates the database if it is absent and applies any pending migrations.
	Migrate bool

	// OptionalStore lets the command carry on when there is no database yet, resolving
	// configuration from files, flags and the environment alone. Reporting configuration is
	// still useful before anything has been initialized.
	OptionalStore bool

	// SettingsTTL overrides how long stored overrides are cached. Zero means the default.
	SettingsTTL time.Duration

	// SkipSettingsRefresh returns without resolving stored overrides.
	//
	// For the commands that exist to repair configuration. A stored value that cannot be
	// decoded makes resolution fail, and if that failure also stopped config unset from
	// running, the one tool that could remove the bad row would be the tool the bad row
	// disables. Nothing that reads configuration should set this.
	SkipSettingsRefresh bool
}

// App holds the constructed pieces.
type App struct {
	// Config resolves files, flags and the environment. It does not include stored
	// overrides, so read configuration through Settings instead unless you specifically
	// want the pre-database view.
	Config *config.Loader

	// Store is nil when there is no database and OptionalStore was set.
	Store store.Store

	Settings *settings.Settings
}

// Open brings up the store and the settings layer, and returns once the configuration has
// been reconciled.
func Open(ctx context.Context, loader *config.Loader, opts Options) (*App, error) {
	st, err := OpenStore(loader.Get().Database, store.OpenOptions{
		Exclusive: opts.Exclusive,
		Migrate:   opts.Migrate,
	})
	if err != nil {
		if !opts.OptionalStore || !errors.Is(err, store.ErrNotInitialized) {
			return nil, err
		}
		log.Debug("no database yet, resolving configuration without stored overrides")
		st = nil
	}

	a := &App{Config: loader, Store: st}

	// A nil store.Store must not be handed over as a non-nil SettingsStore, so the
	// conversion is conditional rather than direct.
	var settingsStore store.SettingsStore
	if st != nil {
		settingsStore = st
	}
	a.Settings = settings.New(loader, settingsStore, opts.SettingsTTL)

	if opts.SkipSettingsRefresh {
		return a, nil
	}

	// Resolved once here so a bad stored value stops the program now, with a message about
	// configuration, rather than surfacing later as a puzzling value.
	if err := a.Settings.Refresh(ctx); err != nil {
		a.Close()
		return nil, err
	}
	a.Settings.WarnShadowed(ctx)
	a.ApplyLogging(ctx)
	return a, nil
}

// OpenStore opens the configured backend, and is the only place that names one.
//
// It is separate from Open for commands that need the database without the settings layer.
// Inspecting or migrating a database means working with one whose schema this build may not
// understand, and reading configuration out of it first would defeat the point.
func OpenStore(cfg config.Database, opts store.OpenOptions) (store.Store, error) {
	switch cfg.Type {
	case "sqlite":
		return sqlite.Open(sqlite.Options{Path: cfg.SQLite.Path, OpenOptions: opts})
	case "postgres":
		return nil, fmt.Errorf("%w: postgres is not implemented yet", store.ErrUnsupportedBackend)
	default:
		return nil, fmt.Errorf("%w: %q", store.ErrUnsupportedBackend, cfg.Type)
	}
}

// Close releases what Open acquired.
func (a *App) Close() error {
	if a.Store == nil {
		return nil
	}
	return a.Store.Close()
}

// ApplyLogging re-applies the log level, file and buffer size from the resolved configuration, stored
// overrides included. Open does it once, and a long-running process does it again whenever the
// configuration changes them.
//
// The startup pass could only see files, flags and the environment, because the database
// naming the log level lives behind the configuration that says where the database is.
func (a *App) ApplyLogging(ctx context.Context) {
	cfg := a.Settings.Config(ctx)
	err := log.SetOptions(log.Options{
		Level: log.Option(log.GetLevelFromString(cfg.Misc.LogLevel)),
		File:  log.Option(cfg.Misc.LogFile()),

		BufferSize: log.Option(cfg.Misc.LogBuffer),
	})
	if err != nil {
		// The console sink is unaffected and is the one that matters, so losing the file is
		// worth a complaint rather than a refusal to start.
		log.Warn("file logging is disabled", "err", err)
	}
}
