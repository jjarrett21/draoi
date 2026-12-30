package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/jjarrett21/draoi/internal/safefile"
)

// Final is the pseudo task that has the state of a goal with several tasks as a whole. No
// task can have its name.
const Final = ".final"

// Joined is what the branch of a goal with several tasks has of their work, in the order
// it got there.
type Joined struct {
	List []Join `json:"list"`
	Next *Join  `json:"next,omitempty"` // a join that may not have moved the branch yet
}

// Join is the accepted work of a task. Commit is where its check passed last on the goal
// branch, and the saved evidence of Attempt is for that commit.
type Join struct {
	Task    string `json:"task"`
	Attempt int    `json:"attempt"`
	Commit  string `json:"commit"`
}

func (s *Store) joinedFile() string { return filepath.Join(s.dir, "joined.json") }

var (
	joinedTask   = regexp.MustCompile(`^[a-z0-9-]+$`)
	joinedCommit = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// LoadJoined returns an empty list if none is saved.
func (s *Store) LoadJoined() (Joined, error) {
	path := s.joinedFile()
	j, err := load[Joined](path, "next")
	if errors.Is(err, fs.ErrNotExist) {
		return Joined{}, nil
	}
	if err != nil {
		return Joined{}, err
	}
	all := j.List
	if j.Next != nil {
		all = append(all[:len(all):len(all)], *j.Next)
	}
	seen := map[string]bool{}
	for i, one := range all {
		// A stop can leave the join in progress in both places.
		twice := seen[one.Task] && i < len(j.List)
		if twice || !joinedTask.MatchString(one.Task) || !joinedCommit.MatchString(one.Commit) || one.Attempt < 1 || one.Attempt > maxAttempt {
			return Joined{}, fmt.Errorf("%s: it holds something else than Draoi saves there: delete this file and approve the goal again", path)
		}
		seen[one.Task] = true
	}
	return j, nil
}

// SaveJoined leaves no file for an empty j, as for a goal that never had several tasks.
func (s *Store) SaveJoined(j Joined) error {
	if len(j.List) > 0 || j.Next != nil {
		if j.List == nil {
			j.List = []Join{} // null would not load
		}
		return s.save(s.joinedFile(), j)
	}
	if err := os.Remove(s.joinedFile()); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	d, err := safefile.OpenDir(s.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync() // without this a power cut can bring the file back
}
