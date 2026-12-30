package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/safefile"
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

// stopLeftover stops what earlier runs left recorded: the process one was waiting
// on when it was killed, and one that could not be stopped before. What may still
// be alive moves to LeftPID, where no later process overwrites it.
func stopLeftover(st *store.TaskState, say func(format string, args ...any)) error {
	// shortcut: one survivor is kept, so a second one replaces it; keep a list if
	// unkillable processes turn out to happen more than once.
	left, leftStart := 0, ""
	for _, p := range []struct {
		pid   int
		start string
	}{{st.LeftPID, st.LeftPIDStart}, {st.PID, st.PIDStart}} {
		// A group of 1 or less is never Draoi's, whatever the file says.
		if p.pid <= 1 {
			continue
		}
		err := proc.KillGroup(p.pid, p.start)
		if errors.Is(err, proc.ErrSurvivors) {
			say("warning: process %d of an earlier run may still be alive: %s", p.pid, name(err.Error()))
			left, leftStart = p.pid, p.start
		} else if err != nil {
			return fmt.Errorf("%w: stop process %d of an earlier run: %w", gate.ErrEnvironment, p.pid, err)
		}
	}
	st.PID, st.PIDStart = 0, ""
	st.LeftPID, st.LeftPIDStart = left, leftStart
	return nil
}

