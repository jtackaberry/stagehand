package library

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
)

// Fetching a series can take a provider a dozen requests, and several operations close
// together want the same one: adding a series and checking candidates for it, or switching a
// series' provider back and forth. So every fetch is kept in the store, and operations that
// don't need the very latest take a recent copy instead of asking again.

const (
	// DefaultCacheTTL is how old a cached series can be and still stand in for a fetch, for
	// operations that don't insist on asking. Long enough that a burst of activity on one series
	// asks each provider once, short enough that nothing a user does shows day-old data.
	DefaultCacheTTL = 4 * time.Hour
	// DefaultCacheMaxStale is how old a cached series can be and still stand in for a provider
	// that's failing. Its episode list is likely still nearly right, and nearly right beats
	// dropping the provider's descriptions and ids until it recovers. It's also how long an
	// entry nobody refreshes is kept.
	DefaultCacheMaxStale = 7 * 24 * time.Hour
)

// cacheFormat names the encoding of cached series: gzipped JSON of provider.Series. Bump it
// whenever provider.Series changes in a way old entries would decode wrongly, and they'll read
// as misses.
const cacheFormat = 1

// freshness says whether a fetch may be answered from the cache.
type freshness int

const (
	// recentWillDo accepts a cached copy younger than the TTL.
	recentWillDo freshness = iota
	// mustAsk always asks the provider. An explicit refresh means "go and look".
	mustAsk
)

// cached returns the cached copy of a series and its age, or ok false when there's no usable
// one. A copy that can't be read counts as none: it's only a cache.
func (l *Library) cached(ctx context.Context, providerName, id, ordering string) (*provider.Series, time.Duration, bool) {
	e, ok, err := l.store.CachedSeries(ctx, providerName, id, ordering)
	if err != nil {
		log.Warn("reading the provider cache failed", "provider", providerName, "id", id, "error", err)
		return nil, 0, false
	}
	if !ok {
		return nil, 0, false
	}
	if e.Format != cacheFormat {
		log.Debug("cached series in an old format, ignored", "provider", providerName, "id", id, "format", e.Format)
		return nil, 0, false
	}
	s, err := decodeSeries(e.Data)
	if err != nil {
		log.Warn("cached series unreadable, ignored", "provider", providerName, "id", id, "error", err)
		return nil, 0, false
	}
	return s, l.opts.Now().Sub(e.FetchedAt), true
}

// remember stores a freshly fetched series. Failing to is logged and otherwise ignored, since
// the fetch itself succeeded.
func (l *Library) remember(ctx context.Context, providerName, id, ordering string, s *provider.Series) {
	data, err := encodeSeries(s)
	if err == nil {
		err = l.store.CacheSeries(ctx, providerName, id, ordering,
			store.CacheEntry{Format: cacheFormat, FetchedAt: l.opts.Now(), Data: data})
	}
	if err != nil {
		log.Warn("caching a fetched series failed", "provider", providerName, "id", id, "error", err)
	}
}

func encodeSeries(s *provider.Series) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(s); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeSeries(data []byte) (*provider.Series, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	var s provider.Series
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("decoding cached series: %w", err)
	}
	return &s, nil
}
