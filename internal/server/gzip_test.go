package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/middleware"
)

// The live update streams set write deadlines through http.ResponseController, which only
// reaches the connection if every wrapper in between unwraps. If one doesn't, the deadline is
// silently unsupported and a stalled client pins its stream again.
func TestWriteDeadlineReachesConnection(t *testing.T) {
	got := make(chan error, 1)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Second))
	})
	srv := httptest.NewServer(middleware.LoggingHandler(GzipHandler(inner)))
	defer srv.Close()

	req, _ := http.NewRequest("GET", srv.URL, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if err := <-got; err != nil {
		t.Errorf("SetWriteDeadline through logging and gzip: %v", err)
	}
}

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
