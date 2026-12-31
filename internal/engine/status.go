package engine

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// Status prints where the goal and its tasks stand. It takes no lock, changes nothing and has
// git run and download nothing. What it reads can be from the middle of a run.
func Status(root, goalID string, personal contract.Personal, out io.Writer) error {
	return statusWithin(standard(), root, goalID, personal, out)
}

func statusWithin(l limits, root, goalID string, personal contract.Personal, out io.Writer) error {
	repo, err := gitx.Find(root)
	if err != nil {
		return err
	}
	repo = repo.Offline()
	g, _, err := loadGoal(repo, goalID)
	if err != nil {
		return needsApproval{err}
	}
	s, err := open(repo, goalID)
	if err != nil {
		return err
	}
	w := &whole{limits: l, repo: repo, s: s, personal: func() (contract.Personal, error) { return personal, nil }, g: g, branch: &branch{repo: repo, goal: goalID}}
	if g.Large() {
		return (&team{whole: w}).status(out)
	}
	r := &run{whole: w, task: g.Tasks[0]}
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
	w.printSpent(out, st, unpriced(st))
	if st.Reason != "" && st.Status != store.Accepted {
		fmt.Fprintf(out, "Last failure:\n%s", block([]byte(st.Reason)))
	}
	printFindings(out, r)
	fmt.Fprintf(out, "Next: %s\n", next)
	return nil
}

func (w *whole) printSpent(out io.Writer, st store.TaskState, unpriced bool) {
	fmt.Fprintf(out, "Time: %s of %s (goal_minutes) spent running since approval\n",
		time.Duration(st.ElapsedSec*float64(time.Second)).Round(time.Second), w.limits.goal(w.g))
	cost, partly := cost(st)
	if w.g.BudgetUSD > 0 {
		cost += fmt.Sprintf(" of $%.2f (budget_usd)", w.g.BudgetUSD)
		if unpriced {
			cost += unenforced
		}
	} else {
		cost += " (no budget_usd limit)"
	}
	fmt.Fprintf(out, "Cost: %s%s\n", cost, partly)
}

func printFindings(out io.Writer, tasks ...*run) {
	header := "Open findings:\n"
	for _, r := range tasks {
		for _, f := range stillOpen(r.reviews) {
			fmt.Fprintf(out, "%s  %s: %s in %s\n", header, name(r.id(f.ID)), name(f.Kind), name(f.File))
			header = ""
		}
	}
	header = "Waived findings:\n"
	for _, r := range tasks {
		listed := map[string]bool{} // work with the same files has a copy of the review
		for _, rv := range r.reviews.List {
			for _, f := range rv.Findings {
				if w, waived := r.reviews.Waived[f.ID]; waived && f.Blocking() && !listed[f.ID] {
					listed[f.ID] = true
					fmt.Fprintf(out, "%s  %s: %s in %s\n    the reason a person gave: %s\n", header, name(r.id(f.ID)), name(f.Kind), name(f.File), strconv.Quote(w.Reason))
					header = ""
				}
			}
		}
	}
}

// status is Status for a goal with several tasks. It says "accepted" only as standing does.
func (t *team) status(out io.Writer) error {
	lanes, err := t.read()
	if err != nil {
		return err
	}
	t.lanes = lanes
	t.mark()
	overall, next, err := t.standing()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Goal %s, %d tasks\nStatus: %s\n", t.g.ID, len(lanes), overall)
	for _, r := range t.all() {
		fmt.Fprintf(out, "  %s: %s\n", r.label(), r.waitsFor())
		if r.st.Status == store.Blocked {
			fmt.Fprint(out, strings.ReplaceAll("\n"+block([]byte(r.st.Reason)), "\n  |", "\n    |")[1:])
		}
	}
	t.printSpent(out, t.total(), t.unenforced())
	printFindings(out, t.all()...)
	fmt.Fprintf(out, "Next: %s\n", next)
	return nil
}

