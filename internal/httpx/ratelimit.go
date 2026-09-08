package httpx

import (
	"net/http"
	"sync"

	"golang.org/x/time/rate"
)

// limiter throttles requests per host.
//
// Per host rather than globally, because the limits belong to whoever is being called: being
// polite to TVmaze is no reason to slow down TheTVDB.
type limiter struct {
	next  http.RoundTripper
	rates map[string]Rate

	mu    sync.Mutex
	hosts map[string]*rate.Limiter
}

func newLimiter(next http.RoundTripper, rates map[string]Rate) *limiter {
	return &limiter{next: next, rates: rates, hosts: map[string]*rate.Limiter{}}
}

func (l *limiter) RoundTrip(req *http.Request) (*http.Response, error) {
	// Wait returns as soon as the context is done, so a cancelled request does not sit in the
	// queue waiting for a token it will never use.
	if err := l.forHost(req.URL.Hostname()).Wait(req.Context()); err != nil {
		return nil, err
	}
	return l.next.RoundTrip(req)
}

// forHost returns the limiter for a host, creating it on first use.
func (l *limiter) forHost(host string) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()

	if existing, ok := l.hosts[host]; ok {
		return existing
	}
	limit, ok := l.rates[host]
	if !ok {
		limit = DefaultRate
	}
	if limit.Burst < 1 {
		limit.Burst = 1
	}
	created := rate.NewLimiter(rate.Every(limit.Every), limit.Burst)
	l.hosts[host] = created
	return created
}
