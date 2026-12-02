package notify

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.urandom.ca/stagehand/internal/log"
)

// KodiName is the Kodi notifier's name in notifiers.enabled.
const KodiName = "kodi"

const (
	// kodiCallTimeout bounds each call, so a Kodi that's switched off costs seconds, not
	// minutes.
	kodiCallTimeout = 5 * time.Second
	// kodiIdleWait bounds waiting for a scan already running to finish. A scan request that
	// arrives during one stops it, so asking regardless isn't an option.
	kodiIdleWait = 2 * time.Minute
)

// KodiOptions configure the Kodi notifier.
type KodiOptions struct {
	Host string
	// Transport is "tcp", JSON-RPC over the raw TCP port, or "http", over the web server.
	Transport string
	TCPPort   int
	HTTPPort  int
	// Username and Password are for the web server, which usually asks for them.
	Username, Password string
	// Toast shows a notification on screen as well as updating the library.
	Toast bool
	// Individual scans each changed series directory. Off, any change rescans the whole
	// library.
	Individual bool
	// LocalTVDir and KodiTVDir say where the library is here and where Kodi sees it, when they
	// differ. A directory under LocalTVDir is passed to Kodi under KodiTVDir.
	LocalTVDir, KodiTVDir string
	// Client makes the HTTP transport's requests. Nil means a plain client.
	Client *http.Client
	// PollEvery is how often to ask whether a scan is still running, and IdleWait how long to
	// wait for it to finish. Zero means a second and kodiIdleWait.
	PollEvery, IdleWait time.Duration
}

// Kodi updates a Kodi library and shows toasts on its screen.
type Kodi struct {
	opts KodiOptions
}

// NewKodi builds a Kodi notifier.
func NewKodi(opts KodiOptions) (*Kodi, error) {
	switch opts.Transport {
	case "", "tcp":
		opts.Transport = "tcp"
	case "http":
	default:
		return nil, fmt.Errorf("notify: kodi transport %q is neither tcp nor http", opts.Transport)
	}
	if opts.Host == "" {
		return nil, errors.New("notify: kodi needs a host (notifiers.kodi.host)")
	}
	if opts.Client == nil {
		opts.Client = &http.Client{}
	}
	if opts.PollEvery == 0 {
		opts.PollEvery = time.Second
	}
	if opts.IdleWait == 0 {
		opts.IdleWait = kodiIdleWait
	}
	return &Kodi{opts: opts}, nil
}

func (k *Kodi) Name() string { return KodiName }

// Notify shows a toast saying what arrived, when toasts are on.
func (k *Kodi) Notify(ctx context.Context, ev Event) error {
	if !k.opts.Toast {
		return nil
	}
	title, msg := "New TV Episodes", ""
	switch {
	case ev.Kind == KindTest:
		title, msg = "Stagehand", ev.Message
	case ev.Episodes() == 1:
		msg = fmt.Sprintf("New episode for %s available.", ev.Items[0].Series.Name)
	case ev.Episodes() > 1:
		msg = fmt.Sprintf("%d new episodes added to library.", ev.Episodes())
	default:
		return nil
	}
	conn, err := k.connect(ctx)
	if err != nil {
		return err
	}
	defer conn.close()
	return conn.call(ctx, "GUI.ShowNotification", map[string]any{"title": title, "message": msg}, nil)
}

// UpdateLibrary scans the given series directories, or the whole library when the list is
// empty or Individual is off.
//
// A series directory, not a season's: Kodi only takes in a new show's details from a scan of
// the show's own directory, and for a show it knows already, a scan of the series finds the new
// episode in its season anyway.
func (k *Kodi) UpdateLibrary(ctx context.Context, dirs []string) error {
	conn, err := k.connect(ctx)
	if err != nil {
		return err
	}
	defer conn.close()
	targets := []string{""}
	if k.opts.Individual && len(dirs) > 0 {
		targets = targets[:0]
		for _, d := range dirs {
			targets = append(targets, k.remap(d))
		}
	}
	for _, dir := range targets {
		if err := k.waitIdle(ctx, conn); err != nil {
			return err
		}
		log.Debug("asking kodi to scan", "directory", cmp.Or(dir, "(everything)"))
		if err := conn.call(ctx, "VideoLibrary.Scan", map[string]any{"directory": dir, "showdialogs": false}, nil); err != nil {
			return err
		}
	}
	log.Info("kodi library update requested", "directories", strings.Join(targets, ", "))
	return nil
}

