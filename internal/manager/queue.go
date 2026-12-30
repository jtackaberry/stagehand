package manager

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// errQueueBusy means the queue is already being processed in this process.
var errQueueBusy = errors.New("the download queue is already being processed")

// queue is the state of a manager's queue processor: which downloads run where, which episodes
// it won't start again for now, and what has arrived since it was last idle.
type queue struct {
	// wake, buffered to one, makes the processor look at the queue again. A wake while one is
	// pending is absorbed by it, since that one sees the same state.
	wake chan struct{}

	mu sync.Mutex
	// live holds every download running in this process, by episode, whoever started it.
	// Downloads register themselves, so a download asked for directly takes a slot too.
	live map[int64]*liveDownload
	// started holds the downloads the processor started and hasn't seen end. It's what keeps
	// a download from being started twice in the moment before it registers itself as live.
	started map[int64]bool
	// held are episodes not to start again until released, with why.
	held map[int64]string
	// halted, when set, stops new downloads starting: a retriever was unusable, and every
	// download would fail the same way. haltedAt is when it was set.
	halted   error
	haltedAt time.Time
	// haltHeld are the episodes held because their download found the retriever unusable,
	// which lifting the halt releases: their failure wasn't theirs.
	haltHeld map[int64]bool
	// batch is what downloads produced since the processor was last idle.
	batch []*download.Result
	// holds counts the holds on starting downloads (see hold), such as a change to misc.tvdir
	// under way, which mustn't start one under the old directory.
	holds int

	serving  bool
	limit    int
	count    int
	progress func(*tv.Candidate, retrieve.Progress)
}

// liveDownload is one download running in this process.
type liveDownload struct {
	// preempt stops the download to free its slot, keeping its partial.
	preempt    context.CancelCauseFunc
	preempting bool
	progress   *DownloadProgress
}

// stop preempts the download, freeing its slot and keeping its partial. Until it has stopped
// it still counts as live, but not as running: nothing new starts for the episode meanwhile.
// Call it with the queue locked.
func (l *liveDownload) stop(cause error) {
	l.preempting = true
	l.preempt(cause)
}

// DownloadProgress is how far a download running in this process has got.
type DownloadProgress struct {
	CandidateID int64  `json:"candidate_id"`
	Filename    string `json:"filename"`
	Position    int64  `json:"position"`
	// Total is zero when the size isn't known.
	Total int64 `json:"total,omitempty"`
	// Rate is bytes per second, smoothed.
	Rate      int64     `json:"rate"`
	UpdatedAt time.Time `json:"updated_at"`
}

func newQueue() *queue {
	return &queue{wake: make(chan struct{}, 1), live: map[int64]*liveDownload{}, started: map[int64]bool{},
		held: map[int64]string{}, haltHeld: map[int64]bool{}}
}

// register records a download of the episode running in this process, returning the function
// that records its end. It's called by every download, however it was started.
func (q *queue) register(episodeID int64, preempt context.CancelCauseFunc) func() {
	q.mu.Lock()
	q.live[episodeID] = &liveDownload{preempt: preempt}
	q.mu.Unlock()
	// The processor may be waiting to preempt it, and couldn't until now.
	poke(q.wake)
	return func() {
		q.mu.Lock()
		delete(q.live, episodeID)
		q.mu.Unlock()
	}
}

func (q *queue) report(episodeID int64, c *tv.Candidate, p retrieve.Progress) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if l := q.live[episodeID]; l != nil {
		l.progress = &DownloadProgress{CandidateID: c.ID, Filename: c.Filename, Position: p.Position, Total: p.Total,
			Rate: p.Rate, UpdatedAt: time.Now()}
	}
}

// liveEpisodes returns the episodes with a download running in this process, stopping or not.
func (q *queue) liveEpisodes() []int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Collect(maps.Keys(q.live))
}

// stop preempts the episode's download in this process, keeping its partial, and reports
// whether there was one. One already stopping counts, since it hasn't stopped yet either.
func (q *queue) stop(episodeID int64, cause error) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := q.live[episodeID]
	if l == nil {
		return false
	}
	if !l.preempting {
		l.stop(cause)
	}
	return true
}

