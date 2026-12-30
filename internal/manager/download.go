package manager

import (
	"context"
	"errors"
	"fmt"

	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/retrieve"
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
// It doesn't notify. Notifications go out once per batch, so whoever runs the batch (the queue
// processor, or a caller downloading several episodes itself) passes the results to
// NotifyRetrieved. Notifying here as well would announce every episode twice.
func (m *Manager) Download(req download.Request) *task.Future[*download.Result] {
	return task.Start(m.tasks, task.KindDownload, downloadKey(req.EpisodeID), func(ctx context.Context, em task.Emitter) (*download.Result, error) {
		d, err := m.Downloader(ctx)
		if err != nil {
			return nil, err
		}
		// Every download in this process takes a queue slot, however it was started, and the
		// queue processor can preempt it to free the slot.
		ctx, preempt := context.WithCancelCause(ctx)
		defer preempt(nil)
		// Deferred ahead of the registration's end, so it runs after it: by then the queue no
		// longer shows the episode downloading. The context is the one the download ran
		// under, which may be done by then.
		defer m.publishEpisodes(context.WithoutCancel(ctx), []int64{req.EpisodeID})
		defer m.queue.register(req.EpisodeID, preempt)()
		m.publishQueue()
		progress := req.Progress
		req.Progress = func(c *tv.Candidate, p retrieve.Progress) {
			em.Progress(p.Position, p.Total, c.Filename)
			m.queue.report(req.EpisodeID, c, p)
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
	if de, ok := errors.AsType[*DownloadError](err); ok {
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
// of each episode it tried. It's the queue processor run until it's idle, for when nothing is
// running it on a schedule: it resumes interrupted downloads, tries each episode once, and
// announces what arrived once, at the end. A retriever that's unusable stops it starting more,
// since every later download would fail the same way, and Drain returns that error.
//
// Downloads in a drain don't search. Cancelling ctx stops new downloads starting, and Drain
// waits for those running, which stop with the manager. ctx must end no later than the manager
// does (the manager's own context, or one derived from it).
func (m *Manager) Drain(ctx context.Context, opts DrainOptions) ([]*download.Result, error) {
	return m.serve(ctx, serveOptions{untilIdle: true, limit: opts.Limit, progress: opts.Progress})
}
