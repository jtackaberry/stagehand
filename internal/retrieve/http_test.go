package retrieve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/tv"
)

// content is a file whose every byte depends on its offset, so a byte in the wrong place shows.
func content(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

// server serves body, honouring ranges unless ignoreRange. handle, when set, runs first and
// returns true to take over the request.
type server struct {
	body        []byte
	ignoreRange bool
	// perChunk slows the body so a test's ticker gets a look in.
	perChunk time.Duration
	handle   func(w http.ResponseWriter, r *http.Request, n int) bool
	requests atomic.Int64
	ranges   []string
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := int(s.requests.Add(1))
	s.ranges = append(s.ranges, r.Header.Get("Range"))
	if s.handle != nil && s.handle(w, r, n) {
		return
	}
	start := 0
	if rng := r.Header.Get("Range"); rng != "" && !s.ignoreRange {
		start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
		if start >= len(s.body) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(s.body)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(s.body)-1, len(s.body)))
		w.Header().Set("Content-Length", strconv.Itoa(len(s.body)-start))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(len(s.body)))
	}
	write(w, s.body[start:], s.perChunk)
}

func write(w http.ResponseWriter, b []byte, perChunk time.Duration) {
	const chunk = 64 << 10
	for len(b) > 0 {
		n := min(chunk, len(b))
		if _, err := w.Write(b[:n]); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		b = b[n:]
		if perChunk > 0 {
			time.Sleep(perChunk)
		}
	}
}

func setup(t *testing.T, s *server) (*HTTP, *tv.Candidate, string) {
	t.Helper()
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	h := NewHTTP(ts.Client(), func(*tv.Candidate) (string, string) { return "user", "pass" })
	h.tick, h.stall = 5*time.Millisecond, time.Second
	c := &tv.Candidate{ID: 7, Retriever: HTTPName, Payload: []byte(`{"url":"` + ts.URL + `/file.mkv"}`)}
	return h, c, filepath.Join(t.TempDir(), ".stagehand-7.part")
}

func retrieve(t *testing.T, h *HTTP, c *tv.Candidate, path string, v Verifier) error {
	t.Helper()
	sink, err := OpenFileSink(path)
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	return h.Retrieve(context.Background(), Request{Candidate: c, Dest: sink, Verify: v})
}

func prefill(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("file is %d bytes and differs from the %d expected", len(got), len(want))
	}
}

func TestResume(t *testing.T) {
	body := content(1 << 20)
	for _, tc := range []struct {
		name        string
		have        []byte
		ignoreRange bool
		wantRange   string
	}{
		{"fresh", nil, false, ""},
		{"partial resumes with a range", body[:300_000], false, "bytes=300000-"},
		// A stale partial longer than the real file, from a server that then ignores the
		// range: everything must be replaced, including the tail past the new end.
		{"ignored range truncates", append(bytes.Repeat([]byte{0xff}, 1<<20), 1, 2, 3), true, "bytes=1048579-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &server{body: body, ignoreRange: tc.ignoreRange}
			h, c, path := setup(t, s)
			if tc.have != nil {
				prefill(t, path, tc.have)
			}
			if err := retrieve(t, h, c, path, nil); err != nil {
				t.Fatal(err)
			}
			assertFile(t, path, body)
			if s.ranges[0] != tc.wantRange {
				t.Errorf("first request's range %q, want %q", s.ranges[0], tc.wantRange)
			}
		})
	}
}