// hold stops the processor starting downloads until the returned release is called. Holds
// nest, and downloads already running carry on.
func (q *queue) hold() (release func()) {
	q.mu.Lock()
	q.holds++
	q.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			q.mu.Lock()
			q.holds--
			q.mu.Unlock()
			poke(q.wake)
		})
	}
}

// release lets the processor start these episodes again, or every held episode when none are
// named, and lifts a halt along with the latter. It reports whether a halt was lifted.
func (q *queue) release(episodeIDs ...int64) bool {
	q.mu.Lock()
	lifted := false
	if len(episodeIDs) == 0 {
		clear(q.held)
		lifted = q.unhalt()
	}
	for _, id := range episodeIDs {
		delete(q.held, id)
	}
	q.mu.Unlock()
	poke(q.wake)
	return lifted
}

// unhalt lifts a halt and releases the episodes it held, reporting whether there was one.
// Call it with the queue locked.
func (q *queue) unhalt() bool {
	had := q.halted != nil
	q.halted, q.haltedAt = nil, time.Time{}
	for id := range q.haltHeld {
		delete(q.held, id)
	}
	clear(q.haltHeld)
	return had
}

// Halt says why the queue processor has stopped starting downloads, when it has.
type Halt struct {
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

// QueueHalt returns why downloads aren't being started, or nil when they are. A retriever
// found unusable (Easynews unreachable, or refusing the credentials) halts the queue, since
// every download would fail the same way, until the next check, a retry or ResumeQueue.
func (m *Manager) QueueHalt() *Halt {
	q := m.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.halted == nil {
		return nil
	}
	return &Halt{Reason: q.halted.Error(), Since: q.haltedAt}
}

// ResumeQueue lifts a halt, so the queue processor tries starting downloads again at once. If
// the retriever is still unusable, the next download halts it again.
func (m *Manager) ResumeQueue() {
	q := m.queue
	q.mu.Lock()
	lifted := q.unhalt()
	q.mu.Unlock()
	poke(q.wake)
	if lifted {
		log.Info("download queue resumed")
		m.publishQueue()
	}
}

// serveOptions shape one run of the queue processor.
type serveOptions struct {
	// untilIdle returns once nothing is running and nothing more can be started, which is a
	// drain. Otherwise it runs until ctx is cancelled.
	untilIdle bool
	// limit stops starting downloads after this many. Zero is no limit.
	limit int
	// progress, when set, hears about every download the processor starts.
	progress func(*tv.Candidate, retrieve.Progress)
}

// serve runs the queue processor. Whenever something changes (a download ending, a check
// finishing, the queue being rearranged) and once a minute regardless, it lines the downloads
// running in this process up with the head of the queue: with retrievers.parallel slots, the
// first that many episodes it could download. One that has moved into the head is started, and
// one pushed out of it is preempted, keeping its partial to resume when its turn comes again.
//
// An episode whose download fails isn't started again until released, which a finished check
// does. A failed candidate stays selectable until it's out of attempts, and retrying it at once
// would only spend another attempt the same way. A download cancelled through its handle is held
// too, or it would start again the moment it stopped.
//
// What arrives is announced whenever the processor goes idle, so a run of downloads makes one
// notification, and again when it stops.
//
// Cancelling ctx stops new downloads starting. Those running belong to the manager and stop when
// it does, or when cancelled through their handles, and serve waits for them. ctx must end no
// later than the manager does.
func (m *Manager) serve(ctx context.Context, opts serveOptions) ([]*download.Result, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	d, err := m.Downloader(ctx)
	if err != nil {
		return nil, err
	}
	q := m.queue
	q.mu.Lock()
	if q.serving {
		q.mu.Unlock()
		return nil, errQueueBusy
	}
	q.serving, q.limit, q.count, q.progress = true, opts.limit, 0, opts.progress
	clear(q.held)
	q.unhalt()
	q.batch = nil
	q.mu.Unlock()

	var all []*download.Result
	// Announces what arrived since the last time, and keeps it for the caller.
	// Notifications wait for idle, so a run of downloads is one notification.
	announce := func() {
		q.mu.Lock()
		batch := q.batch
		q.batch = nil
		q.mu.Unlock()
		all = append(all, batch...)
		m.NotifyRetrieved(ctx, batch)
	}
	defer func() {
		q.mu.Lock()
		q.serving = false
		q.mu.Unlock()
	}()

	recover := func() {
		results, err := d.Recover(ctx)
		if err != nil && ctx.Err() == nil {
			log.Info("couldn't recover interrupted downloads", "error", err)
		}
		q.mu.Lock()
		q.batch = append(q.batch, results...)
		q.mu.Unlock()
	}
	recover()

	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		busy, err := m.align(ctx, st)
		if err != nil && ctx.Err() == nil {
			log.Info("couldn't read the download queue", "error", err)
		}
		if !busy {
			// Idle, so whatever arrived is announced. With nothing new it says nothing.
			announce()
			if opts.untilIdle || ctx.Err() != nil {
				break
			}
		}
		// Once ctx is done nothing more starts, and the running downloads are stopping with
		// the manager or carrying on, as their own contexts decide. Each wakes the loop as it
		// ends, so waiting on ctx too would only spin.
		done := ctx.Done()
		if ctx.Err() != nil {
			done = nil
		}
		select {
		case <-done:
		case <-q.wake:
		case <-ticker.C:
			// A claim another process abandoned may have needed no downloading, only
			// finishing, which only recovery does.
			recover()
		}
	}
	q.mu.Lock()
	halted := q.halted
	q.mu.Unlock()
	return all, halted
}

