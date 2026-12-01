package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// Recover deals with abandoned claims that need no downloading: those that got as far as
// naming their destination, and those whose partial file has gone. A claim with a partial to
// resume is left alone, for Episode to pick up when the episode's turn comes.
func (d *Downloader) Recover(ctx context.Context) error {
	before := time.Now().Add(-StaleAfter)
	claims, err := d.opts.Store.StaleClaims(ctx, before)
	if err != nil {
		return err
	}
	for _, claim := range claims {
		c := claim.Primary()
		tempExists := exists(c.TempPath)
		if c.DestPath == "" && tempExists {
			if wanted, err := d.stillWanted(ctx, claim); err != nil || wanted {
				continue
			}
			// Nobody will come for this one: its episodes aren't wanted any more. Let it go,
			// keeping the partial in case they are again.
			if _, err := d.opts.Store.TakeOverClaim(ctx, c.ID, d.opts.Owner, before); err == nil {
				log.Info("letting go of an interrupted download that's no longer wanted", "candidate_id", c.ID)
				attempt := &Attempt{}
				if err := d.releaser(ctx, c, attempt)(store.Release{Disposition: tv.DispositionPending,
					Reason: "no longer wanted", Refund: true, KeepTemp: true}); err != nil {
					log.Info("couldn't let go of a download", "candidate_id", c.ID, "error", err)
				}
			}
			continue
		}
		taken, err := d.opts.Store.TakeOverClaim(ctx, c.ID, d.opts.Owner, before)
		if errors.Is(err, store.ErrLeaseLost) {
			continue
		}
		if err != nil {
			return err
		}
		if err := d.recoverClaim(ctx, taken, tempExists); err != nil {
			log.Info("couldn't recover an interrupted download", "candidate_id", c.ID, "error", err)
		}
	}
	return nil
}

// stillWanted reports whether any of a claim's episodes is wanted, current, and in a series
// that isn't paused. A paused series keeps its claims for when it's resumed.
func (d *Downloader) stillWanted(ctx context.Context, claim *store.Claim) (bool, error) {
	for _, c := range claim.Candidates {
		ep, err := d.opts.Store.Episode(ctx, c.EpisodeID)
		if err != nil {
			return false, err
		}
		if !ep.Orphaned && ep.Status.Wanted() {
			return true, nil
		}
		if s, err := d.opts.Store.Series(ctx, ep.SeriesID); err != nil || s.Paused {
			return true, err
		}
	}
	return false, nil
}

func (d *Downloader) recoverClaim(ctx context.Context, claim *store.Claim, tempExists bool) error {
	c := claim.Primary()
	ep, err := d.opts.Store.Episode(ctx, c.EpisodeID)
	if err != nil {
		return err
	}
	j, err := d.newJob(ctx, ep.SeriesID, Request{EpisodeID: ep.ID})
	if err != nil {
		return err
	}
	// Recovery's writes outlive an interrupt, so a half-recovered claim isn't misread next time.
	ctx = context.WithoutCancel(ctx)
	res, attempt := &Result{EpisodeID: ep.ID}, &Attempt{CandidateID: c.ID, Filename: c.Filename}
	release := d.releaser(ctx, c, attempt)

	dest := c.DestPath
	destExists := dest != "" && exists(dest)
	switch {
	case dest == "":
		// Nothing was ever written, or the partial was deleted from under us. Either way
		// there's nothing to resume, and it's not the candidate's fault.
		log.Info("interrupted download's partial file is gone, starting it over", "candidate_id", c.ID)
		return release(store.Release{Disposition: tv.DispositionPending, Reason: "partial download missing",
			Refund: true})

	case !tempExists && destExists:
		// The rename happened and recording it didn't. The file is in place, but trust it only
		// once it verifies.
		log.Info("completing an interrupted download", "path", dest)
		return d.recoverFile(ctx, j, claim, dest, res, attempt, release)

	case tempExists && !destExists:
		// Verified and named, but not yet moved. It's checked again before it goes in, so a
		// bad file never enters the library.
		log.Info("finishing an interrupted download", "path", dest)
		if err := d.verifyInPlace(ctx, j, claim, c.TempPath, release); err != nil {
			return err
		}
		if err := os.Rename(c.TempPath, dest); err != nil {
			return errors.Join(err, release(store.Release{Disposition: tv.DispositionFailed, Reason: err.Error(),
				KeepTemp: true}))
		}
		return d.recoverFile(ctx, j, claim, dest, res, attempt, release)

	case tempExists && destExists:
		// Renaming replaces the destination atomically, so both existing means the rename
		// never happened and something else is in the way, unless it's the episode's own old
		// file.
		if err := d.checkDestination(ctx, j, claim, dest); err != nil {
			return d.refuse(ctx, claim, release, err)
		}
		// The episode's own old file is only replaced by one that verifies.
		if err := d.verifyInPlace(ctx, j, claim, c.TempPath, release); err != nil {
			return err
		}
		if err := os.Rename(c.TempPath, dest); err != nil {
			return errors.Join(err, release(store.Release{Disposition: tv.DispositionFailed, Reason: err.Error(),
				KeepTemp: true}))
		}
		return d.recoverFile(ctx, j, claim, dest, res, attempt, release)

	default:
		msg := fmt.Sprintf("the download vanished on its way to %s", dest)
		d.setError(ctx, claimEpisodes(claim), msg)
		return release(store.Release{Disposition: tv.DispositionFailed, Reason: msg})
	}
}

