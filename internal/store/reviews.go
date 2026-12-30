package store

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"time"
)

type Finding struct {
	ID        string `json:"id"`
	Severity  string `json:"severity"` // "blocking" or "note"
	Kind      string `json:"kind"`
	File      string `json:"file"`
	Situation string `json:"situation"`
	Script    string `json:"script"`
	Shown     bool   `json:"shown"` // Draoi saw the script fail on the reviewed commit
}

// Blocking is true unless a note, so that a damaged saved finding blocks.
func (f Finding) Blocking() bool { return f.Severity != "note" }

type Review struct {
	Attempt      int       `json:"attempt"`
	Commit       string    `json:"commit"`
	ContractHash string    `json:"contract_hash"`
	By           string    `json:"by"`
	Takeover     bool      `json:"takeover"`
	Done         bool      `json:"done"` // a valid findings file was read
	Findings     []Finding `json:"findings"`
	Still        []string  `json:"still"` // ids of earlier findings that keep this commit from a review
	// The commit that was reviewed, if this one has the same change on top of more work.
	From string `json:"from,omitempty"`
}

type Waiver struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// Reviews is every review of a task, and by finding id those the person waived.
type Reviews struct {
	List   []Review          `json:"list"`
	Waived map[string]Waiver `json:"waived"`
}

// An id is part of a log's file name.
var findingID = regexp.MustCompile(`^[0-9]+-[0-9]+$`)

func (s *Store) reviewsFile(task string) string {
	return filepath.Join(s.taskDir(task), "review.json")
}

// LoadReviews returns empty reviews for a task that has none saved.
func (s *Store) LoadReviews(task string) (Reviews, error) {
	r, err := load[Reviews](s.reviewsFile(task))
	if errors.Is(err, fs.ErrNotExist) {
		return Reviews{List: []Review{}, Waived: map[string]Waiver{}}, nil
	}
	path := s.reviewsFile(task)
	for _, rv := range r.List {
		ids := append([]string{}, rv.Still...)
		for _, f := range rv.Findings {
			ids = append(ids, f.ID)
		}
		if err == nil {
			err = errors.Join(plain(path, savedHash, rv.Commit, rv.From), plain(path, savedName, rv.By), plain(path, findingID, ids...))
		}
	}
	if err == nil {
		for id := range r.Waived {
			err = errors.Join(err, plain(path, findingID, id))
		}
	}
	if err != nil {
		r = Reviews{} // a report is written after the error, too
		var access *fs.PathError
		if !errors.As(err, &access) {
			err = fmt.Errorf("%w: deleting it also drops the reviews and waivers", err)
		}
	}
	return r, err
}

func (s *Store) SaveReviews(task string, r Reviews) error {
	// Copies, so that the caller's are left as they are. null would not load.
	r.List = append([]Review{}, r.List...)
	for i := range r.List {
		r.List[i].Findings = append([]Finding{}, r.List[i].Findings...)
		r.List[i].Still = append([]string{}, r.List[i].Still...)
	}
	waived := map[string]Waiver{}
	maps.Copy(waived, r.Waived)
	for id, w := range waived {
		w.At = w.At.UTC()
		waived[id] = w
	}
	r.Waived = waived
	return s.save(s.reviewsFile(task), r)
}
