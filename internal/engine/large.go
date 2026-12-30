package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// team is the work on a goal with several tasks. Each has a lane: a run on a base of its
// own, which is the tip of the goal branch plus the task's approved proof. Only a join moves
// the goal branch. For the locks, see whole.
type team struct {
	*whole
	modes bool            // whether git records the executable bit here
	final store.TaskState // the goal's own state: what all tasks spent since approval

	// Every task, in Order. A lane that works is only looked at by its own goroutine.
	lanes []*run
	fates map[string]fateOf // by task; only the coordinator uses it

	joining chan struct{} // holds one token while a lane joins

	mu     sync.Mutex
	joined store.Joined // List: the tasks whose work the tip has

	why, limit string   // the limit that ended the run
	later      []string // what went wrong in other lanes after the run was to end
}

// fateOf is how far a task is.
type fateOf int

const (
	waiting fateOf = iota
	working
	stopped // by what ended the run
	stuck
	barred // needs one that is stuck
	joined
)

func (t *team) unenforced() bool {
	return slices.ContainsFunc(t.lanes, func(r *run) bool { return unpriced(r.st) })
}

func (t *team) again() string {
	return fmt.Sprintf("\"draoi approve %[1]s\" and then \"draoi run %[1]s\" go on. Tasks that are done stay so, the others start again", t.g.ID)
}

// do has the goal's tasks worked on, and then looks at what that did to the rest.
func (t *team) do(ctx context.Context) (Outcome, error) {
	outcome, err := t.proceed(ctx)
	return t.close(ctx, t.lanes, func() error { return t.s.SaveJoined(t.joined) }, outcome, err)
}

func (t *team) proceed(ctx context.Context) (Outcome, error) {
	if err := usablePS(); err != nil {
		return "", err
	}
	// First, so that nothing left from a killed run is still writing.
	if err := stopAll(t.s, t.out.say); err != nil {
		return "", err
	}
	if err := t.begin(ctx); err != nil {
		return "", err
	}
	again := fmt.Sprintf("run \"draoi approve %s\"", t.g.ID)
	if err := t.branch.find(); err != nil {
		return "", needsApproval{fmt.Errorf("branch draoi/%s: %w: %s", t.g.ID, err, again)}
	}
	if err := t.load(); err != nil {
		return "", err
	}
	var err error
	if t.settings, err = t.repo.SettingsFingerprint(); err != nil {
		return "", err
	}
	if t.modes, err = t.repo.FileMode(); err != nil {
		return "", err
	}
	used := []contract.Agent{t.agents.Build, t.agents.Takeover}
	if !t.g.ReviewOff {
		used = append(used, t.agents.Review)
	}
	for _, a := range used {
		if err := agent.Installed(a); err != nil {
			return "", err
		}
	}
	// MoveRef would refuse too, but only after the work is done.
	if at, err := t.repo.CheckedOut(t.branch.ref()); err != nil {
		return "", err
	} else if at != "" {
		return "", fmt.Errorf("branch draoi/%s is checked out in %s: switch that folder to another branch", t.g.ID, name(at))
	}
	t.out.say("%s", unset(t.cfg, used...))
	if err := t.recordHead(); err != nil {
		return "", err
	}
	// Saved before any process starts, so that a kill cannot lose them.
	for _, r := range t.lanes {
		if t.fates[r.task.ID] != joined {
			r.st.Settings = t.settings
		}
		if err := r.save(); err != nil {
			return "", err
		}
	}
	return t.work(ctx)
}

// load reads the state of every task, before anything has run. It requires it to be as an
// approval leaves it.
// shortcut: a goal that a run has worked on has to be approved again, which starts open tasks
// over; go on from the saved state once a lane's base is saved too.
func (t *team) load() error {
	worked := needsApproval{fmt.Errorf("goal %[1]s was worked on since it was approved, and going on from there is not built yet: run \"draoi approve %[1]s\", which keeps the tasks that are done, and then this again", t.g.ID)}
	var err error
	if t.joined, err = t.s.LoadJoined(); err != nil {
		return err
	}
	if t.final, err = t.s.LoadTask(store.Final); err != nil {
		return err
	}
	// Only from here: a task that stays done has what it cost before the approval too.
	t.purse.earlier(t.final.ElapsedSec, t.final.CostUSD)
	var lanes []*run
	t.fates = map[string]fateOf{}
	for _, task := range t.g.Order() {
		r := &run{whole: t.whole, team: t, task: task, commits: map[int]string{}, trees: map[string]string{}}
		if r.st, err = t.s.LoadTask(task.ID); err != nil {
			return err
		}
		if !t.g.ReviewOff {
			if r.reviews, err = t.s.LoadReviews(task.ID); err != nil {
				return err
			}
		}
		lanes = append(lanes, r)
	}
	base := t.approval.BaseCommit
	if t.branch.at() != base || t.joined.Next != nil {
		return worked
	}
	view := t.g.View(t.ids(t.joined.List), false)
	hash, err := sum(only(t.files, view), view)
	if err != nil {
		return err
	}
	kept := 0
	for _, r := range lanes {
		i := slices.IndexFunc(t.joined.List, func(j store.Join) bool { return j.Task == r.task.ID })
		if i < 0 {
			if r.st.Status != store.Pending || r.st.Counted != 0 || r.st.Takeover || r.st.Settings != "" || len(r.reviews.List) > 0 {
				return worked
			}
			continue
		}
		kept++
		j := t.joined.List[i]
		r.base, r.hash, r.view = base, hash, view
		ev, err := t.s.LoadEvidence(j.Task, j.Attempt)
		if r.st.Status != store.Accepted || r.st.Attempt != j.Attempt || err != nil || ev.Kind != "task" || j.Commit != base || !ev.Proves(base, hash) || !r.lets(base) {
			return needsApproval{fmt.Errorf("task %s is marked done, but what is saved about it does not prove branch draoi/%s: run \"draoi approve %s\"", j.Task, t.g.ID, t.g.ID)}
		}
		// With this, close saves again what an agent can write over.
		r.taskEv, r.proven, r.moved, r.held, r.landedAt = ev, true, true, true, base
		t.fates[j.Task] = joined
	}
	if kept != len(t.joined.List) {
		return worked
	}
	t.lanes = lanes
	return nil
}

