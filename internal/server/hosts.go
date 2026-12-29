package server

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
)

// hostLookupTimeout bounds the lookup of this machine's fully qualified name at startup. A
// resolver that doesn't answer costs the {hostname} placeholder its long form, nothing more.
const hostLookupTimeout = 2 * time.Second

// hostGuard refuses requests whose Host header names something web.allowed_hosts doesn't
// accept.
//
// It's the defence against DNS rebinding. A page at evil.example can point that name at
// 127.0.0.1 (or the LAN address Stagehand is on) after it loads, and the visitor's browser
// then treats Stagehand as evil.example: its requests are same-origin as far as the browser
// and the cross-origin guard can tell, and its scripts can read the answers. The one thing
// the attacker can't change is the name the browser puts in Host, which is their own.
type hostGuard struct {
	allowed config.AllowedHosts
	// machine are this machine's names, for the {hostname} placeholder.
	machine []string
}

// newHostGuard builds the guard for allowed, looking up this machine's names if the
// {hostname} placeholder asks for them.
func newHostGuard(ctx context.Context, allowed config.AllowedHosts) *hostGuard {
	g := &hostGuard{allowed: allowed}
	if allowed.Hostname && !allowed.Any {
		g.machine = machineNames(ctx)
	}
	log.Debug("accepting requests for these host names", "any", allowed.Any, "names", allowed.Names,
		"suffixes", allowed.Suffixes, "unqualified", allowed.Unqualified, "machine", g.machine)
	return g
}

// machineNames returns this machine's host name in its short and fully qualified forms, as far
// as they can be found out. The kernel's host name is either one, and the other comes from it:
// the short one by cutting, the long one by asking the resolver, which applies the search
// domain much as a browser's lookup of the short name would.
func machineNames(ctx context.Context) []string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		log.Debug("couldn't get this machine's host name for web.allowed_hosts", "error", err)
		return nil
	}
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	names := []string{h}
	if short, _, ok := strings.Cut(h, "."); ok {
		return append(names, short)
	}
	ctx, cancel := context.WithTimeout(ctx, hostLookupTimeout)
	defer cancel()
	cname, err := net.DefaultResolver.LookupCNAME(ctx, h)
	if err != nil {
		log.Debug("couldn't look up this machine's fully qualified name", "host", h, "error", err)
		return names
	}
	if full := strings.TrimSuffix(strings.ToLower(cname), "."); full != h && strings.HasPrefix(full, h+".") {
		names = append(names, full)
	}
	return names
}

// allows says whether a request for host, as the Host header has it, may be answered.
func (g *hostGuard) allows(host string) bool {
	if g.allowed.Any || host == "" {
		// A browser always sends Host, so a request without one isn't a browser's.
		return true
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	// A browser only sends an address when that's what the user went to, which a rebinding
	// page can't arrange, since it has to be served under a name the attacker controls.
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	// Judged before the trailing dot comes off: "nas." is a fully qualified name, the apex of
	// a top-level domain, where "nas" is one the local resolver completes. Public DNS has no
	// dotless names (ICANN bars address records at a TLD's apex), so only someone already on
	// the network could answer for one.
	if g.allowed.Unqualified && !strings.Contains(host, ".") {
		return true
	}
	host = strings.TrimSuffix(host, ".")
	if slices.Contains(g.allowed.Names, host) || slices.Contains(g.machine, host) {
		return true
	}
	for _, suffix := range g.allowed.Suffixes {
		if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// Handler wraps next with the check. A refusal is logged, since a reverse proxy passing along
// a name nobody listed would otherwise look like a page that simply doesn't load, and the
// message says which setting to change.
func (g *hostGuard) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.allows(r.Host) {
			next.ServeHTTP(w, r)
			return
		}
		log.Warn("refused a request for a host name web.allowed_hosts doesn't accept",
			"host", r.Host, "method", r.Method, "path", r.URL.Path, "remote", r.RemoteAddr)
		http.Error(w, "Stagehand doesn't answer to this host name. If you meant to reach it this way, "+
			"add the name to web.allowed_hosts.", http.StatusForbidden)
	})
}
