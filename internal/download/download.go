// Package download is the retrieval pipeline: it claims a candidate, downloads it next to
// where it will live, verifies it, renames it into the library and records it, and recovers
// whatever an earlier process left half done.
package download

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/naming"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// Lease timing. A claim is renewed every HeartbeatEvery and counts as abandoned once it's gone
// unrenewed for StaleAfter, which allows a few missed beats before another process steps in.
const (
	HeartbeatEvery = 15 * time.Second
	StaleAfter     = time.Minute
)

var (
	// ErrDestinationExists means a file that isn't ours is where the download would go. It's
	// never overwritten.
	ErrDestinationExists = errors.New("destination already exists")

	// ErrUnwanted means the download stopped because none of its episodes is wanted any more.
	// Its partial is deleted.
	ErrUnwanted = errors.New("no longer wanted")

	// ErrSuperseded means the download stopped because the user chose another candidate for
	// its episode. The partial is discarded, since that file isn't wanted, and the attempt
	// given back, since it wasn't the file's fault.
	ErrSuperseded = errors.New("another candidate was chosen")

	// ErrPreempted is the cause to cancel a download's context with when something more
	// important needs its slot. The claim is let go, keeping the partial and giving back the
	// attempt, so the episode resumes where it stopped when its turn comes again.
	ErrPreempted = errors.New("preempted")

	// ErrLibraryMoved is the cause to stop a download with when misc.tvdir changes under it.
	// It's a preemption, keeping the partial and giving back the attempt, so the partial can
	// be found and discarded afterwards, and the episode downloads again under the new
	// directory.
	ErrLibraryMoved = fmt.Errorf("the TV folder changed: %w", ErrPreempted)
)

// Options configure a Downloader.
type Options struct {
	Store      store.Store
	Retrievers []retrieve.Retriever
	Probes     []media.Probe
	// Config is read per download, so settings changed in between apply to the next one.
	Config func(context.Context) config.Root
	// Owner identifies this process's claims. Empty generates one.
	Owner string
	// Search, when set, searches for an episode and saves what it finds. A Request with Search
	// set uses it when the episode has nothing left to try. Unless force is set it may decline,
	// because the episode was searched recently enough that its saved candidates are what a
	// search would find, and it reports whether it searched.
	Search func(ctx context.Context, episodeID int64, force bool) (searched bool, err error)
}

// Downloader runs downloads.
type Downloader struct {
	opts Options
	// heartbeat is how often a download renews its lease and checks it's still wanted, which
	// is HeartbeatEvery outside tests.
	heartbeat time.Duration

	mu sync.Mutex
	// wakes holds, by episode id, the channels that bring forward the heartbeat of each running
	// download covering that episode.
	wakes map[int64]map[chan struct{}]bool
}

// New builds a Downloader.
func New(opts Options) *Downloader {
	if opts.Owner == "" {
		opts.Owner = NewOwner()
	}
	return &Downloader{opts: opts, heartbeat: HeartbeatEvery}
}

// NewOwner makes a token identifying one process's claims: the host and PID for whoever reads
// the database, and randomness so a reused PID is never mistaken for its predecessor.
func NewOwner() string {
	host, _ := os.Hostname()
	b := make([]byte, 4)
	rand.Read(b)
	return fmt.Sprintf("%s:%d:%s", host, os.Getpid(), hex.EncodeToString(b))
}

// Owner is this downloader's lease token.
func (d *Downloader) Owner() string { return d.opts.Owner }

// Pause gives up the lease on this process's claims so the next process resumes them at once.
// Call it on the way out.
func (d *Downloader) Pause(ctx context.Context) error {
	return d.opts.Store.PauseClaims(ctx, d.opts.Owner)
}

// Request is one episode to download.
type Request struct {
	EpisodeID int64
	// CandidateID downloads that candidate rather than the best.
	CandidateID int64
	// NoVerify skips media verification.
	NoVerify bool
	// Search searches for the episode, once, when it has no candidate left to try: none were
	// saved, or every one has been rejected or used up. A fresh search may turn up more.
	Search bool
	// ForceSearch makes that search happen even if the episode was searched recently.
	ForceSearch bool
	// Progress, when set, receives progress for whichever candidate is downloading.
	Progress func(c *tv.Candidate, p retrieve.Progress)
}

