package config

import (
	"fmt"
	"net/netip"
	"strings"
)

// Placeholders that web.allowed_hosts accepts in place of a name.
const (
	// HostsHostname stands for this machine's host name, short and fully qualified.
	HostsHostname = "{hostname}"
	// HostsUnqualified stands for any name without a dot, such as "nas".
	HostsUnqualified = "{unqualified}"
)

// AllowedHosts is web.allowed_hosts parsed: which host names the UI answers to. IP
// addresses aren't in it because they're always accepted.
type AllowedHosts struct {
	// Any turns the check off.
	Any bool
	// Hostname accepts this machine's own names, which are only known at runtime.
	Hostname bool
	// Unqualified accepts any name without a dot.
	Unqualified bool
	// Names are accepted exactly, lowercased and without a trailing dot.
	Names []string
	// Suffixes are accepted with at least one label in front, such as ".local" for
	// "nas.local". Each starts with a dot.
	Suffixes []string
}

// Hosts parses web.allowed_hosts. An entry is a host name, "*." and a domain for any name
// under it, one of the placeholders, or "*" for anything at all. A port or a scheme is a
// mistake, since the check is on the name alone, and an IP address is redundant but harmless.
func (w Web) Hosts() (AllowedHosts, error) {
	var out AllowedHosts
	for _, entry := range w.AllowedHosts {
		e := strings.ToLower(strings.TrimSpace(entry))
		switch {
		case e == "":
			return out, fmt.Errorf("web.allowed_hosts: empty entry")
		case e == "*":
			out.Any = true
			continue
		case e == HostsHostname:
			out.Hostname = true
			continue
		case e == HostsUnqualified:
			out.Unqualified = true
			continue
		case strings.ContainsAny(e, "{}"):
			return out, fmt.Errorf("web.allowed_hosts: %q: unknown placeholder (want %s or %s)",
				entry, HostsHostname, HostsUnqualified)
		}
		if _, err := netip.ParseAddr(strings.Trim(e, "[]")); err == nil {
			continue
		}
		if strings.ContainsAny(e, ":/") {
			return out, fmt.Errorf("web.allowed_hosts: %q: want a host name alone, without a scheme or port", entry)
		}
		name, wild := strings.CutPrefix(e, "*.")
		name = strings.TrimSuffix(name, ".")
		if name == "" || strings.Contains(name, "*") || strings.Contains(name, "..") ||
			strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' }) {
			return out, fmt.Errorf("web.allowed_hosts: %q isn't a host name or a *.domain pattern", entry)
		}
		if wild {
			out.Suffixes = append(out.Suffixes, "."+name)
		} else {
			out.Names = append(out.Names, name)
		}
	}
	return out, nil
}
