package httpx

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
)

// cache is a read-through response cache on disk.
//
// It is a development aid, not an implementation of HTTP caching: it ignores Cache-Control,
// never revalidates, and has no expiry. What it is for is iterating on a provider client
// without asking someone else's API the same question forty times an hour.
//
// Entries are stored in HTTP wire format, so writing and reading them back is
// http.Response.Write and http.ReadResponse rather than a format of our own to keep in step
// with what the status line and headers mean.
type cache struct {
	next http.RoundTripper
	dir  string
}

func (c *cache) RoundTrip(req *http.Request) (*http.Response, error) {
	if !cacheable(req) {
		return c.next.RoundTrip(req)
	}
	key, err := requestKey(req)
	if err != nil {
		// Not being able to name an entry is not a reason to fail the request.
		log.Debug("cannot compute a cache key, passing the request through", "error", err)
		return c.next.RoundTrip(req)
	}
	path := filepath.Join(c.dir, key+".http")

	if !refreshRequested(req) {
		if resp := c.load(path, req); resp != nil {
			log.Trace("response served from cache", "method", req.Method, "url", req.URL.String())
			return resp, nil
		}
	}

	resp, err := c.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if !storable(resp) {
		return resp, nil
	}

	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("httpx: cannot read response body: %w", err)
	}
	// The caller still gets a readable body whether or not storing worked.
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if err := c.store(path, resp, body); err != nil {
		log.Debug("cannot cache response", "url", req.URL.String(), "error", err)
	}
	return resp, nil
}

// cacheable reports whether a request may be served from cache.
//
// POST is included, which is not how an HTTP cache behaves, and the reason is that a token
// endpoint is reached by POST. Logging in is the first thing a client does, so leaving it
// uncached would mean asking for a fresh token on every single invocation while developing
// against the API -- exactly the traffic the cache exists to avoid.
//
// That is only safe because of refreshRequested. A stored token eventually expires, and a
// client that could not get past its own cache would meet a 401, log in again, be handed the
// same dead token, and never recover. **A client that authenticates must retry its login with
// Cache-Control: no-cache after a 401.** The way out has to be used for it to work.
func cacheable(req *http.Request) bool {
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost:
		return true
	default:
		return false
	}
}

// refreshRequested reports whether the caller wants the network rather than what is stored.
//
// This is the standard meaning of the request directive: go and ask, and update the entry with
// what comes back. Anything holding a credential that can expire needs it.
func refreshRequested(req *http.Request) bool {
	for _, value := range req.Header.Values("Cache-Control") {
		if strings.Contains(strings.ToLower(value), "no-cache") {
			return true
		}
	}
	return false
}

// storable reports whether a response is worth keeping.
//
// Successful responses and a plain 404, because "no such series" is a real answer that a
// provider client has to handle and it is useful to have one on hand. Nothing else: a 429 or a
// 500 is a statement about right now, and caching it would make a transient failure permanent.
func storable(resp *http.Response) bool {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true
	}
	return resp.StatusCode == http.StatusNotFound
}

// requestKey identifies a request by method, URL and body.
//
// The body is included so the key stays honest if a request that carries one is ever cached.
// It is read through GetBody, which hands back a fresh copy, because a RoundTripper must leave
// the request it was given intact.
func requestKey(req *http.Request) (string, error) {
	digest := sha256.New()
	fmt.Fprintf(digest, "%s\n%s\n", req.Method, req.URL.String())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return "", err
		}
		defer body.Close()
		if _, err := io.Copy(digest, body); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// load returns a cached response, or nil when there isn't a usable one.
func (c *cache) load(path string, req *http.Request) *http.Response {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(data)), req)
	if err != nil {
		// A truncated or hand-mangled entry is worth ignoring rather than failing over.
		log.Debug("discarding an unreadable cache entry", "path", path, "error", err)
		return nil
	}
	return resp
}

// store writes an entry, atomically so that a crash mid-write cannot leave something that
// later reads as a valid entry.
func (c *cache) store(path string, resp *http.Response, body []byte) error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}

	// Written from a copy: Write consumes the body, and the caller is still going to read it.
	// Content-Length is set and any transfer encoding cleared so the framing on disk agrees
	// with the bytes that follow it.
	stored := *resp
	stored.Body = io.NopCloser(bytes.NewReader(body))
	stored.ContentLength = int64(len(body))
	stored.TransferEncoding = nil

	var buf bytes.Buffer
	if err := stored.Write(&buf); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
