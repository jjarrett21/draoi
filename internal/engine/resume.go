package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// usablePS fails early where ps cannot identify a process, which every run needs.
func usablePS() error {
	_, err := proc.StartTime(os.Getpid())
	if err == nil {
		return nil
	}
	hint := ""
	if runtime.GOOS == "linux" {
		hint = " (install the procps package)"
	}
	return fmt.Errorf("%w: draoi needs a ps that can report when a process started%s: %w", gate.ErrEnvironment, hint, err)
}

// stopLeftover stops the process that a run which was killed left recorded, and
// forgets it unless it may still be alive.
func stopLeftover(st *store.TaskState, out io.Writer) error {
	// A group of 1 or less is never Draoi's, whatever the file says.
	if st.PID > 1 {
		err := proc.KillGroup(st.PID, st.PIDStart)
		if errors.Is(err, proc.ErrSurvivors) {
			fmt.Fprintf(out, "warning: process %d of an earlier run may still be alive: %s\n", st.PID, name(err.Error()))
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: stop process %d of an earlier run: %w", gate.ErrEnvironment, st.PID, err)
		}
	}
	st.PID, st.PIDStart = 0, ""
	return nil
}

// resume deals with a task whose run was killed during an attempt. Saved files
// only suggest that the attempt may be finished: its commit goes through every
// gate again. Neither an outcome nor an error means the attempt was only
// interrupted, and another is due.
func (r *run) resume(ctx context.Context) (Outcome, error) {
	n, base := r.st.Attempt, r.approval.BaseCommit
	commit, err := r.repo.Resolve(r.attemptRef(n))
	if err != nil && !errors.Is(err, gitx.ErrNoRef) {
		return "", err
	}
	moved := commit != "" && commit != base && r.tip == commit
	if !moved && r.tip != base {
		return "", needsApproval{fmt.Errorf("branch draoi/%s is not at the approved commit %s: run \"draoi approve %s\"", r.g.ID, base, r.g.ID)}
	}
	ev, evErr := r.s.LoadEvidence(r.task.ID, n)
	if moved || evErr == nil && ev.Kind == "task" && ev.Proves(commit, r.approval.Hash) {
		why, err := r.judge(ctx, n, commit)
		if err != nil {
			return "", err
		}
		if why == "" {
			r.tries = append(r.tries, tried{n: n})
			return r.accept(ctx, commit)
		}
		if moved {
			return "", needsApproval{fmt.Errorf("branch draoi/%s is at the work of attempt %d, which does not pass: %s\nlook at it, move the branch back with \"git update-ref %s %s\", then run \"draoi approve %s\"",
				r.g.ID, n, why, r.ref, base, r.g.ID)}
		}
	}
	fmt.Fprintf(r.out, "Attempt %d was interrupted\n", n)
	r.tries = append(r.tries, tried{n: n, result: "interrupted"})
	r.st.Status = store.Pending
	return "", r.save()
}

// inScope says why commit, built on the approved commit, holds changes the task
// may not make, or "".
func (r *run) inScope(commit string) (why string, changed int, err error) {
	ok, err := r.repo.Descends(commit, r.approval.BaseCommit)
	if err != nil || !ok {
		return "it does not descend from the approved commit", 0, err
	}
	files, err := r.repo.ChangedFiles(r.approval.BaseCommit, commit)
	if err != nil {
		return "", 0, err
	}
	if err := gate.Scope(files, r.g, r.task, r.cfg); err != nil {
		return err.Error(), len(files), nil
	}
	return "", len(files), nil
}

// judge puts an attempt's commit through the gates without an agent, and says
// why it does not pass, or "".
func (r *run) judge(ctx context.Context, n int, commit string) (string, error) {
	why, changed, err := r.inScope(commit)
	if err != nil || why != "" {
		return why, err
	}
	if changed == 0 {
		return "no changes", nil
	}
	path := filepath.Join(r.s.AttemptDir(r.task.ID, n), "check.log")
	log, err := create(path)
	if err != nil {
		return "", err
	}
	defer log.Close()
	ev, checkErr := r.check(ctx, "task", r.task.Check, commit, log)
	if err := errors.Join(r.unchanged(), r.stayed()); err != nil {
		return "", errors.Join(err, checkErr)
	}
	if errors.Is(checkErr, gate.ErrCheckout) && !errors.Is(checkErr, gate.ErrEnvironment) {
		return checkErr.Error(), nil
	}
	if checkErr != nil {
		return "", checkErr
	}
	r.checks = append(r.checks, checked{"task check", ev, path})
	if err := r.s.SaveEvidence(r.task.ID, n, ev); err != nil {
		return "", err
	}
	if !ev.Proves(commit, r.approval.Hash) {
		return "the check " + describe(ev, r.approval.Hash), nil
	}
	return "", nil
}

// accept moves the goal branch to commit, which passed every gate, unless it is
// there already, and finishes the goal.
func (r *run) accept(ctx context.Context, commit string) (Outcome, error) {
	if r.tip != commit {
		if err := r.repo.MoveRef(r.ref, commit, r.tip); err != nil {
			return "", err
		}
	}
	r.moved, r.held, r.tip = true, true, commit
	r.tries[len(r.tries)-1].result = "passed"
	r.st.Status, r.st.Reason = store.Accepted, ""
	if err := r.save(); err != nil {
		return "", err
	}
	return r.finish(ctx)
}