func (t *team) ids(list []store.Join) []string {
	var ids []string
	for _, j := range list {
		ids = append(ids, j.Task)
	}
	return ids
}

// work starts a lane for each task whose turn it is, and waits for them until nothing more
// can start. What ends the run stops all lanes. It returns the first cause.
func (t *team) work(ctx context.Context) (Outcome, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type end struct {
		r       *run
		outcome Outcome
		err     error
	}
	ended := make(chan end)
	running, said := 0, map[string]bool{}
	var first error
	for {
		over := 0 // tasks that take no place any more
		for _, f := range t.fates {
			if f == stuck || f == barred || f == joined {
				over++
			}
		}
		t.purse.share(min(t.g.Parallel, len(t.lanes)-over))
		if first == nil && t.limit == "" && ctx.Err() == nil {
			for _, r := range t.lanes {
				if t.fates[r.task.ID] != waiting {
					continue
				}
				var missing []string
				for _, d := range r.task.DependsOn {
					if t.fates[d] != joined {
						missing = append(missing, d)
					}
				}
				if len(missing) == 0 && running < t.g.Parallel {
					r.say("Starting")
					t.fates[r.task.ID] = working
					running++
					go func() {
						outcome, err := r.lane(ctx)
						ended <- end{r, outcome, err}
					}()
					continue
				}
				if !said[r.task.ID] {
					said[r.task.ID] = true
					if len(missing) == 0 {
						r.say("Waiting for a free place")
					} else {
						r.say("Waiting for %s", names(missing))
					}
				}
			}
		}
		if running == 0 {
			break
		}
		e := <-ended
		running--
		id := e.r.task.ID
		t.fates[id] = stopped
		ending := first != nil || t.limit != ""
		switch {
		case e.outcome == Accepted:
			t.fates[id] = joined
			e.r.say("Done: its work is on branch draoi/%s, commit %s", t.g.ID, e.r.landedAt)
		case e.outcome == Blocked:
			t.fates[id] = stuck
			line, _, _ := strings.Cut(e.r.why, "\n")
			e.r.say("Blocked: %s", name(line))
			t.bar(id)
		case !ending && e.outcome == OutOfBudget:
			t.limit, t.why = e.r.limit, e.r.why
			cancel()
		case e.outcome == OutOfBudget:
		case !ending:
			first = e.err
			if !echo(first) {
				first = fmt.Errorf("task %s: %w", id, first)
			}
			cancel()
		case !echo(e.err) && !errors.Is(e.err, errMoved): // every lane sees that one, and close says it
			t.later = append(t.later, fmt.Sprintf("task %s: %s", id, Visible(e.err.Error())))
			e.r.say("This went wrong too:\n%s", block([]byte(e.err.Error())))
		}
	}
	switch {
	case first != nil:
		return "", first
	case t.limit != "":
		return OutOfBudget, nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	case slices.ContainsFunc(t.lanes, func(r *run) bool { return t.fates[r.task.ID] == stuck }):
		return Blocked, nil
	}
	return Unchecked, nil
}

// echo reports whether err says no more than that the lane was stopped.
func echo(err error) bool {
	return (errors.Is(err, context.Canceled) || gitx.Interrupted(err)) && !errors.Is(err, proc.ErrSurvivors) && !errors.Is(err, ErrVoided)
}

// bar has the tasks that need id, directly or not, never start.
func (t *team) bar(id string) {
	for _, r := range t.lanes {
		if t.fates[r.task.ID] == waiting && t.g.Before(id, r.task.ID) {
			t.fates[r.task.ID] = barred
			r.why = fmt.Sprintf("it needs the work of %s, which is blocked", id)
			r.say("Does not start: %s", r.why)
		}
	}
}

// now returns the tip of the goal branch and the tasks whose work it has.
func (t *team) now() (tip string, done []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.branch.at(), t.ids(t.joined.List)
}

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
	tip, done := r.team.now()
	if err := r.found(tip, done); err != nil {
		return "", err
	}
	return r.work(ctx)
}

