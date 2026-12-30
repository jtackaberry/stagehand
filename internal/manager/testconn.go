package manager

import (
	"context"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/notify"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/search"
)

// testTimeout bounds a test of a notifier or a login. Kodi in the middle of a scan can take
// a while to answer, but someone is waiting on a button.
const testTimeout = 30 * time.Second

// TestNotifier sends a test notification through one notifier (kodi, jellyfin, email or web) with its
// settings as they'd be with values saved, such as a replacement password not saved yet. It
// needn't be enabled: the point is to try it before relying on it. Kodi is asked to show the
// notification even when notifiers.kodi.notify is off, since showing it is the test. It returns
// what was done.
func (m *Manager) TestNotifier(ctx context.Context, name string, values map[string]string) (string, error) {
	cfg, err := m.candidate(ctx, values)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	ev := notify.Event{Kind: notify.KindTest, Message: "Test notification from Stagehand at " + time.Now().Format("15:04")}
	var n notify.Notifier
	switch name {
	case notify.WebName:
		n = notify.NewWeb(m.events)
	case notify.KodiName:
		cfg.Notifiers.Kodi.Notify = true
		n, err = newKodi(cfg)
	case notify.JellyfinName:
		n, err = newJellyfin(cfg)
	case notify.EmailName:
		n, err = newEmail(cfg)
	default:
		return "", invalidf("%q isn't a notifier (want kodi, jellyfin, email or web)", name)
	}
	if err != nil {
		return "", configErrorf("%v", err)
	}
	log.Info("sending a test notification", "notifier", name)
	if err := n.Notify(ctx, ev); err != nil {
		log.Info("test notification failed", "notifier", name, "error", err)
		return "", err
	}
	if name == notify.JellyfinName {
		return "Jellyfin accepted the API key", nil
	}
	return "Sent a test notification", nil
}

// TestLogin checks that a service (easynews or thetvdb) accepts the credentials it would be
// given with values saved, such as a replacement password not saved yet.
func (m *Manager) TestLogin(ctx context.Context, name string, values map[string]string) error {
	cfg, err := m.candidate(ctx, values)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	log.Info("testing a login", "service", name)
	switch name {
	case search.EasynewsName:
		client, err := m.client(cfg, purposeSearch)
		if err != nil {
			return err
		}
		e, err := search.NewEasynews(client, cfg.Searchers.Easynews)
		if err != nil {
			return configErrorf("%v", err)
		}
		err = e.Login(ctx)
		if err != nil {
			log.Info("login test failed", "service", name, "error", err)
		}
		return err
	case "thetvdb":
		client, err := m.client(cfg, purposeProviders)
		if err != nil {
			return err
		}
		err = provider.NewTheTVDB(provider.TheTVDBOptions{Client: client, PIN: cfg.Providers.TheTVDB.PIN}).Login(ctx)
		if err != nil {
			log.Info("login test failed", "service", name, "error", err)
		}
		return err
	default:
		return invalidf("%q has no login to test (want easynews or thetvdb)", name)
	}
}
