// Package httpx builds the HTTP clients this program makes outbound requests with.
//
// Every client is an ordinary *http.Client. What this package supplies is the transport chain
// underneath: an optional on-disk response cache, retries that respect Retry-After, and a
// per-host rate limit. Nothing here knows about configuration -- callers translate their own
// settings into Options -- so a client for a different purpose is just a different Options.
package httpx

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/adrg/xdg"

	"go.urandom.ca/stagehand/internal/log"
)

// Rate is how often a host may be called.
type Rate struct {
	// Every is the interval between permitted requests.
	Every time.Duration
	// Burst is how many may be issued back to back before the interval applies.
	Burst int
}

// Defaults for anything a caller leaves unset.
//
// The rate is deliberately cautious. TVmaze publishes *at least* twenty requests per ten
// seconds and TheTVDB publishes nothing at all, so this sits under the only published figure
// with room to spare and applies the same restraint to hosts that never said. Seventeen per ten
// seconds rather than twenty: a limit stated as a minimum is not a target to sit exactly on.
var (
	DefaultRate    = Rate{Every: 700 * time.Millisecond, Burst: 3}
	DefaultTimeout = 30 * time.Second
	DefaultRetries = 3
)

// Options describe a client.
type Options struct {
	// UserAgent identifies this program to the services it calls. TVmaze asks for something
	// descriptive, and it is the courtesy that makes a rate limit negotiable.
	UserAgent string

	// Proxy routes requests through the given proxy. When nil the environment is consulted,
	// as Go's own default transport does, so a container that sets HTTPS_PROXY still works.
	Proxy *url.URL

	// BindAddress is the local address to dial from, empty for whichever the OS picks.
	//
	// Resolving what this should be is the caller's job: the configuration has both a global
	// bind address and a per-purpose override that can disable it, and that is a question
	// about configuration rather than about HTTP.
	BindAddress string

	// CacheDir enables the read-through response cache and says where it lives. Empty
	// disables caching, which is what anything moving real payloads wants.
	CacheDir string

	// Rates gives per-host limits, keyed by hostname. Hosts not named here get DefaultRate.
	Rates map[string]Rate

	// Timeout bounds a single attempt rather than the whole operation, because a retry is a
	// new attempt and should get the full allowance.
	Timeout time.Duration

	// MaxAttempts counts the first try, so 1 disables retrying.
	MaxAttempts int

	// Streaming limits Timeout to the wait for response headers, for bodies that take as long
	// as a multi-gigabyte download takes. The caller is then responsible for noticing a body
	// that stalls.
	Streaming bool
}

// DefaultCacheDir is where the development response cache lives.
//
// It is a constant rather than a setting. The cache exists to keep iteration off the live APIs,
// it is safe to delete at any time, and invalidating it means deleting files -- which is also
// why it has no expiry.
func DefaultCacheDir() string {
	return filepath.Join(xdg.CacheHome, "stagehand", "httpcache")
}

// New builds a client.
//
// The chain, from the caller inwards, is: user agent, cache, retry, rate limit, transport.
//
// The cache sits outside the rate limiter so that a cached response costs no quota, which is
// most of the reason to have a cache while developing against someone else's API. The rate
// limiter sits inside the retry loop so that every attempt that actually reaches the network
// takes a token, rather than a burst of retries slipping past the limit.
func New(opts Options) (*http.Client, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if opts.BindAddress != "" {
		local, err := net.ResolveTCPAddr("tcp", net.JoinHostPort(opts.BindAddress, "0"))
		if err != nil {
			return nil, fmt.Errorf("httpx: cannot bind to %q: %w", opts.BindAddress, err)
		}
		dialer.LocalAddr = local
		log.Debug("outbound requests bound to a local address", "address", opts.BindAddress)
	}

	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		Proxy:                 http.ProxyFromEnvironment,
	}
	if opts.Proxy != nil {
		transport.Proxy = http.ProxyURL(opts.Proxy)
		log.Debug("outbound requests routed through a proxy", "host", opts.Proxy.Host)
	}

	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = DefaultRetries
	}

	var chain http.RoundTripper = transport
	chain = newLimiter(chain, opts.Rates)
	chain = &retrier{next: chain, attempts: opts.MaxAttempts, timeout: opts.Timeout, streaming: opts.Streaming}
	if opts.CacheDir != "" {
		chain = &cache{next: chain, dir: opts.CacheDir}
		log.Debug("response cache enabled", "dir", opts.CacheDir)
	}
	if opts.UserAgent != "" {
		chain = &agent{next: chain, userAgent: opts.UserAgent}
	}

	// No Client.Timeout: it bounds the whole chain including every retry and the waiting a
	// rate limit imposes, so a client that retries would fail long before it had finished
	// trying. The per-attempt bound lives in the retrier instead.
	return &http.Client{Transport: chain}, nil
}

// agent sets the User-Agent unless the caller already chose one.
type agent struct {
	next      http.RoundTripper
	userAgent string
}

func (a *agent) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") == "" {
		// Cloned rather than assigned: a RoundTripper must not modify the request it is given.
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", a.userAgent)
	}
	return a.next.RoundTrip(req)
}