// standing says how far the goal is and what to do.
func (t *team) standing() (status, next string, err error) {
	again, approve := fmt.Sprintf("run \"draoi run %s\"", t.g.ID), fmt.Sprintf("run \"draoi approve %s\"", t.g.ID)
	if status, next, err := t.stale(""); status != "" || err != nil {
		return status, next, err
	}
	t.final.hash = t.approval.Hash
	all := t.all()
	if slices.ContainsFunc(all, func(r *run) bool { return r.running() }) {
		return "running", "wait for it to finish; if no run is going, " + again + " to stop what was left and continue", nil
	}
	for _, r := range all {
		if status, next, err := t.otherSettings(r.st.Settings, ""); status != "" || err != nil {
			return status, next, err
		}
	}
	tip, err := t.repo.Resolve(t.branch.ref())
	if errors.Is(err, gitx.ErrNoRef) {
		return "branch draoi/" + t.g.ID + " is missing", approve, nil
	}
	if err != nil {
		return "", "", err
	}
	done, last := len(t.joined.List) == len(t.lanes), t.approval.BaseCommit
	if n := len(t.joined.List); n > 0 {
		last = t.joined.List[n-1].Commit
	}
	proven := done && t.final.wasAt(tip)
	reviewed := t.final.lets(t.final.st.Base) && !t.killed() // else the next run has it reviewed again
	if next := t.joined.Next; tip != last && !proven && (next == nil || next.Commit != tip) {
		return "branch draoi/" + t.g.ID + " is not where the saved state has it", approve, nil
	}
	limit := t.reached(t.final.st)
	p := newPurse(t.limits, t.g)
	if p.earlier(0, t.final.st.CostUSD); limit == "" && p.gone() {
		limit = "budget_usd"
	}
	var stuck []string
	open, short := false, false // open: a task can go on
	for _, r := range t.lanes {
		if r.landedAt != "" {
			continue
		}
		if r.st.Status == store.Blocked {
			stuck, short = append(stuck, r.task.ID), short || r.short()
		} else if !slices.ContainsFunc(t.lanes, func(o *run) bool { return o.st.Status == store.Blocked && t.g.Before(o.task.ID, r.task.ID) }) {
			open = true
		}
	}
	switch {
	case done && t.final.st.Status == store.Accepted && proven && reviewed:
		return "accepted, by the saved evidence (\"draoi run " + t.g.ID + "\" runs the checks again)", t.merge(), nil
	case done && t.final.st.Status == store.Blocked:
		return "blocked by the last checks", t.retry(), nil
	case done && reviewed:
		return "the work of all tasks is on the branch, the last checks are not finished", again, nil
	case !done && !open && !(short && p.gone()): // as work ends a run
		return "blocked", t.retry(), nil
	case limit != "" && (!done || !t.g.ReviewOff):
		return "out of budget: " + limit + " is reached", t.raise(limit), nil
	case len(stuck) == 1:
		return "pending, but " + stuck[0] + " is blocked", again + " to go on with the other tasks", nil
	case len(stuck) > 1:
		return "pending, but these are blocked: " + names(stuck), again + " to go on with the other tasks", nil
	case done:
		return "the work of all tasks is on the branch, the last checks are not finished", again, nil
	}
	return "pending", again, nil
}

// running reports whether a process of r is alive.
func (r *run) running() bool {
	if r.st.PID <= 1 {
		return false
	}
	started, err := proc.StartTime(r.st.PID)
	return err == nil && started == r.st.PIDStart
}

// waitsFor says how far r is, and what it waits for.
func (r *run) waitsFor() string {
	t := r.team
	if r.running() {
		if r.isFinal() {
			return fmt.Sprintf("running (process %d)", r.st.PID)
		}
		return fmt.Sprintf("running (attempt %d, process %d)", r.st.Attempt, r.st.PID)
	}
	if r.isFinal() {
		switch {
		case r.st.Status == store.Blocked:
			return "blocked"
		case len(t.joined.List) < len(t.lanes):
			return "waits for all tasks"
		case r.st.Status == store.Accepted && !t.killed():
			return "passed, commit " + name(r.st.Base)
		case r.st.Status == store.Accepted || r.st.Status == store.Verifying:
			return "not finished"
		}
		return "ready to start"
	}
	if r.landedAt != "" {
		return "done, commit " + r.landedAt
	}
	if r.st.Status == store.Blocked {
		return "blocked"
	}
	var missing, stuck []string
	for _, other := range t.lanes {
		if other.landedAt == "" && slices.Contains(r.task.DependsOn, other.task.ID) {
			missing = append(missing, other.task.ID)
		}
		if other.st.Status == store.Blocked && t.g.Before(other.task.ID, r.task.ID) {
			stuck = append(stuck, other.task.ID)
		}
	}
	failed := ""
	if r.st.Counted > 0 {
		failed = fmt.Sprintf(", failed attempts since %s: %d of %d", since(r.st), r.st.Counted, r.g.Attempts)
	}
	switch {
	case len(stuck) == 1:
		return fmt.Sprintf("waits for %s, which is blocked", stuck[0])
	case len(stuck) > 1:
		return fmt.Sprintf("waits for %s, which are blocked", names(stuck))
	case len(missing) > 0:
		return "waits for " + names(missing)
	case r.proven && !r.joinable():
		return fmt.Sprintf("attempt %d passed its check, waits for its review%s", r.st.Attempt, failed)
	case r.unjudged():
		return fmt.Sprintf("attempt %d %s", r.st.Attempt, heldOver)
	case r.st.Status == store.Running || r.st.Status == store.Verifying:
		return fmt.Sprintf("attempt %d was interrupted%s", r.st.Attempt, failed)
	}
	return "ready to start" + failed
}

