package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/middleware"
)

// A silenced handler has to stay silent when compression sits between it and the logging
// middleware, since browsers and most health checkers ask for gzip.
func TestSilencedHandlerBehindGzip(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: log.LevelTrace})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /quiet", middleware.SilenceLoggingHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	mux.HandleFunc("GET /loud", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	handler := middleware.LoggingHandler(GzipHandler(mux))

	for _, gzip := range []bool{false, true} {
		for _, path := range []string{"/quiet", "/loud"} {
			buf.Reset()
			r := httptest.NewRequest("GET", path, nil)
			if gzip {
				r.Header.Set("Accept-Encoding", "gzip")
			}
			handler.ServeHTTP(httptest.NewRecorder(), r)

			logged := bytes.Contains(buf.Bytes(), []byte("path="+path))
			if want := path == "/loud"; logged != want {
				t.Errorf("gzip=%t %s: logged %t, want %t (log: %q)", gzip, path, logged, want, buf.String())
			}
		}
	}
}
