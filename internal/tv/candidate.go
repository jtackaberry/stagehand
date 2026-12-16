package tv

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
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

// Selectable reports whether a claim could take the candidate, given the attempt limit, as the
// store judges it. One that needs choosing only can once the user has pinned it.
func (c *Candidate) Selectable(maxAttempts int) bool {
	return c.SelectableByName(maxAttempts) && (!c.NeedsChoice() || c.Pinned)
}

// NeedsChoice reports whether the candidate is only ever downloaded because the user chose it:
// a possible match, or a version the series refuses.
func (c *Candidate) NeedsChoice() bool {
	return c.Possible || c.Refused != ""
}

// SelectableByName reports whether a claim that names the candidate could take it: as
// Selectable, except that one needing choice can be, since naming it is the user's choice.
func (c *Candidate) SelectableByName(maxAttempts int) bool {
	return c.Available && !c.Disqualified && c.Disposition.Selectable() && c.Attempts < maxAttempts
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
	// Possible says the release matched only by the looser rule for possible matches, so it's
	// never taken unless the user pins it.
	Possible bool `json:"possible,omitempty"`
	// Refused says why the series doesn't accept the release (its resolution or dynamic range),
	// empty when it does. Like a possible match, a refused one is never taken unless the user
	// pins it. Disqualified wins: a release with a hard reason isn't also refused.
	Refused string `json:"refused,omitempty"`
	// ExtraWords is how many words a possible match has between the title and the code, which
	// decides which possible matches the store keeps. It isn't persisted: only the results of
	// one search are ever compared by it.
	ExtraWords int `json:"-"`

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
	// DestPath is where finalization is renaming the download to, recorded just before the
	// rename so recovery can find the file whatever has happened to the naming config since.
	DestPath string `json:"dest_path,omitempty"`
	// ClaimOwner and HeartbeatAt are an active candidate's lease: which process is retrieving
	// it, and when that process last said it still was. A zero HeartbeatAt is a paused claim.
	ClaimOwner  string    `json:"claim_owner,omitempty"`
	HeartbeatAt time.Time `json:"heartbeat_at,omitzero"`
	// RetrievedAt is when the candidate was last retrieved, zero if it never was. Of an
	// episode's candidates, the latest holds the file the episode has now.
	RetrievedAt time.Time `json:"retrieved_at,omitzero"`
}

// TempPath is where a candidate downloads to: a dotfile in the episode's own destination
// directory, so finalizing is a rename within one directory and therefore atomic, even when
// the series lives on its own mount. The dot keeps media scanners out of it, and the prefix
// marks it as ours, since stray ones are deleted.
func TempPath(dir string, candidateID int64) string {
	return filepath.Join(dir, fmt.Sprintf("%s%d%s", tempPrefix, candidateID, tempSuffix))
}

const tempPrefix, tempSuffix = ".stagehand-", ".part"

// ParseTempName reports the candidate id in a temp file's name, and whether it is one of ours
// at all. Anything not exactly of the form TempPath produces is not.
func ParseTempName(name string) (int64, bool) {
	digits, ok := strings.CutPrefix(name, tempPrefix)
	if !ok {
		return 0, false
	}
	if digits, ok = strings.CutSuffix(digits, tempSuffix); !ok || digits == "" {
		return 0, false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(digits, 10, 64)
	return id, err == nil && id > 0
}

// ErrCandidateRejected means a particular file is unsuitable: it isn't what was asked for, or
// it's broken. Mark the candidate rejected and try the next one.
var ErrCandidateRejected = errors.New("candidate rejected")

// ErrRetrieverUnusable means the retriever itself is broken, through bad credentials or a
// service outage, rather than any one file. Stop using it for this pass.
var ErrRetrieverUnusable = errors.New("retriever unusable")