// stopRecorded removes the old report and stops the leftovers of a goal whose
// files do not load, so that its tasks are known only by their folders.
func stopRecorded(repo gitx.Repo, goalID string, out io.Writer) error {
	// Both before goalID is used in a path, and so that no folder is made for a
	// goal that is not there.
	if !contract.ValidName(goalID) {
		return nil
	}
	dir := filepath.Join(repo.Root, ".draoi", "goals", goalID)
	if _, err := os.Stat(dir); err != nil {
		return nil // nothing recorded; loading the goal says what is wrong
	}
	s, err := open(repo, goalID)
	if err != nil {
		return err
	}
	unlock, err := s.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.Remove(s.ReportPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return stopAll(s, (&terminal{out: out}).say)
}

// stopAll stops the leftovers of every task that has a folder, and of the goal as a whole.
func stopAll(s *store.Store, say func(format string, args ...any)) error {
	tasks, err := safefile.ReadDir(filepath.Join(filepath.Dir(s.ReportPath()), "tasks"))
	if err != nil {
		return nil
	}
	for _, t := range tasks {
		if !contract.ValidName(t.Name()) && t.Name() != store.Final {
			continue
		}
		st, err := s.LoadTask(t.Name())
		if err != nil {
			return err
		}
		if st.PID == 0 && st.LeftPID == 0 {
			continue
		}
		if err := stopLeftover(&st, say); err != nil {
			return err
		}
		if err := s.SaveTask(t.Name(), st); err != nil {
			return err
		}
	}
	return nil
}

// resume deals with a task whose run was killed during an attempt, or whose last
// attempt a person's waivers have cleared of what kept it out, or an approval kept.
// Saved files only suggest that the attempt may be finished: its commit goes through
// every gate again, and if one refuses it, it is a failed attempt. Neither an outcome
// nor an error means that another attempt is due.
func (r *run) resume(ctx context.Context) (Outcome, error) {
	n, approved := r.st.Attempt, r.approval.BaseCommit
	commit := r.commits[n]
	alone := r.team == nil // else the branch is not this task's, and has been looked at
	moved := alone && commit != "" && commit != r.base && r.branch.at() == commit
	if alone && !moved && r.branch.at() != approved {
		return "", r.void(needsApproval{fmt.Errorf("branch draoi/%s is not at the approved commit %s: Draoi did not put it there", r.g.ID, approved)})
	}
	if moved && !r.lets(commit) { // Draoi saves the review before it moves the branch
		return "", r.void(needsApproval{fmt.Errorf("the branch is at the work of attempt %d, but %s", n, r.noReview())})
	}
	proved, ours := r.proven, false // of a lane, as agents of others can have run by now
	if alone {
		ev, evErr := r.s.LoadEvidence(r.task.ID, n)
		proved = evErr == nil && ev.Kind == "task" && ev.Proves(commit, r.hash)
		// What accept leaves when it is stopped after moving the branch.
		goal, goalErr := r.s.LoadGoalEvidence()
		ours = moved && proved && r.st.Status == store.Verifying &&
			goalErr == nil && goal.Kind == "goal" && goal.Proves(commit, r.hash)
	}
	// Work that was refused before its check ran has no evidence.
	again := commit != "" && (commit == cleared(r.reviews, n) || commit == r.st.Kept)
	if moved || proved || again {
		// approve can drop an attempt only while the branch does not hold it.
		r.judging = !moved
		if !moved && !r.g.ReviewOff {
			if err := agent.Installed(r.agents.Review); err != nil {
				return "", err
			}
		}
		tree, err := r.repo.Tree(commit)
		if err != nil {
			return "", err
		}
		v, err := r.gates(ctx, n, commit, tree)
		if err != nil {
			return r.stopped(err)
		}
		defer v.log.Close()
		r.judging = false
		if !moved || v.why == "" { // accept and fail fill in how it went
			r.tries = append(r.tries, tried{n: n, agent: r.maker()})
		}
		if v.why == "" && !alone {
			return r.join(ctx, n, commit, tree)
		}
		if v.why == "" {
			return r.accept(commit)
		}
		if !moved {
			r.proven = false
			cache, err := r.repo.CacheDir()
			if err != nil {
				return "", err
			}
			// Its worktree is gone, but fail has to know paths of the check's there.
			r.dir = filepath.Join(cache, "no-worktree")
			return r.fail(v, tree, false)
		}
		held := needsApproval{fmt.Errorf("branch draoi/%s is at the work of attempt %d, which does not pass: %s\nlook at it, move the branch back with \"git update-ref %s %s\", then run \"draoi approve %s\"",
			r.g.ID, n, v.why, r.branch.ref(), approved, r.g.ID)}
		if ours {
			return "", held // Draoi put it there: a later run may find that it passes
		}
		return "", r.void(held)
	}
	if r.st.Kept != "" {
		r.note = fmt.Sprintf("Attempt %d does not hold the work that the approval kept, so it is not used.", n)
		r.say("%s", r.note)
	} else {
		r.say("Attempt %d was interrupted", n)
		r.tries = append(r.tries, tried{n: n, agent: r.maker(), result: "interrupted"})
	}
	r.st.Status, r.st.Kept, r.st.OverLimit = store.Pending, "", false
	return "", r.save()
}

// inScope says why commit, built on the task's base, holds changes the task may not
// make, or "". The proof of all tasks is protected, not only what the base holds.
func (r *run) inScope(commit string) (why string, changed int, err error) {
	ok, err := r.repo.Descends(commit, r.base)
	if err != nil || !ok {
		return "it does not descend from the approved commit", 0, err
	}
	files, err := r.repo.ChangedFiles(r.base, commit)
	if err != nil {
		return "", 0, err
	}
	if err := gate.Scope(files, r.g, r.task, r.cfg); err != nil {
		return err.Error(), len(files), nil
	}
	return "", len(files), nil
}

// accept moves the goal branch to commit, which gates passed, unless it is there
// already, and the goal is done.
func (r *run) accept(commit string) (Outcome, error) {
	// Before the move, so that resume can tell Draoi's own move from another. The task's
	// was saved before the goal check and the reviewer ran, which could reach it.
	if err := errors.Join(r.s.SaveEvidence(r.task.ID, r.st.Attempt, r.taskEv), r.s.SaveGoalEvidence(r.goalEv)); err != nil {
		return "", err
	}
	r.limits.step()
	if err := r.branch.move(commit); err != nil {
		return "", err
	}
	r.limits.step()
	outcome, err := r.landed(commit)
	r.limits.step()
	return outcome, err
}

// landed notes that the goal branch is at commit, with the task's work.
func (r *run) landed(commit string) (Outcome, error) {
	r.moved, r.held, r.landedAt = true, true, commit
	r.tries[len(r.tries)-1].result = "passed"
	r.st.Status, r.st.Reason = store.Accepted, ""
	if !r.isFinal() {
		r.st.Base = ""
	}
	r.recMu.Lock()
	if r.rec.Tip != "" { // only an approval, which shows the branch, makes up for a lost one
		r.rec.Tip = commit
	}
	r.recMu.Unlock()
	return Accepted, r.save()
}
