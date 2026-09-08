package httpx

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// A misconfigured proxy that is silently ignored is worse than one that fails, because the
// symptom is traffic quietly taking the wrong route. This checks the option is actually wired.
func TestProxyIsUsed(t *testing.T) {
	var proxied atomic.Int64
	var sawAbsoluteURL atomic.Bool

	// A proxy receives the full URL in the request line rather than just the path.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		sawAbsoluteURL.Store(strings.HasPrefix(r.RequestURI, "http://"))
		fmt.Fprint(w, "from the proxy")
	}))
	defer proxy.Close()

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(Options{Proxy: proxyURL})
	if err != nil {
		t.Fatal(err)
	}

	// A host that does not resolve, so a response can only have come via the proxy.
	resp, err := client.Get("http://stagehand.invalid/series/1")
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	if got := body(t, resp); got != "from the proxy" {
		t.Errorf("body = %q, want the proxy's response", got)
	}
	if got := proxied.Load(); got != 1 {
		t.Errorf("the proxy saw %d requests, want 1", got)
	}
	if !sawAbsoluteURL.Load() {
		t.Error("the proxy did not receive an absolute URL, so it was not being used as a proxy")
	}
}

// A bind address that cannot be resolved has to be reported when the client is built, naming the
// value, rather than turning into a dial failure on the first request.
func TestBindAddressIsValidated(t *testing.T) {
	t.Parallel()
	_, err := New(Options{BindAddress: "not-an-address"})
	if err == nil {
		t.Fatal("New accepted an unusable bind address")
	}
	if !strings.Contains(err.Error(), "not-an-address") {
		t.Errorf("error %q does not name the offending value", err)
	}
}

// And a usable one has to actually reach the dialer, or the setting does nothing.
//
// Binding to 127.0.0.2 rather than 127.0.0.1 is what makes this test mean anything: dialling
// loopback without a local address of our own would produce 127.0.0.1 regardless, so asserting
// that would pass whether or not the option was wired to anything. Linux routes all of
// 127.0.0.0/8 to loopback without configuration, which other platforms do not, so this is the
// one test here that has to care where it runs.
func TestBindAddressIsUsed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs an extra loopback address, which only Linux provides unconfigured")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// RemoteAddr is the local address the request was dialled from.
		fmt.Fprint(w, r.RemoteAddr)
	}))
	defer server.Close()

	client, err := New(Options{BindAddress: "127.0.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	from := body(t, get(t, client, server.URL+"/x"))
	if !strings.HasPrefix(from, "127.0.0.2:") {
		t.Errorf("request arrived from %q, want it dialled from the configured 127.0.0.2", from)
	}
}
