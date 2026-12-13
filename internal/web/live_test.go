package web

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/manager"
)

// A stream gets the toasts for everyone and those addressed to its own tab, which it names in
// the request header, and not those addressed to another tab.
func TestStreamToastAudience(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// No store: the page's regions fail to render and are left out, so only toasts are sent.
	m := manager.New(ctx, &app.App{}, manager.Options{})
	w := New(m, "")
	mux := http.NewServeMux()
	w.Routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer w.Shutdown()

	title := regexp.MustCompile(`data-templ-title="([^"]*)"`)
	connect := func(tab string) <-chan string {
		req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/events?page=/nowhere", nil)
		if err != nil {
			t.Fatal(err)
		}
		if tab != "" {
			req.Header.Set(tabHeader, tab)
		}
		titles := make(chan string, 16)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				if m := title.FindStringSubmatch(sc.Text()); m != nil {
					titles <- m[1]
				}
			}
		}()
		return titles
	}
	a, b, none := connect("tab-a"), connect("tab-b"), connect("")

	// Streams subscribe as they connect, which the test can't see, so a broadcast is sent
	// until every stream has had one.
	publish := func(title, audience string) {
		m.Events().Publish(events.Event{Topic: events.TopicToast,
			Toast: &events.Toast{Title: title, Type: events.ToastInfo, Audience: audience}})
	}
	deadline := time.After(5 * time.Second)
	for _, ch := range []<-chan string{a, b, none} {
		for ready := false; !ready; {
			publish("ready", "")
			select {
			case <-ch:
				ready = true
			case <-time.After(50 * time.Millisecond):
			case <-deadline:
				t.Fatal("a stream never connected")
			}
		}
	}
	publish("for a", "tab-a")
	publish("for b", "tab-b")
	publish("for everyone", "")

	got := func(ch <-chan string) []string {
		var out []string
		for {
			select {
			case s := <-ch:
				if s == "ready" {
					continue
				}
				out = append(out, s)
				if s == "for everyone" {
					return out
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("got %q, then nothing", out)
			}
		}
	}
	for _, c := range []struct {
		name string
		ch   <-chan string
		want []string
	}{
		{"tab a", a, []string{"for a", "for everyone"}},
		{"tab b", b, []string{"for b", "for everyone"}},
		{"no tab", none, []string{"for everyone"}},
	} {
		if s := got(c.ch); !slices.Equal(s, c.want) {
			t.Errorf("%s got %q, want %q", c.name, s, c.want)
		}
	}
}

// A page that shows an operation's outcome itself (the add page, moving on to the new series
// with its toast) doesn't also get the toast announcing it. A toast about another operation,
// or about none, still comes.
func TestStreamToastReportedByPage(t *testing.T) {
	rec := httptest.NewRecorder()
	s := &stream{rw: rec, fl: rec, ctx: context.Background(), tab: "tab-a", regions: []region{
		{id: "status", reports: func(*view) string { return "refresh-7" }},
	}}
	for _, task := range []string{"refresh-7", "refresh-8", ""} {
		s.toast(&events.Toast{Title: "about " + task, Type: events.ToastSuccess, Audience: "tab-a", Task: task}, &view{})
	}
	var got []string
	for _, m := range regexp.MustCompile(`data-templ-title="([^"]*)"`).FindAllStringSubmatch(rec.Body.String(), -1) {
		got = append(got, m[1])
	}
	if want := []string{"about refresh-8", "about "}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}
