package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// Outcome is how a run ended without an error.
type Outcome string

const (
	Accepted    Outcome = "accepted"
	Blocked     Outcome = "blocked"
	OutOfBudget Outcome = "out_of_budget"
)

// limits is what a command goes by. Tests pass their own, so that they need not wait
// whole minutes.
type limits struct {
	attempt, check, goal func(contract.Goal) time.Duration
	plan                 time.Duration // of one start of the planner
	skipped              int           // how many attempt numbers in a row may have a ref already
	step                 func()        // called after each thing that an approval, a join, the last checks or the end of a run save
}

func standard() limits {
	return limits{
		attempt: func(g contract.Goal) time.Duration { return g.AttemptTimeout },
		check:   func(g contract.Goal) time.Duration { return g.CheckTimeout },
		goal:    func(g contract.Goal) time.Duration { return g.GoalTimeout },
		plan:    30 * time.Minute,
		skipped: 1000,
		step:    func() {},
	}
}

// Builder makes an approved agent ready to run; agent.New is one.
type Builder func(contract.Agent) (agent.Agent, error)

// run is one task of a Run. What it and whole hold in memory is the truth: an agent can
// write to the user's .draoi, so nothing saved there is read back once one has run.
type run struct {
	*whole
	team *team // nil for a goal with one task
	task contract.Task

	// What the task's work builds on, and what its commits have to hold of the goal: the
	// hash of view, which has only the proof that is there. view is for gate.Check alone.
	base string
	hash string
	view contract.Goal
	// If there is a team: the tip of the goal branch that base was made on, and the tasks
	// whose work it had.
	tip   string
	below []string

	st      store.TaskState
	reviews store.Reviews // unless GOAL.md turns review off
	ran     bool          // setup, an agent or a check may have run

	landedAt string            // where the goal branch was once it had the task's work
	moved    bool              // the goal branch holds passing work: the task is not pending again
	proven   bool              // an attempt's commit passed its check and failed no gate since: the task is not pending again
	taskEv   store.Evidence    // as gates saved it last
	goalEv   store.Evidence    // of the last goal check that passed
	commits  map[int]string    // of each attempt: an agent can change its ref
	trees    map[string]string // of each reviewed commit
	refNotes []string          // refs of attempts that something changed
	stray    bool              // one of them could not be put back
	checkLog *os.File          // of the task check, while gates run
	held     bool              // the goal branch holds work that passed the task check
	judging  bool              // a resume is judging an attempt that approving would drop
	dir      string            // the current attempt's worktree, which may be gone
	from     string            // of the last checks: where the change begins that the person would merge
	limit    string            // the GOAL.md limit that ended the run
	busy     string            // the name that then was not free, if the work needs no more time than its checks
	note     string            // what an earlier run left that the report should mention

	checks    []checked
	tries     []tried
	artifacts []artifact
	why       string // what blocked the goal, or which limit was reached
}

// Run loops the build agent, and then the takeover agent, on the approved task of
// goalID until its check and the goal check pass on a commit, which the goal branch
// is then moved to. An outcome is returned only with a nil error. personal reads the
// person's own config. build is given approved agents, so that none can differ.
func Run(ctx context.Context, root, goalID string, personal func() (contract.Personal, error), build Builder, out io.Writer) (Outcome, error) {
	return runWithin(ctx, standard(), root, goalID, personal, build, out)
}

