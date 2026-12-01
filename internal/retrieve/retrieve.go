// Package retrieve moves a candidate's bytes into a local file, checking along the way that
// they're worth having. What happens to the file afterwards (naming, the library, the
// database) is someone else's business, so a new way of fetching files only has to implement
// Retriever.
package retrieve

import (
	"context"
	"fmt"
	"io"
	"os"

	"go.urandom.ca/stagehand/internal/media"
	"go.urandom.ca/stagehand/internal/tv"
)

// Retriever fetches candidates.
//
// Errors follow tv's sentinels: one wrapping tv.ErrCandidateRejected means the file is wrong,
// so try another; one wrapping tv.ErrRetrieverUnusable means the retriever itself is broken,
// so stop using it for now. A cancelled context returns the context's error. Anything else is
// a transient failure worth retrying later, with the partial file kept for resuming.
type Retriever interface {
	Name() string
	// Accepts reports whether this retriever can fetch the candidate.
	Accepts(c *tv.Candidate) bool
	Retrieve(ctx context.Context, req Request) error
}

// Request is one retrieval.
type Request struct {
	Candidate *tv.Candidate
	// Dest receives the file. Whatever it already holds is a partial download to resume.
	Dest Sink
	// Progress, when non-nil, is called about once a second, from a goroutine of its own
	// while the download writes, so it must be safe to call concurrently with the caller's
	// other work.
	Progress func(Progress)
	// Verify, when non-nil, checks the data as it arrives and once more when it's complete.
	// Its calls come from that same goroutine, never two at once.
	Verify Verifier
}

// Progress is a download's state.
type Progress struct {
	Position int64
	// Total is zero when the size isn't known.
	Total int64
	// Rate is bytes per second, smoothed.
	Rate int64
}

// Sink is the download destination. It's readable so verification can inspect partial data,
// sized so an interrupted download resumes where it stopped, and truncatable because a
// server may ignore a range request and send the whole file again.
type Sink interface {
	io.WriterAt
	io.ReaderAt
	// Size reports how many bytes are present. Writes are sequential, so they're contiguous.
	Size() (int64, error)
	// Truncate discards everything at or beyond n.
	Truncate(n int64) error
	// Sync flushes to stable storage.
	Sync() error
	Close() error
}

// Verifier checks a download's data. Returning media.ErrNeedMoreData means ask again later.
// Any other error aborts the download.
type Verifier interface {
	Verify(ctx context.Context, src media.PartialSource) error
}

// FileSink is a Sink backed by a file.
type FileSink struct {
	*os.File
}

// OpenFileSink opens path for writing, keeping what's there to resume from.
func OpenFileSink(path string) (*FileSink, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	return &FileSink{File: f}, nil
}

// Size implements Sink.
func (s *FileSink) Size() (int64, error) {
	fi, err := s.Stat()
	if err != nil {
		return 0, fmt.Errorf("sizing %s: %w", s.Name(), err)
	}
	return fi.Size(), nil
}
