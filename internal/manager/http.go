package manager

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/httpx"
	"go.urandom.ca/stagehand/internal/media/probes"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// purpose says what an HTTP client is for, which decides its bind address, retries and caching.
type purpose int

const (
	purposeProviders purpose = iota
	purposeSearch
	purposeDownload
)

// client builds an HTTP client for one purpose. Every client shares the user agent and proxy.
func (m *Manager) client(cfg config.Root, p purpose) (*http.Client, error) {
	opts := httpx.Options{UserAgent: m.opts.UserAgent}
	if cfg.Misc.Proxy.Use && cfg.Misc.Proxy.Host != "" {
		proxy := &url.URL{Scheme: "http", Host: cfg.Misc.Proxy.Host}
		if cfg.Misc.Proxy.Port != "" {
			proxy.Host = cfg.Misc.Proxy.Host + ":" + cfg.Misc.Proxy.Port
		}
		if cfg.Misc.Proxy.Username != "" {
			proxy.User = url.UserPassword(cfg.Misc.Proxy.Username, cfg.Misc.Proxy.Password)
		}
		opts.Proxy = proxy
	}
	if m.opts.HTTPCache && p != purposeDownload {
		opts.CacheDir = httpx.DefaultCacheDir()
	}
	switch p {
	case purposeProviders:
		opts.BindAddress = cfg.Misc.BindAddress
	case purposeSearch:
		opts.BindAddress = searchBindAddress(cfg)
		// Retries count the attempts after the first.
		opts.MaxAttempts = cfg.Searchers.Easynews.Retries + 1
	case purposeDownload:
		// Downloads go out from the search bind address, since they go to the same service
		// the search found them on. The response cache can't hold gigabytes and isn't meant
		// to, so it's never used here.
		opts.BindAddress = searchBindAddress(cfg)
		opts.Streaming = true
		opts.Timeout = time.Minute
	}
	return httpx.New(opts)
}

// searchBindAddress resolves the address search traffic is sent from. The searcher setting
// overrides the global one, and "*" means not to bind at all, for when the global bind address
// exists to route other traffic somewhere searching shouldn't go.
func searchBindAddress(cfg config.Root) string {
	switch cfg.Searchers.BindAddress {
	case "":
		return cfg.Misc.BindAddress
	case "*":
		return ""
	default:
		return cfg.Searchers.BindAddress
	}
}

// newDownloader builds the downloader with the HTTP retriever.
func (m *Manager) newDownloader(ctx context.Context, st store.Store) (*download.Downloader, error) {
	client, err := m.client(m.config(ctx), purposeDownload)
	if err != nil {
		return nil, err
	}
	creds := func(c *tv.Candidate) (string, string) {
		// Credentials are looked up per download, never stored with the candidate, so a
		// changed password applies to the next download.
		cfg := m.config(context.Background())
		if c.Searcher == search.EasynewsName {
			return cfg.Searchers.Easynews.Username, cfg.Searchers.Easynews.Password
		}
		return "", ""
	}
	return download.New(download.Options{
		Store:      st,
		Retrievers: []retrieve.Retriever{retrieve.NewHTTP(client, creds)},
		Probes:     probes.All(),
		Config:     m.config,
		Search:     m.searchForDownload,
	}), nil
}
