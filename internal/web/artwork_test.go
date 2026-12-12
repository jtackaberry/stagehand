package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/store"
)

func TestServeImage(t *testing.T) {
	// The first bytes of a JPEG, which is all content sniffing looks at.
	img := &store.SeriesImage{Kind: store.ImageBanner, Data: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10, 'J', 'F', 'I', 'F'},
		Hash: "0123456789abcdef", FetchedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}

	rec := httptest.NewRecorder()
	serveImage(rec, httptest.NewRequest("GET", "/img/series/1/banner", nil), img)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("got %d %q, want 200 image/jpeg", rec.Code, rec.Header().Get("Content-Type"))
	}
	etag := rec.Header().Get("ETag")
	if etag == "" || rec.Header().Get("Cache-Control") != imageMaxAge {
		t.Errorf("ETag %q, Cache-Control %q: want an ETag and %q", etag, rec.Header().Get("Cache-Control"), imageMaxAge)
	}

	// A browser that has the image asks again with the ETag and is told it's still good.
	req := httptest.NewRequest("GET", "/img/series/1/banner", nil)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	serveImage(rec, req, img)
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Errorf("revalidating got %d with %d body bytes, want 304 and none", rec.Code, rec.Body.Len())
	}

	// Asked for by its hash, the image can be kept for good. A stale hash still gets the image,
	// but only for as long as one asked for without a hash.
	for v, want := range map[string]string{img.Hash: imageImmutable, "fedcba9876543210": imageMaxAge} {
		rec = httptest.NewRecorder()
		serveImage(rec, httptest.NewRequest("GET", "/img/series/1/banner?v="+v, nil), img)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != want {
			t.Errorf("v=%s: got %d with Cache-Control %q, want 200 and %q", v, rec.Code, rec.Header().Get("Cache-Control"), want)
		}
	}
}
