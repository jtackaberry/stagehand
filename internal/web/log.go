package web

import (
	"bytes"
	"context"
	"html"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
)

// The Log page shows the log's in-memory buffer and then tails it. It isn't a region like the
// rest of the UI: regions are re-rendered whole and sent again on every connect, which here
// would be the entire buffer each time a tab wakes up. Instead the page is rendered with what
// the buffer holds, and its stream appends what follows.
//
// Nothing on the path that sends lines may log, at any level, or an open page would feed
// itself forever.

const (
	logPath = "/log"
	// logAfterParam is the stream's query parameter naming the last line the page was
	// rendered with.
	logAfterParam  = "after"
	logTimeFormat  = "2006-01-02T15:04:05.000000"
	logBufferKey   = "misc.logbuffer"
	lastEventIDKey = "Last-Event-ID"
)

func init() {
	pageRegions[logPath] = []region{{
		id:     "log-status",
		topics: []events.Topic{events.TopicSettings},
		accepts: func(ev events.Event) bool {
			return ev.Setting == logBufferKey
		},
		render: func(context.Context, *view) (templ.Component, error) {
			return logStatus(log.BufferSize()), nil
		},
	}}
}

// newLogRun makes up the token that tells one process's line numbers from another's, since
// they begin again with each.
func newLogRun() string {
	return strconv.FormatUint(uint64(rand.Uint32()), 16)
}

// logID names a place in the log, as the stream's event id.
func logID(run string, seq uint64) string {
	return run + "-" + strconv.FormatUint(seq, 10)
}

func (w *Web) handleLog(rw http.ResponseWriter, r *http.Request) {
	snap := log.Buffered(0)
	var lines strings.Builder
	for _, e := range snap.Entries {
		writeLogLine(&lines, e)
	}

	// The page's stream URL carries its query, which is how the stream learns where this
	// page's lines end.
	r = r.Clone(r.Context())
	r.URL.RawQuery = logAfterParam + "=" + logID(w.logRun, snap.Last)
	w.render(rw, r, http.StatusOK, logPage(page{Title: "Log", Section: sectionLog}, log.BufferSize(), lines.String()))
}

// logTail is one stream's place in the log.
type logTail struct {
	run   string
	after uint64
	// restarted says the page's lines are from an earlier process, which is yet to be said.
	restarted bool
	broken    bool
}

// newLogTail finds where a stream carries on from. A reconnecting stream says which batch it
// saw last, which is newer than the place in its URL.
func newLogTail(run string, r *http.Request) *logTail {
	id := r.Header.Get(lastEventIDKey)
	if id == "" {
		id = r.URL.Query().Get(logAfterParam)
	}
	t := &logTail{run: run}
	from, seq, ok := strings.Cut(id, "-")
	n, err := strconv.ParseUint(seq, 10, 64)
	switch {
	case !ok || err != nil:
	case from != run:
		t.restarted = true
	default:
		t.after = n
	}
	return t
}

// sendLog appends the lines the page doesn't have yet. It reports whether the stream is
// still writable.
func (s *stream) sendLog(t *logTail) bool {
	if t.broken {
		return true
	}
	snap := log.Buffered(t.after)
	if !t.restarted && len(snap.Entries) == 0 && snap.Missed == 0 {
		return true
	}

	var lines strings.Builder
	if t.restarted {
		writeLogDivider(&lines, "Stagehand restarted")
	}
	if snap.Missed > 0 {
		writeLogDivider(&lines, plural(int(snap.Missed), "line", "lines")+" missed")
	}
	for _, e := range snap.Entries {
		writeLogLine(&lines, e)
	}

	var buf bytes.Buffer
	ctx := templ.WithChildren(s.ctx, templ.Raw(lines.String()))
	if err := partial("#log-lines", "beforeend").Render(ctx, &buf); err != nil {
		// Said once, since saying it for every batch would make a batch of its own.
		t.broken = true
		log.Error("sending log lines failed", "error", err)
		return true
	}
	t.after, t.restarted = snap.Last, false
	return s.write(append([]byte("id: "+logID(t.run, snap.Last)+"\n"), sseData(buf.Bytes())...))
}

func writeLogDivider(b *strings.Builder, text string) {
	b.WriteString(`<div class="log-divider">`)
	b.WriteString(html.EscapeString(text))
	b.WriteString("</div>")
}

// writeLogLine writes an entry as the console shows it. It's written by hand rather than
// from a template because the line's whitespace is shown as it is, and there may be
// thousands of them.
func writeLogLine(b *strings.Builder, e log.Entry) {
	level := log.GetLevelAsString(e.Level)
	b.WriteString(`<div class="log-line"><span class="log-faint">`)
	b.WriteString(e.Time.Format(logTimeFormat))
	b.WriteString(`</span> <span class="log-` + level + `">`)
	b.WriteString(strings.ToUpper(level))
	b.WriteString("</span>")
	if e.Message != "" {
		b.WriteByte(' ')
		b.WriteString(logText(e.Message))
	}
	for _, a := range e.Attrs {
		b.WriteByte(' ')
		if a.Key == "err" {
			b.WriteString(`<span class="log-error">` + logText(a.Key+"="+logQuote(a.Value)) + "</span>")
			continue
		}
		b.WriteString(`<span class="log-faint">` + logText(a.Key) + "=</span>")
		b.WriteString(logText(logQuote(a.Value)))
	}
	b.WriteString("</div>")
}

// logText makes text safe to put in a line. A bare carriage return has to go as well as the
// HTML characters, since the event stream would take it for the end of a line.
func logText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return html.EscapeString(s)
}

// logQuote quotes an attribute's value where it couldn't otherwise be told where it ends.
func logQuote(s string) string {
	needs := s == "" || strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r) || r == '"' || r == '='
	})
	if needs {
		return strconv.Quote(s)
	}
	return s
}