// align starts and preempts downloads to match the head of the queue, and reports whether
// any are running.
func (m *Manager) align(ctx context.Context, st store.Store) (bool, error) {
	cfg := m.config(ctx)
	parallel := max(cfg.Retrievers.Parallel, 1)
	items, err := st.Queue(ctx, cfg.Retrievers.MaxAttempts, time.Now().Add(-download.StaleAfter))

	q := m.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	running := func(id int64) bool {
		l := q.live[id]
		return q.started[id] || l != nil && !l.preempting
	}
	busy := len(q.started) > 0 || len(q.live) > 0
	if err != nil {
		return busy, err
	}
	canStart := q.halted == nil && q.holds == 0 && ctx.Err() == nil && (q.limit == 0 || q.count < q.limit)

	// The head of the queue: what's running here, and what could be started, in queue order.
	// A download running elsewhere, or a held episode, takes no place in it. A running download
	// the queue doesn't list (its series paused, say) is left alone, neither counted nor
	// preempted.
	var head []store.QueueItem
	for _, it := range items {
		if len(head) == parallel {
			break
		}
		switch {
		case running(it.EpisodeID):
		case q.live[it.EpisodeID] != nil:
			// Being preempted: it isn't running for this purpose, and can't be started until
			// it has stopped.
			continue
		case !canStart, q.held[it.EpisodeID] != "", it.Active && !it.Resume:
			continue
		}
		head = append(head, it)
	}
	inHead := func(id int64) bool {
		return slices.ContainsFunc(head, func(it store.QueueItem) bool { return it.EpisodeID == id })
	}
	listed := func(id int64) bool {
		return slices.ContainsFunc(items, func(it store.QueueItem) bool { return it.EpisodeID == id })
	}
	// The download taking the slot starts without waiting for the one it displaces to stop,
	// which it does within a read. Until then both run, one more than retrievers.parallel.
	for id, l := range q.live {
		if !l.preempting && listed(id) && !inHead(id) {
			log.Info("pausing a download for one ahead of it in the queue", "episode_id", id)
			l.stop(download.ErrPreempted)
			m.publishQueue()
		}
	}
	for _, it := range head {
		if running(it.EpisodeID) {
			continue
		}
		m.startQueued(it)
		busy = true
	}
	return busy, nil
}

