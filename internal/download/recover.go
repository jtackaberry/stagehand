package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// Recover deals with abandoned claims that need no downloading: those that got as far as
// naming their destination, and those whose partial file has gone. A claim with a partial to
// resume is left alone, for Episode to pick up when the episode's turn comes.
//
// It returns what became of each claim it recovered. Some of those finish a download, putting
// a file in the library, which whoever runs the batch has to announce like any other.
func (d *Downloader) Recover(ctx context.Context) ([]*Result, error) {
	before := time.Now().Add(-StaleAfter)
	claims, err := d.opts.Store.StaleClaims(ctx, before)
	if err != nil {
		return nil, err
	}
	var results []*Result
	for _, claim := range claims {
		c := claim.Primary()
		tempExists := exists(c.TempPath)
		if c.DestPath == "" && tempExists {
			v := d.verdict(ctx, claim)
			if errors.Is(v, ErrSuperseded) {
				// The user chose another file, so this partial is no use to anyone.
				if _, err := d.opts.Store.TakeOverClaim(ctx, c.ID, d.opts.Owner, before); err == nil {
					log.Info("discarding an interrupted download: another candidate was chosen", "candidate_id", c.ID)
					if err := d.releaser(ctx, c, &Attempt{})(store.Release{Disposition: tv.DispositionPending,
						Reason: "another candidate was chosen", Refund: true}); err != nil {
						log.Info("couldn't let go of a download", "candidate_id", c.ID, "error", err)
					}
				}
				continue
			}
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
			return results, err
		}
		res, err := d.recoverClaim(ctx, taken, tempExists)
		if err != nil {
			log.Info("couldn't recover an interrupted download", "candidate_id", c.ID, "error", err)
		}
		if res != nil {
			results = append(results, res)
		}
	}
	return results, nil
}

// stillWanted reports whether any of a claim's episodes is wanted, current, and in a series
// that isn't paused, or the claim is the file the user chose. A paused series keeps its claims
// for when it's resumed.
func (d *Downloader) stillWanted(ctx context.Context, claim *store.Claim) (bool, error) {
	if claim.Primary().Pinned {
		return true, nil
	}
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

func (d *Downloader) recoverClaim(ctx context.Context, claim *store.Claim, tempExists bool) (*Result, error) {
	c := claim.Primary()
	ep, err := d.opts.Store.Episode(ctx, c.EpisodeID)
	if err != nil {
		return nil, err
	}
	j, err := d.newJob(ctx, ep.SeriesID, Request{EpisodeID: ep.ID})
	if err != nil {
		return nil, err
	}
	// Recovery's writes outlive an interrupt, so a half-recovered claim isn't misread next time.
	ctx = context.WithoutCancel(ctx)
	res, attempt := &Result{EpisodeID: ep.ID, SeriesID: ep.SeriesID}, &Attempt{CandidateID: c.ID, Filename: c.Filename}
	release := d.releaser(ctx, c, attempt)
	err = d.recoverState(ctx, j, claim, tempExists, res, attempt, release)
	res.Attempts = append(res.Attempts, *attempt)
	return res, err
}

// recoverState finishes or resets a claim according to which of its files survived.
func (d *Downloader) recoverState(ctx context.Context, j *job, claim *store.Claim, tempExists bool, res *Result,
	attempt *Attempt, release func(store.Release) error) error {
	c := claim.Primary()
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
			d.removeLibraryFile(j, dest)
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
