package engine

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// Status prints where the goal's task stands. It takes no lock and changes
// nothing, so what it reads can be from the middle of a run.
func Status(root, goalID string, personal contract.Personal, out io.Writer) error {
	return statusWithin(standard(), root, goalID, personal, out)
}

func statusWithin(l limits, root, goalID string, personal contract.Personal, out io.Writer) error {
	repo, err := gitx.Find(root)
	if err != nil {
		return err
	}
	g, _, err := contract.Load(repo.Root, goalID)
	if err != nil {
		return needsApproval{err}
	}
	if err := refuseLarge(g); err != nil {
		return err
	}
	s, err := open(repo, goalID)
	if err != nil {
		return err
	}
	r := &run{limits: l, repo: repo, s: s, personal: func() (contract.Personal, error) { return personal, nil }, g: g, task: g.Tasks[0], branch: &branch{repo: repo, goal: goalID}}
	if r.st, err = r.s.LoadTask(r.task.ID); err != nil {
		return err
	}
	if !g.ReviewOff {
		if r.reviews, err = r.s.LoadReviews(r.task.ID); err != nil {
			return err
		}
	}
	settle(&r.st, r.reviews) // as the next run would
	status, next, err := r.standing()
	if err != nil {
		return err
	}

	st := r.st
	fmt.Fprintf(out, "Goal %s, task %s\nStatus: %s\n", g.ID, r.task.ID, status)
	fmt.Fprintf(out, "Attempts: %d of %d failed since %s (last attempt number %d)\n", st.Counted, g.Attempts, since(st), st.LastNumber())
	fmt.Fprintf(out, "Time: %s of %s (goal_minutes) spent running since approval\n",
		time.Duration(st.ElapsedSec*float64(time.Second)).Round(time.Second), r.limits.goal(g))
	cost, partly := cost(st)
	if g.BudgetUSD > 0 {
		cost += fmt.Sprintf(" of $%.2f (budget_usd)", g.BudgetUSD)
		if unpriced(st) {
			cost += unenforced
		}
	} else {
		cost += " (no budget_usd limit)"
	}
	fmt.Fprintf(out, "Cost: %s%s\n", cost, partly)
	if st.Reason != "" && st.Status != store.Accepted {
		fmt.Fprintf(out, "Last failure:\n%s", block([]byte(st.Reason)))
	}
	header := "Open findings:\n"
	for _, f := range stillOpen(r.reviews) {
		fmt.Fprintf(out, "%s  %s: %s in %s\n", header, name(f.ID), name(f.Kind), name(f.File))
		header = ""
	}
	header = "Waived findings:\n"
	listed := map[string]bool{} // work with the same files has a copy of the review
	for _, rv := range r.reviews.List {
		for _, f := range rv.Findings {
			if w, waived := r.reviews.Waived[f.ID]; waived && f.Blocking() && !listed[f.ID] {
				listed[f.ID] = true
				fmt.Fprintf(out, "%s  %s: %s in %s\n    the reason a person gave: %s\n", header, name(f.ID), name(f.Kind), name(f.File), strconv.Quote(w.Reason))
				header = ""
			}
		}
	}
	fmt.Fprintf(out, "Next: %s\n", next)
	return nil
}

