package web

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
)

// Every page holds one server-sent event stream, GET /events?page=<path>, which keeps it
// current. A page is made of regions, each an element the stream re-renders whole. The stream
// sends every region the page shows when it connects, which covers the first paint, a tab
// that slept and reconnected, and anything missed while it was away, so nothing has to be
// replayed. After that a region is re-rendered when an event on one of its topics arrives,
// or, for progress regions, when its output changes.

const (
	// coalesceWindow is how long a stream collects structural events before re-rendering what
	// they affect, so a burst of changes (a check saving results for twenty episodes, say)
	// becomes one push instead of twenty.
	coalesceWindow = 250 * time.Millisecond
	// keepaliveInterval keeps proxies from closing a stream that has been quiet a while.
	keepaliveInterval = 30 * time.Second
	// progressInterval is how often progress regions are re-rendered while downloads run.
	progressInterval = time.Second
	// externalEvery is how many progress intervals pass between looks for changes another
	// process (the CLI) made to the database, which this process has no other way to hear of.
	externalEvery = 2
	// subscriberBuffer is how many events a stream can fall behind by before it starts
	// dropping them. A stream that drops re-renders everything, so this only needs to cover
	// an ordinary burst.
	subscriberBuffer = 64
)

// region is one live part of a page.
type region struct {
	// id is the element the region renders into.
	id string
	// topics are the events that make the region stale.
	topics []events.Topic
	// progress regions are re-rendered every progressInterval, and sent when they've changed.
	progress bool
	// render returns the region's content, which replaces the element's (morphed, so client
	// state inside survives).
	render func(ctx context.Context, v *view) (templ.Component, error)
	// parts, set instead of render, makes the region several elements whose number varies,
	// such as a progress cell per download. Each is sent on its own, and only parts whose
	// element is on the page apply.
	parts func(ctx context.Context, v *view) ([]regionPart, error)
}

// regionPart is one element of a region made of several.
type regionPart struct {
	id      string
	content templ.Component
}

// contents returns what the region renders, as one part per element.
func (rg region) contents(ctx context.Context, v *view) ([]regionPart, error) {
	if rg.parts != nil {
		return rg.parts(ctx, v)
	}
	c, err := rg.render(ctx, v)
	if err != nil {
		return nil, err
	}
	return []regionPart{{rg.id, c}}, nil
}

// globalRegions are in the layout, so every page shows them.
var globalRegions = []region{
	{id: "global-progress", progress: true, render: renderGlobalProgress},
}

// pageRegions are the regions each page shows besides the global ones, by the page's path.
var pageRegions = map[string][]region{}

// regionsFor returns the regions of the page at path, whose stream was asked for with query.
// An unknown page gets the global ones, which every page has. Any page gets the versions
// dialog's too when its stream says the dialog is open.
func regionsFor(path string, query url.Values) []region {
	return slices.Concat(globalRegions, pageRegions[path], versionsRegions(query))
}

// view is what regions render from. Each push reads what it needs once, however many regions
// want it.
type view struct {
	m *manager.Manager
	// query is the page's query string, which some pages render from (the Downloads page's
	// completed range, say).
	query url.Values
	queue []manager.QueueEntry
	// loaded says queue has been read (or was handed over by the progress feed).
	loaded   bool
	queueErr error
	// banners holds which series have a banner, once read.
	banners map[int64]bool
	// library is the subscribed series with their counts, once read.
	library []manager.LibraryEntry
	// adds are the adds the UI has started, which the add series page follows.
	adds *addTracker
}

func newView(m *manager.Manager, query url.Values) *view {
	return &view{m: m, query: query}
}

// Queue returns the download queue, reading it on first use.
func (v *view) Queue(ctx context.Context) ([]manager.QueueEntry, error) {
	if !v.loaded {
		v.queue, v.queueErr = v.m.Queue(ctx)
		v.loaded = true
	}
	return v.queue, v.queueErr
}

// Banners returns which series have a banner, reading it on first use. Rows of a series
// without one leave the image out, which would only fetch a 404. A failed read counts as
// every series having one, since a missing banner costs no more than a 404.
func (v *view) Banners(ctx context.Context) map[int64]bool {
	if v.banners == nil {
		b, err := v.m.SeriesWithBanner(ctx)
		if err != nil {
			log.Debug("couldn't read which series have banners", "error", err)
			return nil
		}
		v.banners = b
	}
	return v.banners
}

