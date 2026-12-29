package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"unicode/utf8"
)

// Record is what Draoi knows of a goal's branch and of the person's HEAD. It is
// kept outside the repo, once for all its checkouts, since they share the branch.
type Record struct {
	Repo string `json:"repo"` // the common git folder, for a person who reads the file
	Goal string `json:"goal"`
	Tip  string `json:"tip"` // where Draoi last left the goal branch; "" if not known
	// By PathKey of a checkout root: its HEAD when a run started that did not end with it still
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
	if s.noState != nil {
		return Record{}, unusable(s.noState)
	}
	path := s.recordFile()
	r, err := load[Record](path)
	if errors.Is(err, fs.ErrNotExist) {
		return Record{Repo: PathKey(s.repo), Goal: s.goal, Heads: map[string]Head{}}, nil
	}
	var access *fs.PathError
	if errors.As(err, &access) {
		return Record{}, unusable(err)
	}
	if err != nil {
		return Record{}, err
	}
	if r.Repo != PathKey(s.repo) || r.Goal != s.goal {
		return Record{}, fmt.Errorf("%s is the record of another repo or goal", path)
	}
	hashes := []string{r.Tip}
	for _, h := range r.Heads {
		hashes = append(hashes, h.Commit)
		err = errors.Join(err, plain(path, savedRef, h.Branch))
	}
	if err := errors.Join(err, plain(path, savedHash, hashes...)); err != nil {
		return Record{}, err
	}
	return r, nil
}

func (s *Store) SaveRecord(r Record) error {
	r.Repo, r.Goal = PathKey(s.repo), s.goal
	if r.Heads == nil {
		r.Heads = map[string]Head{} // null would not load
	}
	b, err := encode(s.recordFile(), r)
	if err != nil {
		return err
	}
	if err := s.makeRecords(); err != nil {
		return err
	}
	if err := writeAtomic(s.recordFile(), b, 0o600); err != nil {
		return unusable(err)
	}
	return nil
}

func (s *Store) makeRecords() error {
	err := s.noState
	if err == nil {
		err = os.MkdirAll(s.records, 0o700)
	}
	if err != nil {
		return unusable(err)
	}
	return nil
}

func unusable(err error) error {
	return fmt.Errorf("cannot use Draoi's state folder: %w: make it usable, or set XDG_STATE_HOME to the absolute path of a folder that Draoi can write to", err)
}

// PathKey is path as a record holds it. JSON would replace what is not UTF-8, so
// such a path is quoted, which no absolute path is by itself.
func PathKey(path string) string {
	if utf8.ValidString(path) {
		return path
	}
	return strconv.Quote(path)
}