// verifyInPlace checks a recovered partial that's meant to be complete, rejecting the claim
// (which deletes it) if it fails.
func (d *Downloader) verifyInPlace(ctx context.Context, j *job, claim *store.Claim, path string,
	release func(store.Release) error) error {
	info, _, err := d.probe(ctx, path)
	if err == nil {
		err = media.Verify(info, j.criteria(claim.Primary()))
	}
	if err != nil {
		log.Info("an interrupted download fails verification, discarding it", "path", path, "error", err)
		return errors.Join(err, release(store.Release{Disposition: tv.DispositionRejected, Reason: err.Error()}))
	}
	return nil
}

// recoverFile verifies a recovered file in its final place and records it, or deletes it. The
// rejection is recorded before the file goes, so an interrupt between the two can't leave the
// claim looking like a file that vanished.
func (d *Downloader) recoverFile(ctx context.Context, j *job, claim *store.Claim, dest string, res *Result,
	attempt *Attempt, release func(store.Release) error) error {
	info, fi, err := d.probe(ctx, dest)
	if err == nil {
		err = media.Verify(info, j.criteria(claim.Primary()))
	}
	if err != nil {
		log.Info("a recovered download fails verification, deleting it", "path", dest, "error", err)
		rerr := release(store.Release{Disposition: tv.DispositionRejected, Reason: err.Error()})
		if rerr == nil {
			removeQuietly(dest)
		}
		return errors.Join(err, rerr)
	}
	return d.record(ctx, j, claim, dest, fileInfo(info, fi), res, attempt, release)
}

func exists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}

// RunQueue recovers what it can, then downloads every queued episode, up to limit (zero for
// all), with retrievers.parallel workers. It stops early when a retriever is unusable, since
// every later download would fail the same way, and returns that error.
func (d *Downloader) RunQueue(ctx context.Context, limit int, progress func(*tv.Candidate, retrieve.Progress)) ([]*Result, error) {
	if err := d.Recover(ctx); err != nil {
		return nil, err
	}
	cfg := d.opts.Config(ctx)
	items, err := d.opts.Store.Queue(ctx, cfg.Retrievers.MaxAttempts, time.Now().Add(-StaleAfter))
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	log.Info("download queue", "episodes", len(items))

	// Stopping the feed doesn't cancel downloads already running: they may be on another
	// retriever, and if not, they'll find out for themselves.
	feedCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	feed := make(chan store.QueueItem)
	var mu sync.Mutex
	var results []*Result
	var wg sync.WaitGroup
	for range max(cfg.Retrievers.Parallel, 1) {
		wg.Go(func() {
			for it := range feed {
				res, err := d.Episode(ctx, Request{EpisodeID: it.EpisodeID, Progress: progress})
				mu.Lock()
				if res != nil {
					results = append(results, res)
				}
				mu.Unlock()
				switch {
				case errors.Is(err, tv.ErrRetrieverUnusable):
					stop(err)
				case err != nil && !errors.Is(err, store.ErrNoCandidate) && ctx.Err() == nil:
					log.Info("download failed", "series", it.Series, "code", it.Code, "error", err)
				}
			}
		})
	}
feeding:
	for _, it := range items {
		select {
		case feed <- it:
		case <-feedCtx.Done():
			break feeding
		}
	}
	close(feed)
	wg.Wait()
	if cause := context.Cause(feedCtx); errors.Is(cause, tv.ErrRetrieverUnusable) {
		return results, cause
	}
	return results, nil
}
