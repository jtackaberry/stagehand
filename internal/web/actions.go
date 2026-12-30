package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/store"
)

// Actions are POSTs that call the manager and answer 204 No Content. The page doesn't update
// from the response: the manager publishes what changed, and every open page, this one
// included, re-renders from the live stream, so all of them agree.
//
// A failed action answers with an error status, a plain-text body saying what went wrong, and
// the toast's title in errorTitleHeader. One listener in the page turns any such response into
// an error toast, so no action needs its own error handling. 422 is the exception, kept for
// validation errors that are swapped into the form they belong to.

// errorTitleHeader carries the title of the error toast a failed action shows.
const errorTitleHeader = "X-Stagehand-Error-Title"

// actionError answers a failed action. The status follows from the error (see errorStatus).
func actionError(rw http.ResponseWriter, title string, err error) {
	status := errorStatus(err)
	log.Info("action failed", "action", title, "status", status, "error", err)
	rw.Header().Set(errorTitleHeader, title)
	rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(status)
	rw.Write([]byte(err.Error()))
}

// errorStatus is the status a failure answers with: ErrInvalid is the request not making
// sense for the state things are in (the episode left the queue a moment ago, say),
// ErrNotFound is something that doesn't exist, and anything else is ours.
func errorStatus(err error) int {
	switch {
	case errors.Is(err, manager.ErrInvalid), errors.Is(err, manager.ErrConfig):
		return http.StatusConflict
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, errBadRequest):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// pageError answers a page that couldn't be read with the error page, in the layout like any
// other, where actionError's plain text would leave the browser a bare line with no way on.
func (w *Web) pageError(rw http.ResponseWriter, r *http.Request, title string, err error) {
	status := errorStatus(err)
	log.Info("page failed", "path", r.URL.Path, "status", status, "error", err)
	w.render(rw, r, status, errorPage(title, err.Error()))
}

// errBadRequest is a request that's malformed, such as an episode id that isn't a number.
var errBadRequest = errors.New("bad request")

type badRequestError struct{ msg string }

func (e badRequestError) Error() string        { return e.msg }
func (e badRequestError) Is(target error) bool { return target == errBadRequest }

// episodeIDs reads the episode ids an action names, as repeated id fields.
func episodeIDs(r *http.Request) ([]int64, error) {
	if err := r.ParseForm(); err != nil {
		return nil, badRequestError{"couldn't read the form: " + err.Error()}
	}
	var ids []int64
	// A form repeats the field, and a button's hx-vals joins the ids with commas.
	for _, field := range r.PostForm["id"] {
		for v := range strings.SplitSeq(field, ",") {
			id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil || id <= 0 {
				return nil, badRequestError{"not an episode id: " + v}
			}
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return nil, badRequestError{"no episodes given"}
	}
	return ids, nil
}

// action wraps an action handler: it reads the episode ids, runs fn, and answers.
func (w *Web) action(title string, fn func(ctx context.Context, r *http.Request, ids []int64) error) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		ids, err := episodeIDs(r)
		if err == nil {
			err = fn(r.Context(), r, ids)
		}
		if err != nil {
			actionError(rw, title, err)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	}
}

func (w *Web) handleIgnore(ctx context.Context, r *http.Request, ids []int64) error {
	log.Info("ignore from the web UI", "episodes", ids)
	return w.manager.IgnoreEpisodes(ctx, ids)
}

func (w *Web) handleRetry(ctx context.Context, r *http.Request, ids []int64) error {
	n, err := w.manager.Retry(ctx, ids)
	log.Info("retry from the web UI", "episodes", ids, "candidates", n)
	return err
}

// handleMove moves the episodes to index in the queue, keeping their order. Dragging a row
// moves one, and Move to top moves the selection to 0.
func (w *Web) handleMove(ctx context.Context, r *http.Request, ids []int64) error {
	index, err := strconv.Atoi(r.PostForm.Get("index"))
	if err != nil || index < 0 {
		return badRequestError{"not a queue position: " + r.PostForm.Get("index")}
	}
	log.Info("move in the queue from the web UI", "episodes", ids, "index", index)
	return w.manager.MoveInQueue(ctx, ids, index)
}

// handleResume lifts a halt on the queue, so downloads are tried again now.
func (w *Web) handleResume(rw http.ResponseWriter, r *http.Request) {
	log.Info("download queue resumed from the web UI")
	w.manager.ResumeQueue()
	rw.WriteHeader(http.StatusNoContent)
}

func (w *Web) handleDelete(ctx context.Context, r *http.Request, ids []int64) error {
	log.Info("delete files from the web UI", "episodes", ids)
	_, err := w.manager.DeleteFiles(ctx, ids)
	return err
}

// handleQueue answers with the queue as it is now, as the live stream would push it. A page
// asks after a drag that moved nothing, since the stream's pushes of the queue were held off
// while the drag lasted, and nothing else would bring it up to date.
func (w *Web) handleQueue(rw http.ResponseWriter, r *http.Request) {
	c, err := renderQueue(r.Context(), w.newView(nil))
	if err != nil {
		actionError(rw, "Couldn't read the queue", err)
		return
	}
	w.fragment(rw, r, http.StatusOK, part{"#queue", "innerMorph", c})
}
