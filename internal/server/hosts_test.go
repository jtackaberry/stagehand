package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.urandom.ca/stagehand/internal/config"
)

// TestHostGuard covers the names a rebinding page could send, which must be refused, and the
// ways people really reach the UI, which mustn't be.
func TestHostGuard(t *testing.T) {
	t.Parallel()
	allowed, err := config.Web{AllowedHosts: []string{
		"localhost", "{hostname}", "{unqualified}", "*.local", "Stagehand.Example.com",
	}}.Hosts()
	if err != nil {
		t.Fatalf("Hosts: %v", err)
	}
	// Set by hand, so the test doesn't depend on the machine it runs on.
	g := &hostGuard{allowed: allowed, machine: []string{"anya.d.urandom.ca", "anya"}}

	for host, want := range map[string]bool{
		"":                                   true,
		"127.0.0.1:8088":                     true,
		"192.168.1.10:8088":                  true,
		"[::1]:8088":                         true,
		"[fe80::1]":                          true,
		"localhost:8088":                     true,
		"nas:8088":                           true,
		"anya.d.urandom.ca:8088":             true,
		"ANYA.d.urandom.ca.":                 true,
		"nas.local:8088":                     true,
		"stagehand.example.com":              true,
		"stagehand.example.com.:80":          true,
		"evil.example:8088":                  false,
		"evil.example.":                      false,
		"local":                              true, // Unqualified, not because of *.local.
		".local":                             false,
		"nas.:8088":                          false, // A top-level domain's apex, not a local name.
		"stagehand.example.com.evil.example": false,
		"127.0.0.1.evil.example":             false,
	} {
		if got := g.allows(host); got != want {
			t.Errorf("allows(%q) = %v, want %v", host, got, want)
		}
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "evil.example:8088"
	g.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a refused request reached the handler")
	})).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("refusal status = %d, want 403", rec.Code)
	}

	// Without {unqualified}, only the names given are let through.
	strict := &hostGuard{allowed: config.AllowedHosts{Names: []string{"localhost"}}}
	if strict.allows("nas:8088") {
		t.Error("an unqualified name got through without {unqualified}")
	}

	for _, bad := range []string{"", "{host}", "http://nas", "nas:8088", "*nas", "foo.*.com", "a..b"} {
		if _, err := (config.Web{AllowedHosts: []string{bad}}).Hosts(); err == nil {
			t.Errorf("Hosts accepted %q", bad)
		}
	}
}
