package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"

	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// lane works on the task until its work has joined or it is blocked.
func (r *run) lane(ctx context.Context) (outcome Outcome, err error) {
	// It would end the program, and leave the agents of all lanes running.
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("Draoi itself failed, which is a bug in it: %v\n%s", p, debug.Stack())
			defer func() { recover() }() // the same bug can be in what follows; err stays the first
			outcome, err = r.ended("", errors.Join(err, stopLeftover(&r.st, r.say)))
		}
	}()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if outcome, err := r.goOn(ctx); outcome != "" || err != nil {
		outcome, err = r.ended(outcome, err)
		r.giveUp(ctx, err)
		return outcome, err
	}
	return r.work(ctx)
}

// cutShort reports whether an earlier run was stopped during the last attempt.
func (r *run) cutShort() bool {
	return r.st.Status == store.Running || r.st.Status == store.Verifying
}

// goOn has the task build on what the goal branch has now, or, if it has work from an
// earlier run, on the base of that. Work that passed is judged again. Neither an outcome nor
// an error means that an attempt is due.
func (r *run) goOn(ctx context.Context) (Outcome, error) {
	n, had := r.st.Attempt, len(r.commits) > 0
	last := r.commits[r.st.LastCounted]
	ours, err := r.regain()
	if err != nil {
		return "", err
	}
	// Without work, what the branch has now is the better start.
	if tip, done := r.team.now(); !ours || !had && r.tip != tip {
		if err := r.found(tip, done); err != nil {
			return "", err
		}
	}
	if !ours && !had && r.st.Base != "" {
		r.say("The commit that is saved as its start does not fit branch draoi/%s, so it starts from what the branch has", r.g.ID)
	}
	lost := had && !ours
	if commit := r.commits[n]; r.cutShort() && commit != "" {
		// A join saves its evidence, then its base, then the ref, and one that fails the ref
		// before the base. Stopped in between, the evidence has the commit that fits the base.
		at, err := r.fitting(commit, r.taskEv.Commit)
		if err != nil {
			return "", err
		}
		switch at {
		case commit:
		case "":
			delete(r.commits, n)
			r.proven, lost = false, true
		default:
			r.commits[n] = at
			if err := r.repo.PutBack(r.attemptRef(n), at); err != nil {
				return "", err
			}
		}
	}
	if last != "" {
		at, err := r.fitting(last)
		if err != nil {
			return "", err
		}
		if at == "" {
			r.st.RestartClean, lost = true, true
		}
	}
	if lost {
		r.say("What is saved about its work does not fit branch draoi/%s, so it starts again without that work. Its failed attempts still count: %d", r.g.ID, r.st.Counted)
	}
	r.st.Base = r.base
	if err := r.save(); err != nil {
		return "", err
	}
	if r.cutShort() {
		return r.resume(ctx)
	}
	return "", nil
}

// fitting is the first of commits that is built on the task's base, or "".
func (r *run) fitting(commits ...string) (string, error) {
	for _, c := range commits {
		if c == "" {
			continue
		}
		ok, err := r.repo.Descends(c, r.base)
		if gitx.Interrupted(err) {
			return "", err
		}
		if ok { // not if the commit is unknown
			return c, nil
		}
	}
	return "", nil
}

// regain has the task build on its saved base, if that is what Draoi makes of a commit that
// the goal branch was at and the task's approved proof. Without any proof that is the commit
// itself.
func (r *run) regain() (bool, error) {
	if r.st.Base == "" {
		return false, nil
	}
	r.team.mu.Lock()
	list := slices.Clone(r.team.joined.List)
	r.team.mu.Unlock()
	for _, rev := range []string{r.st.Base + "^", r.st.Base} {
		tip, err := r.repo.Resolve(rev)
		if gitx.Interrupted(err) {
			return false, err
		}
		if err != nil {
			continue
		}
		// Those that an approval kept come first.
		last := -1
		for i, j := range list {
			if j.Commit == tip {
				last = i
			}
		}
		if last < 0 && tip != r.approval.BaseCommit {
			continue
		}
		if err := r.found(tip, r.team.ids(list[:last+1])); err != nil {
			return false, err
		}
		if ours, err := r.rebase(); ours || err != nil {
			return ours, err
		}
	}
	return false, nil
}

