package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Record is what Draoi knows of a goal's branch and of the person's HEAD. It is
// kept outside the repo, once for all its checkouts, since they share the branch.
type Record struct {
	Repo string `json:"repo"` // the common git folder, for a person who reads the file
	Goal string `json:"goal"`
	Tip  string `json:"tip"` // where Draoi last left the goal branch; "" if not known
	// By checkout root: its HEAD when a run started that did not end with it still
	// there, until an approval.
	Heads map[string]Head `json:"heads"`
}

type Head struct {
	Commit string `json:"commit"`
	Branch string `json:"branch"` // "" if detached
}

// StateDir is where records are kept. It may not exist yet.
func StateDir() (string, error) {
	if dir := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "draoi"), nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "draoi"), err
}

func (s *Store) recordFile() string { return filepath.Join(s.records, s.goal+".json") }

// LoadRecord returns a record with no Tip if there is none.
func (s *Store) LoadRecord() (Record, error) {
	path := s.recordFile()
	r, err := load[Record](path)
	if errors.Is(err, fs.ErrNotExist) {
		return Record{Repo: s.repo, Goal: s.goal, Heads: map[string]Head{}}, nil
	}
	if err != nil {
		return Record{}, err
	}
	if r.Repo != s.repo || r.Goal != s.goal {
		return Record{}, fmt.Errorf("%s is the record of another repo or goal", path)
	}
	return r, nil
}

func (s *Store) SaveRecord(r Record) error {
	r.Repo, r.Goal = s.repo, s.goal
	if r.Heads == nil {
		r.Heads = map[string]Head{} // null would not load
	}
	b, err := encode(s.recordFile(), r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.records, 0o700); err != nil {
		return err
	}
	return writeAtomic(s.recordFile(), b, 0o600)
}
