package middleware

import (
	"context"
	"net/http"
	"time"

	"go.urandom.ca/stagehand/internal/log"
)

// loggingResponseWriter is a custom http.Response writer that tracks the response payload
// size and HTTP status code for logging purposes.
type loggingResponseWriter struct {
	http.ResponseWriter
	status int
	size   int
}

// silenceKey is the context key under which [LoggingHandler] leaves the flag that
// [SilenceLoggingHandlerFunc] sets. The flag travels with the request rather than the response
// writer because other middleware (compression, say) wraps the writer and would hide it.
type silenceKey struct{}

func (r *loggingResponseWriter) Write(b []byte) (int, error) {
	size, err := r.ResponseWriter.Write(b)
	r.size += size
	return size, err
}

func (r *loggingResponseWriter) WriteHeader(statusCode int) {
	r.ResponseWriter.WriteHeader(statusCode)
	r.status = statusCode
}

// Flush implements http.Flusher
func (r *loggingResponseWriter) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection underneath, for write deadlines.
func (r *loggingResponseWriter) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// LoggingHandler is an HTTP handler middleware that logs all requests after completion,
// and, in addition to any attributes added by the user handler using [Request], includes
// attributes in the log line for response status, request path, request method, handler
// duration, remote address, and response payload size.
func LoggingHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, _ := log.AddContextInfo(r.Context(), true)
		silence := new(bool)
		ctx = context.WithValue(ctx, silenceKey{}, silence)
		lw := &loggingResponseWriter{ResponseWriter: w}

		t0 := time.Now()
		next.ServeHTTP(lw, r.WithContext(ctx))
		t1 := time.Now()

		if *silence {
			// Log was suppressed for this request.
			return
		}

		if lw.status == 0 {
			lw.status = http.StatusOK
		}
		var remote string
		if ip := r.Header.Get("X-Forwarded-For-Proxy-Protocol"); ip != "" {
			remote = ip
		} else if ip := r.Header.Get("X-Forwarded-For"); ip != "" {
			remote = ip
		}
		if remote == "" {
			remote = r.RemoteAddr
		}
		attrs := []log.Attr{
			log.Int("status", lw.status),
			log.String("path", r.URL.String()),
			log.String("method", r.Method),
			log.Duration("duration", t1.Sub(t0)),
			log.String("remote", remote),
			log.Int("size", lw.size),
		}
		log.LogAttrs(ctx, log.LevelHTTP, "request", attrs...)
	})
}

// HTTPHandlerFunc is the HandlerFunc version for [LoggingHandler].
func LoggingHandlerFunc(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		LoggingHandler(next).ServeHTTP(w, r)
	}
}

// SilenceHTTPHandlerFunc is an HTTP handler middleware that suppresses all logging
// for the given handler.  This is useful for endpoints like health checks that are
// frequently called and would otherwise clutter the logs.
func SilenceLoggingHandlerFunc(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if silence, ok := r.Context().Value(silenceKey{}).(*bool); ok {
			*silence = true
		}
		next.ServeHTTP(w, r)
	}
}