// rebase has r build on its saved base in place of the one that found has just made, if the
// two are the same but for when they were made.
func (r *run) rebase() (bool, error) {
	if r.base == r.st.Base {
		return true, nil
	}
	for _, parent := range []struct{ of, want string }{{"^", r.tip}, {"^2", ""}} {
		at, err := r.repo.Resolve(r.st.Base + parent.of)
		if gitx.Interrupted(err) {
			return false, err
		}
		if at != parent.want || err != nil && !errors.Is(err, gitx.ErrNoRef) {
			return false, nil
		}
	}
	made, err := r.repo.Tree(r.base)
	if err != nil {
		return false, err
	}
	saved, err := r.repo.Tree(r.st.Base)
	if err != nil {
		return false, err
	}
	if saved != made {
		return false, nil
	}
	r.base = r.st.Base
	return true, nil
}

// found has the task build on tip, which has the work of done, with its own approved proof
// on top. That comes from memory: an agent can write to every file.
func (r *run) found(tip string, done []string) error {
	// Before git checks anything out, which other settings could steer.
	if err := r.unchanged(); err != nil {
		return err
	}
	view := r.g.View(append(slices.Clone(done), r.task.ID), r.isFinal())
	what := "task " + r.task.ID
	if r.isFinal() {
		what = "the whole goal"
	}
	base, hash, err := partial(r.repo, r.files, view, nil, nil, tip, fmt.Sprintf("draoi: goal %s, tests of %s", r.g.ID, what), r.team.modes)
	var by altered
	if errors.As(err, &by) && len(by.paths) > 0 {
		return r.hit(by.paths, errors.Is(err, ErrNeedsApproval))
	}
	if err != nil {
		if errors.Is(err, ErrNeedsApproval) || gitx.Interrupted(err) {
			return err
		}
		return fmt.Errorf("%w: prepare the base of %s: %w", gate.ErrEnvironment, what, err)
	}
	r.tip, r.below, r.base, r.hash, r.view = tip, done, base, hash, view
	return nil
}

// hit is the error for joined work that changes what git makes of paths: of the task's own
// tests, or else of files that the branch has. The approval tried the same on the work
// approved then, with the same settings of git, so what joined since did it.
func (r *run) hit(paths []string, tests bool) error {
	r.team.mu.Lock()
	since := slices.DeleteFunc(slices.Clone(r.team.joined.List), func(j store.Join) bool { return j.Commit == r.approval.BaseCommit })
	r.team.mu.Unlock()
	by := ""
	if len(since) == 1 {
		by = fmt.Sprintf(" The work of %s did that.", since[0].Task)
	} else if len(since) > 1 {
		by = fmt.Sprintf(" The work of one of these did that: %s.", names(r.team.ids(since)))
	}
	stops := "task " + r.task.ID + " cannot start"
	if r.isFinal() {
		stops = "the goal's own tests cannot be added"
	} else if r.base != "" {
		stops = "task " + r.task.ID + " cannot join" // it is done, and gets a new base
	}
	what, fix := "would change", "run \"git add --renormalize .\""
	if tests {
		what, fix = "does not take", "change .gitignore or .gitattributes so that git takes it as it is"
	}
	return needsApproval{fmt.Errorf("%[1]s: on branch draoi/%[2]s, git %[3]s %[4]s in a commit.%[5]s Check that branch out, %[6]s, commit, and switch back. Then run \"draoi approve %[2]s\"", stops, r.g.ID, what, names(paths), by, fix)}
}

// unfit blocks the task because its check does not do what TASK.md says before any work.
func (r *run) unfit(err error) (Outcome, error) {
	on := "the approved commit"
	if len(r.below) > 0 {
		on = "the goal branch with the work of " + names(r.below)
	}
	r.st.Status = store.Blocked
	r.st.Reason = head(Visible(fmt.Sprintf("%s. It ran on %s, and no agent was started. Its output is in %s. Change %s or the task's tests to fit that", err, on, r.s.BaselineLog(r.task.ID), taskFile(r.g.ID, r.task.ID))), reasonBytes)
	r.why = r.st.Reason
	return Blocked, r.save()
}