// remap turns a directory as this process sees it into one as Kodi does, with a trailing
// separator, which is how Kodi names directories. The prefixes are compared with trailing
// separators too, so /data/tv doesn't claim /data/tvold. A Kodi directory written with
// backslashes (Kodi on Windows) gets backslashes for the rest of the path as well.
func (k *Kodi) remap(dir string) string {
	dir = filepath.ToSlash(filepath.Clean(dir)) + "/"
	if k.opts.KodiTVDir == "" || k.opts.LocalTVDir == "" {
		return dir
	}
	from := filepath.ToSlash(filepath.Clean(k.opts.LocalTVDir)) + "/"
	rest, ok := strings.CutPrefix(dir, from)
	if !ok {
		return dir
	}
	to := k.opts.KodiTVDir
	if strings.Contains(to, `\`) && !strings.Contains(to, "/") {
		return strings.TrimSuffix(to, `\`) + `\` + strings.ReplaceAll(rest, "/", `\`)
	}
	return strings.TrimSuffix(to, "/") + "/" + rest
}

// waitIdle waits for a scan in progress to finish, up to IdleWait. It gives up with an
// error rather than asking anyway: Kodi takes a scan request during a scan as a request to
// stop it, which would lose that scan and not do ours either.
func (k *Kodi) waitIdle(ctx context.Context, conn kodiConn) error {
	deadline := time.Now().Add(k.opts.IdleWait)
	for {
		var res map[string]bool
		if err := conn.call(ctx, "XBMC.GetInfoBooleans", map[string]any{"booleans": []string{"library.isscanning"}}, &res); err != nil {
			return err
		}
		if !res["library.isscanning"] {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("kodi: still scanning after %s, so not asking for another (it would stop the one running)", k.opts.IdleWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(k.opts.PollEvery):
		}
	}
}

// kodiConn makes JSON-RPC calls over one transport.
type kodiConn interface {
	call(ctx context.Context, method string, params, result any) error
	close()
}

func (k *Kodi) connect(ctx context.Context) (kodiConn, error) {
	if k.opts.Transport == "http" {
		return &kodiHTTP{k: k, url: "http://" + net.JoinHostPort(k.opts.Host, strconv.Itoa(k.opts.HTTPPort)) + "/jsonrpc"}, nil
	}
	addr := net.JoinHostPort(k.opts.Host, strconv.Itoa(k.opts.TCPPort))
	dctx, cancel := context.WithTimeout(ctx, kodiCallTimeout)
	defer cancel()
	nc, err := (&net.Dialer{}).DialContext(dctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("kodi: %w", err)
	}
	c := &kodiTCP{conn: nc, dec: json.NewDecoder(bufio.NewReader(nc))}
	// The TCP connection carries Kodi's own announcements (playback, library changes) mixed
	// in with the answers. They're skipped either way, but turning them off leaves less to
	// skip and none to fill the socket while a scan runs.
	off := map[string]bool{}
	for _, n := range []string{"Application", "AudioLibrary", "GUI", "Input", "Other", "Player", "Playlist", "PVR",
		"System", "VideoLibrary"} {
		off[n] = false
	}
	err = c.call(ctx, "JSONRPC.SetConfiguration", map[string]any{"notifications": off}, nil)
	var refused *rpcError
	switch {
	case errors.As(err, &refused):
		// Kodi answered, just not to this, so the connection still works.
		log.Debug("couldn't turn off kodi's notifications", "error", err)
	case err != nil:
		// A read that failed leaves the stream unusable, so there's no going on with it.
		nc.Close()
		return nil, err
	}
	return c, nil
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
	ID      int64  `json:"id"`
}

type rpcResponse struct {
	ID     *int64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// rpcError is Kodi's answer refusing a call.
type rpcError struct {
	method  string
	code    int
	message string
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("kodi: %s: %s (%d)", e.method, e.message, e.code)
}

func (r rpcResponse) into(method string, result any) error {
	if r.Error != nil {
		return &rpcError{method, r.Error.Code, r.Error.Message}
	}
	if result == nil || len(r.Result) == 0 {
		return nil
	}
	if err := json.Unmarshal(r.Result, result); err != nil {
		return fmt.Errorf("kodi: %s: unexpected result %s: %w", method, truncate(r.Result), err)
	}
	return nil
}

// kodiTCP speaks JSON-RPC over the raw TCP port. Messages aren't delimited, one JSON object
// simply follows another, so a decoder over the stream reads them, and anything that isn't
// the answer to the call in flight (an announcement, which has no id) is skipped.
type kodiTCP struct {
	conn net.Conn
	dec  *json.Decoder
	next atomic.Int64
}

func (c *kodiTCP) call(ctx context.Context, method string, params, result any) error {
	id := c.next.Add(1)
	deadline := time.Now().Add(kodiCallTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	c.conn.SetDeadline(deadline)
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: params, ID: id})
	if err != nil {
		return err
	}
	if _, err := c.conn.Write(body); err != nil {
		return fmt.Errorf("kodi: %s: %w", method, err)
	}
	for {
		var resp rpcResponse
		if err := c.dec.Decode(&resp); err != nil {
			return fmt.Errorf("kodi: %s: %w", method, err)
		}
		if resp.ID == nil || *resp.ID != id {
			log.Trace("kodi: skipping a message that isn't our answer", "method", method)
			continue
		}
		return resp.into(method, result)
	}
}

func (c *kodiTCP) close() { c.conn.Close() }

// kodiHTTP speaks JSON-RPC over Kodi's web server, one request per call.
type kodiHTTP struct {
	k    *Kodi
	url  string
	next atomic.Int64
}

func (c *kodiHTTP) call(ctx context.Context, method string, params, result any) error {
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: params, ID: c.next.Add(1)})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, kodiCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.k.opts.Username != "" || c.k.opts.Password != "" {
		req.SetBasicAuth(c.k.opts.Username, c.k.opts.Password)
	}
	resp, err := c.k.opts.Client.Do(req)
	if err != nil {
		return fmt.Errorf("kodi: %s: %w", method, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("kodi: %s: %w", method, err)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("kodi: %s: %s (check notifiers.kodi.username and password)", method, resp.Status)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("kodi: %s: %s", method, resp.Status)
	}
	var r rpcResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return fmt.Errorf("kodi: %s: unexpected answer %s: %w", method, truncate(data), err)
	}
	return r.into(method, result)
}

func (c *kodiHTTP) close() {}

func truncate(b []byte) string {
	if len(b) > 200 {
		return string(b[:200]) + "..."
	}
	return string(b)
}
