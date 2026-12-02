package notify

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeKodi answers JSON-RPC the way Kodi does, recording each call. It reports a scan in
// progress for the first busy polls.
type fakeKodi struct {
	mu    sync.Mutex
	calls []string // method, and the directory for scans
	busy  int
}

func (f *fakeKodi) answer(req rpcRequest) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := req.Method
	var result any = "OK"
	switch req.Method {
	case "VideoLibrary.Scan":
		p, _ := req.Params.(map[string]any)
		call += " " + p["directory"].(string)
	case "XBMC.GetInfoBooleans":
		result = map[string]bool{"library.isscanning": f.busy > 0}
		if f.busy > 0 {
			f.busy--
		}
	}
	f.calls = append(f.calls, call)
	return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}
}

func (f *fakeKodi) scans() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if dir, ok := strings.CutPrefix(c, "VideoLibrary.Scan "); ok {
			out = append(out, dir)
		} else if c == "VideoLibrary.Scan" {
			out = append(out, "")
		}
	}
	return out
}

// serveTCP speaks to one connection at a time, putting an announcement of the kind Kodi sends
// unprompted ahead of every answer, written in pieces, so the client has to find its answer
// in an undelimited stream.
func (f *fakeKodi) serveTCP(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				dec := json.NewDecoder(c)
				for {
					var req rpcRequest
					if err := dec.Decode(&req); err != nil {
						return
					}
					notice := `{"jsonrpc":"2.0","method":"Player.OnPlay","params":{"data":{}}}`
					answer, _ := json.Marshal(f.answer(req))
					out := notice + string(answer)
					c.Write([]byte(out[:len(out)/2]))
					time.Sleep(time.Millisecond)
					c.Write([]byte(out[len(out)/2:]))
				}
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

func (f *fakeKodi) serveHTTP(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "kodi" || p != "secret" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(f.answer(req))
	}))
	t.Cleanup(srv.Close)
	port, _ := strconv.Atoi(srv.URL[strings.LastIndex(srv.URL, ":")+1:])
	return port
}

// Over either transport: a scan per series directory, mapped to Kodi's view of the library,
// each after any scan already running has finished.
func TestKodiUpdateLibrary(t *testing.T) {
	for _, transport := range []string{"tcp", "http"} {
		t.Run(transport, func(t *testing.T) {
			f := &fakeKodi{busy: 2}
			opts := KodiOptions{Hostname: "127.0.0.1", Transport: transport, Username: "kodi", Password: "secret",
				Individual: true, LocalTVDir: "/data/tv/", KodiTVDir: "smb://nas/tv", PollEvery: time.Millisecond}
			if transport == "tcp" {
				opts.TCPPort = f.serveTCP(t)
			} else {
				opts.HTTPPort = f.serveHTTP(t)
			}
			k, err := NewKodi(opts)
			if err != nil {
				t.Fatal(err)
			}
			err = k.UpdateLibrary(context.Background(), []string{"/data/tv/Some_Show", "/data/tvold/Other", "/data/tv/Third/"})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"smb://nas/tv/Some_Show/", "/data/tvold/Other/", "smb://nas/tv/Third/"}
			if got := f.scans(); !slices.Equal(got, want) {
				t.Errorf("scans %q, want %q", got, want)
			}
			f.mu.Lock()
			first := slices.Index(f.calls, "VideoLibrary.Scan smb://nas/tv/Some_Show/")
			polls := 0
			for _, c := range f.calls[:first] {
				if c == "XBMC.GetInfoBooleans" {
					polls++
				}
			}
			f.mu.Unlock()
			if polls != 3 {
				t.Errorf("%d polls before the first scan, want 3 (two busy, one idle)", polls)
			}
		})
	}
}

// Without individual scans, one scan covers everything.
func TestKodiFullScan(t *testing.T) {
	f := &fakeKodi{}
	k, err := NewKodi(KodiOptions{Hostname: "127.0.0.1", TCPPort: f.serveTCP(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := k.UpdateLibrary(context.Background(), []string{"/data/tv/A", "/data/tv/B"}); err != nil {
		t.Fatal(err)
	}
	if got := f.scans(); !slices.Equal(got, []string{""}) {
		t.Errorf("scans %q, want one of everything", got)
	}
}

// Wrong credentials say what to fix.
func TestKodiHTTPUnauthorized(t *testing.T) {
	f := &fakeKodi{}
	k, err := NewKodi(KodiOptions{Hostname: "127.0.0.1", Transport: "http", HTTPPort: f.serveHTTP(t), Toast: true,
		Username: "kodi", Password: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	err = k.Notify(context.Background(), Event{Kind: KindTest, Message: "hi"})
	if err == nil || !strings.Contains(err.Error(), "username and password") {
		t.Errorf("Notify = %v, want a hint about the credentials", err)
	}
}

// A scan that won't finish isn't interrupted: Kodi takes a scan request during a scan as a
// request to stop it.
func TestKodiDoesntInterruptAScan(t *testing.T) {
	f := &fakeKodi{busy: 1 << 30}
	k, err := NewKodi(KodiOptions{Hostname: "127.0.0.1", TCPPort: f.serveTCP(t), PollEvery: time.Millisecond,
		IdleWait: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := k.UpdateLibrary(context.Background(), nil); err == nil {
		t.Error("UpdateLibrary succeeded while Kodi was scanning")
	}
	if got := f.scans(); len(got) != 0 {
		t.Errorf("sent scans %q while Kodi was scanning", got)
	}
}

func TestKodiRemap(t *testing.T) {
	for _, tc := range []struct{ local, kodi, dir, want string }{
		{"/data/tv", "smb://nas/tv/", "/data/tv/Show", "smb://nas/tv/Show/"},
		{"/data/tv", "/mnt/tv", "/data/tvold/Show", "/data/tvold/Show/"},
		{"/data/tv", `D:\TV`, "/data/tv/Show/Sub", `D:\TV\Show\Sub\`},
		{"/data/tv", "", "/data/tv/Show", "/data/tv/Show/"},
	} {
		k := &Kodi{opts: KodiOptions{LocalTVDir: tc.local, KodiTVDir: tc.kodi}}
		if got := k.remap(tc.dir); got != tc.want {
			t.Errorf("remap(%q) from %q to %q = %q, want %q", tc.dir, tc.local, tc.kodi, got, tc.want)
		}
	}
}
