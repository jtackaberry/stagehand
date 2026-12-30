package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.urandom.ca/stagehand/assets"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/middleware"
	"go.urandom.ca/stagehand/internal/web"
)

const (
	// readHeaderTimeout is how long a client has to send its request headers. Without it, a
	// client that opens connections and dribbles bytes can hold them open indefinitely.
	readHeaderTimeout = 10 * time.Second
	// idleTimeout is how long a keep-alive connection may sit between requests.
	idleTimeout = 2 * time.Minute
	// shutdownTimeout is how long shutdown waits for requests in progress to finish. The live
	// update streams end as soon as they're told to, so anything still running after this
	// is stuck.
	shutdownTimeout = 10 * time.Second
)

type Server struct {
	manager        *manager.Manager
	bindAddress    string
	port           int
	basePrefix     string
	requestLogging bool
	shutdownGrace  time.Duration
	settings       config.WebSettings
	allowedHosts   config.AllowedHosts
	buildDate      string
	version        string
}

// NewServer returns a server for the web UI, whose handlers act through m.
func NewServer(m *manager.Manager) *Server {
	return &Server{
		manager:       m,
		port:          8080,
		basePrefix:    "",
		shutdownGrace: 0,
		settings:      config.WebSettings{Enabled: true},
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

// WithAllowedHosts sets the host names the server answers to, besides IP addresses, which
// it always does. The zero value accepts IP addresses alone.
func (s *Server) WithAllowedHosts(hosts config.AllowedHosts) *Server {
	s.allowedHosts = hosts
	return s
}

// WithBuildDate sets the build date that /healthz reports, so a script can tell which build
// is the one running.
func (s *Server) WithBuildDate(date string) *Server {
	s.buildDate = date
	return s
}

// WithVersion sets the version the Settings page reports.
func (s *Server) WithVersion(version string) *Server {
	s.version = version
	return s
}

func (s *Server) WithBasePrefix(prefix string) *Server {
	s.basePrefix = strings.TrimSuffix(prefix, "/")
	return s
}

// WithSettings controls whether the web UI's Settings page is enabled and whether it may reveal
// stored secrets.
func (s *Server) WithSettings(settings config.WebSettings) *Server {
	s.settings = settings
	return s
}

// handleAsset serves an embedded asset by its hashed name. The name changes whenever the
// content does, so a response can be cached for as long as browsers allow. Unhashed names
// aren't served, since nothing links to them and caching them this way would be wrong.
func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	a, ok := assets.Lookup(r.PathValue("asset"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", a.ETag)
	// ServeContent picks the type from the extension and answers conditional and range
	// requests. Embedded files have no modification time, so the ETag does that job.
	http.ServeContent(w, r, a.Name, time.Time{}, bytes.NewReader(a.Data))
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

// Run starts the server and blocks until ctx is cancelled and the server has shut down. It
// returns an error only when the listener couldn't be established or the shutdown didn't
// complete.
func (s *Server) Run(ctx context.Context) error {
	router := http.NewServeMux()

	// The web UI has no authentication, so without a cross-origin guard any page the user
	// happens to visit could post to Stagehand through their browser, and some actions delete
	// files. The guard wraps the router so that it covers every path, including ones
	// registered later and ones no handler matches. The host check goes around that, for the
	// requests a rebinding page sends, which the cross-origin guard takes for same-origin
	// ones. Compression is wrapped by logging, where
	// there is logging, so that compression time is included in the logged request duration.
	var handler http.Handler = GzipHandler(crossOriginProtection().Handler(router))
	handler = newHostGuard(ctx, s.allowedHosts).Handler(handler)
	if s.requestLogging {
		// Individual handlers can still suppress their own line.
		handler = middleware.LoggingHandler(handler)
	}
	if s.basePrefix != "" {
		handler = s.stripBasePrefix(handler)
	}

	addr := net.JoinHostPort(s.bindAddress, strconv.Itoa(s.port))
	// No WriteTimeout: it bounds a whole response, and the live update streams are meant to
	// last as long as the tab is open. They bound each write themselves instead.
	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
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
		// Bounded, so one handler that won't finish can't keep the process from exiting.
		// What's still open when time runs out is closed under it.
		sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		err := server.Shutdown(sctx)
		if errors.Is(err, context.DeadlineExceeded) {
			log.Warn("requests still running at shutdown, closing them", "waited", shutdownTimeout)
			err = server.Close()
		}
		shutdownErr <- err
	}()
	router.HandleFunc("GET "+assets.URLPrefix+"{asset...}", s.handleAsset)
	// Suppress logging for health check endpoint
	router.HandleFunc("GET /healthz", middleware.SilenceLoggingHandlerFunc(s.handleHealthZ))
	// Everything else is the UI, which claims the remaining paths for its 404 page.
	ui := web.New(s.manager, s.basePrefix).
		WithSettings(s.settings).
		WithBuild(s.version, s.buildDate)
	ui.Routes(router)
	// Shutdown waits for responses to finish, and the UI's live update streams don't until
	// told to, so without this a shutdown would wait on any open tab forever.
	server.RegisterOnShutdown(ui.Shutdown)

	log.Info("starting server", "addr", addr, "request_logging", s.requestLogging)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("cannot listen on %s: %w", addr, err)
	}
	return <-shutdownErr
}

// crossOriginProtection refuses state-changing requests a browser made on behalf of another
// site, going by Sec-Fetch-Site or, from older browsers, Origin. Safe methods and requests
// with neither header (curl, scripts) pass. Refusals are logged, since a page quietly failing
// to post is otherwise hard to explain.
func crossOriginProtection() *http.CrossOriginProtection {
	p := http.NewCrossOriginProtection()
	p.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Warn("refused cross-origin request", "method", r.Method, "path", r.URL.Path,
			"sec_fetch_site", r.Header.Get("Sec-Fetch-Site"), "origin", r.Header.Get("Origin"),
			"host", r.Host)
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
	}))
	return p
}

// stripBasePrefix removes the base prefix before routing. The prefix alone, without a trailing
// slash, is redirected to the UI's root, since that's how people type it and what a proxy
// rule like "location /stagehand" passes through.
func (s *Server) stripBasePrefix(next http.Handler) http.Handler {
	strip := http.StripPrefix(s.basePrefix, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == s.basePrefix {
			http.Redirect(w, r, s.basePrefix+"/", http.StatusMovedPermanently)
			return
		}
		strip.ServeHTTP(w, r)
	})
}
