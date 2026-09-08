package httpx

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// counted wraps a handler and records how many requests reached it, which is the only way to
// tell a cache hit from a fast miss.
func counted(handler http.HandlerFunc) (http.Handler, *atomic.Int64) {
	var hits atomic.Int64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler(w, r)
	}), &hits
}

func get(t *testing.T, client *http.Client, url string) *http.Response {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	return string(out)
}

// A cached response must be returned intact: status, headers and body all survive the trip
// through disk, because a provider client reads all three.
func TestCacheServesRepeatRequests(t *testing.T) {
	handler, hits := counted(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Custom", "kept")
		fmt.Fprint(w, `{"series":"example"}`)
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	client, err := New(Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	first := get(t, client, server.URL+"/series/1")
	if got := body(t, first); got != `{"series":"example"}` {
		t.Fatalf("first body = %q", got)
	}

	second := get(t, client, server.URL+"/series/1")
	if got := body(t, second); got != `{"series":"example"}` {
		t.Errorf("cached body = %q, want the same as the first", got)
	}
	if got := second.StatusCode; got != http.StatusOK {
		t.Errorf("cached status = %d, want 200", got)
	}
	if got := second.Header.Get("X-Custom"); got != "kept" {
		t.Errorf("cached X-Custom = %q, want kept", got)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("the server saw %d requests, want 1", got)
	}

	// A different URL is a different question.
	get(t, client, server.URL+"/series/2").Body.Close()
	if got := hits.Load(); got != 2 {
		t.Errorf("the server saw %d requests after a new URL, want 2", got)
	}
}

// The cache sits outside the rate limiter so that a cached response costs no quota. This is the
// whole reason to order the chain that way, so it is worth pinning: with the limiter outside,
// the second request would wait for a token that is an hour away.
func TestCacheHitDoesNotConsumeRateQuota(t *testing.T) {
	handler, _ := counted(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	client, err := New(Options{
		CacheDir: t.TempDir(),
		// One token, then nothing for an hour.
		Rates: map[string]Rate{"127.0.0.1": {Every: time.Hour, Burst: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}

	get(t, client, server.URL+"/x").Body.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		get(t, client, server.URL+"/x").Body.Close()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a cached response waited on the rate limiter, so the chain is ordered wrongly")
	}
}

// Logging in is a POST, and it is the first thing a client does, so it has to be cached or
// developing against the API means asking for a fresh token every single run.
func TestLoginIsCached(t *testing.T) {
	var issued atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"token":"t%d"}`, issued.Add(1))
	}))
	defer server.Close()

	client, err := New(Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	first, second := login(t, client, server.URL, false), login(t, client, server.URL, false)
	if first != second {
		t.Errorf("two logins returned %s and %s, want the second served from cache", first, second)
	}
	if got := issued.Load(); got != 1 {
		t.Errorf("the server issued %d tokens, want 1", got)
	}
}

// Caching a credential is only safe if the client can get past its own cache, because a stored
// token expires. Without this, a 401 would send the client to log in again, hand it the same
// dead token, and leave it stuck there.
func TestRefreshRequestReplacesACachedEntry(t *testing.T) {
	var issued atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"token":"t%d"}`, issued.Add(1))
	}))
	defer server.Close()

	client, err := New(Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	stale := login(t, client, server.URL, false)
	fresh := login(t, client, server.URL, true)
	if fresh == stale {
		t.Fatalf("a no-cache login returned the stored %s, so there is no way past the cache", stale)
	}

	// And the entry must have been replaced, not merely bypassed, or the next ordinary login
	// would go back to serving the expired token.
	if got := login(t, client, server.URL, false); got != fresh {
		t.Errorf("the next login returned %s, want the refreshed %s", got, fresh)
	}
	if got := issued.Load(); got != 2 {
		t.Errorf("the server issued %d tokens, want 2", got)
	}
}

// login posts to the token endpoint, optionally asking to bypass the cache.
func login(t *testing.T, client *http.Client, base string, refresh bool) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/login", strings.NewReader(`{"apikey":"k"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if refresh {
		req.Header.Set("Cache-Control", "no-cache")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST login: %v", err)
	}
	return body(t, resp)
}

// Caching a transient failure would make it permanent, which is the opposite of useful.
func TestTransientFailuresAreNotCached(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "boom")
			return
		}
		fmt.Fprint(w, "recovered")
	}))
	defer server.Close()

	// One attempt, so the 500 reaches the caller and can be checked for.
	client, err := New(Options{CacheDir: t.TempDir(), MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}

	first := get(t, client, server.URL+"/x")
	if first.StatusCode != http.StatusInternalServerError {
		t.Fatalf("first status = %d, want 500", first.StatusCode)
	}
	first.Body.Close()

	if got := body(t, get(t, client, server.URL+"/x")); got != "recovered" {
		t.Errorf("second response = %q, want recovered rather than a cached failure", got)
	}
}

// A 404 is a real answer that a provider client has to handle, so it is worth keeping.
func TestNotFoundIsCached(t *testing.T) {
	handler, hits := counted(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	client, err := New(Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		resp := get(t, client, server.URL+"/missing")
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("status = %d, want 404", resp.StatusCode)
		}
		resp.Body.Close()
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("the server saw %d requests, want 1", got)
	}
}