// A server that can't say how big the file is still resumes, as long as the range starts
// where we asked.
func TestResumeWithUnknownTotal(t *testing.T) {
	body := content(100_000)
	s := &server{handle: func(w http.ResponseWriter, r *http.Request, n int) bool {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 40000-%d/*", len(body)-1))
		w.WriteHeader(http.StatusPartialContent)
		write(w, body[40000:], 0)
		return true
	}}
	h, c, path := setup(t, s)
	prefill(t, path, body[:40000])
	if err := retrieve(t, h, c, path, nil); err != nil {
		t.Fatal(err)
	}
	assertFile(t, path, body)
}

// A partial that's already the whole file gets a 416, which means done, not failed.
func TestCompleteOnRangeNotSatisfiable(t *testing.T) {
	body := content(1000)
	s := &server{body: body}
	h, c, path := setup(t, s)
	prefill(t, path, body)
	v := &countingVerifier{acceptComplete: true}
	if err := retrieve(t, h, c, path, v); err != nil {
		t.Fatal(err)
	}
	assertFile(t, path, body)
	if v.calls.Load() != 1 {
		t.Errorf("verified %d times, want once on the complete file", v.calls.Load())
	}
}

// A body that breaks off is resumed within the same retrieval.
func TestResumesADroppedBody(t *testing.T) {
	body := content(1 << 20)
	s := &server{body: body}
	s.handle = func(w http.ResponseWriter, r *http.Request, n int) bool {
		if n != 1 {
			return false
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		write(w, body[:100_000], 0)
		// Hijack and close, so the client sees the connection die mid-body.
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
		return true
	}
	h, c, path := setup(t, s)
	if err := retrieve(t, h, c, path, nil); err != nil {
		t.Fatal(err)
	}
	assertFile(t, path, body)
	if !strings.HasPrefix(s.ranges[1], "bytes=") {
		t.Errorf("second request didn't resume: range %q", s.ranges[1])
	}
}

func TestStatusMeaning(t *testing.T) {
	for status, want := range map[int]error{
		http.StatusUnauthorized: tv.ErrRetrieverUnusable,
		http.StatusForbidden:    tv.ErrRetrieverUnusable,
		http.StatusNotFound:     tv.ErrCandidateRejected,
		http.StatusGone:         tv.ErrCandidateRejected,
		http.StatusBadRequest:   tv.ErrCandidateRejected,
	} {
		s := &server{handle: func(w http.ResponseWriter, r *http.Request, n int) bool {
			if u, p, ok := r.BasicAuth(); !ok || u != "user" || p != "pass" {
				t.Errorf("credentials not sent: %q %q", u, p)
			}
			w.WriteHeader(status)
			return true
		}}
		h, c, path := setup(t, s)
		if err := retrieve(t, h, c, path, nil); !errors.Is(err, want) {
			t.Errorf("%d: got %v, want %v", status, err, want)
		}
	}
	// A server error is neither: retryable later.
	s := &server{handle: func(w http.ResponseWriter, r *http.Request, n int) bool {
		w.WriteHeader(http.StatusBadGateway)
		return true
	}}
	h, c, path := setup(t, s)
	err := retrieve(t, h, c, path, nil)
	if err == nil || errors.Is(err, tv.ErrCandidateRejected) || errors.Is(err, tv.ErrRetrieverUnusable) {
		t.Errorf("502: got %v, want a plain failure", err)
	}
}

// A body that stops arriving is abandoned, and a server that only ever sends the same first
// bytes again isn't retried forever.
func TestStall(t *testing.T) {
	s := &server{handle: func(w http.ResponseWriter, r *http.Request, n int) bool {
		w.Header().Set("Content-Length", "1000000")
		write(w, content(1000), 0)
		<-r.Context().Done()
		return true
	}}
	h, c, path := setup(t, s)
	h.stall = 30 * time.Millisecond
	if err := retrieve(t, h, c, path, nil); err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Errorf("got %v, want a stall", err)
	}
}

// countingVerifier counts its calls. It rejects once it has seen rejectAt bytes, if set,
// accepts a complete file if acceptComplete, and otherwise asks for more.
type countingVerifier struct {
	rejectAt       int64
	acceptComplete bool
	calls          atomic.Int64
}

func (v *countingVerifier) Verify(_ context.Context, src media.PartialSource) error {
	v.calls.Add(1)
	got, total := src.Available()
	if v.rejectAt > 0 && got >= v.rejectAt {
		return &media.Rejection{Gate: media.GateResolution, Reason: "too small"}
	}
	if v.acceptComplete && got == total {
		return nil
	}
	return media.ErrNeedMoreData
}

// Verification stops a wrong file early, rather than after the whole thing has arrived.
func TestVerificationAbortsEarly(t *testing.T) {
	body := content(8 << 20)
	s := &server{body: body, perChunk: time.Millisecond}
	h, c, path := setup(t, s)
	v := &countingVerifier{rejectAt: VerifyFrom}
	err := retrieve(t, h, c, path, v)
	if !errors.Is(err, tv.ErrCandidateRejected) {
		t.Fatalf("got %v, want a rejection", err)
	}
	if fi, _ := os.Stat(path); fi.Size() >= int64(len(body)) {
		t.Errorf("downloaded all %d bytes before rejecting", fi.Size())
	}
}

// A verifier that panics on a file rejects it, and the process lives on. Verification runs on
// a goroutine of the download's own, so an unrecovered panic there would end everything.
func TestVerifierPanicRejects(t *testing.T) {
	s := &server{body: content(2 << 20), perChunk: time.Millisecond}
	h, c, path := setup(t, s)
	err := retrieve(t, h, c, path, panickingVerifier{})
	if !errors.Is(err, tv.ErrCandidateRejected) {
		t.Errorf("got %v, want a rejection", err)
	}
}

type panickingVerifier struct{}

func (panickingVerifier) Verify(context.Context, media.PartialSource) error {
	panic("index out of range")
}

// A verifier that never decides is a rejection once the file is complete, since nothing more
// is coming.
func TestUndecidedAtCompletionRejects(t *testing.T) {
	s := &server{body: content(1000)}
	h, c, path := setup(t, s)
	if err := retrieve(t, h, c, path, &countingVerifier{}); !errors.Is(err, tv.ErrCandidateRejected) {
		t.Errorf("got %v, want a rejection", err)
	}
}
