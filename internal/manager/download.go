package manager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// Download downloads one episode as an operation of its own, which observers can follow and
// cancel. Asking for an episode already downloading joins that download, whatever the
// request, so a click in the web UI on an episode the queue has started watches it rather than
// fighting it.
//
// Cancelling the operation through its handle means the download isn't wanted: the partial
// file is discarded and the attempt refunded. The manager stopping pauses it instead, to
// resume next time.
//
// It doesn't notify. Notifications go out once per batch, so whoever runs the batch (Drain,
// or a caller downloading several episodes itself) passes the results to NotifyRetrieved.
// Notifying here as well would announce every episode of a drain twice.
func (m *Manager) Download(req download.Request) *task.Future[*download.Result] {
	return task.Start(m.tasks, task.KindDownload, downloadKey(req.EpisodeID), func(ctx context.Context, em task.Emitter) (*download.Result, error) {
		d, err := m.Downloader(ctx)
		if err != nil {
			return nil, err
		}
		progress := req.Progress
		req.Progress = func(c *tv.Candidate, p retrieve.Progress) {
			em.Progress(p.Position, p.Total, c.Filename)
			if progress != nil {
				progress(c, p)
			}
		}
		res, err := d.Episode(ctx, req)
		// The result says what each attempt came to, which is worth having even when the
		// download failed, so it travels with the error rather than being lost to it.
		if err != nil && res != nil {
			return nil, &DownloadError{Result: res, Err: err}
		}
		return res, err
	})
}

// downloadKey is the operation key of an episode's download, which is what makes asking for
// an episode already downloading join that download.
func downloadKey(episodeID int64) string { return fmt.Sprintf("episode:%d", episodeID) }

// DownloadError is a failed download, carrying what its attempts came to.
type DownloadError struct {
	Result *download.Result
	Err    error
}

func (e *DownloadError) Error() string { return e.Err.Error() }
func (e *DownloadError) Unwrap() error { return e.Err }

// DownloadOutcome splits what a download operation produced into its result and its error.
// The result is there for a failed download too, saying what each attempt came to.
//
//	res, err := manager.DownloadOutcome(f.Value(ctx))
func DownloadOutcome(res *download.Result, err error) (*download.Result, error) {
	var de *DownloadError
	if errors.As(err, &de) {
		return de.Result, de.Err
	}
	return res, err
}

// DrainOptions shape a drain.
type DrainOptions struct {
	// Limit stops after starting this many downloads. Zero is no limit.
	Limit int
	// Progress, when set, receives progress for every download the drain runs.
	Progress func(*tv.Candidate, retrieve.Progress)
}

// Drain downloads everything queued, retrievers.parallel at a time, and returns what became
// of each episode it tried. It resumes interrupted downloads first, and when it's done, tells
// the notifiers what arrived, once for the whole drain.
//
// The queue is read again whenever a download finishes, so an episode that becomes
// downloadable mid-drain is included. Each episode is tried once per drain, though: a failed
// candidate stays selectable until it's out of attempts, and trying it again at once would
// only spend another attempt the same way. A retriever that's unusable stops the drain from
// starting more, since every later download would fail the same way, and Drain returns that
// error.
//
// Downloads in a drain don't search. Searching happens on the schedule, and a drain may run at
// other times. Cancelling ctx stops new downloads starting. Those running belong to the manager
// and stop when it does, or when cancelled through their handles, and Drain waits for them. ctx
// must end no later than the manager does (the manager's own context, or one derived from it),
// since Drain doesn't otherwise know to stop starting downloads the manager can no longer run.
func (m *Manager) Drain(ctx context.Context, opts DrainOptions) ([]*download.Result, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	d, err := m.Downloader(ctx)
	if err != nil {
		return nil, err
	}
	// What recovery finishes counts as this drain's, so it's announced with the rest.
	results, err := d.Recover(ctx)
	if err != nil {
		return nil, err
	}

	type outcome struct {
		item store.QueueItem
		res  *download.Result
		err  error
	}
	done := make(chan outcome)
	tried := map[int64]bool{}
	var unusable error
	// However the drain ends, what it did download is announced.
	defer func() { m.NotifyRetrieved(ctx, results) }()
	running, started := 0, 0
	for {
		if unusable == nil && ctx.Err() == nil && (opts.Limit == 0 || started < opts.Limit) {
			// Read per pass, so a change to either takes effect within a running drain.
			cfg := m.config(ctx)
			parallel := max(cfg.Retrievers.Parallel, 1)
			if running < parallel {
				items, err := st.Queue(ctx, cfg.Retrievers.MaxAttempts, time.Now().Add(-download.StaleAfter))
				if err != nil {
					if running == 0 {
						return results, err
					}
					// Downloads are still running, and the queue is read again when the next
					// one finishes.
					log.Info("couldn't read the download queue", "error", err)
				}
				if started == 0 && running == 0 {
					log.Info("download queue", "episodes", len(items))
				}
				for _, it := range items {
					if running >= parallel || (opts.Limit > 0 && started >= opts.Limit) {
						break
					}
					if tried[it.EpisodeID] {
						continue
					}
					tried[it.EpisodeID] = true
					running++
					started++
					f := m.Download(download.Request{EpisodeID: it.EpisodeID, Progress: opts.Progress})
					go func() {
						// The download is the manager's, so it ends with the manager rather
						// than with this drain's ctx.
						res, err := DownloadOutcome(f.Value(context.Background()))
						done <- outcome{it, res, err}
					}()
				}
			}
		}
		if running == 0 {
			break
		}
		o := <-done
		running--
		if o.res != nil {
			results = append(results, o.res)
		}
		switch {
		case errors.Is(o.err, tv.ErrRetrieverUnusable):
			if unusable == nil {
				log.Info("stopping the queue: a retriever is unusable", "error", o.err)
			}
			unusable = o.err
		case errors.Is(o.err, task.ErrCancelled), errors.Is(o.err, context.Canceled), errors.Is(o.err, download.ErrUnwanted):
			// Cancelled by someone, paused with the manager stopping, or no longer wanted. None
			// is a failure.
			log.Debug("download stopped", "series", o.item.Series, "code", o.item.Code, "error", o.err)
		case errors.Is(o.err, store.ErrEpisodeBusy):
			// Another process is downloading it, which is no failure.
			log.Debug("episode busy elsewhere", "series", o.item.Series, "code", o.item.Code)
		case o.err != nil && !errors.Is(o.err, store.ErrNoCandidate) && ctx.Err() == nil:
			log.Info("download failed", "series", o.item.Series, "code", o.item.Code, "error", o.err)
		}
	}
	return results, unusable
}
