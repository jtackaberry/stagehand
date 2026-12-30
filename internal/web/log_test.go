package web

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
)

// logServer serves the UI over a manager with no store, which the Log page doesn't need.
func logServer(t *testing.T) (*Web, *httptest.Server) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w := New(manager.New(ctx, &app.App{}, manager.Options{}), "")
	mux := http.NewServeMux()
	w.Routes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(w.Shutdown)
	return w, srv
}

// nextBatch reads the stream up to its next event that has an id, which is a batch of lines.
func nextBatch(t *testing.T, sc *bufio.Scanner) (id, data string) {
	t.Helper()
	for sc.Scan() {
		switch line := sc.Text(); {
		case strings.HasPrefix(line, "id: "):
			id = strings.TrimPrefix(line, "id: ")
		case line == "" && id != "":
			return id, data
		case line == "":
			data = ""
		case strings.HasPrefix(line, "data: "):
			data += strings.TrimPrefix(line, "data: ") + "\n"
		}
	}
	t.Fatalf("the stream ended without a batch: %v", sc.Err())
	return "", ""
}

func connectLog(t *testing.T, url, lastID string) *bufio.Scanner {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if lastID != "" {
		req.Header.Set(lastEventIDKey, lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return bufio.NewScanner(resp.Body)
}

// wantLines checks which of the test's lines a piece of markup holds.
func wantLines(t *testing.T, what, got string, want ...string) {
	t.Helper()
	found := regexp.MustCompile(`tail-test-[a-z]+`).FindAllString(got, -1)
	if strings.Join(found, " ") != strings.Join(want, " ") {
		t.Errorf("%s holds lines %v, want %v", what, found, want)
	}
}

// The page's lines and its stream's join up with nothing repeated or left out, a reconnecting
// stream gets only what followed its last batch, and lines from an earlier process are
// followed by a note of the restart.
func TestLogTail(t *testing.T) {
	_, srv := logServer(t)
	// The buffer is the process's, so it's emptied of what earlier tests logged.
	for _, size := range []int{0, log.DefaultBufferSize} {
		if err := log.SetOptions(log.Options{BufferSize: log.Option(size)}); err != nil {
			t.Fatal(err)
		}
	}
	log.Info("tail-test-before")

	resp, err := http.Get(srv.URL + "/log")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body strings.Builder
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		body.WriteString(sc.Text() + "\n")
	}
	wantLines(t, "the page", body.String(), "tail-test-before")
	m := regexp.MustCompile(`hx-sse:connect="([^"]+)"`).FindStringSubmatch(body.String())
	if m == nil {
		t.Fatal("the page has no stream")
	}
	url := srv.URL + strings.ReplaceAll(m[1], "&amp;", "&")

	log.Info("tail-test-between")
	stream := connectLog(t, url, "")
	id, data := nextBatch(t, stream)
	wantLines(t, "the first batch", data, "tail-test-between")

	log.Info("tail-test-live")
	id, data = nextBatch(t, stream)
	wantLines(t, "the live batch", data, "tail-test-live")

	log.Info("tail-test-away")
	_, data = nextBatch(t, connectLog(t, url, id))
	wantLines(t, "the reconnected batch", data, "tail-test-away")

	_, data = nextBatch(t, connectLog(t, url, "0ld-99"))
	if !strings.Contains(data, "Stagehand restarted") {
		t.Errorf("no note of the restart in %q", data)
	}
	wantLines(t, "after a restart", data, "tail-test-before", "tail-test-between", "tail-test-live", "tail-test-away")
}

// Sending a batch logs nothing, even with everything being logged, or an open page would
// feed itself.
func TestSendLogIsSilent(t *testing.T) {
	level := log.GetLevel()
	log.SetLevel(log.LevelTrace)
	t.Cleanup(func() { log.SetLevel(level) })
	log.Info("something to send")

	rec := httptest.NewRecorder()
	s := &stream{rw: rec, rc: http.NewResponseController(rec), ctx: context.Background()}
	before := log.Buffered(0).Last
	s.sendLog(&logTail{run: "r"})
	if after := log.Buffered(0).Last; after != before || rec.Body.Len() == 0 {
		t.Errorf("sent %d bytes and logged %d lines", rec.Body.Len(), after-before)
	}
}

// A line's parts can't break out of their markup or the event stream's framing.
func TestLogLineEscaping(t *testing.T) {
	var b strings.Builder
	writeLogLine(&b, log.Entry{Level: log.LevelInfo, Message: "a <b>\rdata: x", Attrs: []log.EntryAttr{
		{Key: "path", Value: "/a b"}, {Key: "n", Value: "1"}, {Key: "empty", Value: ""}}})
	got := b.String()
	for _, want := range []string{"a &lt;b&gt;\ndata: x", "&#34;/a b&#34;", "n=</span>1 ", "empty=</span>&#34;&#34;"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
}