// since is where the count of failed attempts starts.
func since(st store.TaskState) string {
	if st.Takeover {
		return "the fresh start (takeover)"
	}
	return "approval"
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
	_, cfg, _, err := r.verified()
	if err != nil {
		return marked + ", but the goal's files changed since approval", approve, nil
	}
	if _, hash, err := r.resolved(cfg); err != nil {
		reason := strings.TrimSuffix(block([]byte(err.Error())), "\n")
		return marked + ", but the agents changed since approval:\n" + reason, approve, nil
	} else if hash != r.approval.Setup {
		return marked + ", but " + otherAgents, approve, nil
	}

	during := fmt.Sprintf("attempt %d", r.st.Attempt)
	if r.st.Baseline {
		during = "the baseline check"
	}
	if r.st.Status != store.Pending && r.st.Status != store.Blocked && r.st.PID > 1 {
		if started, err := proc.StartTime(r.st.PID); err == nil && started == r.st.PIDStart {
			return fmt.Sprintf("running (%s, process %d)", during, r.st.PID), "wait for it to finish; if no run is going, " + run + " to stop what was left and continue", nil
		}
	}
	// What "run" would refuse.
	if r.st.Settings != "" {
		now, err := r.repo.SettingsFingerprint()
		if err != nil {
			return "", "", err
		}
		if now != r.st.Settings {
			return marked + ", but git settings are not what they were when an earlier run started",
				"look at " + settingsFiles + "; put them back, or if you want them as they are, " + approve, nil
		}
	}
	limit := ""
	switch {
	case r.st.ElapsedSec >= r.limits.goal(r.g).Seconds():
		limit = "goal_minutes"
	case r.g.BudgetUSD > 0 && r.st.CostUSD >= r.g.BudgetUSD:
		limit = "budget_usd"
	}
	switch r.st.Status {
	case store.Running, store.Verifying:
		if r.st.Status == store.Verifying && !r.g.ReviewOff && limit != "" && r.waits() {
			return fmt.Sprintf("attempt %d waits for its review, out of budget: %s is reached", r.st.Attempt, limit), r.raise(limit, true), nil
		}
		if r.st.PID == 0 && r.st.Kept != "" && !r.waits() {
			if at, err := r.repo.Resolve(r.attemptRef(r.st.Attempt)); err != nil || at != r.st.Kept {
				return fmt.Sprintf("attempt %d does not hold the work that the approval kept", r.st.Attempt), run, nil
			}
			return fmt.Sprintf("attempt %d holds work kept from before the approval, and is to be judged again", r.st.Attempt), run, nil
		}
		if r.st.PID == 0 && !r.st.Baseline && cleared(r.reviews, r.st.Attempt) != "" {
			return fmt.Sprintf("attempt %d has no open finding any more, and is to be judged again", r.st.Attempt), run, nil
		}
		if r.st.Status == store.Verifying && r.st.PID == 0 && !r.g.ReviewOff && r.waits() {
			// waits looks at the task check alone, and the goal check can have been cut short.
			commit, _ := r.repo.Resolve(r.attemptRef(r.st.Attempt))
			if goal, err := r.s.LoadGoalEvidence(); err == nil && goal.Kind == "goal" && goal.Proves(commit, r.approval.Hash) {
				return fmt.Sprintf("attempt %d passed its checks and waits for its review", r.st.Attempt), run, nil
			}
		}
		return "possibly interrupted during " + during, run, nil
	case store.Blocked:
		return "blocked", r.retry(), nil
	}

	tip, err := r.repo.Resolve(r.branch.ref())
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
		if !r.lets(tip) {
			return "marked done, but " + r.noReview(), approve, nil
		}
		goal, err := r.s.LoadGoalEvidence()
		// A failure since this approval, on this commit, blocked the goal.
		if err == nil && r.st.PID == 0 && goal.Kind == "goal" && goal.Commit == tip && goal.Start.After(r.approval.At) && !goal.Proves(tip, r.approval.Hash) {
			return "blocked: the goal check failed on branch draoi/" + r.g.ID, r.retry(), nil
		}
		if err != nil || goal.Kind != "goal" || !goal.Proves(tip, r.approval.Hash) {
			return "the task check passed, but the goal check has not passed on branch draoi/" + r.g.ID, run, nil
		}
		return "accepted, by the saved evidence (\"draoi run " + r.g.ID + "\" runs the checks again)",
			r.merge(), nil
	}
	switch {
	case tip != r.approval.BaseCommit:
		return "pending, but branch draoi/" + r.g.ID + " is not at the approved commit", approve, nil
	case limit != "":
		return "pending, out of budget: " + limit + " is reached", r.raise(limit, false), nil
	}
	return "pending", run, nil
}

// waits reports whether the saved evidence shows the last attempt passing its check,
// and no saved review counts.
func (r *run) waits() bool {
	commit, err := r.repo.Resolve(r.attemptRef(r.st.Attempt))
	if err != nil {
		return false
	}
	ev, err := r.s.LoadEvidence(r.task.ID, r.st.Attempt)
	return err == nil && ev.Kind == "task" && ev.Proves(commit, r.approval.Hash) && !r.counts(commit)
}

// raise is what to do once a limit is reached. waiting is whether the last attempt
// passed its check, and so lacks only its review.
func (r *run) raise(limit string, waiting bool) string {
	s := fmt.Sprintf("raise %s in GOAL.md, then run \"draoi approve %s\"", limit, r.g.ID)
	if !waiting {
		return s + " to continue"
	}
	return s + fmt.Sprintf(". Attempt %d passed its check and waits for its review. If you change nothing but limits, agents and \"review\", the approval keeps its work, %s, and the next run checks it again", r.st.Attempt, r.attemptRef(r.st.Attempt))
}

const unenforced = ": the budget could not be enforced, because an attempt did not report its cost"

// unpriced says whether budget_usd had nothing to go by. An agent that was cut
// short does not count if another attempt has reported a cost, and one that is
// still running may yet report one.
func unpriced(st store.TaskState) bool {
	return st.Unpriced || st.Uncosted && !st.CostKnown && st.Status != store.Running
}