// handleEvents streams a page's live updates until the browser goes away or the server shuts
// down.
func (w *Web) handleEvents(rw http.ResponseWriter, r *http.Request) {
	fl, ok := rw.(http.Flusher)
	if !ok {
		http.Error(rw, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	// Everything but page is the page's own query, which its regions may render from.
	query := r.URL.Query()
	page := query.Get("page")
	query.Del("page")
	s := &stream{w: w, rw: rw, fl: fl, ctx: withBase(r.Context(), w.base), regions: regionsFor(page, query),
		last: map[string]string{}}
	fresh := func() *view {
		v := newView(w.manager, query)
		v.adds = w.adds
		return v
	}

	topics := []events.Topic{events.TopicToast}
	wantProgress := false
	for _, rg := range s.regions {
		for _, t := range rg.topics {
			if !slices.Contains(topics, t) {
				topics = append(topics, t)
			}
		}
		wantProgress = wantProgress || rg.progress
	}
	sub := w.manager.Events().Subscribe(subscriberBuffer, topics...)
	defer sub.Close()
	var ticks <-chan []manager.QueueEntry
	if wantProgress {
		var stop func()
		ticks, stop = w.progress.subscribe()
		defer stop()
	}

	h := rw.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	// nginx buffers responses unless told otherwise, which would hold every push back.
	h.Set("X-Accel-Buffering", "no")
	rw.WriteHeader(http.StatusOK)

	log.Debug("live updates connected", "page", page, "query", query.Encode(), "regions", len(s.regions))
	defer log.Debug("live updates disconnected", "page", page)
	if !s.push(s.regions, fresh(), false) {
		return
	}

	keepalive := time.NewTicker(keepaliveInterval)
	defer keepalive.Stop()
	// coalesce runs while structural events are being collected, and is nil otherwise.
	var coalesce <-chan time.Time
	stale := map[string]bool{}
	drops := sub.Drops()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-w.done:
			return
		case ev, ok := <-sub.Events():
			if !ok {
				return
			}
			if ev.Topic == events.TopicToast {
				if !s.toast(ev.Toast) {
					return
				}
				continue
			}
			for _, rg := range s.regions {
				if slices.Contains(rg.topics, ev.Topic) {
					stale[rg.id] = true
				}
			}
			if coalesce == nil {
				coalesce = time.After(coalesceWindow)
			}
		case <-coalesce:
			coalesce = nil
			var due []region
			if n := sub.Drops(); n != drops {
				// Some events never arrived, so nothing can be trusted to be current.
				log.Debug("live updates fell behind, re-rendering everything", "page", page, "drops", n-drops)
				drops = n
				due = s.regions
			} else {
				for _, rg := range s.regions {
					if stale[rg.id] {
						due = append(due, rg)
					}
				}
			}
			clear(stale)
			if !s.push(due, fresh(), false) {
				return
			}
		case q := <-ticks:
			var due []region
			for _, rg := range s.regions {
				if rg.progress {
					due = append(due, rg)
				}
			}
			v := fresh()
			v.queue, v.loaded = q, true
			if !s.push(due, v, true) {
				return
			}
		case <-keepalive.C:
			if !s.write([]byte(": keepalive\n\n")) {
				return
			}
		}
		// Drops are noticed even when no event of this stream's topics arrives to wake it, as
		// long as something does. A stream that's dropping is busy by definition.
		if n := sub.Drops(); n != drops && coalesce == nil {
			coalesce = time.After(coalesceWindow)
		}
	}
}

// stream is one connected page.
type stream struct {
	w       *Web
	rw      http.ResponseWriter
	fl      http.Flusher
	ctx     context.Context
	regions []region
	// last is the content each region was last sent with, so progress ticks send only what
	// changed.
	last map[string]string
}

