package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jjarrett21/draoi/internal/store"
)

// report writes REPORT.md: the outcome, all tasks at a glance, and then for each of them, and
// for the goal as a whole, what the report of a goal with one task has.
func (t *team) report(outcome Outcome, failed error) error {
	again := fmt.Sprintf("run \"draoi run %s\"", t.g.ID)
	var next string
	switch {
	case errors.Is(failed, ErrVoided):
		outcome, next = "error", fmt.Sprintf("read the files and agents again, and what branch draoi/%[1]s holds, then run \"draoi approve %[1]s\"", t.g.ID)
	case errors.Is(failed, context.Canceled):
		outcome, next = "error", again+" to continue it"
	case failed != nil && !errors.Is(failed, ErrNeedsApproval) && !errors.Is(failed, store.ErrNotApproved):
		outcome, next = "error", "fix the problem below, then "+again
	case failed != nil:
		outcome, next = "error", "fix the problem below, then "+t.anew()
	case outcome == Accepted:
		next = t.merge()
	case outcome == Blocked:
		next = t.retry()
	case outcome == OutOfBudget:
		if next = t.raise(t.limit); t.busy != "" { // first, as an approval has finished work judged again
			next = t.onceFree(t.busy)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Outcome: %s\nNext: %s\n", outcome, next)
	if failed != nil {
		fmt.Fprintf(&b, "\n## What went wrong\n%s", block([]byte(failed.Error())))
	}
	if len(t.later) > 0 {
		fmt.Fprintf(&b, "\n## What went wrong after that\n%s", block([]byte(strings.Join(t.later, "\n"))))
	}
	if t.why != "" {
		fmt.Fprintf(&b, "\n## Why\n%s", block([]byte(t.why)))
	}
	b.WriteString("\n## Tasks\n")
	if len(t.lanes) == 0 {
		b.WriteString("None was looked at.\n")
		t.notes(&b, nil)
		return replace(t.s.ReportPath(), b.String())
	}
	b.WriteString("| Task | State | Agent | Attempts | Commit | Cost |\n| --- | --- | --- | --- | --- | --- |\n")
	var refs []string
	for _, r := range t.all() {
		builder, attempts, commit := r.st.MadeBy, fmt.Sprint(r.st.LastNumber()), r.landedAt
		amount, _ := cost(r.st)
		if r.isFinal() {
			builder, commit, amount = "", r.st.Base, "" // its state has the cost of all
		}
		for _, field := range []string{r.label(), r.state(), builder, attempts, commit, amount} {
			if field == "" {
				field = "-"
			}
			b.WriteString("| " + strings.ReplaceAll(name(field), "|", "\\|") + " ")
		}
		b.WriteString("|\n")
		refs = append(refs, r.refNotes...)
	}
	t.notes(&b, refs)
	t.reportRequirements(&b, outcome == Accepted)

	for _, r := range t.all() {
		title := "Task " + r.task.ID
		if r.isFinal() {
			title = "The goal as a whole"
		}
		fmt.Fprintf(&b, "\n## %s\n%s\n", title, r.standsAt())
		var one strings.Builder
		r.reportChecks(&one)
		if !r.isFinal() {
			r.reportArtifacts(&one)
			r.reportAttempts(&one)
		}
		if r.landedAt == "" {
			r.reportFailure(&one)
		}
		r.reportReviews(&one)
		if !r.isFinal() {
			fmt.Fprintf(&one, "\n## Cost\n%s\n", r.spentMoney())
		}
		// No line of a file or an agent begins with "##": block and name see to that.
		b.WriteString(strings.ReplaceAll(one.String(), "\n## ", "\n### "))
	}
	money, partly := cost(t.total())
	money += partly
	if t.g.BudgetUSD > 0 && t.unenforced() {
		money += "\nBudget: budget_usd is set" + unenforced
	}
	fmt.Fprintf(&b, "\n## Time and cost\nTime: %s since approval\nCost: %s\n", t.spentTime(), money)
	return replace(t.s.ReportPath(), b.String())
}

// reportRequirements shows each requirement with every task that covers it.
func (t *team) reportRequirements(b *strings.Builder, accepted bool) {
	if len(t.g.Requirements) == 0 {
		return
	}
	b.WriteString("\n## Requirements\n")
	for _, q := range t.g.Requirements {
		fmt.Fprintf(b, "- %s: %s\n", q.ID, name(q.Text))
		for _, r := range t.lanes {
			if !slices.Contains(r.task.Covers, q.ID) {
				continue
			}
			commit := r.landedAt
			if accepted { // all checks have run there
				commit = t.branch.at()
			} else if commit == "" {
				commit = "not shown yet"
			}
			fmt.Fprintf(b, "  task: %s\n    check: %s\n    commit: %s\n", r.task.ID, name(r.task.Check), commit)
		}
	}
}

// anew is how to go on with the tasks that are not done after an approval.
func (t *team) anew() string {
	var done, kept, open []string
	for _, r := range t.lanes {
		if r.landedAt != "" {
			done = append(done, r.task.ID)
		} else if r.keepable() {
			kept = append(kept, r.task.ID)
		} else {
			open = append(open, r.task.ID)
		}
	}
	s := fmt.Sprintf("run \"draoi approve %[1]s\" and then \"draoi run %[1]s\"", t.g.ID)
	if len(done) > 0 {
		s += ". What is done stays done: " + names(done)
	}
	if len(kept) > 0 {
		s += ". What passed its check is kept, to be judged again: " + names(kept)
	}
	if len(open) > 0 {
		s += ". What starts again from nothing: " + names(open)
	}
	return s
}

// short reports whether the last attempt of a blocked task failed because its share of the
// money was used up: fail saves nothing to compare such an attempt by.
func (r *run) short() bool {
	return r.st.Counted > 0 && r.st.LastFailure != "" && r.st.LastTree == "" && r.st.LastFailureHash == ""
}

// raise is what to do once a limit of GOAL.md is reached.
func (t *team) raise(limit string) string {
	var finished []string
	for _, r := range t.lanes {
		if r.joinable() {
			finished = append(finished, r.task.ID)
		}
	}
	if len(finished) > 0 {
		return fmt.Sprintf("run \"draoi run %[1]s\" again first: the work of these tasks is finished, but not on branch draoi/%[1]s yet, and approving now would have it judged again: %[2]s. After that, raise %[3]s in GOAL.md if the goal needs more", t.g.ID, names(finished), limit)
	}
	return fmt.Sprintf("raise %s in GOAL.md, then %s", limit, t.anew())
}

// retry is what to do about a blocked goal.
func (t *team) retry() string {
	if t.final.st.Status == store.Blocked {
		s := fmt.Sprintf("read why in REPORT.md, then add a task that repairs it, by hand or with \"draoi plan --goal %[1]s \"...\"\", and run \"draoi approve %[1]s\" and \"draoi run %[1]s\"", t.g.ID)
		if waive := t.waivable(t.final); waive != "" {
			return s + waive
		}
		return s + fmt.Sprintf("; or, if this computer is why and not the work, put that right and run \"draoi run %s\"", t.g.ID)
	}
	return "read why in REPORT.md, change the task or its tests, then " + t.anew() + t.waivable(t.lanes...)
}

// state says in a few words how far r is.
func (r *run) state() string {
	if r.isFinal() {
		switch {
		case r.st.Status == store.Accepted:
			return "passed"
		case r.st.Status == store.Blocked:
			return "blocked"
		case r.st.Base == "":
			return "not started"
		case r.proven:
			return "waits for its review"
		}
		return "not finished"
	}
	switch {
	case r.landedAt != "":
		return "done"
	case r.team.fates[r.task.ID] == stuck:
		return "blocked"
	case r.team.fates[r.task.ID] == barred || r.team.fates[r.task.ID] == waiting && r.st.Base == "":
		return "not started"
	case r.joinable():
		return "waits to join"
	case r.proven:
		return "waits for its review"
	}
	return "not done"
}

// standsAt says how far r is, with the reason below it if it is blocked.
func (r *run) standsAt() string {
	switch state := r.state(); {
	case state == "done" || state == "passed":
		at := r.landedAt
		if r.isFinal() {
			at = r.st.Base
		}
		s := fmt.Sprintf("%s, commit %s, attempt %d", state, at, r.st.Attempt)
		if r.g.ReviewOff {
			return s + ", not reviewed, as review is off in GOAL.md"
		}
		i := settled(r.reviews, at)
		if i < 0 {
			return s + ", no review on record"
		}
		rv := r.reviews.List[i]
		if s += ", reviewed by " + name(rv.By); rv.From != "" {
			s += fmt.Sprintf(" as commit %s, before the work of other tasks was below it", name(rv.From))
		}
		return s
	case state == "blocked":
		if r.isFinal() && r.st.Base != r.team.joined.List[len(r.team.joined.List)-1].Commit && r.team.branch.at() == r.st.Base {
			state += fmt.Sprintf(", though branch draoi/%s is at this commit already", r.g.ID)
		}
		return state + "\n" + strings.TrimSuffix(block([]byte(r.st.Reason)), "\n")
	case state == "not started" && r.team.fates[r.task.ID] == barred:
		return "not started: " + r.why
	case state == "not started":
		return state
	case r.isFinal():
		s := state + ", commit " + name(r.st.Base)
		if r.proven {
			s = "all checks passed, but the review is not finished, commit " + name(r.st.Base)
		}
		return s
	}
	s := fmt.Sprintf("not done; failed attempts since %s: %d", since(r.st), r.st.Counted)
	if r.proven {
		s += fmt.Sprintf(". Attempt %d passed its check but did not join", r.st.Attempt)
	} else if r.unjudged() {
		s += fmt.Sprintf(". Attempt %d %s", r.st.Attempt, heldOver)
	}
	if r.keepable() {
		s += ". " + r.outlook(r.st.Attempt)
	} else if r.proven || r.unjudged() {
		s += fmt.Sprintf(". The next approval drops its work, and %s stays only for you to look at", r.attemptRef(r.st.Attempt))
	}
	if r.st.Attempt > 0 {
		s += ". Its files are in " + name(filepath.Dir(r.s.AttemptDir(r.task.ID, r.st.Attempt)))
	}
	return s
}
