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
	Still        []string  `json:"still"` // ids of earlier findings whose scripts failed on this commit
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
	for _, rv := range r.List {
		for _, f := range rv.Findings {
			if err == nil && !findingID.MatchString(f.ID) {
				err = fmt.Errorf("%s: %.40q is not a finding's id", s.reviewsFile(task), f.ID)
			}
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
