package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/store"
)

// other is what a run can see of another goal. Its zero value is a goal with no
// approval or branch, which includes one where they cannot be read.
type other struct {
	approval, tip string
	replaced      bool // its folder, or the one holding it, is something else now
}

// replaced reports whether path is there and is not a folder.
func replaced(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && !info.IsDir()
}

// others reads every other goal under .draoi/goals, and those in known.
func (r *run) others(known map[string]other) map[string]other {
	var names []string
	for goal := range known {
		names = append(names, goal)
	}
	goals := filepath.Join(r.repo.Root, ".draoi", "goals")
	// Never waits, even if a pipe is where the folder was. A failure loses
	// nothing: those in known are read anyway.
	if f, err := os.OpenFile(goals, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0); err == nil {
		entries, _ := f.ReadDir(-1)
		f.Close()
		for _, e := range entries {
			names = append(names, e.Name())
		}
	}
	found := map[string]other{}
	for _, goal := range names {
		if goal == r.g.ID || !contract.ValidName(goal) {
			continue
		}
		approval, err := store.Open(r.repo.Root, goal).ApprovalBytes()
		if err != nil {
			approval = nil
		}
		tip, err := r.repo.Resolve("refs/heads/draoi/" + goal)
		if err != nil {
			tip = ""
		}
		found[goal] = other{string(approval), tip, replaced(goals) || replaced(filepath.Join(goals, goal))}
	}
	return found
}

// warnOthers says which other goals changed since the run started. Nothing is
// removed: the person may have been working on them.
func (r *run) warnOthers() {
	now := r.others(r.atStart)
	goals := make([]string, 0, len(now))
	for goal := range now {
		goals = append(goals, goal)
	}
	slices.Sort(goals)
	for _, goal := range goals {
		if now[goal] == r.atStart[goal] {
			continue
		}
		warning := fmt.Sprintf("goal %s: its approval or branch draoi/%s changed while this run was going. Unless you did that yourself, read its files and approve it again before you run it.", goal, goal)
		r.warnings = append(r.warnings, warning)
		fmt.Fprintf(r.out, "warning: %s\n", warning)
	}
}
