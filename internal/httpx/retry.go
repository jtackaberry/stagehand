package httpx

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"go.urandom.ca/stagehand/internal/log"
)

// retryBaseDelay is the first backoff interval, doubled per attempt and capped.
const (
	retryBaseDelay = 500 * time.Millisecond
	retryMaxDelay  = 10 * time.Second
)

// retrier repeats a request that failed in a way worth repeating.
type retrier struct {
	next     http.RoundTripper
	attempts int
	timeout  time.Duration
	// streaming limits the timeout to the wait for response headers. See Options.Streaming.
	streaming bool
}

func (r *retrier) RoundTrip(req *http.Request) (*http.Response, error) {
	var lastErr error
	for attempt := 1; ; attempt++ {
		resp, err := r.attempt(req)
		if !worthRetrying(req.Context(), resp, err) || attempt >= r.attempts {
			return resp, err
		}
		lastErr = err

		delay := retryDelay(resp, attempt)
		if resp != nil {
			// The body has to be drained and closed or the connection cannot be reused, which
			// turns a retry storm into a socket leak.
			// Bounded, because a streaming attempt's timeout no longer covers the body, and an
			// error page that never ends would otherwise hang here. A body bigger than the
			// bound just costs the connection.
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			log.Debug("retrying request", "url", req.URL.String(),
				"status", resp.StatusCode, "attempt", attempt, "in", delay)
		} else {
			log.Debug("retrying request", "url", req.URL.String(),
				"error", lastErr, "attempt", attempt, "in", delay)
		}

		select {
		case <-time.After(delay):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
}

// attempt makes one try, bounded by its own timeout.
//
// The request is cloned per attempt and its body rewound, because a body is a stream that the
// previous attempt has already consumed.
func (r *retrier) attempt(req *http.Request) (*http.Response, error) {
	var ctx context.Context
	var cancel context.CancelFunc
	var timer *time.Timer
	timedOut := fmt.Errorf("no response within %v: %w", r.timeout, context.DeadlineExceeded)
	if r.streaming {
		var cancelCause context.CancelCauseFunc
		ctx, cancelCause = context.WithCancelCause(req.Context())
		cancel = func() { cancelCause(context.Canceled) }
		timer = time.AfterFunc(r.timeout, func() { cancelCause(timedOut) })
	} else {
		ctx, cancel = context.WithTimeout(req.Context(), r.timeout)
	}

	clone := req.Clone(ctx)
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			cancel()
			return nil, err
		}
		clone.Body = body
	}

	resp, err := r.next.RoundTrip(clone)
	// The timer has to be stopped before the body is handed on. If it fired first, even by a
	// hair, the context is already gone and the body unreadable, so that's a timeout too.
	if timer != nil && !timer.Stop() {
		if resp != nil {
			resp.Body.Close()
		}
		cancel()
		return nil, timedOut
	}
	if err != nil {
		cancel()
		return nil, err
	}
	// The response body is still being read after RoundTrip returns, so the context has to
	// outlive this function. Closing the body is what releases it.
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// worthRetrying reports whether another attempt could plausibly do better.
//
// A 429 or a 5xx is a statement about right now. Every other 4xx is a statement about the
// request, and repeating it would only ask a question that has already been answered.
//
// A caller that has given up is final. That's judged from the caller's own context, not from
// the error: an attempt that ran out of its own timeout also reports context.DeadlineExceeded,
// and that one is a slow server, which is exactly what the next attempt is for.
func worthRetrying(ctx context.Context, resp *http.Response, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		return true
	}
	return resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
}

// retryDelay honours Retry-After when the server sent one, and otherwise backs off.
func retryDelay(resp *http.Response, attempt int) time.Duration {
	if resp != nil {
		if after, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
			if after > retryMaxDelay {
				return retryMaxDelay
			}
			return after
		}
	}

	delay := retryBaseDelay << (attempt - 1)
	if delay > retryMaxDelay {
		delay = retryMaxDelay
	}
	// Jittered so that several clients meeting the same limit do not come back in step.
	return delay/2 + time.Duration(rand.Int64N(int64(delay/2)+1))
}

// parseRetryAfter reads both forms the header is allowed to take: a number of seconds, or a
// date to wait until.
func parseRetryAfter(value string) (time.Duration, bool) {
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	if when, err := http.ParseTime(value); err == nil {
		if until := time.Until(when); until > 0 {
			return until, true
		}
		// A date already past means go now rather than never.
		return 0, true
	}
	return 0, false
}

// cancelOnClose releases an attempt's context when its body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}