func runWithin(ctx context.Context, l limits, root, goalID string, personal func() (contract.Personal, error), build Builder, out io.Writer) (Outcome, error) {
	repo, err := gitx.Find(root)
	if err != nil {
		return "", err
	}
	// Validates goalID before it is used in a path. What it reads is not yet
	// verified: do adopts the contract.
	g, cfg, err := loadGoal(repo, goalID)
	if err != nil {
		if serr := stopRecorded(repo, goalID, out); serr != nil {
			return "", errors.Join(serr, err)
		}
		return "", needsApproval{err}
	}
	s, err := open(repo, goalID)
	if err != nil {
		return "", err
	}
	unlock, err := s.Lock()
	if err != nil {
		return "", err
	}
	defer unlock()

	w := &whole{limits: l, repo: repo, s: s, build: build, personal: personal, out: &terminal{out: out}, g: g, cfg: cfg, branch: &branch{repo: repo, goal: goalID}, purse: newPurse(l, g)}
	var work interface {
		do(context.Context) (Outcome, error)
		report(Outcome, error) error
		unenforced() bool
		again() string
	} = &run{whole: w, task: g.Tasks[0]}
	if g.Large() {
		work = &team{whole: w, joining: make(chan struct{}, 1)}
	}
	// An old report must not outlive a run that dies before writing its own.
	if err := os.Remove(s.ReportPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	outcome, err := work.do(ctx)
	// An interrupt also reaches git, so the cancel explains whatever git said.
	if cerr := ctx.Err(); err != nil && cerr != nil && !errors.Is(err, cerr) {
		err = errors.Join(cerr, err)
	}
	if err != nil {
		outcome = ""
	}
	if rerr := work.report(outcome, err); rerr != nil {
		return "", errors.Join(err, fmt.Errorf("write the report: %w", rerr))
	}
	if w.g.BudgetUSD > 0 && work.unenforced() {
		w.out.say("warning: budget_usd is set%s", unenforced)
	}
	if err == nil {
		w.out.say("Outcome: %s", outcome)
	}
	if errors.Is(err, context.Canceled) && !errors.Is(err, ErrVoided) {
		w.out.say("Interrupted: %s", work.again())
	}
	w.out.say("Report: %s", name(s.ReportPath()))
	return outcome, err
}

func (r *run) unenforced() bool { return unpriced(r.st) }

func (r *run) again() string { return fmt.Sprintf("\"draoi run %s\" continues it", r.g.ID) }

// do has the goal's one task worked on, and then looks at what that did to the rest.
func (r *run) do(ctx context.Context) (Outcome, error) {
	outcome, err := r.late(r.proceed(ctx))
	r.giveUp(ctx, err)
	return r.close(ctx, []*run{r}, func() error { return nil }, outcome, err)
}

// giveUp has an approval drop work that no run gets through: err kept this one from judging it.
func (r *run) giveUp(ctx context.Context, err error) {
	if err != nil && r.judging && ctx.Err() == nil && !gitx.Interrupted(err) {
		r.st.OverLimit = false
	}
}

// close is how a run that would end with outcome and err ends: it looks at what the work on
// tasks did to the rest, and saves everything from memory. also saves what is not of a task.
func (w *whole) close(ctx context.Context, tasks []*run, also func() error, outcome Outcome, err error) (Outcome, error) {
	written := true // back from memory, all that a later run believes
	// Here, so that every way out of the run goes through it.
	if slices.ContainsFunc(tasks, func(r *run) bool { return r.ran }) {
		outcome, err = w.sealed(outcome, err)
		for _, r := range tasks {
			if kerr := r.keep(); kerr != nil {
				outcome, err, written = "", errors.Join(err, kerr), false
			}
		}
		w.lookAround(ctx) // after the approval is safe: looking at other goals can be slow
	}
	if w.recorded {
		w.lookAtHead()
		// From memory, after every process: an agent can write to the saved record.
		serr := also()
		for _, r := range tasks {
			serr = errors.Join(serr, r.save())
			if !w.g.ReviewOff {
				serr = errors.Join(serr, w.s.SaveReviews(r.task.ID, r.reviews))
			}
		}
		if serr != nil {
			outcome, err, written = "", errors.Join(err, serr), false
		}
	}
	if written {
		for _, r := range tasks {
			if serr := r.endClean(); serr != nil {
				outcome, err = "", errors.Join(err, serr)
			}
		}
	}
	return outcome, err
}

// sealed voids the approval if it or the goal branch is not as this run left it. It returns
// how the run then ends, which is outcome and err if all is well.
func (w *whole) sealed(outcome Outcome, err error) (Outcome, error) {
	if !errors.Is(err, ErrVoided) {
		if ok, stopped := w.intact(); !ok {
			outcome, err = "", w.void(err)
		} else if stopped != nil {
			outcome, err = "", errors.Join(err, stopped)
		}
	}
	// Only now that the approval is gone: git can be made to wait.
	if errors.Is(err, ErrVoided) && !errors.Is(err, errMoved) {
		if stray := w.branch.stayed(); !gitx.Interrupted(stray) {
			err = errors.Join(err, stray)
		}
	}
	return outcome, err
}

// lookAround warns of what changed outside the goal while the run was going.
func (w *whole) lookAround(ctx context.Context) {
	if w.confNote = configNote(w.config, "this run"); w.confNote != "" {
		w.out.say("warning: %s", w.confNote)
	}
	w.warnOthers(ctx)
}

// recordHead notes where HEAD is, unless an earlier run's note still stands.
func (w *whole) recordHead() error {
	if noted(w.rec, w.repo.Root) == (headAt{}) {
		at, err := seeHead(w.repo)
		if err != nil {
			return err
		}
		note(w.rec, w.repo.Root, at)
	}
	w.recorded = true
	return nil
}

// lookAtHead warns if HEAD moved, and else forgets where it was.
func (w *whole) lookAtHead() {
	if w.headNote = headNote(w.repo, w.g, w.cfg, noted(w.rec, w.repo.Root)); w.headNote == "" {
		note(w.rec, w.repo.Root, headAt{})
	} else {
		w.out.say("warning: %s", w.headNote)
	}
}

// endClean takes git's settings off the task's state, once all else is saved, as without
// the fingerprint the next run takes this one for a clean end. It stays while a process may
// be left, or the settings are not what they were: the next run then refuses them.
func (r *run) endClean() error {
	if r.stray || r.st.Settings == "" || r.st.Settings != r.settings || r.st.PID != 0 || r.st.LeftPID != 0 || r.unchanged() != nil {
		return nil
	}
	r.st.Settings = ""
	return r.save()
}

// keep writes back from memory what agents and checks can have changed: the refs of
// attempts and, for work that passed its check, the evidence that resume needs.
func (r *run) keep() error {
	var err error
	if r.proven {
		err = r.s.SaveEvidence(r.task.ID, r.st.Attempt, r.taskEv)
		if r.goalEv.Proves(r.taskEv.Commit, r.hash) {
			err = errors.Join(err, r.s.SaveGoalEvidence(r.goalEv))
		}
	}
	if r.team != nil { // a join can have failed halfway: in its order, for a kill in here
		r.limits.step()
		err = errors.Join(err, r.save())
		r.limits.step()
	}
	r.keepRefs()
	r.limits.step()
	return err
}

func (r *run) keepRefs() {
	now, listed := r.repo.Refs(r.attemptRefs())
	numbers := make([]int, 0, len(r.commits))
	for n := range r.commits {
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)
	r.stray = false
	for _, n := range numbers {
		ref, commit := r.attemptRef(n), r.commits[n]
		at := now[ref]
		if listed != nil {
			at, _ = r.repo.CommitAt(ref)
		}
		if at == commit {
			continue
		}
		note := fmt.Sprintf("something changed or deleted %s during this run. It is back at %s, the commit of attempt %d.", ref, commit, n)
		if err := r.repo.PutBack(ref, commit); err != nil {
			r.stray = true
			note = fmt.Sprintf("something changed or deleted %s during this run, and it could not be put back at %s, the commit of attempt %d: %s", ref, commit, n, name(err.Error()))
		}
		r.refNotes = append(r.refNotes, note)
		r.say("warning: %s", note)
	}
}

// unreadable is the error for the saved work of attempt n that git could not give.
func (r *run) unreadable(n int, err error) error {
	return fmt.Errorf("%w: %s, the work of attempt %d, cannot be read: %w: run \"draoi run %s\" again; if this stays, \"draoi approve %s\" starts again from the approved work", gate.ErrEnvironment, r.attemptRef(n), n, err, r.g.ID, r.g.ID)
}

// remember reads, before anything runs, the commits of the at most two attempts that
// this run can go on from, and the tree of each commit that a review refused.
func (r *run) remember() error {
	r.commits, r.trees = map[int]string{}, map[string]string{}
	if r.st.Status == store.Accepted || r.st.Status == store.Blocked {
		return nil // nothing goes on from them
	}
	var needed []int
	resumed := !r.st.Baseline && (r.st.Status == store.Running || r.st.Status == store.Verifying)
	if resumed {
		needed = append(needed, r.st.Attempt)
	}
	if r.st.LastCounted > 0 && !r.st.RestartClean {
		needed = append(needed, r.st.LastCounted)
	}
	for i, n := range needed {
		commit, err := r.repo.CommitAt(r.attemptRef(n))
		if errors.Is(err, gitx.ErrNoRef) {
			ev, everr := r.s.LoadEvidence(r.task.ID, n)
			was, said, how := ev.Commit, "the saved evidence", "passed its check"
			if everr != nil || !r.passing(ev) {
				was, said, how = cleared(r.reviews, n), "review.json", "is to be judged again"
				if was == "" {
					was, said = r.st.Kept, "state.json"
				}
			}
			if i > 0 || !resumed || was == "" {
				continue
			}
			// An agent can write both files: nothing of them is printed but a commit that git knows.
			err = fmt.Errorf("it is gone, but %s says that attempt %d %s", said, n, how)
			if at, rerr := r.repo.Resolve(was); rerr == nil && at == was {
				err = fmt.Errorf("it is gone, but attempt %d %s with commit %s, and \"git update-ref %s %s\" puts it back", n, how, at, r.attemptRef(n), at)
			}
		}
		if gitx.Interrupted(err) {
			return err
		}
		if errors.Is(err, gitx.ErrRefAbove) {
			return fmt.Errorf("%w: %s, the work of attempt %d, cannot be read: %w; then run \"draoi run %s\" again", gate.ErrEnvironment, r.attemptRef(n), n, err, r.g.ID)
		}
		if err != nil {
			return r.unreadable(n, err)
		}
		r.commits[n] = commit
	}
	for _, rv := range r.reviews.List {
		if rv.Done && len(standing(r.reviews, rv)) > 0 {
			tree, err := r.repo.Tree(rv.Commit)
			if gitx.Interrupted(err) {
				return err
			}
			if err != nil {
				return r.unreadable(rv.Attempt, err)
			}
			r.trees[rv.Commit] = tree
		}
	}
	return nil
}

// passing reports whether ev, as saved, says that work of the task passed its check. In a
// lane it can be for either commit of a join that was cut short, each with its own hash.
func (r *run) passing(ev store.Evidence) bool {
	hash := r.hash
	if r.team != nil {
		hash = ev.ContractHash
	}
	return ev.Kind == "task" && ev.Proves(ev.Commit, hash)
}

// intact reports whether the goal branch is where this run left it and the
// approval file is what it loaded. What cannot be read is not intact, except that
// stopped is set if only an interrupt kept git from reading the branch.
func (w *whole) intact() (ok bool, stopped error) {
	at, tip, err := w.branch.look()
	if gitx.Interrupted(err) {
		stopped = err
	}
	return (stopped != nil || err == nil && at == tip) && w.s.SeeApproval().Same(w.saved), stopped
}

// void removes the approval, which can no longer be trusted, and returns cause
// with the reason added.
func (w *whole) void(cause error) error { return void(w.s, w.g.ID, cause) }

func void(s *store.Store, goalID string, cause error) error {
	what := fmt.Sprintf("something changed the approval or branch draoi/%s since Draoi last looked", goalID)
	again := fmt.Sprintf("read the files and agents again before you run \"draoi approve %s\"", goalID)
	said := fmt.Errorf("%s, so the approval was removed: %s", what, again)
	if err := s.VoidApproval(); err != nil {
		said = fmt.Errorf("%s, and the approval could not be removed (%w): delete it, then %s", what, err, again)
	}
	return voided{errors.Join(said, cause)}
}

func (r *run) proceed(ctx context.Context) (Outcome, error) {
	if err := usablePS(); err != nil {
		return "", err
	}
	var err error
	if r.st, err = r.s.LoadTask(r.task.ID); err != nil {
		return "", err
	}
	r.purse.earlier(r.st.ElapsedSec, r.st.CostUSD)
	// Saved by an earlier run that was stopped or left a process behind.
	unfinished := r.st.Settings != ""
	// First, so that nothing left from a killed run is still writing.
	if err := stopLeftover(&r.st, r.say); err != nil {
		return "", err
	}
	err = r.begin(ctx)
	r.task = r.g.Tasks[0] // also for the report of a run that ends here
	if err != nil {
		return "", err
	}
	r.alone()
	used, err := r.recall()
	if err != nil {
		return "", err
	}
	again := fmt.Sprintf("run \"draoi approve %s\"", r.g.ID)
	if err := r.branch.find(); err != nil {
		return "", needsApproval{fmt.Errorf("branch draoi/%s: %w: %s", r.g.ID, err, again)}
	}
	// Before anything is saved: if this stops the run, the next one finds all as it was.
	if err := r.remember(); err != nil {
		return "", err
	}
	if unfinished {
		if err := r.disbelieve(); err != nil {
			return "", err
		}
	}
	if r.settings, err = r.repo.SettingsFingerprint(); err != nil {
		return "", err
	}
	// Before anything is checked out: an earlier run's agent may have set them.
	if err := r.asBefore(); err != nil {
		return "", err
	}

	if r.st.Status == store.Blocked {
		r.why = r.st.Reason
		return Blocked, nil
	}
	// Saved before any process starts, so that a kill cannot lose them. What an
	// earlier run left stands until an approval.
	r.st.Settings = r.settings
	if err := r.recordHead(); err != nil {
		return "", err
	}
	if err := r.save(); err != nil {
		return "", err
	}
	if r.st.Baseline && (r.st.Status == store.Running || r.st.Status == store.Verifying) {
		// Not an attempt: there is nothing to judge, and it runs again if needed.
		r.note = "The baseline check of an earlier run was interrupted."
		r.say("%s", r.note)
		r.st.Status, r.st.Baseline = store.Pending, false
	}
	switch r.st.Status {
	case store.Running, store.Verifying:
		if outcome, err := r.resume(ctx); outcome != "" || err != nil {
			return outcome, err
		}
	case store.Accepted:
		// After a clean end the branch may have been moved by hand, and the
		// run only stops. After a stopped one it is not trusted.
		refuse := func(why error) (Outcome, error) {
			if unfinished {
				return "", r.void(needsApproval{why})
			}
			return "", needsApproval{why}
		}
		ev, err := r.s.LoadEvidence(r.task.ID, r.st.Attempt)
		if err != nil || ev.Kind != "task" || !ev.Proves(r.branch.at(), r.hash) {
			return refuse(errors.Join(fmt.Errorf("task %s is marked done, but its saved evidence does not prove branch draoi/%s: %s", r.task.ID, r.g.ID, again), err))
		}
		if why, _, err := r.inScope(r.branch.at()); err != nil {
			return "", err
		} else if why != "" {
			return refuse(fmt.Errorf("branch draoi/%s holds work the task may not do: %s\n%s", r.g.ID, why, again))
		}
		if !r.lets(r.branch.at()) {
			return refuse(fmt.Errorf("task %s is marked done, but %s: %s", r.task.ID, r.noReview(), again))
		}
		r.moved = true
		if err := r.recheck(ctx); err != nil {
			return "", err
		}
		return r.finish(ctx)
	}

	if r.branch.at() != r.approval.BaseCommit {
		why := needsApproval{fmt.Errorf("branch draoi/%s is not at the approved commit %s: Draoi did not put it there: %s", r.g.ID, r.approval.BaseCommit, again)}
		if unfinished { // stopped in its baseline check, or left a process
			return "", r.void(why)
		}
		return "", why
	}
	for _, a := range used {
		if err := agent.Installed(a); err != nil {
			return "", err
		}
	}
	// MoveRef would refuse too, but only after the work is done.
	if at, err := r.repo.CheckedOut(r.branch.ref()); err != nil {
		return "", err
	} else if at != "" {
		return "", fmt.Errorf("branch draoi/%s is checked out in %s: switch that folder to another branch", r.g.ID, name(at))
	}
	return r.work(ctx)
}

// asBefore fails if git's settings are not what they were when a run began that was stopped.
func (r *run) asBefore() error {
	if r.st.Settings == "" || r.st.Settings == r.settings {
		return nil
	}
	return fmt.Errorf("%w: git settings are not what they were when an earlier run started: look at %s; put them back, or if you want them as they are, run \"draoi approve %s\"", gate.ErrEnvironment, settingsFiles, r.g.ID)
}

// begin reads all that a run needs once for its goal, before anything has run, and requires
// it to be what was approved.
func (w *whole) begin(ctx context.Context) error {
	var err error
	if w.rec, err = w.s.LoadRecord(); err != nil {
		return err
	}
	if err := w.repo.PruneWorktrees(); err != nil {
		return fmt.Errorf("%w: remove stale worktrees: %w", gate.ErrEnvironment, err)
	}
	if w.atStart = w.others(ctx, nil); w.atStart == nil {
		return ctx.Err()
	}
	p, _ := w.personal() // what is wrong with it is said below
	w.config = p.See()
	if w.approval, err = w.s.LoadApproval(); err != nil {
		if errors.Is(err, store.ErrNotApproved) { // say now what approving would find
			if _, _, rerr := w.resolved(w.cfg); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
		return err
	}
	if w.saved = w.s.SeeApproval(); w.saved.Err != nil {
		return w.saved.Err
	}
	g, cfg, files, err := w.verified()
	if err != nil {
		return err
	}
	w.g, w.cfg, w.files = g, cfg, files
	for _, f := range files {
		if f.path == ".draoi/DOGMA.md" {
			w.dogma = f.data
		}
	}
	w.purse.bound(g)
	w.agents, err = w.approved(w.cfg)
	return err
}

// recall reads the task's reviews and brings its state up to date with them. It returns the
// agents that the task can still need.
func (r *run) recall() (used []contract.Agent, err error) {
	used = []contract.Agent{r.agents.Build, r.agents.Takeover}
	if r.st.Takeover {
		used = used[1:]
	}
	if !r.g.ReviewOff {
		used = append(used, r.agents.Review)
		if r.reviews, err = r.s.LoadReviews(r.task.ID); err != nil {
			return nil, err
		}
	}
	settle(&r.st, r.reviews)
	r.say("%s", unset(r.cfg, used...))
	return used, nil
}

// work runs attempts until one decides the outcome. If it is stopped before one passed its
// checks, the task is pending again.
func (r *run) work(ctx context.Context) (Outcome, error) {
	return r.ended(r.attempts(ctx))
}

func (r *run) ended(outcome Outcome, err error) (Outcome, error) {
	if err != nil && !r.moved && !r.proven && r.st.Kept == "" { // kept work is still to be judged
		// Nothing is counted against the task for a run that stopped. A PID is
		// still recorded only if its processes may be alive.
		r.st.Status, r.st.Baseline = store.Pending, false
		err = errors.Join(err, r.save())
	}
	return r.late(outcome, err)
}

// late has a run that ended as a stop, because its time was over while it waited for a name,
// end as out of budget. What a stop leaves of the task's state is right for it too.
func (r *run) late(outcome Outcome, err error) (Outcome, error) {
	over, ok := waited(err)
	if !ok {
		return outcome, err
	}
	r.limit, r.why = "goal_minutes", over.why
	r.st.OverLimit = r.st.OverLimit || r.proven
	reviewed := r.g.ReviewOff || settled(r.reviews, r.commits[r.st.Attempt]) >= 0
	if r.moved || reviewed && (r.proven || r.judging || r.isFinal()) {
		r.busy = over.name
	}
	if r.proven && !r.moved && !r.isFinal() {
		r.why += fmt.Sprintf(". Attempt %d passed its check. %s", r.st.Attempt, r.outlook(r.st.Attempt))
	}
	r.say("%s", r.why)
	return OutOfBudget, r.save()
}

func (r *run) attempts(ctx context.Context) (Outcome, error) {
	if r.st.Counted == 0 {
		if limit, why := r.purse.spent(); limit != "" {
			return r.outOf(limit, why)
		}
		if outcome, err := r.baseline(ctx); outcome != "" || err != nil {
			return outcome, err
		}
	}
	for {
		if outcome, err := r.attempt(ctx); outcome != "" || err != nil {
			return outcome, err
		}
	}
}

// alone has the task build on the approved commit, which holds all of the goal.
func (r *run) alone() { r.base, r.hash, r.view = r.approval.BaseCommit, r.approval.Hash, r.g }

// verified takes one private copy of the goal's files, parses and hashes that
// copy, and requires it to be what was approved.
func (w *whole) verified() (contract.Goal, contract.Config, []file, error) {
	var g contract.Goal
	var cfg contract.Config
	var hash string
	files, err := readContract(w.repo.Root, w.g)
	if err == nil {
		g, cfg, hash, err = parse(files, w.g.ID)
	}
	if err == nil && hash == w.approval.Hash {
		return g, cfg, files, nil
	}
	err = errors.Join(fmt.Errorf("the goal's files changed since approval: run \"draoi approve %s\"", w.g.ID), err)
	return g, cfg, nil, needsApproval{err}
}

func (w *whole) resolved(cfg contract.Config) (contract.Setup, string, error) {
	p, err := w.personal()
	if err != nil {
		return contract.Setup{}, "", err
	}
	return resolve(cfg, p)
}

// otherAgents also covers an approval from a version that used other roles.
const otherAgents = "the agents changed since approval, or this version of Draoi uses more or fewer of them"

// approved returns the agents of cfg and the personal config, and requires them to
// be those that were approved.
func (w *whole) approved(cfg contract.Config) (contract.Setup, error) {
	setup, hash, err := w.resolved(cfg)
	if err != nil || hash != w.approval.Setup {
		err = errors.Join(fmt.Errorf("%s: run \"draoi approve %s\"", otherAgents, w.g.ID), err)
		return contract.Setup{}, needsApproval{err}
	}
	return setup, nil
}

// unedited requires the checkout and the personal config to still hold what was
// approved. Nothing read here is adopted.
func (w *whole) unedited() error {
	_, _, _, err := w.verified()
	if err == nil {
		_, err = w.approved(w.cfg)
	}
	return err
}

// baseline runs the task's check before any work. An outcome means that it does not do
// what TASK.md says, and that no attempt may start.
func (r *run) baseline(ctx context.Context) (Outcome, error) {
	log, err := os.CreateTemp("", "draoi-baseline-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(log.Name())
	defer func() { log.Close() }() // it can be replaced
	// Recorded, so that a kill here is not taken for an interrupted attempt. The
	// next save after the check, whoever makes it, clears it.
	r.st.Baseline = true
	ev, checkErr := r.check(ctx, "baseline", r.task.Uses, r.task.Check, r.base, &log)
	r.st.Baseline = false
	output, err := io.ReadAll(io.NewSectionReader(log, 0, math.MaxInt64))
	if err == nil {
		err = replace(r.s.BaselineLog(r.task.ID), string(output))
	}
	if checkErr != nil || err != nil {
		return "", errors.Join(checkErr, err)
	}
	r.checks = append(r.checks, checked{"baseline", ev, r.s.BaselineLog(r.task.ID)})
	if ev.ContractHash != r.hash {
		return "", needsApproval{fmt.Errorf("branch draoi/%s does not hold the approved files: run \"draoi approve %s\"", r.g.ID, r.g.ID)}
	}
	if err := gate.Baseline(ev, string(output), r.task); err != nil {
		if r.team != nil {
			return r.unfit(err)
		}
		return "", needsApproval{fmt.Errorf("%w; no agent was started", err)}
	}
	return "", nil
}

func (r *run) attemptRefs() string {
	task := r.task.ID
	if r.isFinal() {
		task = "_final" // no part of a ref may start with a dot
	}
	return "refs/draoi/" + r.g.ID + "/" + task
}

func (r *run) attemptRef(n int) string { return r.attemptRefs() + "/" + strconv.Itoa(n) }

// outlook says what becomes of the work of attempt n, which passed its check before a limit
// ended the run.
func (r *run) outlook(n int) string {
	if r.team == nil {
		return "Its work is kept as " + r.attemptRef(n)
	}
	return "The next approval keeps it if you change only limits, agents and \"review\""
}

// free is the number of the next attempt. Only one without a ref is free: whatever is
// there, the saved state can have forgotten finished work.
func (r *run) free(ctx context.Context) (int, error) {
	last := r.st.LastNumber()
	n := last + 1
	for {
		_, err := r.repo.CommitAt(r.attemptRef(n))
		if errors.Is(err, gitx.ErrNoRef) {
			return n, nil
		}
		if cerr := ctx.Err(); cerr != nil || gitx.Interrupted(err) {
			return 0, errors.Join(cerr, err)
		}
		if errors.Is(err, gitx.ErrRefAbove) { // the same for every number
			return 0, fmt.Errorf("%w: no attempt can be saved: %w; then run \"draoi run %s\" again", gate.ErrEnvironment, err, r.g.ID)
		}
		if n++; n > last+r.limits.skipped {
			return 0, errors.Join(fmt.Errorf("%w: none of the %d attempt numbers from %d on is free: look at the refs in %s", gate.ErrEnvironment, r.limits.skipped, last+1, r.attemptRefs()), err)
		}
	}
}

// attempt runs the agent once and judges what it left. Neither an outcome nor
// an error means another attempt is due.
func (r *run) attempt(ctx context.Context) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := r.unedited(); err != nil {
		return "", err
	}
	if limit, why := r.purse.spent(); limit != "" {
		return r.outOf(limit, why)
	}
	n, err := r.free(ctx)
	if err != nil {
		return "", err
	}
	r.st.Attempt, r.st.Status, r.st.Kept = n, store.Running, ""
	r.st.OverLimit, r.st.MadeBy = false, brief(r.worker())
	if err := r.save(); err != nil {
		return "", err
	}
	r.tries = append(r.tries, tried{n: n, agent: r.maker(), result: "stopped"})
	r.say("Attempt %d", n)

	start := r.base
	// Only a counted attempt's commit: a stopped one may not even set up.
	if r.st.LastCounted > 0 && !r.st.RestartClean {
		if commit := r.commits[r.st.LastCounted]; commit != "" { // one lost earlier leaves the base
			start = commit
		}
	}
	dir, remove, err := r.repo.AddWorktree(start)
	if err != nil {
		return "", fmt.Errorf("%w: add the attempt worktree: %w", gate.ErrEnvironment, err)
	}
	defer func() {
		if err := remove(); err != nil {
			r.say("warning: could not remove the attempt worktree: %s", name(err.Error()))
		}
	}()
	r.dir = dir

	files := r.s.AttemptDir(r.task.ID, n)
	log, err := create(filepath.Join(files, "agent.log"))
	if err != nil {
		return "", err
	}
	defer log.Close()
	if err := r.setup(ctx, dir, log); err != nil {
		// The commit may be why. Saved with the reset to pending.
		if start != r.base && errors.Is(err, gate.ErrEnvironment) {
			r.st.RestartClean = true
		}
		return "", err
	}
	// Once one of its own attempts has failed, that is the last failure. One whose failure
	// was waived still leaves the work that the next starts from.
	fresh := r.st.Takeover && r.st.Counted == 0 && r.st.LastCounted == 0
	text := work{dogma: r.dogma, task: r.task, requirements: covered(r.g, r.task), failure: r.st.LastFailure, findings: r.findings(fresh), takeover: fresh}.prompt()
	if err := replace(filepath.Join(files, "prompt.md"), text); err != nil {
		return "", err
	}
	r.st.Status = store.Running
	if err := r.save(); err != nil {
		return "", err
	}
	if err := r.unchanged(); err != nil {
		return "", err
	}

	end, err := r.start(ctx, r.worker(), dir, text, log, n, fmt.Sprintf("attempt %d", n))
	if err != nil {
		return "", err
	}
	if end.failed != nil {
		return "", end.failed
	}
	if end.limit != "" {
		return r.outOf(end.limit, end.why)
	}

	commit, err := r.repo.CommitAll(dir, start, fmt.Sprintf("draoi: goal %s task %s attempt %d", r.g.ID, r.task.ID, n))
	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}
	if err != nil {
		return r.fail(verdict{why: "the work could not be committed: " + err.Error(), clean: true}, "", false)
	}
	r.commits[n] = commit
	if err := r.repo.PutBack(r.attemptRef(n), commit); err != nil {
		return "", err
	}
	tree, err := r.repo.Tree(commit)
	if err != nil {
		return "", err
	}
	if ok, err := r.repo.Descends(commit, r.base); err != nil {
		return "", err
	} else if !ok {
		return r.fail(verdict{why: "the attempt's commit does not descend from the goal branch: history was rewritten", clean: true}, tree, false)
	}
	if end.timedOut > 0 {
		return r.fail(verdict{why: fmt.Sprintf("the agent timed out after %s", end.timedOut)}, tree, true)
	}
	if end.used > 0 {
		return r.fail(verdict{why: fmt.Sprintf("the agent used up its share ($%.2f) of budget_usd before it was done", end.used), cut: true}, tree, false)
	}
	r.st.Status = store.Verifying
	if err := r.save(); err != nil {
		return "", err
	}

	v, err := r.gates(ctx, n, commit, tree)
	if err != nil {
		return r.stopped(err)
	}
	defer v.log.Close()
	if v.why != "" {
		return r.fail(v, tree, false)
	}
	if r.team != nil {
		return r.join(ctx, n, commit, tree)
	}
	return r.accept(commit)
}

// agentEnd is how an agent ended that is gone and touched nothing that it may not.
type agentEnd struct {
	limit, why string        // the limit of GOAL.md that ended it, or ""
	timedOut   time.Duration // the time limit of one attempt, if that ended it
	used       float64       // its share of the money, if that ended it while the goal may have more
	failed     error         // it could not do its work
}

// start runs a in dir until it ends or a limit does, and counts what it cost. The
// task keeps its status meanwhile. Messages call the work what. An error means that
// nothing the agent left may be used.
func (r *run) start(ctx context.Context, a contract.Agent, dir, text string, log *os.File, n int, what string) (agentEnd, error) {
	worker, err := r.build(a)
	if err != nil {
		return agentEnd{}, err
	}
	// In a lane, agents end also when another lane reaches a limit. All else goes on.
	forAgents := ctx
	if r.team != nil && r.team.forAgents != nil {
		forAgents = r.team.forAgents
	}
	cut := func(err error) bool {
		return ctx.Err() == nil && forAgents.Err() != nil && errors.Is(err, context.Canceled)
	}
	byOther := func() agentEnd {
		limit := context.Cause(forAgents).Error()
		return agentEnd{limit: limit, why: fmt.Sprintf("the limit %s was reached before %s was done, which is not counted", limit, what)}
	}
	budget, part, ok, err := r.purse.claim(forAgents)
	if cut(err) {
		return byOther(), nil
	}
	if err != nil {
		return agentEnd{}, err
	}
	if !ok { // to the agent, no money left would read as no limit
		return agentEnd{limit: "budget_usd", why: fmt.Sprintf("the money limit budget_usd ($%.2f) leaves nothing for %s", r.g.BudgetUSD, what)}, nil
	}
	free, err := r.hold(forAgents, r.task.Uses)
	if err != nil {
		r.purse.settle(budget, agent.Result{})
		if cut(err) {
			return byOther(), nil
		}
		if over, ok := waited(err); ok {
			return agentEnd{limit: "goal_minutes", why: over.why}, nil
		}
		return agentEnd{}, err
	}
	free = sync.OnceFunc(free)
	defer free() // after a panic
	watched, onStart, onEnd, done := r.watch(forAgents, r.st.Status)
	limit := r.limits.attempt(r.g)
	left := r.left()
	goalCut := left < limit
	if goalCut {
		limit = left
	}
	timed, cancel := context.WithTimeout(watched, limit)
	defer cancel()
	uncosted := r.st.Uncosted
	started := func(pid int) {
		r.st.Uncosted = true // saved now, so that a kill leaves it
		onStart(pid)
	}
	res, agentErr := worker.Run(timed, agent.Request{
		Dir: dir, Prompt: text, Attempt: n, Env: proc.Env(slices.Concat(r.cfg.Env, a.Env)),
		BudgetUSD: budget, Log: log, OnStart: started, OnEnd: onEnd,
	})
	free()
	r.purse.settle(budget, res)
	timedOut := errors.Is(agentErr, context.DeadlineExceeded)
	if res.CostKnown {
		r.st.CostUSD += res.CostUSD
		r.st.CostKnown, r.st.Uncosted = true, uncosted
	} else if agentErr == nil { // one that did not finish says nothing of its cost
		r.st.Unpriced = true
	}
	if err := done(agentErr); err != nil {
		return agentEnd{}, errors.Join(err, r.unchanged())
	}
	// Before any other git call, which the agent's settings could steer.
	if err := r.unchanged(); err != nil {
		return agentEnd{}, errors.Join(err, ctx.Err())
	}
	if err := r.branch.stayed(); err != nil {
		return agentEnd{}, err
	}
	switch {
	case errors.Is(agentErr, proc.ErrSurvivors):
		return agentEnd{}, errors.Join(ctx.Err(), agentErr)
	case ctx.Err() != nil: // before the attempt's own deadline, which looks alike
		return agentEnd{}, ctx.Err()
	case cut(agentErr):
		return byOther(), nil
	case errors.Is(agentErr, agent.ErrBudget) && part && r.purse.gone(): // others spent the rest meanwhile
		return agentEnd{limit: "budget_usd", why: fmt.Sprintf("the money limit budget_usd ($%.2f) was reached", r.g.BudgetUSD)}, nil
	case errors.Is(agentErr, agent.ErrBudget) && part:
		return agentEnd{used: budget}, nil
	case errors.Is(agentErr, agent.ErrBudget):
		return agentEnd{limit: "budget_usd", why: "the agent reached the money limit budget_usd"}, nil
	case timedOut && goalCut:
		return agentEnd{limit: "goal_minutes", why: fmt.Sprintf("the time limit goal_minutes (%s) cut %s short, which is not counted", r.limits.goal(r.g), what)}, nil
	case timedOut:
		return agentEnd{timedOut: limit}, nil
	}
	return agentEnd{failed: agentErr}, nil
}

// verdict is what the gates say of a commit.
type verdict struct {
	why      string   // why it does not pass, or ""
	log      *os.File // the last check's, for the caller to close, or nil
	clean    bool     // the next attempt must not build on the commit
	findings string   // as TaskState.LastFindings
	cut      bool     // an agent's share of the money ended it, which says nothing of the work
}

// gates puts attempt n's commit, whose tree is tree, through everything that it has
// to pass before the goal branch may hold it. An error says nothing of the work.
func (r *run) gates(ctx context.Context, n int, commit, tree string) (verdict, error) {
	why, changed, err := r.inScope(commit)
	if err != nil || why != "" {
		return verdict{why: why, clean: true}, err
	}
	if changed == 0 {
		return verdict{why: "no changes"}, nil
	}
	if v, refused, err := r.refused(n, commit, tree); refused || err != nil {
		return v, err
	}
	dir := r.s.AttemptDir(r.task.ID, n)
	ev, v, err := r.judge(ctx, "task", "task check", r.task.Uses, r.task.Check, commit, filepath.Join(dir, "check.log"))
	if err != nil {
		return v, err
	}
	// A failure does not replace what shows why Draoi moved the branch to commit.
	if ev.Commit != "" && (v.why == "" || !r.onBranch(commit)) {
		r.taskEv = ev
		if err := r.s.SaveEvidence(r.task.ID, n, ev); err != nil {
			v.log.Close()
			return verdict{}, err
		}
	}
	if v.why != "" {
		return v, nil
	}
	// From here a run that stops leaves the state verifying, so that the next one
	// judges this commit again instead of paying for another.
	r.proven = true
	r.checkLog = v.log
	defer v.log.Close()
	if !r.g.ReviewOff {
		still, log, err := r.scripts(ctx, n, commit)
		if err != nil {
			return verdict{}, err
		}
		if len(still) > 0 {
			// A failure does not replace the review that let Draoi move the branch.
			if !r.onBranch(commit) {
				err = r.record(store.Review{Attempt: n, Commit: commit, ContractHash: r.hash, Takeover: r.st.Takeover, Still: still})
			}
			v := r.refuse("the scripts of earlier findings still fail", pick(unresolved(r.reviews), still))
			v.log = log
			return v, err
		}
	}
	v = verdict{}
	if r.team == nil { // the work of one of several tasks is not the whole goal
		if v, err = r.goalCheck(ctx, n, commit); v.why != "" {
			r.proven = false
		}
	}
	// resume has seen to it that work which the branch holds has a review.
	if err != nil || v.why != "" || r.g.ReviewOff || r.onBranch(commit) {
		return v, err
	}
	v.log.Close()
	return r.reviewed(ctx, n, commit, tree)
}

func (r *run) goalCheck(ctx context.Context, n int, commit string) (verdict, error) {
	ev, v, err := r.judge(ctx, "goal", "goal check", r.task.Uses, r.g.Check, commit, filepath.Join(r.s.AttemptDir(r.task.ID, n), "goal.log"))
	if err == nil && v.why == "" { // a check that changed the settings proves nothing
		r.goalEv = ev
	}
	return v, err
}

// reviewed has attempt n's commit, whose tree is tree and which passed its checks, reviewed,
// unless a person's waivers spare it that.
func (r *run) reviewed(ctx context.Context, n int, commit, tree string) (verdict, error) {
	// Saved in either case before the branch moves, as a check can have written over it.
	if i := r.spares(commit); i >= 0 {
		rv := r.reviews.List[i]
		if rv.Commit == commit {
			return verdict{}, r.s.SaveReviews(r.task.ID, r.reviews)
		}
		rv.Attempt, rv.Commit, rv.Takeover = n, commit, r.st.Takeover
		return verdict{}, r.record(rv)
	}
	rv, err := r.review(ctx, n, commit)
	var cut cutOff
	if errors.As(err, &cut) {
		r.proven = false
		return verdict{why: cut.why + ", also when it was tried once more", cut: true}, nil
	}
	if err != nil {
		return verdict{}, err
	}
	if found := standing(r.reviews, rv); len(found) > 0 {
		r.trees[commit] = tree
		return r.refuse("the review found problems that block the work", found), nil
	}
	return verdict{}, nil
}

// onBranch reports whether the goal branch has commit as this task's work. That of others
// can be on top of it.
func (r *run) onBranch(commit string) bool {
	if r.team != nil {
		return commit != "" && r.landedAt == commit
	}
	return r.branch.at() == commit
}

// judge runs one check on commit for gates, with its log at path. The report calls it
// title, and it has the names in uses. Once the check has run, the verdict holds its log.
func (r *run) judge(ctx context.Context, kind, title string, uses []string, command, commit, path string) (ev store.Evidence, v verdict, err error) {
	log, err := create(path)
	if err != nil {
		return ev, v, err
	}
	defer func() { // log can be replaced
		if v.log == nil {
			log.Close()
		}
	}()
	ev, checkErr := r.check(ctx, kind, uses, command, commit, &log)
	// The check runs the agent's code.
	if err := r.unchanged(); err != nil {
		return ev, v, errors.Join(err, checkErr)
	}
	if err := r.branch.stayed(); err != nil {
		return ev, v, errors.Join(err, checkErr)
	}
	if errors.Is(checkErr, gate.ErrCheckout) && !errors.Is(checkErr, gate.ErrEnvironment) {
		return ev, verdict{why: checkErr.Error(), clean: true}, nil
	}
	if checkErr != nil {
		return ev, v, checkErr
	}
	r.checks = append(r.checks, checked{title, ev, path})
	v.log = log
	if !ev.Proves(commit, r.hash) {
		v.why = "the check " + describe(ev, r.hash)
		if kind == "goal" { // the prompt has only the task check's command
			v.why = "the goal check " + describe(ev, r.hash) + "; its command: " + name(command)
		}
	}
	return ev, v, nil
}

// outOf ends the run because a limit of GOAL.md is reached.
func (r *run) outOf(limit, why string) (Outcome, error) {
	r.limit, r.why = limit, why
	if !r.proven { // else its review is all that is missing
		r.st.Status = store.Pending
	}
	r.st.OverLimit = r.proven
	r.say("%s", why)
	return OutOfBudget, r.save()
}

// describe says why ev is not a pass.
func describe(ev store.Evidence, hash string) string {
	switch {
	case ev.TimedOut:
		return "timed out"
	case ev.ExitCode == 0 && ev.ContractHash != hash:
		return "passed on a commit that does not hold the approved files"
	}
	return fmt.Sprintf("failed with exit code %d", ev.ExitCode)
}

// recheck runs the task check again on a goal branch that holds finished work.
func (r *run) recheck(ctx context.Context) error {
	path := filepath.Join(r.s.AttemptDir(r.task.ID, r.st.Attempt), "check.log")
	log, err := create(path)
	if err != nil {
		return err
	}
	defer func() { log.Close() }() // it can be replaced
	ev, checkErr := r.check(ctx, "task", r.task.Uses, r.task.Check, r.branch.at(), &log)
	if err := errors.Join(r.unchanged(), checkErr); err != nil {
		// Running again only helps with a problem outside the branch.
		if errors.Is(err, gate.ErrCheckout) && !errors.Is(err, gate.ErrEnvironment) {
			return needsApproval{err}
		}
		return err
	}
	if err := r.branch.stayed(); err != nil {
		return err
	}
	r.checks = append(r.checks, checked{"task check", ev, path})
	if !ev.Proves(r.branch.at(), r.hash) {
		return needsApproval{fmt.Errorf("branch draoi/%s no longer passes: the task check %s", r.g.ID, describe(ev, r.hash))}
	}
	return nil
}

// finish runs the goal check on a goal branch that holds accepted work.
func (r *run) finish(ctx context.Context) (Outcome, error) {
	r.held = true
	path := filepath.Join(filepath.Dir(r.s.ReportPath()), "goal.log")
	log, err := create(path)
	if err != nil {
		return "", err
	}
	defer func() { log.Close() }() // it can be replaced
	ev, checkErr := r.check(ctx, "goal", r.task.Uses, r.g.Check, r.branch.at(), &log)
	// The goal check can have changed the settings before anything is believed.
	changed := r.unchanged()
	// The task stays done, however the goal check went.
	r.st.Status = store.Accepted
	if err := errors.Join(changed, r.save(), checkErr); err != nil {
		return "", err
	}
	if err := r.branch.stayed(); err != nil {
		return "", err
	}
	r.checks = append(r.checks, checked{"goal check", ev, path})
	if err := r.s.SaveGoalEvidence(ev); err != nil {
		return "", err
	}
	if !ev.Proves(r.branch.at(), r.hash) {
		output, err := tail(log)
		if err != nil {
			return "", err
		}
		r.why = "the goal check " + describe(ev, r.hash) + "\n" + output
		return Blocked, nil
	}
	return Accepted, nil
}

// early reports whether the last attempt is still the builder's although the takeover
// agent has the task: work that was refused, and is judged again after a waiver.
func (r *run) early() bool {
	return r.st.Takeover && slices.ContainsFunc(r.reviews.List, func(rv store.Review) bool { return rv.Attempt == r.st.Attempt && !rv.Takeover })
}

// worker is the agent that made the last attempt.
func (r *run) worker() contract.Agent {
	if r.st.Takeover && !r.early() {
		return r.agents.Takeover
	}
	return r.agents.Build
}

// maker says which agent made the last attempt, also if that was before the approval.
func (r *run) maker() string {
	if r.st.KeptAs == r.st.Attempt {
		return r.st.KeptBy
	}
	return brief(r.worker())
}

// common reports whether two TaskState.LastFindings share an entry.
func common(a, b string) bool {
	entries := strings.Split(a, "\n")
	return slices.ContainsFunc(strings.Split(b, "\n"), func(e string) bool { return e != "" && slices.Contains(entries, e) })
}

// fail counts a failed attempt. When an agent's attempts are used up, or two in a
// row got nowhere, the takeover agent gets the task, and if it had it, the task is
// blocked. Timeouts all read alike, so only their trees are compared. An attempt that a share
// of the money cut off is compared with none, before or after it.
func (r *run) fail(v verdict, tree string, timedOut bool) (Outcome, error) {
	r.keepRefs() // before the state says that the next attempt starts from one
	reason, log := Visible(v.why), v.log
	var output, sum string
	var whole *io.SectionReader
	if log != nil {
		var err error
		if output, err = tail(log); err != nil {
			return "", err
		}
		info, err := log.Stat()
		if err != nil {
			return "", err
		}
		whole = io.NewSectionReader(log, 0, info.Size())
	}
	if !timedOut {
		var err error
		if sum, err = failureHash(reason, whole, r.dir); err != nil {
			return "", err
		}
	}
	if v.cut {
		sum, tree = "", ""
	}
	same := !v.cut && r.st.Counted > 0 && (tree != "" && tree == r.st.LastTree || sum != "" && sum == r.st.LastFailureHash || common(r.st.LastFindings, v.findings))
	reason = head(reason, reasonBytes)
	text := reason
	if output != "" {
		text += "\n" + output
	}
	last := &r.tries[len(r.tries)-1]
	last.result, last.why = "failed", reason
	r.st.Counted++
	r.st.Status, r.st.Reason = store.Pending, reason
	r.st.OverLimit, r.st.Kept = false, "" // a waiver can have it judged again
	r.st.LastFailure, r.st.LastFailureHash, r.st.LastTree, r.st.LastFindings = text, sum, tree, v.findings
	r.st.RestartClean, r.st.LastCounted = v.clean, r.st.Attempt
	if v.clean {
		r.st.LastCounted = 0
	}
	r.say("Attempt %d failed", r.st.Attempt)
	stuck, early := "", r.early()
	switch {
	case early:
		stuck = "the work that a waiver brought back does not pass"
	case same:
		stuck = "two attempts in a row got nowhere"
	case r.st.Counted >= r.g.Attempts:
		stuck = "the attempts are used up"
	default:
		return "", r.save()
	}
	first, second := name(r.agents.Build.Name), name(r.agents.Takeover.Name)
	if r.st.Takeover && !early {
		r.st.Status = store.Blocked
		r.st.Reason = fmt.Sprintf("%s got stuck, and so did %s after a fresh start: %s: %s", first, second, stuck, reason)
		r.why = r.st.Reason
		return Blocked, r.save()
	}
	// In one save, so that a kill leaves the task with one agent or the other. The
	// time and money spent stay.
	r.st.Takeover, r.st.RestartClean, r.st.Counted, r.st.LastCounted = true, true, 0, 0
	r.st.LastTree, r.st.LastFailureHash, r.st.LastFindings = "", "", ""
	r.say("Taking over: %s starts again from the approved work (%s)", second, stuck)
	return "", r.save()
}

// say tells the person how the task goes; what is of the whole goal goes to out.say.
func (r *run) say(format string, args ...any) {
	text := strings.TrimSuffix(fmt.Sprintf(format, args...), "\n")
	if r.team != nil && text != "" {
		lead := "[" + r.label() + "] "
		text = lead + strings.ReplaceAll(text, "\n", "\n"+lead)
	}
	r.out.say("%s", text)
}

func (r *run) save() error {
	var err error
	if !r.isFinal() { // which is saved below, with all that was spent
		r.st.ElapsedSec = r.purse.elapsed()
		err = r.s.SaveTask(r.task.ID, r.st)
	}
	r.recMu.Lock()
	defer r.recMu.Unlock()
	if t := r.team; t != nil {
		// Read under the lock, so that no lane saves an older total over a newer one.
		all := &t.final.st
		all.ElapsedSec, all.CostUSD = r.purse.total()
		all.CostKnown = all.CostUSD > 0
		err = errors.Join(err, t.s.SaveTask(store.Final, *all))
	}
	return errors.Join(err, r.s.SaveRecord(r.rec))
}

// watch records, as status, each process that starts under the returned context.
// If that cannot be saved the context ends, which stops the process. onEnd voids
// an approval that the process changed, before anything that could wait on what
// it left, and ends the context. done takes what running it returned, and reports
// a failure to save or a voided approval.
func (r *run) watch(ctx context.Context, status store.Status) (_ context.Context, onStart func(int), onEnd func(), done func(error) error) {
	r.ran = true
	r.looks.started()
	ctx, cancel := context.WithCancel(ctx)
	var failed error
	onStart = func(pid int) {
		started, err := proc.StartTime(pid)
		if err == nil {
			r.st.Status, r.st.PID, r.st.PIDStart = status, pid, started
			err = r.save()
		}
		if err != nil {
			failed = fmt.Errorf("record process %d: %w", pid, err)
			cancel()
		}
	}
	onEnd = func() {
		if !r.s.SeeApproval().Same(r.saved) {
			failed = r.void(failed)
			cancel()
		}
	}
	done = func(ran error) error {
		cancel()
		r.looks.ended()
		survivors := errors.Is(ran, proc.ErrSurvivors)
		if !survivors {
			r.st.PID, r.st.PIDStart = 0, ""
		}
		if err := r.save(); failed == nil {
			failed = err
		}
		if failed != nil && survivors {
			return errors.Join(failed, ran)
		}
		return failed
	}
	return ctx, onStart, onEnd, done
}

func (r *run) setup(ctx context.Context, dir string, log *os.File) error {
	watched, onStart, onEnd, done := r.watch(ctx, store.Verifying)
	timed, cancel := context.WithTimeout(watched, r.limits.check(r.g))
	defer cancel()
	err := gate.Setup(timed, r.repo, r.cfg, dir, log, onStart, onEnd)
	if serr := done(err); serr != nil {
		return serr
	}
	if cerr := ctx.Err(); cerr != nil && !errors.Is(err, proc.ErrSurvivors) {
		return cerr
	}
	return err
}

// check runs gate.Check with the names in uses, recording its processes. Finished work stays
// accepted while it runs, so that a kill cannot leave it stuck. A failure to save them is
// the error, whatever the check did.
func (r *run) check(ctx context.Context, kind string, uses []string, command, commit string, log **os.File) (store.Evidence, error) {
	status := store.Verifying
	if r.st.Status == store.Accepted {
		status = store.Accepted
	}
	watched, onStart, onEnd, done := r.watch(ctx, status)
	spec := gate.CheckSpec{
		Kind: kind, Command: command, Commit: commit, Timeout: r.limits.check(r.g), Log: log, OnStart: onStart, OnEnd: onEnd,
		Hold: func(ctx context.Context) (func(), error) { return r.hold(ctx, uses) },
	}
	if kind == "task" {
		spec.After = r.keepArtifacts
	}
	ev, err := gate.Check(watched, r.repo, r.view, r.cfg, spec)
	if serr := done(err); serr != nil {
		return store.Evidence{}, serr
	}
	return ev, err
}

// settingsFiles is where SettingsFingerprint looks.
const settingsFiles = ".git/config, .git/config.worktree, .git/info/attributes, .git/info/exclude and the files that core.attributesFile and core.excludesFile name"

// unchanged fails if git's settings are not what they were when the run began.
// They are read once after each process, and each time while another task has one: git can
// take long to say.
func (w *whole) unchanged() error {
	return w.looks.at(func() error { return sameSettings(w.repo, w.settings) })
}

func sameSettings(r gitx.Repo, before string) error {
	now, err := r.SettingsFingerprint()
	if err == nil && now != before {
		err = fmt.Errorf("%w: git settings changed during the run: look at %s", gate.ErrEnvironment, settingsFiles)
	}
	return err
}
