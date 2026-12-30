package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// gzipResponseWriter wraps an http.ResponseWriter and compresses the response body using gzip
// if the client supports it. It implements http.ResponseWriter and optionally http.Flusher.
type gzipResponseWriter struct {
	http.ResponseWriter
	gzipWriter      *gzip.Writer
	wroteHeader     bool
	skipCompression bool
}

// Write compresses data and writes it to the underlying response writer.
func (w *gzipResponseWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}

	if w.skipCompression {
		return w.ResponseWriter.Write(data)
	}

	// Lazy initialization of gzip writer on first write
	if w.gzipWriter == nil {
		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(w.ResponseWriter)
		w.gzipWriter = gz
	}

	return w.gzipWriter.Write(data)
}

// WriteHeader sets the response status code and modifies headers for gzip compression.
func (w *gzipResponseWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true

	if w.skipCompression {
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}

	// Don't compress if content is already encoded
	if w.ResponseWriter.Header().Get("Content-Encoding") != "" {
		w.skipCompression = true
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}

	// Set gzip encoding header and remove content length (will be incorrect after compression)
	w.ResponseWriter.Header().Set("Content-Encoding", "gzip")
	w.ResponseWriter.Header().Del("Content-Length")
	w.ResponseWriter.Header().Add("Vary", "Accept-Encoding")

	w.ResponseWriter.WriteHeader(statusCode)
}

// Flush implements http.Flusher. It flushes both the gzip writer and the underlying response writer
// if they support flushing.
func (w *gzipResponseWriter) Flush() {
	if w.gzipWriter != nil {
		w.gzipWriter.Flush()
	}

	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection underneath, for write deadlines.
func (w *gzipResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// close finalizes the gzip writer and returns it to the pool.
func (w *gzipResponseWriter) close() error {
	if w.gzipWriter == nil {
		return nil
	}

	err := w.gzipWriter.Close()
	gzipWriterPool.Put(w.gzipWriter)
	w.gzipWriter = nil
	return err
}

// GzipHandler is an HTTP middleware that compresses response bodies using gzip when the client
// supports it (indicated by "gzip" in the Accept-Encoding header). It uses sync.Pool to reuse
// gzip writers for better performance.
//
// The middleware wraps the response writer and compresses all response data written through it.
// If the client doesn't support gzip or the response is already encoded, compression is skipped.
func GzipHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check if client accepts gzip encoding
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}

		// Wrap the response writer
		gzw := &gzipResponseWriter{
			ResponseWriter: w,
		}
		defer gzw.close()

		next.ServeHTTP(gzw, r)
	})
}
