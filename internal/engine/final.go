package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// isFinal reports whether r is not a task, but the last checks of a goal with several.
// An attempt of those is a commit with the work of all tasks and the goal's own proof, which
// is also its base. No agent builds it.
func (r *run) isFinal() bool { return r.task.ID == store.Final }

// label is what the person knows r by, next to other tasks.
func (r *run) label() string {
	if r.isFinal() {
		return "final"
	}
	return r.task.ID
}

// id is what the person knows a finding by, as each task counts its own.
func (r *run) id(finding string) string {
	if r.team == nil {
		return finding
	}
	return r.label() + "/" + finding
}

func (r *run) ids(findings []string) []string {
	var list []string
	for _, f := range findings {
		list = append(list, r.id(f))
	}
	return list
}

// named is what a review is of.
func (r *run) named(n int) string {
	if r.isFinal() {
		return "the whole goal"
	}
	return fmt.Sprintf("attempt %d", n)
}

// wasAt reports whether the saved state has commit, with the goal's own proof, as what an
// earlier run moved the goal branch to. That says nothing of a review, and an agent can have
// written it: holds and last look at what is in commit.
func (r *run) wasAt(commit string) bool {
	ev, err := r.s.LoadGoalEvidence()
	if err != nil || r.st.Base != commit || ev.Kind != "goal" || !ev.Proves(commit, r.hash) {
		return false
	}
	// With this, close saves again what an agent can write over.
	r.goalEv, r.taskEv, r.proven, r.landedAt = ev, ev, true, commit
	return true
}

// finish judges the goal as a whole, once the work of every task has joined and no lane is
// left. Only what passes gets the goal's own proof on the goal branch.
func (t *team) finish(ctx context.Context) (Outcome, error) {
	outcome, err := t.final.last(ctx)
	if outcome, err = t.final.ended(outcome, err); err != nil && !echo(err) {
		err = fmt.Errorf("the last checks: %w", err)
	}
	if outcome == OutOfBudget {
		t.limit, t.why = t.final.limit, t.final.why
	}
	return outcome, err
}

func (r *run) last(ctx context.Context) (Outcome, error) {
	t := r.team
	if err := ctx.Err(); err != nil {
		return "", err
	}
	t.purse.share(1)
	// The branch can be at the commit of an earlier run already.
	tip := t.joined.List[len(t.joined.List)-1].Commit
	if err := r.found(tip, t.ids(t.joined.List)); err != nil {
		return "", err
	}
	same := r.st.Base == r.base
	if !same && r.st.Base != "" {
		var err error
		if same, err = r.rebase(); err != nil {
			return "", err
		}
	}
	if at := t.branch.at(); at != tip && at != r.base {
		return "", t.void(needsApproval{fmt.Errorf("branch draoi/%s is at %s, which has more or other than the work of all tasks and the approved tests", r.g.ID, at)})
	}
	n := r.st.Attempt
	if !same || n == 0 {
		var err error
		if n, err = r.free(ctx); err != nil {
			return "", err
		}
	}
	// Of an earlier run, and for this very commit.
	r.landedAt = ""
	if r.lets(r.base) {
		r.landedAt = r.base
	}
	if r.moved = r.landedAt != "" && r.st.Status == store.Accepted; !r.moved {
		r.st.Status = store.Verifying
	}
	r.st.Attempt, r.st.Base, r.st.OverLimit, r.commits[n] = n, r.base, false, r.base
	r.tries = append(r.tries, tried{n: n, result: "stopped"})
	if err := r.save(); err != nil {
		return "", err
	}
	r.limits.step()
	if err := r.repo.PutBack(r.attemptRef(n), r.base); err != nil {
		return "", err
	}
	r.limits.step()

	v, err := r.together(ctx, n, r.base)
	if err != nil {
		return r.stopped(err)
	}
	defer v.log.Close()
	if v.why != "" {
		return r.block(v)
	}
	r.limits.step()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := t.inForce(); err != nil {
		return "", err
	}
	return r.accept(r.base)
}

// together puts commit through the check of every task, the goal check and a review of all
// that the person would merge.
func (r *run) together(ctx context.Context, n int, commit string) (verdict, error) {
	r.say("Checking all tasks together, on commit %s", commit)
	for _, lane := range r.team.lanes {
		if r.team.passed == commit {
			break // a moment ago, and nothing but those checks has run since
		}
		task := lane.task
		_, v, err := r.judge(ctx, "joined", "check of task "+task.ID, task.Check, commit, filepath.Join(r.s.AttemptDir(task.ID, lane.st.Attempt), "check.log"))
		if err != nil {
			return v, err
		}
		if v.why != "" {
			v.why = fmt.Sprintf("with the work of all tasks together, %s. It is the check of task %s: %s", v.why, task.ID, name(task.Check))
			return v, nil
		}
		v.log.Close()
	}
	v, err := r.goalCheck(ctx, n, commit)
	if err != nil || v.why != "" {
		return v, err
	}
	defer v.log.Close()
	r.proven, r.taskEv, r.checkLog = true, r.goalEv, v.log
	if r.g.ReviewOff || r.onBranch(commit) {
		return verdict{}, nil
	}
	tree, err := r.repo.Tree(commit)
	if err != nil {
		return verdict{}, err
	}
	for _, rv := range r.reviews.List {
		if len(standing(r.reviews, rv)) > 0 {
			was, err := r.repo.Tree(rv.Commit)
			if gitx.Interrupted(err) {
				return verdict{}, err
			}
			r.trees[rv.Commit] = was // "" if git does not know it
		}
	}
	if v, refused, err := r.refused(n, commit, tree); refused || err != nil {
		return v, err
	}
	if r.from, err = r.team.mergedFrom(noted(r.rec, r.repo.Root).commit); err != nil {
		return verdict{}, err
	}
	return r.reviewed(ctx, n, commit, tree)
}

// block ends the goal as blocked, because the last checks say v.
func (r *run) block(v verdict) (Outcome, error) {
	reason := head(Visible(v.why), reasonBytes)
	text := reason
	if v.log != nil {
		output, err := tail(v.log)
		if err != nil {
			return "", err
		}
		text += "\n" + output
	}
	r.proven, r.landedAt = false, ""
	r.st.Status, r.st.Reason, r.st.LastFailure, r.st.LastFindings = store.Blocked, reason, text, v.findings
	line, _, _ := strings.Cut(reason, "\n")
	r.say("Blocked: %s", name(line))
	return Blocked, r.save()
}

// mergedFrom is where the change begins that the person, who has head, would merge: the first
// approval that their branch does not have, however many came after it. What that commit has
// itself is only the goal's files. If the goal branch does not begin with such a commit there,
// it is where the two branches parted.
func (t *team) mergedFrom(head string) (string, error) {
	tip, left := t.branch.at(), head
	if left != "" {
		parted, err := t.repo.MergeBase(left, tip)
		if err != nil {
			return "", err
		}
		if parted != "" { // else it is compared with HEAD, as an approval does
			left = parted
		}
	}
	first, err := t.repo.Above(left, tip)
	if err != nil || left == "" || first == "" {
		return cmp.Or(first, left), err
	}
	parent, err := t.repo.Resolve(first + "^")
	if err != nil && !errors.Is(err, gitx.ErrNoRef) {
		return "", err
	}
	changed, err := t.repo.ChangedFiles(left, first)
	if err != nil {
		return "", err
	}
	if parent != left || slices.ContainsFunc(changed, func(p string) bool {
		return !strings.HasPrefix(p, ".draoi/") && !slices.Contains(t.g.ProofFiles(), p)
	}) {
		return left, nil
	}
	return first, nil
}