// found has the task build on tip, which has the work of done, with its own approved proof
// on top. That comes from memory: an agent can write to every file.
func (r *run) found(tip string, done []string) error {
	// Before git checks anything out, which other settings could steer.
	if err := r.unchanged(); err != nil {
		return err
	}
	view := r.g.View(append(slices.Clone(done), r.task.ID), false)
	base, hash, err := partial(r.repo, r.files, view, nil, nil, tip, fmt.Sprintf("draoi: goal %s, tests of task %s", r.g.ID, r.task.ID), r.team.modes)
	var by altered
	if errors.As(err, &by) && len(by.paths) > 0 {
		return r.hit(by.paths, errors.Is(err, ErrNeedsApproval))
	}
	if err != nil {
		if errors.Is(err, ErrNeedsApproval) || gitx.Interrupted(err) {
			return err
		}
		return fmt.Errorf("%w: prepare the base of task %s: %w", gate.ErrEnvironment, r.task.ID, err)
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
	verb := "start"
	if r.base != "" {
		verb = "join" // it is done, and gets a new base
	}
	what, fix := "would change", "run \"git add --renormalize .\""
	if tests {
		what, fix = "does not take", "change .gitignore or .gitattributes so that git takes it as it is"
	}
	return needsApproval{fmt.Errorf("task %[1]s cannot %[7]s: on branch draoi/%[2]s, git %[3]s %[4]s in a commit.%[5]s Check that branch out, %[6]s, commit, and switch back. Then run \"draoi approve %[2]s\"", r.task.ID, r.g.ID, what, names(paths), by, fix, verb)}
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

// report writes REPORT.md.
// shortcut: one line a task; it needs the requirements, checks and reviews once the last
// checks can accept the goal.
func (t *team) report(outcome Outcome, failed error) error {
	approve := fmt.Sprintf("run \"draoi approve %[1]s\" and then \"draoi run %[1]s\". Tasks that are done stay so, the others start again", t.g.ID)
	var next string
	switch {
	case errors.Is(failed, ErrVoided):
		outcome, next = "error", fmt.Sprintf("read the files and agents again, and what branch draoi/%[1]s holds, then run \"draoi approve %[1]s\"", t.g.ID)
	case errors.Is(failed, context.Canceled):
		outcome, next = "error", approve
	case failed != nil && len(t.lanes) == 0 && !errors.Is(failed, ErrNeedsApproval) && !errors.Is(failed, store.ErrNotApproved):
		outcome, next = "error", fmt.Sprintf("fix the problem below, then run \"draoi run %s\"", t.g.ID)
	case failed != nil:
		outcome, next = "error", "fix the problem below, then "+approve
	case outcome == Blocked:
		next = "read below why, change the task or its tests, then " + approve
	case outcome == OutOfBudget:
		next = fmt.Sprintf("raise %s in GOAL.md, then %s", t.limit, approve)
	case outcome == Unchecked:
		next = "the work of every task is on branch draoi/" + t.g.ID + ", but nothing has checked it as a whole: this version of Draoi does not have the last checks of a goal with several tasks yet. Run the goal check yourself and read the changes before you use them"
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
	}
	var refs []string
	for _, r := range t.lanes {
		fmt.Fprintf(&b, "- %s: %s\n", r.task.ID, r.standsAt(t.fates[r.task.ID]))
		refs = append(refs, r.refNotes...)
	}
	t.notes(&b, refs)
	return replace(t.s.ReportPath(), b.String())
}

// standsAt says on one line how far the task is, with the reason below it if it is blocked.
func (r *run) standsAt(f fateOf) string {
	if r.landedAt != "" { // also if the run was stopped before it could save that
		f = joined
	}
	switch f {
	case joined:
		s := fmt.Sprintf("done, commit %s, attempt %d", r.landedAt, r.st.Attempt)
		if r.g.ReviewOff {
			return s + ", not reviewed, as review is off in GOAL.md"
		}
		i := settled(r.reviews, r.landedAt)
		if i < 0 {
			return s + ", no review on record"
		}
		rv := r.reviews.List[i]
		if s += ", reviewed by " + name(rv.By); rv.From != "" {
			s += fmt.Sprintf(" as commit %s, before the work of other tasks was below it", name(rv.From))
		}
		return s
	case stuck:
		text := block([]byte(r.st.Reason))
		if r.st.LastFailure != "" {
			text += "  The last failure, with the end of the output:\n" + block([]byte(r.st.LastFailure))
		}
		return "blocked\n" + strings.TrimSuffix(text, "\n")
	case barred:
		return "not started: " + r.why
	case waiting:
		return "not started"
	}
	s := fmt.Sprintf("not done; failed attempts since %s: %d", since(r.st), r.st.Counted)
	if r.proven {
		s += fmt.Sprintf(". Attempt %d passed its check but did not join. Its work is kept as %s", r.st.Attempt, r.attemptRef(r.st.Attempt))
	}
	if r.st.Attempt > 0 {
		s += ". Its files are in " + name(filepath.Dir(r.s.AttemptDir(r.task.ID, r.st.Attempt)))
	}
	return s
}
