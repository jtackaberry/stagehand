package httpx

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A 429 has to be retried rather than treated as fatal, and the server's own Retry-After has to
// be what decides the wait. Getting this wrong means either giving up on a request the service
// invited us to repeat, or ignoring the one instruction it gave us about when.
func TestRetriesAfterTooManyRequests(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	client, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	resp := get(t, client, server.URL+"/x")
	elapsed := time.Since(start)

	if got := body(t, resp); got != "ok" {
		t.Errorf("body = %q, want ok", got)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("the server saw %d requests, want 2", got)
	}
	// The header asked for a second. Backoff alone would have waited a fraction of that, so a
	// wait this long is evidence the header was read rather than ignored.
	if elapsed < time.Second {
		t.Errorf("retried after %v, want at least the 1s the server asked for", elapsed)
	}
}

func TestRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   int64
		why    string
	}{
		{"server error", http.StatusInternalServerError, 3, "a 5xx is about right now, so try again"},
		{"too many requests", http.StatusTooManyRequests, 3, "explicitly an invitation to retry"},
		{"not found", http.StatusNotFound, 1, "a 404 is an answer, not a failure"},
		{"unauthorized", http.StatusUnauthorized, 1, "retrying will not make credentials work"},
		{"bad request", http.StatusBadRequest, 1, "the request itself is wrong"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
			}))
			defer server.Close()

			// Retry-After keeps the backoff from making this slow.
			client, err := New(Options{MaxAttempts: 3})
			if err != nil {
				t.Fatal(err)
			}
			resp := get(t, client, server.URL+"/x")
			resp.Body.Close()

			if got := calls.Load(); got != tc.want {
				t.Errorf("the server saw %d requests, want %d (%s)", got, tc.want, tc.why)
			}
			if resp.StatusCode != tc.status {
				t.Errorf("status = %d, want the server's %d", resp.StatusCode, tc.status)
			}
		})
	}
}

// Retries have to stop, and the caller has to receive the last response rather than an error
// that hides what the server said.
func TestRetriesAreBounded(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client, err := New(Options{MaxAttempts: 2})
	if err != nil {
		t.Fatal(err)
	}
	resp := get(t, client, server.URL+"/x")
	resp.Body.Close()

	if got := calls.Load(); got != 2 {
		t.Errorf("the server saw %d requests, want exactly the 2 attempts allowed", got)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want the server's 503 rather than a synthesised error", resp.StatusCode)
	}
}

// An attempt that runs out of its own timeout is a slow server, which is what retrying is for.
// Its error wraps context.DeadlineExceeded, the same as a caller's expired deadline, so this
// pins down which of the two stops retrying.
func TestRetriesAfterAttemptTimeout(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%v", streaming), func(t *testing.T) {
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					select {
					case <-time.After(time.Second):
					case <-r.Context().Done():
					}
					return
				}
				fmt.Fprint(w, "ok")
			}))
			defer server.Close()

			client, err := New(Options{Timeout: 100 * time.Millisecond, MaxAttempts: 3, Streaming: streaming})
			if err != nil {
				t.Fatal(err)
			}
			if got := body(t, get(t, client, server.URL)); got != "ok" {
				t.Errorf("body = %q, want ok", got)
			}
			if got := calls.Load(); got != 2 {
				t.Errorf("the server saw %d requests, want 2: a timed-out attempt wasn't retried", got)
			}
		})
	}

	t.Run("caller deadline", func(t *testing.T) {
		var calls atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			<-r.Context().Done()
		}))
		defer server.Close()

		client, err := New(Options{Timeout: time.Second, MaxAttempts: 3})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			t.Fatal("request succeeded, want the caller's deadline")
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("the server saw %d requests, want 1: the caller's deadline was retried", got)
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()
	if got, ok := parseRetryAfter("5"); !ok || got != 5*time.Second {
		t.Errorf("seconds form: got %v, %v", got, ok)
	}
	if _, ok := parseRetryAfter(""); ok {
		t.Error("an absent header should not produce a delay")
	}
	if _, ok := parseRetryAfter("soon"); ok {
		t.Error("an unparseable header should not produce a delay")
	}
	if _, ok := parseRetryAfter("-3"); ok {
		t.Error("a negative delay should be rejected")
	}
	// The date form, which some services use instead of seconds.
	future := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	if got, ok := parseRetryAfter(future); !ok || got <= 0 || got > 31*time.Second {
		t.Errorf("date form: got %v, %v", got, ok)
	}
	// A date in the past means go now, not never.
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	if got, ok := parseRetryAfter(past); !ok || got != 0 {
		t.Errorf("past date: got %v, %v, want 0 and usable", got, ok)
	}
}

// Every attempt that reaches the network has to take a token, or a run of retries slips past
// the limit that exists to keep us welcome.
func TestRetriesRespectTheRateLimit(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client, err := New(Options{
		MaxAttempts: 3,
		Rates:       map[string]Rate{"127.0.0.1": {Every: 200 * time.Millisecond, Burst: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	resp := get(t, client, server.URL+"/x")
	resp.Body.Close()
	elapsed := time.Since(start)

	if got := calls.Load(); got != 3 {
		t.Fatalf("the server saw %d requests, want 3", got)
	}
	// One token is ready immediately, so the two retries wait 200ms each.
	if elapsed < 400*time.Millisecond {
		t.Errorf("three attempts took %v, want at least 400ms: retries bypassed the limiter", elapsed)
	}
}

// A download takes longer than any sensible request timeout. Streaming bounds only the wait for
// headers, so a body still arriving after the timeout is read to the end.
func TestStreamingOutlivesTheTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for range 3 {
			time.Sleep(50 * time.Millisecond)
			fmt.Fprint(w, "x")
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()

	for _, streaming := range []bool{false, true} {
		client, err := New(Options{Timeout: 75 * time.Millisecond, Streaming: streaming})
		if err != nil {
			t.Fatal(err)
		}
		resp := get(t, client, server.URL)
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		if streaming && err != nil {
			t.Errorf("streaming body failed: %v", err)
		}
		if !streaming && err == nil {
			t.Error("a body outlasting the timeout was read without streaming, so this test proves nothing")
		}
	}
}
