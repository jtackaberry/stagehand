package manager

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/libpath"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/notify"
	"go.urandom.ca/stagehand/internal/tv"
)

// notifyTimeout bounds each notifier, long enough for a Kodi that's partway through a scan to
// finish it first.
const notifyTimeout = 3 * time.Minute

// Notifiers builds the enabled notifiers, or only the one named, which must be enabled too.
// They're built per use, so a changed setting applies to the next notification. Any that
// can't be built are reported in the error, alongside those that could.
//
// The web notifier is enabled by notifiers.web.enabled rather than by being listed in
// notifiers.enabled, and comes first: it can't fail or take time, so its toast goes out
// whatever the others make of the event.
func (m *Manager) Notifiers(ctx context.Context, name string) ([]notify.Notifier, error) {
	cfg := m.config(ctx)
	var out []notify.Notifier
	if name == notify.WebName {
		if !cfg.Notifiers.Web.Enabled {
			return nil, configErrorf("the web notifier isn't enabled (notifiers.web.enabled)")
		}
		return []notify.Notifier{notify.NewWeb(m.events)}, nil
	}
	if name != "" && !slices.Contains(cfg.Notifiers.Enabled, name) {
		return nil, configErrorf("notifier %q isn't enabled (notifiers.enabled is %v)", name, cfg.Notifiers.Enabled)
	}
	if name == "" && cfg.Notifiers.Web.Enabled {
		out = append(out, notify.NewWeb(m.events))
	}
	var errs []error
	for _, n := range cfg.Notifiers.Enabled {
		if name != "" && n != name {
			continue
		}
		switch n {
		case notify.EmailName:
			em, err := newEmail(cfg)
			if err != nil {
				errs = append(errs, configErrorf("%v", err))
				continue
			}
			out = append(out, em)
		case notify.KodiName:
			k, err := newKodi(cfg)
			if err != nil {
				errs = append(errs, configErrorf("%v", err))
				continue
			}
			out = append(out, k)
		case notify.JellyfinName:
			j, err := newJellyfin(cfg)
			if err != nil {
				errs = append(errs, configErrorf("%v", err))
				continue
			}
			out = append(out, j)
		case notify.WebName:
			// Enabled by its own setting, and listing it here as well changes nothing.
		default:
			errs = append(errs, configErrorf("notifiers.enabled: %q is not a notifier (want email, jellyfin or kodi)", n))
		}
	}
	return out, errors.Join(errs...)
}

func newEmail(cfg config.Root) (*notify.Email, error) {
	e := cfg.Notifiers.Email
	return notify.NewEmail(notify.EmailOptions{Host: e.Host, Port: e.Port, TLS: e.TLS, TLSVerify: e.TLSVerify,
		Username: e.Username, Password: e.Password, From: e.From, To: e.To})
}

func newKodi(cfg config.Root) (*notify.Kodi, error) {
	k := cfg.Notifiers.Kodi
	return notify.NewKodi(notify.KodiOptions{
		Host: k.Host, Transport: k.Transport, TCPPort: k.TCPPort, HTTPPort: k.HTTPPort,
		Username: k.Username, Password: k.Password, Toast: k.Notify, Individual: k.Individual,
		LocalTVDir: cfg.Misc.TVDir, KodiTVDir: k.TVDir,
	})
}

func newJellyfin(cfg config.Root) (*notify.Jellyfin, error) {
	j := cfg.Notifiers.Jellyfin
	return notify.NewJellyfin(notify.JellyfinOptions{
		URL: j.URL, APIKey: j.APIKey, LocalTVDir: cfg.Misc.TVDir, JellyfinTVDir: j.TVDir,
	})
}

// NotifyRetrieved tells the notifiers what a batch of downloads retrieved, as one event
// grouped by series: library updates first, so a toast announcing an episode doesn't arrive
// before the media centre can play it. Results that retrieved nothing are skipped, and with none left
// nothing is sent. Failures are logged and dropped. A broken notifier must never hold up
// downloading, and a notification that missed its moment isn't worth sending late.
//
// A cancelled ctx still notifies, briefly. The batch was interrupted, but what did arrive is
// in the library, and a media centre left not knowing would never show it.
func (m *Manager) NotifyRetrieved(ctx context.Context, results []*download.Result) {
	if ctx.Err() != nil {
		nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		ctx = nctx
	}
	ev, err := m.retrievedEvent(ctx, results)
	if err != nil {
		log.Info("couldn't describe the downloads to notify about", "error", err)
		return
	}
	if len(ev.Items) == 0 {
		return
	}
	// One notifier that can't be built is no reason to leave the others silent.
	notifiers, err := m.Notifiers(ctx, "")
	if err != nil {
		log.Warn("some notifiers can't be used", "error", err)
	}
	dirs := make([]string, len(ev.Items))
	for i, it := range ev.Items {
		dirs[i] = it.Dir
	}
	updateLibraries(ctx, notifiers, dirs)
	for _, n := range notifiers {
		nctx, cancel := context.WithTimeout(ctx, notifyTimeout)
		if err := n.Notify(nctx, ev); err != nil {
			log.Info("notification failed", "notifier", n.Name(), "error", err)
		} else {
			log.Debug("notified", "notifier", n.Name(), "episodes", ev.Episodes())
		}
		cancel()
	}
}

// updateLibraries asks the notifiers that keep a media library (Kodi, Jellyfin) to rescan the series
// directories. Failures are logged, and returned for a caller that wants to say so.
func updateLibraries(ctx context.Context, notifiers []notify.Notifier, dirs []string) error {
	var errs []error
	for _, n := range notifiers {
		if u, ok := n.(notify.LibraryUpdater); ok {
			nctx, cancel := context.WithTimeout(ctx, notifyTimeout)
			if err := u.UpdateLibrary(nctx, dirs); err != nil {
				log.Info("library update failed", "notifier", n.Name(), "error", err)
				// The notifiers' errors name themselves already ("kodi: ...").
				errs = append(errs, err)
			}
			cancel()
		}
	}
	return errors.Join(errs...)
}

// retrievedEvent groups what a drain retrieved by series, in the order the series first
// appear, with each file's episodes.
func (m *Manager) retrievedEvent(ctx context.Context, results []*download.Result) (notify.Event, error) {
	ev := notify.Event{Kind: notify.KindRetrieved}
	st, err := m.store()
	if err != nil {
		return ev, err
	}
	cfg := m.config(ctx)
	index := map[int64]int{}
	for _, r := range results {
		if !r.Retrieved() {
			continue
		}
		i, ok := index[r.SeriesID]
		if !ok {
			s, err := st.Series(ctx, r.SeriesID)
			if err != nil {
				return ev, err
			}
			i = len(ev.Items)
			index[r.SeriesID] = i
			ev.Items = append(ev.Items, notify.Item{Series: s, Dir: libpath.SeriesDir(cfg, s)})
		}
		ids := r.Episodes
		if len(ids) == 0 {
			ids = []int64{r.EpisodeID}
		}
		for _, id := range ids {
			ep, err := st.Episode(ctx, id)
			if err != nil {
				return ev, err
			}
			ev.Items[i].Episodes = append(ev.Items[i].Episodes, ep)
		}
	}
	for i := range ev.Items {
		slices.SortFunc(ev.Items[i].Episodes, func(a, b *tv.Episode) int {
			return cmp.Or(cmp.Compare(a.Season, b.Season), cmp.Compare(a.Episode, b.Episode))
		})
	}
	return ev, nil
}