// push renders the regions into one event and sends it. With onlyChanged, regions whose
// content is what was last sent are left out, and nothing is sent if that's all of them. It
// reports whether the stream is still writable.
func (s *stream) push(regions []region, v *view, onlyChanged bool) bool {
	var buf bytes.Buffer
	for _, rg := range regions {
		parts, err := rg.contents(s.ctx, v)
		if err != nil {
			// Left as it was. The next push that covers it tries again.
			log.Debug("not rendering a live region", "region", rg.id, "error", err)
			continue
		}
		for _, p := range parts {
			var html bytes.Buffer
			if err := p.content.Render(s.ctx, &html); err != nil {
				log.Error("rendering a live region failed", "region", p.id, "error", err)
				continue
			}
			if onlyChanged && s.last[p.id] == html.String() {
				continue
			}
			s.last[p.id] = html.String()
			inner := templ.WithChildren(s.ctx, templ.Raw(html.String()))
			if err := partial("#"+p.id, "innerMorph").Render(inner, &buf); err != nil {
				log.Error("rendering a live region failed", "region", p.id, "error", err)
			}
		}
	}
	if buf.Len() == 0 {
		return true
	}
	return s.write(sseData(buf.Bytes()))
}

// toast sends a toast to the page.
func (s *stream) toast(t *events.Toast) bool {
	if t == nil {
		return true
	}
	var buf bytes.Buffer
	if err := partial("#toast-sink", "beforeend").Render(templ.WithChildren(s.ctx, toastMarker(*t)), &buf); err != nil {
		log.Error("rendering a toast failed", "error", err)
		return true
	}
	return s.write(sseData(buf.Bytes()))
}

func (s *stream) write(b []byte) bool {
	if _, err := s.rw.Write(b); err != nil {
		return false
	}
	s.fl.Flush()
	return true
}

// sseData frames HTML as one unnamed server-sent event. The browser joins data lines back up
// with newlines, so each line of the HTML gets a field of its own.
func sseData(html []byte) []byte {
	var out bytes.Buffer
	for line := range strings.SplitSeq(strings.TrimRight(string(html), "\n"), "\n") {
		out.WriteString("data: ")
		out.WriteString(line)
		out.WriteByte('\n')
	}
	out.WriteByte('\n')
	return out.Bytes()
}

// progressFeed reads the queue once a progress interval for every stream showing progress, so
// a dozen open tabs cost one read a second, not a dozen. It only runs while some stream is
// subscribed, which every page's is (global progress is on all of them), so it also looks for
// changes made by other processes, which reach the streams as ordinary events.
type progressFeed struct {
	m *manager.Manager

	mu   sync.Mutex
	subs map[chan []manager.QueueEntry]struct{}
	stop context.CancelFunc
}

func newProgressFeed(m *manager.Manager) *progressFeed {
	return &progressFeed{m: m, subs: map[chan []manager.QueueEntry]struct{}{}}
}

// subscribe returns a channel of queue readings and the function that ends the subscription.
// The channel holds only the latest reading: a stream that's slow to take one gets the newer
// one instead, which is all it would want.
func (f *progressFeed) subscribe() (<-chan []manager.QueueEntry, func()) {
	ch := make(chan []manager.QueueEntry, 1)
	f.mu.Lock()
	f.subs[ch] = struct{}{}
	if f.stop == nil {
		ctx, cancel := context.WithCancel(context.Background())
		f.stop = cancel
		go f.run(ctx)
	}
	f.mu.Unlock()
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.subs, ch)
		if len(f.subs) == 0 && f.stop != nil {
			f.stop()
			f.stop = nil
		}
	}
}

func (f *progressFeed) run(ctx context.Context) {
	log.Debug("progress feed started")
	defer log.Debug("progress feed stopped")
	t := time.NewTicker(progressInterval)
	defer t.Stop()
	// A reading to compare the next one with, so what changed before anyone was watching
	// isn't announced: each stream rendered everything when it connected.
	f.m.NoticeExternalChanges(ctx)
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if n%externalEvery == 0 {
			f.m.NoticeExternalChanges(ctx)
		}
		q, err := f.m.Queue(ctx)
		if err != nil {
			if ctx.Err() == nil {
				log.Debug("progress feed couldn't read the queue", "error", err)
			}
			continue
		}
		f.mu.Lock()
		for ch := range f.subs {
			// This is the only sender, so once the stale reading is taken out there's room.
			select {
			case <-ch:
			default:
			}
			ch <- q
		}
		f.mu.Unlock()
	}
}