// startQueued starts a download of a queued episode and has its end recorded. Call it with
// the queue locked.
func (m *Manager) startQueued(it store.QueueItem) {
	q := m.queue
	q.started[it.EpisodeID] = true
	q.count++
	log.Debug("starting a queued download", "series", it.Series, "code", it.Code, "candidate", it.Filename)
	f := m.Download(download.Request{EpisodeID: it.EpisodeID, Progress: q.progress})
	go func() {
		// The download is the manager's, so it ends with the manager rather than with the
		// processor's ctx.
		res, err := DownloadOutcome(f.Value(context.Background()))
		q.mu.Lock()
		delete(q.started, it.EpisodeID)
		// Paused for one ahead of it, or stopped for the candidate the user chose instead.
		// Either way it isn't finished, and its turn comes again: at once, for the latter,
		// since it hasn't moved in the queue.
		preempted := errors.Is(err, download.ErrPreempted) || errors.Is(err, download.ErrSuperseded)
		if res != nil && !preempted {
			q.batch = append(q.batch, res)
		}
		switch {
		case preempted:
		case errors.Is(err, tv.ErrRetrieverUnusable):
			if q.halted == nil {
				log.Info("not starting more downloads: a retriever is unusable", "error", err)
				q.haltedAt = time.Now()
			}
			q.halted = err
			q.held[it.EpisodeID] = err.Error()
			q.haltHeld[it.EpisodeID] = true
		case errors.Is(err, context.Canceled) && !errors.Is(err, task.ErrCancelled):
			// The manager is stopping, which pauses the download for next time.
		case err != nil:
			if !errors.Is(err, store.ErrNoCandidate) && !errors.Is(err, store.ErrEpisodeBusy) &&
				!errors.Is(err, download.ErrUnwanted) && !errors.Is(err, task.ErrCancelled) {
				log.Info("download failed", "series", it.Series, "code", it.Code, "error", err)
			}
			q.held[it.EpisodeID] = err.Error()
		case res == nil || !res.Retrieved():
			q.held[it.EpisodeID] = "nothing retrieved"
		}
		q.mu.Unlock()
		// The download announced its end already, but whether the episode is now held is
		// only known here.
		m.publishQueue()
		poke(q.wake)
	}()
}

// QueueState is what's happening with an episode in the queue, as this process sees it.
type QueueState string

const (
	// QueueDownloading is downloading in this process.
	QueueDownloading QueueState = "downloading"
	// QueuePausing is being stopped to free its slot for one ahead of it.
	QueuePausing QueueState = "pausing"
	// QueueElsewhere is being downloaded by another process.
	QueueElsewhere QueueState = "elsewhere"
	// QueueHeld isn't being started again until the next check or a retry, because its last
	// download failed.
	QueueHeld QueueState = "held"
	// QueueWaiting is waiting its turn.
	QueueWaiting QueueState = "waiting"
)

// QueueEntry is one episode in the download queue.
type QueueEntry struct {
	store.QueueItem
	State QueueState `json:"state"`
	// Reason says why an episode is held.
	Reason string `json:"reason,omitempty"`
	// Progress is set for a download running in this process once it has reported.
	Progress *DownloadProgress `json:"progress,omitempty"`
}

// Queue returns the download queue in order, with what's happening to each episode.
func (m *Manager) Queue(ctx context.Context) ([]QueueEntry, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	cfg := m.config(ctx)
	items, err := st.Queue(ctx, cfg.Retrievers.MaxAttempts, time.Now().Add(-download.StaleAfter))
	if err != nil {
		return nil, err
	}
	owner := ""
	if d := m.existingDownloader(); d != nil {
		owner = d.Owner()
	}
	q := m.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]QueueEntry, len(items))
	for i, it := range items {
		e := QueueEntry{QueueItem: it, State: QueueWaiting}
		l := q.live[it.EpisodeID]
		switch {
		case l != nil && l.preempting:
			e.State = QueuePausing
		case l != nil || q.started[it.EpisodeID]:
			e.State = QueueDownloading
		case it.Active && !it.Resume && owner != "" && it.Owner == owner:
			// Claimed alongside another episode, because one file holds both.
			e.State = QueueDownloading
		case it.Active && !it.Resume:
			e.State = QueueElsewhere
		case q.held[it.EpisodeID] != "":
			e.State, e.Reason = QueueHeld, q.held[it.EpisodeID]
		}
		if l != nil && l.progress != nil {
			p := *l.progress
			e.Progress = &p
		}
		out[i] = e
	}
	return out, nil
}

