package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/safefile"
	"github.com/jjarrett21/draoi/internal/store"
)

// other is what a run can see of another goal. Its zero value is a goal with no
// approval or branch.
type other struct {
	approval store.Seen
	tip      string
	lost     bool // tip cannot be read
	replaced bool // its folder, or the one holding it, is something else now
}

func (a other) same(b other) bool {
	return a.approval.Same(b.approval) && a.tip == b.tip && !a.lost && !b.lost && a.replaced == b.replaced
}

// replaced reports whether path is there and is not a folder.
func replaced(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && !info.IsDir()
}

// others reads every other goal under .draoi/goals, and those in known. It
// returns nil if ctx ended first.
func (r *run) others(ctx context.Context, known map[string]other) map[string]other {
	var names []string
	for goal := range known {
		names = append(names, goal)
	}
	goals := filepath.Join(r.repo.Root, ".draoi", "goals")
	// Never waits, even if a pipe is where the folder was. A failure loses
	// nothing: those in known are read anyway.
	entries, _ := safefile.ReadDir(goals)
	for _, e := range entries {
		if e.Type().IsRegular() {
			continue // not a goal; one that was is in known
		}
		names = append(names, e.Name())
	}
	found := map[string]other{}
	for _, goal := range names {
		if goal == r.g.ID || !contract.ValidName(goal) {
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		approval := store.Open(r.repo.Root, goal).SeeApproval()
		tip, err := r.repo.Resolve("refs/heads/draoi/" + goal)
		if ctx.Err() != nil {
			return nil // an interrupt also reaches git
		}
		found[goal] = other{approval, tip, err != nil && !errors.Is(err, gitx.ErrNoRef), replaced(goals) || replaced(filepath.Join(goals, goal))}
	}
	return found
}

// warnOthers says which other goals changed since the run started. Nothing is
// removed: the person may have been working on them.
func (r *run) warnOthers(ctx context.Context) {
	warn := func(warning string) {
		r.warnings = append(r.warnings, warning)
		fmt.Fprintf(r.out, "warning: %s\n", warning)
	}
	now := r.others(ctx, r.atStart)
	if now == nil {
		warn("the run was stopped, so other goals were not compared with what they were when it started.")
		return
	}
	goals := make([]string, 0, len(now))
	for goal := range now {
		goals = append(goals, goal)
	}
	slices.Sort(goals)
	for _, goal := range goals {
		if now[goal].same(r.atStart[goal]) {
			continue
		}
		warn(fmt.Sprintf("goal %s: its approval or branch draoi/%s changed while this run was going. Unless you did that yourself, read its files and approve it again before you run it.", goal, goal))
	}
}
