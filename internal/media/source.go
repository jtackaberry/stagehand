package media

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// PartialSource is a random-access view over a file that may still be arriving. The first
// contiguous bytes are readable. Reads past them return ErrNeedMoreData while the file is
// incomplete, or io.EOF once contiguous has reached total.
//
// It's random-access, not a stream, so that a source could one day serve a range from
// elsewhere in the file, such as an MP4's trailing metadata fetched separately, without the
// probes changing.
type PartialSource interface {
	io.ReaderAt
	// Available returns how many leading bytes are readable and the file's full size. Total
	// is the expected size when the file is still downloading.
	Available() (contiguous, total int64)
}

// ReadFull fills p from off. It turns running off the end of a complete file into
// ErrUnrecognized, since that file is truncated and waiting won't help, and passes
// ErrNeedMoreData through.
func ReadFull(src PartialSource, p []byte, off int64) error {
	n, err := src.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	switch {
	case errors.Is(err, ErrNeedMoreData):
		return ErrNeedMoreData
	case err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return fmt.Errorf("%w: truncated at offset %d", ErrUnrecognized, off+int64(n))
	default:
		return err
	}
}

// Truncated presents the first limit bytes of r as everything that's arrived of a file whose
// full size is total. A limit at or beyond total means the file is complete.
type Truncated struct {
	r     io.ReaderAt
	limit int64
	total int64
}

// NewTruncated returns a source over r. Pass limit equal to total for a complete file.
func NewTruncated(r io.ReaderAt, limit, total int64) *Truncated {
	return &Truncated{r: r, limit: min(limit, total), total: total}
}

// OpenFile opens a file as a source, with only the first limit bytes visible. A limit of zero
// or less shows the whole file. The caller closes the returned file.
func OpenFile(path string, limit int64) (*Truncated, *os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if limit <= 0 {
		limit = fi.Size()
	}
	return NewTruncated(f, limit, fi.Size()), f, nil
}

func (t *Truncated) Available() (int64, int64) { return t.limit, t.total }

func (t *Truncated) ReadAt(p []byte, off int64) (int, error) {
	if off >= t.limit {
		return 0, t.short()
	}
	want := len(p)
	if off+int64(want) > t.limit {
		p = p[:t.limit-off]
	}
	n, err := t.r.ReadAt(p, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, err
	}
	if n < want {
		return n, t.short()
	}
	return n, nil
}

func (t *Truncated) short() error {
	if t.limit < t.total {
		return ErrNeedMoreData
	}
	return io.EOF
}