// MoveInQueue puts episodes at index in the queue (zero being first), keeping their order
// relative to each other, and moves everything from there down. If that brings any into the
// first retrievers.parallel, they start downloading, and whatever they displaced is paused to
// resume later. A held episode moved is released, since moving it says it's wanted now. It's
// one change to the queue, announced once, however many episodes move.
//
// The episodes ahead of them keep their places, and so does every episode moved before. Those
// after them that were never moved stay in air-date order, so an episode newly queued goes
// after everything arranged by hand.
func (m *Manager) MoveInQueue(ctx context.Context, episodeIDs []int64, index int) error {
	st, err := m.store()
	if err != nil {
		return err
	}
	if len(episodeIDs) == 0 {
		return invalidf("no episodes to move")
	}
	cfg := m.config(ctx)
	items, err := st.Queue(ctx, cfg.Retrievers.MaxAttempts, time.Now().Add(-download.StaleAfter))
	if err != nil {
		return err
	}
	var moved, rest []store.QueueItem
	var from []int
	for i, it := range items {
		if slices.Contains(episodeIDs, it.EpisodeID) {
			moved = append(moved, it)
			from = append(from, i)
		} else {
			rest = append(rest, it)
		}
	}
	for _, id := range episodeIDs {
		if !slices.ContainsFunc(moved, func(it store.QueueItem) bool { return it.EpisodeID == id }) {
			return invalidf("episode %d isn't in the download queue", id)
		}
	}
	index = min(max(index, 0), len(rest))
	items = slices.Insert(rest, index, moved...)

	// Everything down to the last moved episode is positioned, and so is anything positioned
	// before, wherever it now is.
	last := index + len(moved) - 1
	for i, it := range items {
		if it.Position > 0 && i > last {
			last = i
		}
	}
	ids := make([]int64, last+1)
	for i, it := range items[:last+1] {
		ids[i] = it.EpisodeID
	}
	if err := st.SetQueuePositions(ctx, ids); err != nil {
		return err
	}
	if len(moved) == 1 {
		log.Info("moved in the download queue", "series", moved[0].Series, "code", moved[0].Code, "from", from[0], "to", index)
	} else {
		log.Info("moved episodes in the download queue", "episodes", len(moved), "to", index)
	}
	m.queue.release(episodeIDs...)
	m.publishQueue()
	return nil
}

// Retry gives episodes' failed candidates and those out of attempts another go, and releases
// the episodes for the queue processor to start. It returns how many candidates were reset.
func (m *Manager) Retry(ctx context.Context, episodeIDs []int64) (int64, error) {
	st, err := m.store()
	if err != nil {
		return 0, err
	}
	n, err := st.RetryCandidates(ctx, episodeIDs)
	if err != nil {
		return n, err
	}
	// Retrying asks for downloads to start, which a halted queue wouldn't do until the next
	// check, so it lifts the halt too.
	m.ResumeQueue()
	m.queue.release(episodeIDs...)
	m.publishEpisodes(ctx, episodeIDs)
	return n, nil
}

// HistoryEntry is one finished download.
type HistoryEntry struct {
	store.Retrieval
	// Shared are the other episodes in the file the episode has now, which deleting its file
	// deletes too, as FileSharers says. They're there whether or not their own downloads are
	// in the history.
	Shared []*tv.Episode `json:"shared,omitempty"`
}

// History lists the downloads finished at or after since, most recent first.
func (m *Manager) History(ctx context.Context, since time.Time) ([]HistoryEntry, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	rs, err := st.Retrievals(ctx, since)
	if err != nil {
		return nil, err
	}
	sharers := map[int64]map[int64][]*tv.Episode{}
	out := make([]HistoryEntry, len(rs))
	for i, r := range rs {
		out[i].Retrieval = r
		if r.Filename == "" {
			continue
		}
		if sharers[r.SeriesID] == nil {
			eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &r.SeriesID})
			if err != nil {
				return nil, err
			}
			sharers[r.SeriesID] = FileSharers(eps)
		}
		out[i].Shared = sharers[r.SeriesID][r.EpisodeID]
	}
	return out, nil
}

// SeriesWithBanner returns, for each series that has a banner cached, the banner's hash. A
// page leaves out the banners it would only get a 404 for, and names the version of the rest
// in their URLs, so a browser can keep each one until it changes.
func (m *Manager) SeriesWithBanner(ctx context.Context) (map[int64]string, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	return st.SeriesWithImage(ctx, store.ImageBanner)
}
