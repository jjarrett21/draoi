package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// join puts attempt n's commit, whose tree is tree and which passed the task's own gates, on
// the goal branch, together with the task's proof. If others joined since the task's base
// was made, the change is replayed on top of theirs. The branch moves only to a commit on
// which this task's check passed and that of every task that joined before. Work that cannot
// join is a failed attempt, and the next one builds on what the branch has now.
func (r *run) join(ctx context.Context, n int, commit, tree string) (Outcome, error) {
	t := r.team
	if len(t.joining) > 0 {
		r.say("Waiting for another task to join")
	}
	select {
	case t.joining <- struct{}{}:
		defer func() { <-t.joining }()
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !r.lets(commit) {
		return "", fmt.Errorf("attempt %d of task %s has no review on record that lets it join", n, r.task.ID)
	}
	tip, done := t.now()
	work, ev := commit, r.taskEv
	dir := r.s.AttemptDir(r.task.ID, n)

	// refuse fails the attempt for v. The next one starts from work, unless v is clean.
	refuse := func(v verdict, short string) (Outcome, error) {
		defer v.log.Close()
		r.say("Attempt %d cannot join: %s", n, short)
		if work != commit && !v.clean {
			if err := r.repo.PutBack(r.attemptRef(n), work); err != nil {
				return "", err
			}
			r.commits[n] = work
			t.limits.step()
		}
		r.proven, r.st.Base = false, r.base
		return r.fail(v, tree, false)
	}

	if tip != r.tip {
		r.say("Joining attempt %d on top of the work of %s", n, names(done))
		old := r.base
		if err := r.found(tip, done); err != nil {
			return "", err
		}
		replayed, err := r.repo.Replay(commit, old, r.base, fmt.Sprintf("draoi: goal %s task %s attempt %d, on top of other tasks", r.g.ID, r.task.ID, n))
		var both gitx.Conflict
		if errors.As(err, &both) {
			why := fmt.Sprintf("the work conflicts with that of other tasks, which joined first (%s). Both changed: %s", names(done), names(both.Paths))
			return refuse(verdict{why: why, clean: true}, "it conflicts with the work of other tasks")
		}
		if err != nil {
			return "", err
		}
		work = replayed
		if tree, err = r.repo.Tree(work); err != nil {
			return "", err
		}
		why, _, err := r.inScope(work)
		if err != nil {
			return "", err
		}
		if why != "" {
			return refuse(verdict{why: why, clean: true}, "its changes are out of scope")
		}
		var v verdict
		if ev, v, err = r.judge(ctx, "task", "task check, joined", r.task.Uses, r.task.Check, work, filepath.Join(dir, "check.log")); err != nil {
			return "", err
		}
		if v.why != "" {
			v.why = fmt.Sprintf("on top of the work of other tasks (%s), %s", names(done), v.why)
			return refuse(v, "its check does not pass on top of the work of other tasks")
		}
		v.log.Close()
	}

	// On the task's own commit too: only its own check has run there.
	for _, other := range r.g.Order() {
		if !slices.Contains(done, other.ID) {
			continue
		}
		v, err := r.stillPasses(ctx, other, work, filepath.Join(dir, "goal.log"))
		if err != nil {
			return "", err
		}
		if v.why != "" {
			return refuse(v, fmt.Sprintf("with it, the check of task %s does not pass", other.ID))
		}
		v.log.Close()
	}
	return r.land(n, commit, work, ev)
}

// stillPasses runs the check of a task that joined before on commit.
func (r *run) stillPasses(ctx context.Context, other contract.Task, commit, path string) (verdict, error) {
	_, v, err := r.judge(ctx, "joined", "check of task "+other.ID, other.Uses, other.Check, commit, path)
	if v.why != "" {
		v.why = fmt.Sprintf("the work breaks task %s, which is done and has to stay so. With both together, %s. The command of that check: %s", other.ID, v.why, name(other.Check))
	}
	return v, err
}

// land moves the goal branch to work, which has the change of commit and has passed
// everything; ev is that of the task's check. Each step is saved before the next, so that
// after a kill the files say how far it got.
func (r *run) land(n int, commit, work string, ev store.Evidence) (Outcome, error) {
	t := r.team
	reviews := r.reviews
	if work != commit && !r.g.ReviewOff {
		rv := r.reviews.List[settled(r.reviews, commit)]
		rv.Commit, rv.ContractHash, rv.From = work, r.hash, commit
		reviews.List = append(slices.Clone(r.reviews.List), rv)
	}
	next := store.Join{Task: r.task.ID, Attempt: n, Commit: work}
	r.taskEv, r.reviews, r.commits[n], r.st.Base = ev, reviews, work, r.base
	for _, step := range []func() error{
		func() error { return r.s.SaveEvidence(r.task.ID, n, ev) },
		func() error {
			if r.g.ReviewOff {
				return nil
			}
			return r.s.SaveReviews(r.task.ID, reviews)
		},
		r.save, // the base, before the ref has work that needs it: see goOn
		func() error { return r.repo.PutBack(r.attemptRef(n), work) },
		func() error {
			t.joined.Next = &next // only the lane that joins, and close, use it
			return t.s.SaveJoined(t.joined)
		},
	} {
		if err := step(); err != nil {
			return "", err
		}
		t.limits.step()
	}
	// Processes of other lanes can have changed either meanwhile.
	if err := t.inForce(); err != nil {
		return "", err
	}
	at, err := t.advance(next)
	if !at {
		return "", err
	}
	t.limits.step()
	t.joined.Next = nil
	err = errors.Join(err, t.s.SaveJoined(t.joined))
	t.limits.step()
	outcome, serr := r.landed(work)
	t.limits.step()
	if err = errors.Join(err, serr); err != nil {
		return "", err
	}
	return outcome, nil
}

// inForce requires git's settings and the approval to be what they were when the run began.
// Last before the goal branch moves.
func (t *team) inForce() error {
	if err := t.unchanged(); err != nil {
		return err
	}
	if !t.s.SeeApproval().Same(t.saved) {
		return t.void(nil)
	}
	return nil
}

// advance moves the goal branch to the commit of next, and reports whether it is there. It
// can be with an error too, as git can report a failure for a move that it made.
func (t *team) advance(next store.Join) (at bool, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	err = t.branch.move(next.Commit)
	if at = t.branch.at() == next.Commit; at {
		t.joined.List = append(t.joined.List, next)
	}
	return at, err
}
