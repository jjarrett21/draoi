package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/store"
)

// other is what a run can see of another goal's approval. Its zero value is a
// goal with neither, which includes one whose approval cannot be read.
type other struct{ approval, tip string }

// others reads every other goal under .draoi/goals, and those in known.
func (r *run) others(known map[string]other) map[string]other {
	var names []string
	for goal := range known {
		names = append(names, goal)
	}
	entries, _ := os.ReadDir(filepath.Join(r.repo.Root, ".draoi", "goals")) // those in known are read anyway
	for _, e := range entries {
		names = append(names, e.Name())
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
		found[goal] = other{string(approval), tip}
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
