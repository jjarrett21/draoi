package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/store"
)

// checked is one check this run ran or relied on.
type checked struct {
	title string
	ev    store.Evidence
	log   string // "" if none is kept
}

// tried is one attempt of this run.
type tried struct {
	n           int
	agent       string
	result, why string
}

// report writes REPORT.md. Everything an agent or a check chose goes through
// block or name, so that none of it can pass for one of Draoi's own lines.
func (r *run) report(outcome Outcome, failed error) error {
	var next string
	switch {
	case failed != nil:
		var stale needsApproval
		outcome, next = "error", fmt.Sprintf("fix the problem below, then run \"draoi run %s\"", r.g.ID)
		switch {
		case errors.Is(failed, ErrVoided):
			next = fmt.Sprintf("read the files and agents again, then run \"draoi approve %s\"", r.g.ID)
		case errors.Is(failed, context.Canceled):
			next = fmt.Sprintf("run \"draoi run %s\" to continue it", r.g.ID)
		case r.proven && !r.held:
			next = fmt.Sprintf("attempt %d passed its check. Fix the problem below, then run \"draoi run %s\" to finish it", r.st.Attempt, r.g.ID)
		case errors.Is(failed, store.ErrNotApproved) || errors.As(failed, &stale):
			next = fmt.Sprintf("fix the problem below, then run \"draoi approve %s\"", r.g.ID)
		case r.held:
			next = fmt.Sprintf("branch draoi/%s already holds work that passed the task check; %s", r.g.ID, next)
		}
		// Else approving would keep it.
		if limit, _ := r.purse.spent(); limit == "" && !r.st.OverLimit && r.judging && !r.moved && errors.Is(failed, gate.ErrEnvironment) {
			next += fmt.Sprintf(", or run \"draoi approve %s\", which drops that attempt and starts again", r.g.ID)
		}
	case outcome == Accepted:
		next = r.merge()
	case outcome == Blocked:
		next = r.retry()
	case outcome == OutOfBudget:
		next = r.raise(r.limit, r.proven)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Outcome: %s\nNext: %s\n", outcome, next)
	if failed != nil {
		fmt.Fprintf(&b, "\n## What went wrong\n%s", block([]byte(failed.Error())))
	}
	if r.why != "" {
		fmt.Fprintf(&b, "\n## Why\n%s", block([]byte(r.why)))
	}

	r.notes(&b, r.refNotes)

	commit := ""
	if outcome == Accepted {
		commit = r.branch.at()
	}
	r.reportRequirements(&b, commit)

	b.WriteString("\n## Checks\n")
	for _, c := range r.checks {
		result := "failed"
		switch {
		case c.ev.TimedOut:
			result = "timed out"
		case c.ev.ExitCode == 0:
			result = "passed"
		}
		log := "not kept"
		if c.log != "" {
			log = name(c.log)
		}
		fmt.Fprintf(&b, "- %s: %s\n", c.title, result)
		if c.ev.Kind != "finding" { // a script can be long, and is shown with its finding
			fmt.Fprintf(&b, "  command: %s\n", name(c.ev.Command))
		}
		fmt.Fprintf(&b, "  commit: %s\n  exit code: %d\n  log: %s\n", c.ev.Commit, c.ev.ExitCode, log)
	}
	if len(r.checks) == 0 {
		b.WriteString("None were run.\n")
	}

	r.reportArtifacts(&b)

	fmt.Fprintf(&b, "\n## Attempts\nLast attempt number: %d. Failed since %s: %d.\n", r.st.LastNumber(), since(r.st), r.st.Counted)
	if r.note != "" {
		fmt.Fprintln(&b, r.note)
	}
	for _, t := range r.tries {
		fmt.Fprintf(&b, "- attempt %d: %s\n  agent: %s", t.n, t.result, name(t.agent))
		if t.n == r.st.KeptAs { // so no agent ran under its number
			b.WriteString(", before the approval\n")
		} else {
			fmt.Fprintf(&b, "\n  agent log: %s\n", name(filepath.Join(r.s.AttemptDir(r.task.ID, t.n), "agent.log")))
		}
		if t.why != "" {
			b.WriteString(block([]byte(t.why)))
		}
	}
	if (outcome == Blocked || outcome == OutOfBudget) && r.st.LastFailure != "" {
		fmt.Fprintf(&b, "\n## Last failure\n%s", block([]byte(r.st.LastFailure)))
	}

	r.reportReviews(&b)

	cost, partly := cost(r.st)
	cost += partly
	if r.g.BudgetUSD > 0 && unpriced(r.st) {
		cost += "\nBudget: budget_usd is set" + unenforced
	}
	fmt.Fprintf(&b, "\n## Time and cost\nTime: %s since approval\nCost: %s\n",
		time.Duration(r.purse.elapsed()*float64(time.Second)).Round(time.Second), cost)

	return replace(r.s.ReportPath(), b.String())
}

// notes writes what a run saw change outside the tasks' own work.
func (w *whole) notes(b *strings.Builder, refs []string) {
	if len(w.warnings) > 0 {
		b.WriteString("\n## Other goals\n")
		for _, w := range w.warnings {
			fmt.Fprintf(b, "- %s\n", w)
		}
	}

	if len(refs) > 0 {
		b.WriteString("\n## Refs of attempts\n")
		for _, n := range refs {
			fmt.Fprintf(b, "- %s\n", n)
		}
	}

	if w.headNote != "" {
		fmt.Fprintf(b, "\n## Your HEAD\n%s", w.headNote)
	}

	if w.confNote != "" {
		fmt.Fprintf(b, "\n## Your personal config\n%s", w.confNote)
	}
}

// cost is what is known to have been spent since approval, and a note if that may
// not be all of it.
func cost(st store.TaskState) (amount, note string) {
	switch {
	case !st.CostKnown:
		return "not reported", ""
	case st.Uncosted:
		return fmt.Sprintf("at least $%.4f", st.CostUSD), "; not every attempt has reported its cost"
	}
	return fmt.Sprintf("$%.4f", st.CostUSD), ""
}

// merge is how to take accepted work. git refuses to merge over the untracked or
// edited files that the branch holds too, so those are committed first, alone.
func (r *run) merge() string {
	files := ".draoi/.gitignore .draoi/config.json"
	if _, err := lstat(r.repo.Root, ".draoi/DOGMA.md"); err == nil {
		files += " .draoi/DOGMA.md"
	}
	files += " .draoi/goals/" + r.g.ID
	for _, p := range r.g.ProofFiles() {
		files += " '" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	}
	return fmt.Sprintf(`look over branch draoi/%[1]s, then merge it, at the top of the repo. The goal's files have to be committed first; if git finds nothing to commit, go on. git also refuses to merge while anything is staged, so commit or stash any other work that is staged before the last step:
  git add -- %[2]s
  git commit -m "Goal %[1]s" -- %[2]s
  git merge draoi/%[1]s`, r.g.ID, Visible(files))
}

// brief is a on one line.
func brief(a contract.Agent) string {
	s := name(a.Name) + " (" + kind(a)
	if a.Model != "" {
		s += ", model " + name(a.Model)
	}
	s += ")"
	if a.Personal {
		s += ", from your personal config"
	}
	return s
}

// retry is what to do about a blocked goal.
func (r *run) retry() string {
	waive := ""
	read := "read why in REPORT.md, change the task or the checks"
	if r.st.Status == store.Blocked && r.st.LastFindings != "" {
		read = "read the findings in REPORT.md, change the task so that it says what to do about them"
		if ids := against(r.reviews, r.st.Attempt); len(ids) > 0 {
			waive = fmt.Sprintf("; or, if a finding is wrong, run \"draoi waive %s %s\"", r.g.ID, ids[0])
			if len(ids) > 1 {
				waive += ", and the same for " + names(ids[1:])
			}
		}
	}
	return fmt.Sprintf("%s, then run \"draoi approve %s\" to try again%s", read, r.g.ID, waive)
}

// needsApproval is an error that only approving the goal again clears.
type needsApproval struct{ error }

func (e needsApproval) Unwrap() error { return e.error }

// ErrNeedsApproval matches every error that needs the goal's files fixed or
// approved again.
var ErrNeedsApproval = errors.New("needs approval")

func (needsApproval) Is(target error) bool { return target == ErrNeedsApproval }

// ErrVoided matches the error of a run that found the approval or the goal
// branch changed by something else, and removed the approval.
var ErrVoided = errors.New("approval voided")

type voided struct{ error }

func (e voided) Unwrap() error { return e.error }

func (voided) Is(target error) bool { return target == ErrVoided || target == ErrNeedsApproval }

// replace writes path by renaming over it, so that a link planted there is not
// followed.
func replace(path, content string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".draoi-tmp-*") // ignored by git
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // nothing left to remove after the rename
	_, err = f.WriteString(content)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// create opens a new file at path, in place of anything already there, never
// writing through a link. What an agent adds to it by its path is not written over,
// and does not end up after what is written later.
func create(path string) (*os.File, error) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|os.O_APPEND, 0o644)
}
