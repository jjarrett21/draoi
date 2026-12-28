package engine

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// Status prints where the goal's task stands. It takes no lock and changes
// nothing, so what it reads can be from the middle of a run.
func Status(root, goalID string, out io.Writer) error {
	repo, err := gitx.Find(root)
	if err != nil {
		return err
	}
	g, _, err := contract.Load(repo.Root, goalID)
	if err != nil {
		return needsApproval{err}
	}
	r := &run{repo: repo, s: store.Open(repo.Root, goalID), g: g, task: g.Tasks[0], ref: "refs/heads/draoi/" + goalID}
	if r.st, err = r.s.LoadTask(r.task.ID); err != nil {
		return err
	}
	status, next, err := r.standing()
	if err != nil {
		return err
	}

	st := r.st
	fmt.Fprintf(out, "Goal %s, task %s\nStatus: %s\n", g.ID, r.task.ID, status)
	fmt.Fprintf(out, "Attempts: %d of %d failed since approval (last attempt number %d)\n", st.Counted, g.Attempts, st.Attempt)
	fmt.Fprintf(out, "Time: %s of %s (goal_minutes) spent running since approval\n",
		time.Duration(st.ElapsedSec*float64(time.Second)).Round(time.Second), goalLimit(g))
	cost := "not reported"
	if st.CostKnown {
		cost = fmt.Sprintf("$%.2f", st.CostUSD)
	}
	if g.BudgetUSD > 0 {
		cost += fmt.Sprintf(" of $%.2f (budget_usd)", g.BudgetUSD)
		if !st.CostKnown && st.Attempt > 0 {
			cost += unenforced
		}
	} else {
		cost += " (no budget_usd limit)"
	}
	fmt.Fprintf(out, "Cost: %s\n", cost)
	if st.Reason != "" && st.Status != store.Accepted {
		fmt.Fprintf(out, "Last failure:\n%s", block([]byte(st.Reason)))
	}
	fmt.Fprintf(out, "Next: %s\n", next)
	return nil
}

// standing says what state the task is in and what to do. It says "accepted"
// only where the saved evidence proves the goal branch under the approval that
// the files on disk still match.
func (r *run) standing() (status, next string, err error) {
	run := fmt.Sprintf("run \"draoi run %s\"", r.g.ID)
	approve := fmt.Sprintf("run \"draoi approve %s\"", r.g.ID)
	r.approval, err = r.s.LoadApproval()
	if errors.Is(err, store.ErrNotApproved) {
		return "not approved", approve, nil
	}
	if err != nil {
		return "", "", err
	}
	marked := string(r.st.Status)
	if r.st.Status == store.Accepted {
		marked = "marked done"
	}
	if _, _, _, err := r.verified(); err != nil {
		return marked + ", but the goal's files changed since approval", approve, nil
	}

	if r.st.Status != store.Pending && r.st.Status != store.Blocked && r.st.PID > 1 {
		if started, err := proc.StartTime(r.st.PID); err == nil && started == r.st.PIDStart {
			return fmt.Sprintf("running (attempt %d, process %d)", r.st.Attempt, r.st.PID), "wait for it to finish; if no run is going, " + run + " to stop what was left and continue", nil
		}
	}
	switch r.st.Status {
	case store.Running, store.Verifying:
		return fmt.Sprintf("possibly interrupted during attempt %d", r.st.Attempt), run, nil
	case store.Blocked:
		return "blocked", "change the task or the checks, then " + approve, nil
	}

	tip, err := r.repo.Resolve(r.ref)
	if errors.Is(err, gitx.ErrNoRef) {
		return marked + ", but branch draoi/" + r.g.ID + " is missing", approve, nil
	}
	if err != nil {
		return "", "", err
	}
	if r.st.Status == store.Accepted {
		ev, err := r.s.LoadEvidence(r.task.ID, r.st.Attempt)
		if err != nil || ev.Kind != "task" || !ev.Proves(tip, r.approval.Hash) {
			return fmt.Sprintf("marked done, but the saved evidence does not prove branch draoi/%s at %s", r.g.ID, tip), approve, nil
		}
		goal, err := r.s.LoadGoalEvidence()
		if err != nil || goal.Kind != "goal" || !goal.Proves(tip, r.approval.Hash) {
			return "the task check passed, but the goal check has not passed on branch draoi/" + r.g.ID, run, nil
		}
		return "accepted, by the saved evidence (\"draoi run " + r.g.ID + "\" runs the checks again)",
			"look over branch draoi/" + r.g.ID + " and merge it", nil
	}
	limit := ""
	switch {
	case r.st.ElapsedSec >= goalLimit(r.g).Seconds():
		limit = "goal_minutes"
	case r.g.BudgetUSD > 0 && r.st.CostUSD >= r.g.BudgetUSD:
		limit = "budget_usd"
	}
	switch {
	case tip != r.approval.BaseCommit:
		return "pending, but branch draoi/" + r.g.ID + " is not at the approved commit", approve, nil
	case limit != "":
		return "pending, out of budget: " + limit + " is reached", raise(limit, r.g.ID), nil
	}
	return "pending", run, nil
}

// raise is what to do once a limit is reached.
func raise(limit, goalID string) string {
	return fmt.Sprintf("raise %s in GOAL.md, then run \"draoi approve %s\" to continue", limit, goalID)
}

const unenforced = ": the budget could not be enforced, because the agent does not report cost"
