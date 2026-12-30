package retrieve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/tv"
)

// HTTPName is the HTTP retriever's name, which candidates name in their Retriever field.
const HTTPName = "http"

// VerifyFrom is how much of a file must arrive before verification starts. Matroska puts what
// verification needs in its first few KiB, and a faststart MP4 a little further in.
const VerifyFrom = 512 << 10

// Credentials returns the login for a candidate's URL, or empty strings for none. They're
// looked up when needed rather than stored in the candidate's payload, so the database never
// holds a password.
type Credentials func(c *tv.Candidate) (username, password string)

// HTTP fetches candidates whose payload is {"url": "..."}.
type HTTP struct {
	client *http.Client
	creds  Credentials
	// tick is how often progress is reported and verification polled. stall is how long the
	// body may deliver nothing before the attempt is abandoned.
	tick, stall time.Duration
	// attempts is how many tries in a row may fail without the file growing before the
	// retrieval gives up and leaves the rest for a later one.
	attempts int
}

// NewHTTP builds the retriever. The client should be built with httpx's Streaming option, so
// its timeout doesn't cut a long download short. creds may be nil.
func NewHTTP(client *http.Client, creds Credentials) *HTTP {
	return &HTTP{client: client, creds: creds, tick: time.Second, stall: 2 * time.Minute, attempts: 3}
}

// Name implements Retriever.
func (h *HTTP) Name() string { return HTTPName }

// Accepts implements Retriever.
func (h *HTTP) Accepts(c *tv.Candidate) bool {
	if c.Retriever != HTTPName {
		return false
	}
	_, err := payloadURL(c)
	return err == nil
}

func payloadURL(c *tv.Candidate) (*url.URL, error) {
	var p struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(c.Payload, &p); err != nil {
		return nil, fmt.Errorf("candidate %d payload: %w", c.ID, err)
	}
	u, err := url.Parse(p.URL)
	if err != nil {
		return nil, fmt.Errorf("candidate %d url: %w", c.ID, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("candidate %d url %q isn't http", c.ID, p.URL)
	}
	return u, nil
}

// Retrieve implements Retriever.
//
// A body that breaks off is resumed at once, as long as each try gets the file further than
// it has been. Only a run of tries that don't hands the failure back. Further than it has
// been, not merely further than the try began, or a server that keeps restarting from zero
// and breaking off would be retried forever.
func (h *HTTP) Retrieve(ctx context.Context, req Request) error {
	u, err := payloadURL(req.Candidate)
	if err != nil {
		return fmt.Errorf("%w: %w", tv.ErrCandidateRejected, err)
	}
	best, err := req.Dest.Size()
	if err != nil {
		return err
	}
	failures := 0
	for {
		err := h.attempt(ctx, req, u)
		if err == nil {
			return finish(ctx, req)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, tv.ErrCandidateRejected) || errors.Is(err, tv.ErrRetrieverUnusable) {
			return err
		}
		if size, serr := req.Dest.Size(); serr == nil && size > best {
			best, failures = size, 0
		} else {
			failures++
		}
		if failures >= h.attempts {
			return err
		}
		log.Debug("download interrupted, resuming", "candidate_id", req.Candidate.ID, "error", err)
	}
}

// finish runs verification on the complete file.
func finish(ctx context.Context, req Request) error {
	if req.Verify == nil {
		return nil
	}
	size, err := req.Dest.Size()
	if err != nil {
		return err
	}
	err = verifyPartial(ctx, req, media.NewTruncated(req.Dest, size, size))
	if errors.Is(err, media.ErrNeedMoreData) {
		// There's no more to come, so a verifier still asking for it has nothing to go on.
		return &media.Rejection{Gate: media.GateContainer, Reason: "nothing to verify in the complete file"}
	}
	return err
}

// attempt makes one request and copies its body into the sink. A nil error means the file is
// complete.
func (h *HTTP) attempt(ctx context.Context, req Request, u *url.URL) error {
	offset, err := req.Dest.Size()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	if offset > 0 {
		hreq.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	if h.creds != nil {
		if user, pass := h.creds(req.Candidate); user != "" {
			hreq.SetBasicAuth(user, pass)
		}
	}
	resp, err := h.client.Do(hreq)
	if err != nil {
		if unreachable(err) {
			return fmt.Errorf("%w: %w", tv.ErrRetrieverUnusable, err)
		}
		return err
	}
	defer resp.Body.Close()

	var total int64
	switch resp.StatusCode {
	case http.StatusPartialContent:
		start, size, ok := contentRange(resp.Header.Get("Content-Range"))
		if !ok || start != offset {
			// Writing it at our offset would corrupt the file. Start again from nothing.
			if err := req.Dest.Truncate(0); err != nil {
				return err
			}
			return fmt.Errorf("asked for bytes from %d, got range %q", offset, resp.Header.Get("Content-Range"))
		}
		total = size
	case http.StatusOK:
		if offset > 0 {
			// The server ignored the range and is sending the whole file. Writing it over a
			// longer partial would leave the old tail past the new end.
			log.Debug("server ignored the range request, restarting", "candidate_id", req.Candidate.ID, "had", offset)
			if err := req.Dest.Truncate(0); err != nil {
				return err
			}
			offset = 0
		}
		total = max(resp.ContentLength, 0)
	case http.StatusRequestedRangeNotSatisfiable:
		// Asking for bytes past the end is how a resume finds out the file was already
		// complete.
		if _, size, ok := contentRange(resp.Header.Get("Content-Range")); ok && size > 0 && size == offset {
			return nil
		}
		if err := req.Dest.Truncate(0); err != nil {
			return err
		}
		return fmt.Errorf("range from %d refused (%s), restarting", offset, resp.Header.Get("Content-Range"))
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: %s", tv.ErrRetrieverUnusable, resp.Status)
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return fmt.Errorf("download: %s", resp.Status)
	default:
		// Any other 4xx is the server's answer about this file, and asking again won't
		// change it: 404 and 410 for an expired posting, most commonly.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return fmt.Errorf("%w: %s", tv.ErrCandidateRejected, resp.Status)
		}
		return fmt.Errorf("download: %s", resp.Status)
	}
	return h.copy(ctx, cancel, req, resp.Body, offset, total)
}

// copy streams body into the sink from offset, while a ticker reports progress, polls
// verification and watches for a stall. Either of the last two cancels the request.
func (h *HTTP) copy(ctx context.Context, cancel context.CancelFunc, req Request, body io.Reader, offset, total int64) error {
	var pos atomic.Int64
	pos.Store(offset)
	var abort error
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Go(func() {
		abort = h.watch(ctx, req, &pos, total, done)
		if abort != nil {
			cancel()
		}
	})

	buf := make([]byte, 1<<20)
	var err error
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if _, werr := req.Dest.WriteAt(buf[:n], pos.Load()); werr != nil {
				err = fmt.Errorf("writing download: %w", werr)
				break
			}
			pos.Add(int64(n))
			if total > 0 && pos.Load() > total {
				err = fmt.Errorf("body ran past the %d bytes the server announced", total)
				break
			}
		}
		if rerr == io.EOF {
			if total > 0 && pos.Load() < total {
				err = fmt.Errorf("body ended at %d of %d bytes", pos.Load(), total)
			}
			break
		}
		if rerr != nil {
			err = rerr
			break
		}
	}
	close(done)
	wg.Wait()
	if abort != nil {
		return abort
	}
	return err
}

