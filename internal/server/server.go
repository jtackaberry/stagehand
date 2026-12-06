package server

import (
	"context"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.urandom.ca/stagehand/assets"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/middleware"
)

type Server struct {
	bindAddress    string
	port           int
	basePrefix     string
	requestLogging bool
	shutdownGrace  time.Duration
	cacheBuster    string
	buildDate      string
}

func NewServer() *Server {
	return &Server{
		port:          8080,
		basePrefix:    "",
		shutdownGrace: 0,
	}
}

func (s *Server) WithPort(port int) *Server {
	s.port = port
	return s
}

// WithBindAddress sets the address to listen on. Empty means every interface.
func (s *Server) WithBindAddress(addr string) *Server {
	s.bindAddress = addr
	return s
}

// WithRequestLogging enables a log line per completed request.
func (s *Server) WithRequestLogging(enabled bool) *Server {
	s.requestLogging = enabled
	return s
}

func (s *Server) WithShutdownGrace(grace time.Duration) *Server {
	s.shutdownGrace = grace
	return s
}

// WithBuildDate sets the build date that /healthz reports, so a script can tell which build
// is the one running.
func (s *Server) WithBuildDate(date string) *Server {
	s.buildDate = date
	return s
}

func (s *Server) WithBasePrefix(prefix string) *Server {
	s.basePrefix = strings.TrimSuffix(prefix, "/")
	return s
}

func (s *Server) WithCacheBuster(cacheBuster string) *Server {
	s.cacheBuster = cacheBuster
	return s
}

// handleAsset handles a request to serve a static asset from the embedded filesystem
func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("asset")
	// Set long cache lifetime for static assets since we use cache busting when needed
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeFileFS(w, r, assets.FS, name)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
}

// handleHealthZ answers health checks. The build date goes in a header so the body stays the
// plain "ok" that health checkers look for.
func (s *Server) handleHealthZ(w http.ResponseWriter, r *http.Request) {
	if s.buildDate != "" {
		w.Header().Set("X-Stagehand-Build", s.buildDate)
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("ok"))
}

func (s *Server) basePathMiddleware(next http.Handler) http.Handler {
	h := fnv.New32a()
	h.Write([]byte(s.cacheBuster))
	// Just take the bottom 16 bits for a short build hash which
	// should be enough for cache busting.
	buildHash := fmt.Sprintf("%04x", h.Sum32()&0xffff)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), "base", s.basePrefix)
		ctx = context.WithValue(ctx, "buildhash", buildHash)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Run starts the server and blocks until ctx is cancelled and the server has shut down. It
// returns an error only when the listener couldn't be established or the shutdown didn't
// complete.
func (s *Server) Run(ctx context.Context) error {
	router := http.NewServeMux()

	// Compression is wrapped by logging, where there is logging, so that compression time
	// is included in the logged request duration.
	var handler http.Handler = GzipHandler(s.basePathMiddleware(router))
	if s.requestLogging {
		// Individual handlers can still suppress their own line.
		handler = middleware.LoggingHandler(handler)
	}
	if s.basePrefix != "" {
		handler = http.StripPrefix(s.basePrefix, handler)
	}

	addr := net.JoinHostPort(s.bindAddress, strconv.Itoa(s.port))
	server := &http.Server{
		Addr:    addr,
		Handler: handler,
	}

	// Shutdown reports back through a channel so a failed or timed-out shutdown surfaces as
	// an error from Run rather than a panic out of a goroutine.
	shutdownErr := make(chan error, 1)
	go func() {
		<-ctx.Done()
		if s.shutdownGrace > 0 {
			log.Info("waiting before shutdown", "grace", s.shutdownGrace)
			time.Sleep(s.shutdownGrace)
		}
		log.Info("shutting down now")
		shutdownErr <- server.Shutdown(context.Background())
	}()
	// Only handles for / exactly
	router.HandleFunc("GET /{$}", s.handleIndex)
	router.HandleFunc("GET /assets/{asset...}", s.handleAsset)
	// Suppress logging for health check endpoint
	router.HandleFunc("GET /healthz", middleware.SilenceLoggingHandlerFunc(s.handleHealthZ))

	log.Info("starting server", "addr", addr, "request_logging", s.requestLogging)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("cannot listen on %s: %w", addr, err)
	}
	return <-shutdownErr
}
