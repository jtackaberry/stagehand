package tv

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Disposition is what has happened to a candidate. Stored as its string value, so these
// spellings are persisted and must not change.
type Disposition string

const (
	// DispositionPending has never been attempted.
	DispositionPending Disposition = "pending"
	// DispositionActive is being retrieved, and is resumed after a restart.
	DispositionActive Disposition = "active"
	// DispositionRetrieved is the file we have.
	DispositionRetrieved Disposition = "retrieved"
	// DispositionFailed failed in transport and is worth trying again.
	DispositionFailed Disposition = "failed"
	// DispositionRejected was retrieved but failed media verification.
	DispositionRejected Disposition = "rejected"
	// DispositionExcluded was rejected by the user.
	DispositionExcluded Disposition = "excluded"
	// DispositionSuperseded is reserved for upgrades.
	DispositionSuperseded Disposition = "superseded"
)

// Selectable reports whether a candidate in this disposition may be chosen for retrieval.
// Availability, disqualification and the attempt limit are separate conditions.
func (d Disposition) Selectable() bool {
	return d == DispositionPending || d == DispositionFailed
}

// ParseDisposition reads a disposition name.
func ParseDisposition(name string) (Disposition, error) {
	switch d := Disposition(name); d {
	case DispositionPending, DispositionActive, DispositionRetrieved, DispositionFailed,
		DispositionRejected, DispositionExcluded, DispositionSuperseded:
		return d, nil
	}
	return "", fmt.Errorf("tv: %q is not a candidate disposition", name)
}

// Candidate is a file that might be an episode. Searchers return it, ranking annotates it, the
// store persists it and retrievers consume it, so it's one type throughout and no stage can
// lose another's fields in a conversion.
type Candidate struct {
	// Filled by the searcher.
	Searcher string `json:"searcher"`
	Filename string `json:"filename"`
	// Subject is the post subject, which matching falls back to when the filename doesn't say
	// what the file is. It isn't persisted.
	Subject  string    `json:"subject,omitempty"`
	Size     int64     `json:"size"`
	PostedAt time.Time `json:"posted_at,omitzero"`
	// DedupKey identifies the file stably within its searcher, so the same file found under two
	// URLs is one candidate.
	DedupKey string `json:"dedup_key"`
	// Retriever names the retriever that can fetch this, and Payload is whatever it needs.
	Retriever string          `json:"retriever"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	// EpisodeID is the episode this candidate is for. A searcher only ever sets it to an id it
	// was handed in the request, and zero means the dispatcher must work it out.
	EpisodeID int64 `json:"episode_id,omitempty"`

	// Filled by ranking. Score orders candidates, and ScoreDetail explains it.
	Score        int64           `json:"score"`
	ScoreDetail  json.RawMessage `json:"score_detail,omitempty"`
	Disqualified bool            `json:"disqualified"`

	// Filled by the store.
	ID          int64       `json:"id,omitempty"`
	Disposition Disposition `json:"disposition,omitempty"`
	Reason      string      `json:"reason,omitempty"`
	Attempts    int         `json:"attempts"`
	Pinned      bool        `json:"pinned"`
	Available   bool        `json:"available"`
	FirstSeen   time.Time   `json:"first_seen,omitzero"`
	LastSeen    time.Time   `json:"last_seen,omitzero"`
	TempPath    string      `json:"temp_path,omitempty"`
}

// ErrCandidateRejected means a particular file is unsuitable: it isn't what was asked for, or
// it's broken. Mark the candidate rejected and try the next one.
var ErrCandidateRejected = errors.New("candidate rejected")

// ErrRetrieverUnusable means the retriever itself is broken, through bad credentials or a
// service outage, rather than any one file. Stop using it for this pass.
var ErrRetrieverUnusable = errors.New("retriever unusable")