// watch runs beside the copy until done. It returns an error that should stop the download.
func (h *HTTP) watch(ctx context.Context, req Request, pos *atomic.Int64, total int64, done <-chan struct{}) error {
	ticker := time.NewTicker(h.tick)
	defer ticker.Stop()
	last, lastAt := pos.Load(), time.Now()
	var rate float64
	verifying := req.Verify != nil
	for {
		select {
		case <-done:
			if req.Progress != nil {
				req.Progress(Progress{Position: pos.Load(), Total: total, Rate: int64(rate)})
			}
			return nil
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			p := pos.Load()
			// An exponential average, so the rate settles quickly but one slow second doesn't
			// swing it.
			sample := float64(p-last) / now.Sub(lastAt).Seconds()
			if rate == 0 {
				rate = sample
			} else {
				rate = 0.3*sample + 0.7*rate
			}
			if p > last {
				last, lastAt = p, now
			} else if now.Sub(lastAt) >= h.stall {
				return fmt.Errorf("download stalled at %d bytes for %v", p, h.stall)
			}
			if req.Progress != nil {
				req.Progress(Progress{Position: p, Total: total, Rate: int64(rate)})
			}
			if verifying && p >= VerifyFrom {
				// The total only matters to verification as "more is coming", so an unknown
				// one is anything past what's here.
				expected := max(total, p+1)
				err := verifyPartial(ctx, req, media.NewTruncated(req.Dest, p, expected))
				switch {
				case err == nil:
					verifying = false
				case errors.Is(err, media.ErrNeedMoreData):
				default:
					log.Debug("verification aborted the download", "candidate_id", req.Candidate.ID, "at", p, "error", err)
					return err
				}
			}
		}
	}
}

// verifyPartial verifies what has arrived so far, or the whole file, turning a panic into a
// rejection of the file.
//
// Verifying runs the media parsers over bytes from a stranger. While the download runs that's
// on the watch's own goroutine, where nothing further up would catch a panic, so one would take
// the whole process down. It rejects the file and not merely this attempt, since the same bytes
// would only panic again on every resume.
func verifyPartial(ctx context.Context, req Request, src media.PartialSource) (err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Error("verifying a download panicked", "candidate_id", req.Candidate.ID, "panic", p,
				"stack", string(debug.Stack()))
			err = &media.Rejection{Gate: media.GateContainer, Reason: fmt.Sprintf("reading the file panicked: %v", p)}
		}
	}()
	return req.Verify.Verify(ctx, src)
}

// contentRange parses "bytes start-end/size" and "bytes */size". An unknown size ("*") comes
// back as zero: the start is what a resume is checked against.
func contentRange(v string) (start, size int64, ok bool) {
	spec, found := strings.CutPrefix(v, "bytes ")
	if !found {
		return 0, 0, false
	}
	rng, sz, found := strings.Cut(spec, "/")
	if !found {
		return 0, 0, false
	}
	if sz != "*" {
		var err error
		if size, err = strconv.ParseInt(sz, 10, 64); err != nil {
			return 0, 0, false
		}
	}
	if rng == "*" {
		return 0, size, true
	}
	from, _, found := strings.Cut(rng, "-")
	if !found {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(from, 10, 64)
	return start, size, err == nil
}

// unreachable reports whether a request failed because the server couldn't be found or
// refused to talk at all, which says the service is down rather than anything about one file.
func unreachable(err error) bool {
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsNotFound {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}
