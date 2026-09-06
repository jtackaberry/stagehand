package server

import (
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.urandom.ca/stagehand/assets"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/middleware"
)

type Server struct {
	port          int
	basePrefix    string
	shutdownGrace int
	cacheBuster   string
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

func (s *Server) WithShutdownGrace(seconds int) *Server {
	s.shutdownGrace = seconds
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

func (s *Server) handleHealthZ(w http.ResponseWriter, r *http.Request) {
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

func (s *Server) Run() {
	log.SetLevel(log.LevelDebug)

	router := http.NewServeMux()

	// Wrap the router with logging middleware. Individul handlers can suppress logging if
	// needed. Logging wraps compression so that compression time is included in the
	// logged request duration.
	handler := middleware.LoggingHandler(
		GzipHandler(
			s.basePathMiddleware(router),
		),
	)
	if s.basePrefix != "" {
		handler = http.StripPrefix(s.basePrefix, handler)
	}

	server := &http.Server{
		Addr:    fmt.Sprintf(":%d", s.port),
		Handler: handler,
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGUSR1)
	go func() {
		for {
			sig := <-signals
			if sig == nil {
				return
			}
			log.Info("received signal", "signal", sig)
			if sig == syscall.SIGUSR1 {
				log.Info("USR1")
			} else {
				if s.shutdownGrace > 0 {
					log.Info("waiting before shutdown", "seconds", s.shutdownGrace)
					time.Sleep(time.Duration(s.shutdownGrace) * time.Second)
				}
				log.Info("shutting down now")
				if err := server.Shutdown(context.TODO()); err != nil {
					panic(err) // failure/timeout shutting down the server gracefully
				}
			}
		}
	}()
	// Only handles for / exactly
	router.HandleFunc("GET /{$}", s.handleIndex)
	router.HandleFunc("GET /assets/{asset...}", s.handleAsset)
	// Suppress logging for health check endpoint
	router.HandleFunc("GET /healthz", middleware.SilenceLoggingHandlerFunc(s.handleHealthZ))

	log.Infof("starting server on port %d", s.port)
	err := server.ListenAndServe()
	if err != nil && err != http.ErrServerClosed {
		log.Fatal("couldn't start https server", "err", err)
	}
}