const heldOver = "holds work kept from before the approval, and is to be judged again"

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
	marked := string(r.st.Status)
	if r.st.Status == store.Accepted {
		marked = "marked done"
	}
	if status, next, err := r.stale(marked + ", but "); status != "" || err != nil {
		return status, next, err
	}
	r.alone()

	during := fmt.Sprintf("attempt %d", r.st.Attempt)
	if r.st.Baseline {
		during = "the baseline check"
	}
	if r.st.Status != store.Pending && r.st.Status != store.Blocked && r.running() {
		return fmt.Sprintf("running (%s, process %d)", during, r.st.PID), "wait for it to finish; if no run is going, " + run + " to stop what was left and continue", nil
	}
	if status, next, err := r.otherSettings(r.st.Settings, marked+", but "); status != "" || err != nil {
		return status, next, err
	}
	limit := r.reached(r.st)
	switch r.st.Status {
	case store.Running, store.Verifying:
		if r.st.Status == store.Verifying && !r.g.ReviewOff && limit != "" && r.waits() {
			return fmt.Sprintf("attempt %d waits for its review, out of budget: %s is reached", r.st.Attempt, limit), r.raise(limit, true), nil
		}
		if r.st.PID == 0 && r.st.Kept != "" && !r.waits() {
			if at, err := r.repo.Resolve(r.attemptRef(r.st.Attempt)); err != nil || at != r.st.Kept {
				return fmt.Sprintf("attempt %d does not hold the work that the approval kept", r.st.Attempt), run, nil
			}
			return fmt.Sprintf("attempt %d %s", r.st.Attempt, heldOver), run, nil
		}
		if r.st.PID == 0 && !r.st.Baseline && cleared(r.reviews, r.st.Attempt) != "" {
			return fmt.Sprintf("attempt %d has no open finding any more, and is to be judged again", r.st.Attempt), run, nil
		}
		if r.st.Status == store.Verifying && r.st.PID == 0 && !r.g.ReviewOff && r.waits() {
			// waits looks at the task check alone, and the goal check can have been cut short.
			commit, _ := r.repo.Resolve(r.attemptRef(r.st.Attempt))
			if goal, err := r.s.LoadGoalEvidence(); err == nil && goal.Kind == "goal" && goal.Proves(commit, r.hash) {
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
		if err != nil || ev.Kind != "task" || !ev.Proves(tip, r.hash) {
			return fmt.Sprintf("marked done, but the saved evidence does not prove branch draoi/%s at %s", r.g.ID, tip), approve, nil
		}
		if !r.lets(tip) {
			return "marked done, but " + r.noReview(), approve, nil
		}
		goal, err := r.s.LoadGoalEvidence()
		// A failure since this approval, on this commit, blocked the goal.
		if err == nil && r.st.PID == 0 && goal.Kind == "goal" && goal.Commit == tip && goal.Start.After(r.approval.At) && !goal.Proves(tip, r.hash) {
			return "blocked: the goal check failed on branch draoi/" + r.g.ID, r.retry(), nil
		}
		if err != nil || goal.Kind != "goal" || !goal.Proves(tip, r.hash) {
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

// stale loads the approval. If a run would need another first, it says why, after lead, and
// what to do.
func (w *whole) stale(lead string) (status, next string, err error) {
	approve := fmt.Sprintf("run \"draoi approve %s\"", w.g.ID)
	w.approval, err = w.s.LoadApproval()
	if errors.Is(err, store.ErrNotApproved) {
		return "not approved", approve, nil
	}
	if err != nil {
		return "", "", err
	}
	_, cfg, _, err := w.verified()
	if err != nil {
		return lead + "the goal's files changed since approval", approve, nil
	}
	if _, hash, err := w.resolved(cfg); err != nil {
		reason := strings.TrimSuffix(block([]byte(err.Error())), "\n")
		return lead + "the agents changed since approval:\n" + reason, approve, nil
	} else if hash != w.approval.Setup {
		return lead + otherAgents, approve, nil
	}
	return "", "", nil
}

// otherSettings says, after lead, that a run would refuse git's settings, which were was when
// an earlier run started, or "" if that has ended.
func (w *whole) otherSettings(was, lead string) (status, next string, err error) {
	if was == "" {
		return "", "", nil
	}
	now, err := w.repo.SettingsFingerprint()
	if err != nil || now == was {
		return "", "", err
	}
	return lead + "git settings are not what they were when an earlier run started",
		fmt.Sprintf("look at %s; put them back, or if you want them as they are, run \"draoi approve %s\"", settingsFiles, w.g.ID), nil
}

// reached is the limit of GOAL.md that what st says was spent has reached, or "".
func (w *whole) reached(st store.TaskState) string {
	switch {
	case st.ElapsedSec >= w.limits.goal(w.g).Seconds():
		return "goal_minutes"
	case w.g.BudgetUSD > 0 && st.CostUSD >= w.g.BudgetUSD:
		return "budget_usd"
	}
	return ""
}

// waits reports whether the saved evidence shows the last attempt passing its check,
// and no saved review counts.
func (r *run) waits() bool {
	commit, err := r.repo.Resolve(r.attemptRef(r.st.Attempt))
	if err != nil {
		return false
	}
	ev, err := r.s.LoadEvidence(r.task.ID, r.st.Attempt)
	return err == nil && ev.Kind == "task" && ev.Proves(commit, r.hash) && !r.counts(commit)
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