// Result is what became of an episode's download.
type Result struct {
	EpisodeID int64 `json:"episode_id"`
	SeriesID  int64 `json:"series_id"`
	// Path is the file the episode is now in, when it was retrieved.
	Path string `json:"path,omitempty"`
	// Episodes are every episode the file was recorded for.
	Episodes []int64 `json:"episodes,omitempty"`
	// Attempts lists each candidate tried, in order, with its outcome.
	Attempts []Attempt `json:"attempts"`
}

// Attempt is one candidate's outcome.
type Attempt struct {
	CandidateID int64          `json:"candidate_id"`
	Filename    string         `json:"filename"`
	Outcome     tv.Disposition `json:"outcome"`
	Reason      string         `json:"reason,omitempty"`
}

// Retrieved reports whether the episode was downloaded.
func (r *Result) Retrieved() bool { return r.Path != "" }

// job is what a claim is downloaded in context of.
type job struct {
	series    *tv.Series
	seriesDir string // absolute
	cfg       config.Root
	namer     *naming.Namer
	req       Request
}

func (d *Downloader) newJob(ctx context.Context, seriesID int64, req Request) (*job, error) {
	cfg := d.opts.Config(ctx)
	namer, err := naming.Compile(cfg.Naming.Format())
	if err != nil {
		return nil, err
	}
	s, err := d.opts.Store.Series(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	return &job{series: s, seriesDir: SeriesDir(cfg, s), cfg: cfg, namer: namer, req: req}, nil
}

// SeriesDir is a series' directory, absolute: its path, under misc.tvdir unless the path is
// absolute already.
func SeriesDir(cfg config.Root, s *tv.Series) string {
	if filepath.IsAbs(s.Path) {
		return s.Path
	}
	return filepath.Join(cfg.Misc.TVDir, s.Path)
}

// LibraryPath is where a file holding eps would be filed in the library, absolute, by the
// naming settings in cfg: under the series' directory, named from a release with the given
// name and extension (without the dot). It's for showing a name before there's a file.
func LibraryPath(cfg config.Root, s *tv.Series, eps []*tv.Episode, ext, release string) (string, error) {
	namer, err := naming.Compile(cfg.Naming.Format())
	if err != nil {
		return "", err
	}
	j := &job{series: s, seriesDir: SeriesDir(cfg, s), cfg: cfg, namer: namer}
	return j.path(eps, ext, release)
}

// Episode downloads an episode: it resumes a claim another process abandoned, if there is one,
// or claims the best candidate, moving on to the next whenever one is rejected. It returns
// when the episode is retrieved, nothing is left to try, or a failure means trying more now
// would be pointless.
func (d *Downloader) Episode(ctx context.Context, req Request) (*Result, error) {
	st := d.opts.Store
	ep, err := st.Episode(ctx, req.EpisodeID)
	if err != nil {
		return nil, err
	}
	j, err := d.newJob(ctx, ep.SeriesID, req)
	if err != nil {
		return nil, err
	}
	res := &Result{EpisodeID: ep.ID, SeriesID: ep.SeriesID}

	claim, err := d.staleClaimFor(ctx, ep.ID, req.CandidateID)
	if err != nil {
		return res, err
	}
	// The directory is made before downloading, since the temp file lives in it.
	dir, err := j.dirFor(ep)
	if err != nil {
		return res, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return res, fmt.Errorf("creating %s: %w", dir, err)
	}
	d.cleanStrays(ctx, dir, j.cfg.Retrievers.MaxAttempts)
	// searched is whether a search has been tried, and recent whether it declined because
	// the episode was searched recently.
	searched, recent := false, false
	for {
		if claim == nil {
			claim, err = st.ClaimCandidate(ctx, ep.ID, store.ClaimOptions{Owner: d.opts.Owner, Dir: dir,
				MaxAttempts: j.cfg.Retrievers.MaxAttempts, CandidateID: req.CandidateID})
			if errors.Is(err, store.ErrEpisodeBusy) {
				// Another download has it, perhaps a multi-episode file covering it.
				log.Debug("episode already being downloaded", "series", j.series.Name, "code", ep.Code())
				return res, err
			}
			if errors.Is(err, store.ErrNoCandidate) && req.Search && !searched && req.CandidateID == 0 && d.opts.Search != nil {
				searched = true
				did, err := d.opts.Search(ctx, ep.ID, req.ForceSearch)
				if err != nil {
					return res, err
				}
				if did {
					continue
				}
				recent = true
			}
			if errors.Is(err, store.ErrNoCandidate) {
				why := d.whyNothing(ctx, ep.ID, j.cfg.Retrievers.MaxAttempts, recent)
				if len(res.Attempts) > 0 {
					d.setError(ctx, []int64{ep.ID}, "every candidate was rejected")
				}
				log.Info("nothing left to download", "series", j.series.Name, "code", ep.Code(), "why", why)
				return res, fmt.Errorf("%w: %s", store.ErrNoCandidate, why)
			}
			if err != nil {
				return res, err
			}
			// The abandoned paths are whatever the database recorded, which isn't always
			// where this library is.
			for _, p := range claim.Abandoned {
				d.removePartial(ctx, p)
			}
		}
		err := d.run(ctx, j, claim, res)
		if !errors.Is(err, tv.ErrCandidateRejected) || req.CandidateID != 0 {
			return res, err
		}
		// The chosen file for an episode that isn't wanted was a replacement, and no other
		// file was asked for in its place.
		if claim.Primary().Pinned {
			if now, eerr := st.Episode(ctx, ep.ID); eerr == nil && !now.Status.Wanted() {
				return res, err
			}
		}
		claim = nil
	}
}

// whyNothing explains an episode having no candidate to try, from what became of the ones it
// has. recent says a search was declined because the episode was searched recently.
func (d *Downloader) whyNothing(ctx context.Context, episodeID int64, maxAttempts int, recent bool) string {
	const again = "searched recently, so not again (force a search to look again)"
	cands, err := d.opts.Store.ListCandidates(ctx, episodeID)
	if err != nil || len(cands) == 0 {
		if recent {
			return "nothing found when last " + again
		}
		return "no candidates saved; search for it (search --save)"
	}
	counts := map[string]int{}
	var order []string
	for _, c := range cands {
		var k string
		switch {
		case c.Disposition == tv.DispositionActive:
			k = "being downloaded"
		case !c.Disposition.Selectable():
			k = string(c.Disposition)
		case c.Disqualified:
			k = "disqualified"
		case !c.Available:
			k = "no longer available"
		case c.Attempts >= maxAttempts:
			k = "out of attempts"
		case c.Possible && !c.Pinned:
			k = "possible matches, downloaded only if chosen"
		case c.Refused != "" && !c.Pinned:
			k = "refused by the series' resolutions or dynamic range, downloaded only if chosen"
		default:
			k = "selectable"
		}
		if counts[k] == 0 {
			order = append(order, k)
		}
		counts[k]++
	}
	parts := make([]string, len(order))
	for i, k := range order {
		parts[i] = fmt.Sprintf("%d %s", counts[k], k)
	}
	why := fmt.Sprintf("of %d candidates: %s", len(cands), strings.Join(parts, ", "))
	if recent {
		why += "; " + again
	}
	return why
}

// staleClaimFor takes over an abandoned claim that includes the episode, if there is one. When a
// particular candidate is wanted, only a claim on that candidate is resumed.
func (d *Downloader) staleClaimFor(ctx context.Context, episodeID, candidateID int64) (*store.Claim, error) {
	before := time.Now().Add(-StaleAfter)
	claims, err := d.opts.Store.StaleClaims(ctx, before)
	if err != nil {
		return nil, err
	}
	for _, c := range claims {
		for _, cand := range c.Candidates {
			if cand.EpisodeID != episodeID || (candidateID != 0 && cand.ID != candidateID) {
				continue
			}
			taken, err := d.opts.Store.TakeOverClaim(ctx, cand.ID, d.opts.Owner, before)
			if errors.Is(err, store.ErrLeaseLost) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			log.Info("resuming an interrupted download", "candidate_id", cand.ID, "temp_path", cand.TempPath)
			return taken, nil
		}
	}
	return nil, nil
}

// dirFor is the directory an episode's file goes in.
func (j *job) dirFor(ep *tv.Episode) (string, error) {
	rel, err := j.namer.Path(naming.Request{Show: j.series.Name, Identifier: j.series.Identifier,
		Episodes: []*tv.Episode{ep}, Ext: "mkv", Release: "x.mkv"})
	if err != nil {
		return "", err
	}
	return filepath.Join(j.seriesDir, filepath.Dir(rel)), nil
}

// destination names a claim's file.
func (d *Downloader) destination(ctx context.Context, j *job, claim *store.Claim, ext string) (string, error) {
	var eps []*tv.Episode
	for _, id := range claim.Episodes {
		e, err := d.opts.Store.Episode(ctx, id)
		if err != nil {
			return "", err
		}
		eps = append(eps, e)
	}
	return j.path(eps, ext, claim.Primary().Filename)
}

// path names the file for eps, from a release with the given name and extension.
func (j *job) path(eps []*tv.Episode, ext, release string) (string, error) {
	rel, err := j.namer.Path(naming.Request{Show: j.series.Name, Identifier: j.series.Identifier,
		Episodes: eps, Ext: ext, Release: release})
	if err != nil {
		return "", err
	}
	return filepath.Join(j.seriesDir, rel), nil
}

// Destination is where c's file would be filed for ep, for showing before downloading. The
// extension is judged by the release's name, since the real one comes from probing the
// download, and a file that turns out to cover more episodes is named for all of them.
func (d *Downloader) Destination(ctx context.Context, ep *tv.Episode, c *tv.Candidate) (string, error) {
	j, err := d.newJob(ctx, ep.SeriesID, Request{})
	if err != nil {
		return "", err
	}
	return j.path([]*tv.Episode{ep}, strings.TrimPrefix(filepath.Ext(c.Filename), "."), c.Filename)
}

// run downloads one claim and records the outcome, returning an error wrapping
// tv.ErrCandidateRejected when the next candidate deserves a try.
func (d *Downloader) run(ctx context.Context, j *job, claim *store.Claim, res *Result) error {
	c := claim.Primary()
	attempt := Attempt{CandidateID: c.ID, Filename: c.Filename}
	defer func() { res.Attempts = append(res.Attempts, attempt) }()
	log.Info("downloading", "series", j.series.Name, "file", c.Filename, "candidate_id", c.ID,
		"episodes", len(claim.Episodes))

	release := d.releaser(ctx, c, &attempt)

	// Refuse a file in the way before fetching gigabytes only to refuse it afterwards. The
	// extension may change once the file is probed, so the check is repeated at the end.
	if dest, err := d.destination(ctx, j, claim, strings.TrimPrefix(filepath.Ext(c.Filename), ".")); err == nil {
		if err := d.checkDestination(ctx, j, claim, dest); err != nil {
			return d.refuse(ctx, claim, release, err)
		}
	}

	var r retrieve.Retriever
	for _, candidate := range d.opts.Retrievers {
		if candidate.Accepts(c) {
			r = candidate
			break
		}
	}
	if r == nil {
		if err := release(store.Release{Disposition: tv.DispositionRejected, Reason: "no retriever accepts it"}); err != nil {
			return err
		}
		return fmt.Errorf("candidate %d: no retriever: %w", c.ID, tv.ErrCandidateRejected)
	}

	sink, err := retrieve.OpenFileSink(c.TempPath)
	if err != nil {
		return errors.Join(fmt.Errorf("opening %s: %w", c.TempPath, err),
			release(store.Release{Disposition: tv.DispositionFailed, Reason: err.Error()}))
	}
	var verifier retrieve.Verifier
	if !j.req.NoVerify {
		verifier = retrieve.NewMediaVerifier(j.criteria(c), d.opts.Probes)
	}
	dctx, stop := d.keepAlive(ctx, claim, j.req.CandidateID != 0)
	err = r.Retrieve(dctx, retrieve.Request{Candidate: c, Dest: sink, Verify: verifier,
		Progress: func(p retrieve.Progress) {
			if j.req.Progress != nil {
				j.req.Progress(c, p)
			}
		}})
	cause := stop()
	if err == nil {
		err = sink.Sync()
	}
	if cerr := sink.Close(); err == nil {
		err = cerr
	}

	switch {
	case err == nil:
		return d.finalize(ctx, j, claim, res, &attempt, release)
	case errors.Is(cause, store.ErrLeaseLost):
		log.Info("another process took over the download", "candidate_id", c.ID)
		attempt.Outcome, attempt.Reason = tv.DispositionActive, "taken over"
		return cause
	case errors.Is(cause, ErrUnwanted):
		// The user stopped wanting it, which is cancelling the download, so its partial goes
		// as it would from a browser's cancel. The attempt is given back: it didn't fail.
		log.Info("download stopped: no longer wanted", "candidate_id", c.ID)
		return errors.Join(ErrUnwanted, release(store.Release{Disposition: tv.DispositionPending,
			Reason: "no longer wanted", Refund: true}))
	case errors.Is(cause, ErrSuperseded):
		log.Info("download stopped: another candidate was chosen", "candidate_id", c.ID)
		return errors.Join(ErrSuperseded, release(store.Release{Disposition: tv.DispositionPending,
			Reason: "another candidate was chosen", Refund: true}))
	case errors.Is(cause, ErrLibraryMoved):
		log.Info("download stopped: the TV folder changed", "candidate_id", c.ID)
		return errors.Join(ErrLibraryMoved, release(store.Release{Disposition: tv.DispositionPending,
			Reason: "the TV folder changed", Refund: true, KeepTemp: true}))
	case errors.Is(cause, ErrPreempted):
		log.Info("download paused for another", "candidate_id", c.ID)
		return errors.Join(ErrPreempted, release(store.Release{Disposition: tv.DispositionPending,
			Reason: "paused for another download", Refund: true, KeepTemp: true}))
	case errors.Is(cause, task.ErrCancelled):
		// Someone doesn't want this download, so its partial goes. Any other cancellation is
		// the process stopping, which pauses the download to resume later.
		log.Info("download cancelled", "candidate_id", c.ID)
		return errors.Join(task.ErrCancelled, release(store.Release{Disposition: tv.DispositionPending,
			Reason: "cancelled", Refund: true}))
	case ctx.Err() != nil:
		// The process is stopping. The claim stays active, to be resumed.
		log.Info("download paused", "candidate_id", c.ID)
		attempt.Outcome, attempt.Reason = tv.DispositionActive, "paused"
		return ctx.Err()
	case errors.Is(err, tv.ErrCandidateRejected):
		log.Info("download rejected", "candidate_id", c.ID, "reason", err)
		return errors.Join(err, release(store.Release{Disposition: tv.DispositionRejected, Reason: err.Error()}))
	case errors.Is(err, tv.ErrRetrieverUnusable):
		log.Info("retriever unusable, stopping", "retriever", r.Name(), "error", err)
		return errors.Join(err, release(store.Release{Disposition: tv.DispositionPending, Reason: err.Error(),
			Refund: true, KeepTemp: true}))
	default:
		log.Info("download failed, will retry later", "candidate_id", c.ID, "error", err)
		return errors.Join(err, release(store.Release{Disposition: tv.DispositionFailed, Reason: err.Error(),
			KeepTemp: true}))
	}
}

// releaser returns how a claim is ended: the outcome is recorded first, even if the caller's
// context has been cancelled, and only then is the partial deleted if it isn't being kept. A
// claim that turns out to belong to someone else now is left entirely alone, partial included,
// since its new owner is resuming it.
func (d *Downloader) releaser(ctx context.Context, c *tv.Candidate, attempt *Attempt) func(store.Release) error {
	ctx = context.WithoutCancel(ctx)
	return func(r store.Release) error {
		err := d.opts.Store.ReleaseCandidate(ctx, c.ID, d.opts.Owner, r)
		if errors.Is(err, store.ErrLeaseLost) {
			attempt.Outcome, attempt.Reason = tv.DispositionActive, "taken over"
			return err
		}
		if err != nil {
			return err
		}
		attempt.Outcome, attempt.Reason = r.Disposition, r.Reason
		if !r.KeepTemp {
			d.removePartial(ctx, c.TempPath)
		}
		return nil
	}
}

// keepAlive renews the claim's lease while a download runs, and stops the download when it
// stops being wanted: its episodes are no longer wanted, or the user chose another candidate.
// Checking on each beat means a change made anywhere, another process included, reaches the
// download within a beat, and Recheck brings the beat forward for a change made in this
// process. The returned stop ends it and reports why the download's context was cancelled, if
// it was.
//
// For an episode's status only a change counts: a download asked for by hand of an episode
// that isn't wanted is left to finish. So is one asked for by hand to take a particular
// candidate (explicit), though another is chosen. Any other download claimed the chosen
// candidate if there was one, so another chosen now was chosen since, and stops it.
func (d *Downloader) keepAlive(ctx context.Context, claim *store.Claim, explicit bool) (context.Context, func() error) {
	candidateID := claim.Primary().ID
	dctx, cancel := context.WithCancelCause(ctx)
	// Registered before the first look, so a Recheck from here on wakes the loop, and one
	// that came before is answered by the look itself.
	wake, unregister := d.register(claim)
	// The first verdict to come back is the baseline that decides whether the download is
	// watched at all. One that can't be had (a database hiccup, say) decides nothing, and the
	// next beat asks again. Not watching on that account would leave a download nobody wants
	// any more running to the end, and watching anyway could stop one asked for by hand of an
	// episode that was never wanted.
	settled, watch := false, false
	settle := func(v error) {
		if v != nil && !errors.Is(v, ErrUnwanted) && !errors.Is(v, ErrSuperseded) {
			log.Debug("can't tell yet whether the download is wanted", "candidate_id", candidateID, "error", v)
			return
		}
		settled = true
		watch = v == nil || errors.Is(v, ErrSuperseded) && !explicit
		if watch && errors.Is(v, ErrSuperseded) {
			cancel(v)
		}
	}
	settle(d.verdict(ctx, claim))
	// beat renews the lease and, when watching, checks the download is still wanted. It
	// reports whether the download has been stopped.
	beat := func() bool {
		err := d.opts.Store.Heartbeat(dctx, candidateID, d.opts.Owner)
		if errors.Is(err, store.ErrLeaseLost) {
			cancel(err)
			return true
		}
		if err != nil {
			// A missed beat or two is what StaleAfter allows for.
			log.Debug("heartbeat failed", "candidate_id", candidateID, "error", err)
			return false
		}
		if !settled {
			settle(d.verdict(dctx, claim))
			return dctx.Err() != nil
		}
		if !watch {
			return false
		}
		switch v := d.verdict(dctx, claim); {
		case errors.Is(v, ErrUnwanted), errors.Is(v, ErrSuperseded):
			cancel(v)
			return true
		case v != nil:
			log.Debug("can't tell whether the download is still wanted", "candidate_id", candidateID, "error", v)
		}
		return false
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Go(func() {
		ticker := time.NewTicker(d.heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-dctx.Done():
				return
			case <-wake:
				log.Trace("heartbeat brought forward", "candidate_id", candidateID)
				if beat() {
					return
				}
			case <-ticker.C:
				if beat() {
					return
				}
			}
		}
	})
	return dctx, func() error {
		close(done)
		wg.Wait()
		unregister()
		cause := context.Cause(dctx)
		cancel(nil)
		return cause
	}
}

// register makes a claim's downloads wakeable by Recheck, through the returned channel, until
// unregister is called.
func (d *Downloader) register(claim *store.Claim) (wake <-chan struct{}, unregister func()) {
	// Buffered, so a Recheck arriving mid-beat isn't lost, and a burst of them is one beat.
	ch := make(chan struct{}, 1)
	ids := claim.Episodes
	for _, c := range claim.Candidates {
		ids = append(ids, c.EpisodeID)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.wakes == nil {
		d.wakes = map[int64]map[chan struct{}]bool{}
	}
	for _, id := range ids {
		if d.wakes[id] == nil {
			d.wakes[id] = map[chan struct{}]bool{}
		}
		d.wakes[id][ch] = true
	}
	return ch, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, id := range ids {
			delete(d.wakes[id], ch)
			if len(d.wakes[id]) == 0 {
				delete(d.wakes, id)
			}
		}
	}
}

// Recheck makes this process's downloads of any of the episodes renew their lease and check
// they're still wanted now, rather than at their next heartbeat. Call it after changing
// something a running download should notice, such as an episode's status. Downloads in other
// processes notice at their next heartbeat as usual.
func (d *Downloader) Recheck(episodeIDs []int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, id := range episodeIDs {
		for ch := range d.wakes[id] {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

// verdict says whether a claim's download is still wanted: nil if so, ErrSuperseded if the user
// has chosen another candidate for its episode, or withdrawn the choice of a possible match or
// a refused version, which are only ever downloaded by choice, and ErrUnwanted if none of its
// episodes is wanted and its candidate isn't the chosen one either. Any other error means it couldn't
// tell. Unlike stillWanted, a paused series doesn't count: pausing leaves a running download
// alone, but ignoring its episode mustn't, paused or not.
func (d *Downloader) verdict(ctx context.Context, claim *store.Claim) error {
	primary := claim.Primary()
	maxAttempts := d.opts.Config(ctx).Retrievers.MaxAttempts
	cands, err := d.opts.Store.ListCandidates(ctx, primary.EpisodeID)
	if err != nil {
		return err
	}
	for _, c := range cands {
		if c.Pinned && c.ID != primary.ID && c.Selectable(maxAttempts) {
			return ErrSuperseded
		}
		if c.ID == primary.ID && c.NeedsChoice() && !c.Pinned {
			return ErrSuperseded
		}
	}
	for _, c := range claim.Candidates {
		ep, err := d.opts.Store.Episode(ctx, c.EpisodeID)
		if err != nil {
			return err
		}
		if !ep.Orphaned && ep.Status.Wanted() {
			return nil
		}
	}
	// None of its episodes is wanted, which is fine when this is the file the user chose: a
	// replacement for one already had.
	for _, c := range cands {
		if c.ID == primary.ID && c.Pinned {
			return nil
		}
	}
	return ErrUnwanted
}

func (j *job) criteria(c *tv.Candidate) media.Criteria {
	langs, original := j.series.AudioLanguages(j.cfg.Misc.Audio, j.cfg.Misc.Language)
	resolutions, dynamic := j.series.Resolutions, j.series.DynamicRange
	if c.Pinned {
		// The user chose this version, perhaps knowing the series refuses its resolution or
		// dynamic range, so the file isn't rejected for them after downloading.
		resolutions, dynamic = nil, nil
	}
	return media.Criteria{Resolutions: resolutions, DynamicRange: dynamic, Languages: langs, Original: original,
		Filename: c.Filename}
}

// checkDestination fails with ErrDestinationExists when something other than one of the
// claim's own episodes' files is at dest.
func (d *Downloader) checkDestination(ctx context.Context, j *job, claim *store.Claim, dest string) error {
	if _, err := os.Lstat(dest); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, c := range claim.Candidates {
		if ep, err := d.opts.Store.Episode(ctx, c.EpisodeID); err == nil && ep.Filename != "" &&
			filepath.Join(j.seriesDir, ep.Filename) == dest {
			return nil
		}
	}
	return fmt.Errorf("%s: %w", dest, ErrDestinationExists)
}

// refuse gives up a claim because its destination is taken, keeping the partial so the
// download can carry on once the user has dealt with the file in the way.
func (d *Downloader) refuse(ctx context.Context, claim *store.Claim, release func(store.Release) error, err error) error {
	log.Info("not overwriting a file that isn't ours", "error", err)
	d.setError(ctx, claimEpisodes(claim), err.Error())
	// Refunded: the file in the way isn't the candidate's fault, and spending its attempts would
	// eventually make the kept partial look stray and get it deleted.
	return errors.Join(err, release(store.Release{Disposition: tv.DispositionFailed, Reason: err.Error(),
		KeepTemp: true, Refund: true}))
}

func claimEpisodes(claim *store.Claim) []int64 {
	var eps []int64
	for _, c := range claim.Candidates {
		eps = append(eps, c.EpisodeID)
	}
	return eps
}

func (d *Downloader) setError(ctx context.Context, episodeIDs []int64, msg string) {
	if err := d.opts.Store.SetRetrievalError(context.WithoutCancel(ctx), episodeIDs, msg); err != nil {
		log.Info("couldn't record a retrieval error", "error", err)
	}
}

// finalize moves a verified download into the library and records it. The filesystem goes
// first: the database can be put right from what's on disk, and not the other way round.
func (d *Downloader) finalize(ctx context.Context, j *job, claim *store.Claim, res *Result, attempt *Attempt,
	release func(store.Release) error) error {
	ctx = context.WithoutCancel(ctx)
	c := claim.Primary()
	info, fi, err := d.probe(ctx, c.TempPath)
	ext := strings.TrimPrefix(filepath.Ext(c.Filename), ".")
	if err == nil {
		ext = extension(info.Container)
	} else if !j.req.NoVerify {
		return errors.Join(err, release(store.Release{Disposition: tv.DispositionRejected, Reason: err.Error()}))
	}
	dest, err := d.destination(ctx, j, claim, ext)
	if err != nil {
		return errors.Join(err, release(store.Release{Disposition: tv.DispositionFailed, Reason: err.Error(), KeepTemp: true}))
	}
	if err := d.checkDestination(ctx, j, claim, dest); err != nil {
		return d.refuse(ctx, claim, release, err)
	}
	if err := d.opts.Store.SetDestPath(ctx, c.ID, d.opts.Owner, dest); err != nil {
		return err
	}
	if err := os.Rename(c.TempPath, dest); err != nil {
		return errors.Join(fmt.Errorf("moving into place: %w", err),
			release(store.Release{Disposition: tv.DispositionFailed, Reason: err.Error(), KeepTemp: true}))
	}
	return d.record(ctx, j, claim, dest, fileInfo(info, fi), res, attempt, release)
}

// record completes a claim whose file is at dest, and deletes files the episodes had before,
// once nothing refers to them.
func (d *Downloader) record(ctx context.Context, j *job, claim *store.Claim, dest string, f tv.FileInfo,
	res *Result, attempt *Attempt, release func(store.Release) error) error {
	rel, err := filepath.Rel(j.seriesDir, dest)
	if err != nil || !filepath.IsLocal(rel) {
		// The series moved between naming the file and recording it. Holding the claim would
		// only fail the same way every time, so it's let go with an explanation.
		err := fmt.Errorf("%s isn't inside the series directory %s, which must have moved", dest, j.seriesDir)
		d.setError(ctx, claimEpisodes(claim), err.Error())
		return errors.Join(err, release(store.Release{Disposition: tv.DispositionFailed, Reason: err.Error(),
			KeepTemp: true, Refund: true}))
	}
	var old []string
	for _, c := range claim.Candidates {
		if ep, err := d.opts.Store.Episode(ctx, c.EpisodeID); err == nil && ep.Filename != "" && ep.Filename != rel {
			old = append(old, ep.Filename)
		}
	}
	if err := d.opts.Store.MarkRetrieved(ctx, claim.Primary().ID, d.opts.Owner, rel, f); err != nil {
		return err
	}
	attempt.Outcome = tv.DispositionRetrieved
	res.Path = dest
	for _, c := range claim.Candidates {
		res.Episodes = append(res.Episodes, c.EpisodeID)
	}
	log.Info("downloaded", "series", j.series.Name, "path", dest)
	d.removeUnreferenced(ctx, j, old)
	return nil
}

// removeUnreferenced deletes an episode's previous files, unless another episode still uses
// one, as the episodes of a multi-episode file do.
func (d *Downloader) removeUnreferenced(ctx context.Context, j *job, files []string) {
	if len(files) == 0 {
		return
	}
	eps, err := d.opts.Store.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &j.series.ID})
	if err != nil {
		log.Info("not deleting replaced files, since the episodes couldn't be read", "error", err)
		return
	}
	for _, f := range files {
		used := false
		for _, e := range eps {
			used = used || e.Filename == f
		}
		if !used {
			log.Info("deleting the file this download replaced", "file", f)
			d.removeRecorded(j, f)
		}
	}
}

func (d *Downloader) probe(ctx context.Context, path string) (*media.Info, os.FileInfo, error) {
	src, f, err := media.OpenFile(path, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	info, err := media.Detect(ctx, src, d.opts.Probes...)
	if err != nil {
		return nil, fi, fmt.Errorf("probing the complete file: %w", err)
	}
	return info, fi, nil
}

func fileInfo(info *media.Info, fi os.FileInfo) tv.FileInfo {
	var f tv.FileInfo
	if fi != nil {
		f.Size = fi.Size()
	}
	if info != nil && len(info.Video) > 0 {
		v := info.Video[0]
		f.Width, f.Height, f.Codec = v.Width, v.Height, v.Codec
	}
	return f
}

// extension is the file extension for a container.
func extension(container string) string {
	switch container {
	case "matroska":
		return "mkv"
	case "webm":
		return "webm"
	default:
		return container
	}
}

// cleanStrays deletes partial downloads in dir that nothing can resume. They're leftovers of
// claims that ended without their file, or of candidates since dropped. Only names exactly of
// our own temp form are touched.
func (d *Downloader) cleanStrays(ctx context.Context, dir string, maxAttempts int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if _, ok := tv.ParseTempName(e.Name()); !ok || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		used, err := d.opts.Store.TempPathInUse(ctx, path, maxAttempts)
		if err != nil || used {
			continue
		}
		log.Info("deleting a stray partial download", "path", path)
		d.removePartial(ctx, path)
		if err := d.opts.Store.ForgetTempPath(ctx, path); err != nil {
			log.Debug("forgetting a stray partial", "path", path, "error", err)
		}
	}
}
