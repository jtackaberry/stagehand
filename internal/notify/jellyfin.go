package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
)

// JellyfinName is the Jellyfin notifier's name in notifiers.enabled.
const JellyfinName = "jellyfin"

// jellyfinCallTimeout bounds each call, so a server that's switched off costs seconds, not
// minutes.
const jellyfinCallTimeout = 10 * time.Second

// JellyfinOptions configure the Jellyfin notifier.
type JellyfinOptions struct {
	// URL is where the server is, including any base path it's served under.
	URL    string
	APIKey string
	// LocalTVDir and JellyfinTVDir say where the library is here and where Jellyfin sees it,
	// when they differ.
	LocalTVDir, JellyfinTVDir string
	// Client makes the requests. Nil means a plain client.
	Client *http.Client
}

// Jellyfin tells a Jellyfin server which directories changed. It has nowhere to announce
// episodes, so all it does with a notification is check, for a test one, that it can reach
// the server.
type Jellyfin struct {
	opts JellyfinOptions
	base *url.URL
}

// NewJellyfin builds a Jellyfin notifier.
func NewJellyfin(opts JellyfinOptions) (*Jellyfin, error) {
	if opts.URL == "" {
		return nil, errors.New("notify: jellyfin needs a URL (notifiers.jellyfin.url)")
	}
	base, err := url.Parse(opts.URL)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, fmt.Errorf("notify: jellyfin URL %q isn't an http or https URL", opts.URL)
	}
	if opts.APIKey == "" {
		return nil, errors.New("notify: jellyfin needs an API key (notifiers.jellyfin.api_key)")
	}
	client := http.Client{}
	if opts.Client != nil {
		client = *opts.Client
	}
	// A redirected POST arrives as a GET with no body, which fails in ways that don't point at
	// the URL. Better to report the redirect so that the URL gets fixed.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	opts.Client = &client
	return &Jellyfin{opts: opts, base: base}, nil
}

func (j *Jellyfin) Name() string { return JellyfinName }

// Notify checks the server and the API key for a test event, and otherwise does nothing.
func (j *Jellyfin) Notify(ctx context.Context, ev Event) error {
	if ev.Kind != KindTest {
		return nil
	}
	// Any call that needs authentication would do.
	return j.call(ctx, http.MethodGet, "System/Info", nil)
}

type jellyfinUpdate struct {
	Path       string `json:"Path"`
	UpdateType string `json:"UpdateType"`
}

// UpdateLibrary reports the given series directories as changed, or starts a scan of every
// library when the list is empty. Jellyfin only queues the report and looks once the
// directory has been quiet for a while, so success means it heard, not that it's done.
func (j *Jellyfin) UpdateLibrary(ctx context.Context, dirs []string) error {
	if len(dirs) == 0 {
		if err := j.call(ctx, http.MethodPost, "Library/Refresh", nil); err != nil {
			return err
		}
		log.Info("jellyfin library scan requested")
		return nil
	}
	updates := make([]jellyfinUpdate, len(dirs))
	paths := make([]string, len(dirs))
	for i, d := range dirs {
		p := remapDir(d, j.opts.LocalTVDir, j.opts.JellyfinTVDir)
		paths[i] = strings.TrimRight(p, `/\`)
		// Jellyfin looks at what's on disk whatever the type says, so one covers files that
		// arrived and files that went.
		updates[i] = jellyfinUpdate{Path: paths[i], UpdateType: "Modified"}
	}
	if err := j.call(ctx, http.MethodPost, "Library/Media/Updated", map[string]any{"Updates": updates}); err != nil {
		return err
	}
	log.Info("jellyfin library update requested", "directories", strings.Join(paths, ", "))
	return nil
}

// call makes one API request, discarding whatever a successful one answers.
func (j *Jellyfin) call(ctx context.Context, method, path string, body any) error {
	ctx, cancel := context.WithTimeout(ctx, jellyfinCallTimeout)
	defer cancel()
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, j.base.JoinPath(path).String(), r)
	if err != nil {
		return fmt.Errorf("jellyfin: %w", err)
	}
	// The one form of authentication that servers with legacy authorization off accept.
	req.Header.Set("Authorization", `MediaBrowser Token="`+url.QueryEscape(j.opts.APIKey)+`"`)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	log.Trace("jellyfin request", "method", method, "path", path)
	resp, err := j.opts.Client.Do(req)
	if err != nil {
		return fmt.Errorf("jellyfin: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("jellyfin: %s: %s (check notifiers.jellyfin.api_key)", path, resp.Status)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return fmt.Errorf("jellyfin: %s: redirected to %s (set notifiers.jellyfin.url to the server's own address)",
			path, resp.Header.Get("Location"))
	case resp.StatusCode >= 300:
		return fmt.Errorf("jellyfin: %s: %s", path, resp.Status)
	}
	return nil
}
