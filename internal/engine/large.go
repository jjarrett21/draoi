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
	return fmt.Sprintf("\"draoi run %s\" continues it", t.g.ID)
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
	// Before the settings are known, as with them close takes the mark of the kill off.
	if slices.ContainsFunc(t.lanes, func(r *run) bool { return r.st.Settings != "" }) {
		for _, r := range t.lanes {
			if r.landedAt != "" {
				continue
			}
			if err := r.disbelieve(); err != nil {
				return "", err
			}
		}
	}
	var err error
	if t.modes, err = t.repo.FileMode(); err != nil {
		return "", err
	}
	if t.settings, err = t.repo.SettingsFingerprint(); err != nil {
		return "", err
	}
	for _, r := range t.lanes {
		if err := r.asBefore(); err != nil {
			return "", err
		}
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
	if err := t.s.SaveJoined(t.joined); err != nil {
		return "", err
	}
	for _, r := range t.lanes {
		r.st.Settings = t.settings
		if err := r.save(); err != nil {
			return "", err
		}
	}
	if err := t.holds(ctx); err != nil {
		return "", err
	}
	return t.work(ctx)
}

// load reads what is saved, before anything has run. An agent can have written it, so it only
// suggests how far the tasks are: joined work is checked again, and that of other tasks goes
// through every gate again. It voids the approval if the branch is not where a run left it.
func (t *team) load() error {
	var err error
	if t.joined, err = t.s.LoadJoined(); err != nil {
		return err
	}
	if t.final, err = t.s.LoadTask(store.Final); err != nil {
		return err
	}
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
	if err := t.loadJoined(lanes); err != nil {
		return err
	}
	seconds, cost := t.final.ElapsedSec, 0.0
	for _, r := range lanes {
		// A task that stays done has what it cost before the approval.
		if r.landedAt == t.approval.BaseCommit {
			continue
		}
		seconds, cost = max(seconds, r.st.ElapsedSec), cost+r.st.CostUSD
		if r.landedAt != "" {
			continue
		}
		if err := r.recollect(); err != nil {
			return err
		}
	}
	// A task's state is saved before that of the goal, so a kill can leave the goal's behind.
	t.purse.earlier(seconds, max(t.final.CostUSD, cost))
	if t.purse.gone() { // no agent may get what rounding left
		t.purse.earlier(seconds, max(t.final.CostUSD, cost, t.g.BudgetUSD))
	}
	t.lanes = lanes
	return nil
}

// loadJoined finds which tasks the goal branch has the work of. A join that was stopped
// counts if the branch has moved and the evidence is for that very commit.
func (t *team) loadJoined(lanes []*run) error {
	base, at := t.approval.BaseCommit, t.branch.at()
	list, last := t.joined.List, base
	if len(list) > 0 {
		last = list[len(list)-1].Commit
	}
	sure := len(list)
	if next := t.joined.Next; next != nil && at == next.Commit && at != last {
		list, last = append(list, *next), at
	}
	if at != last {
		return t.void(needsApproval{fmt.Errorf("branch draoi/%s is at %s, and not at %s, where the saved state has it: Draoi did not put it there", t.g.ID, at, last)})
	}
	for from, to := 0, 0; from < len(list); from = to {
		commit := list[from].Commit
		for to < len(list) && list[to].Commit == commit { // an approval keeps several with one commit
			to++
		}
		view := t.g.View(t.ids(list[:to]), false)
		hash, err := sum(only(t.files, view), view)
		if err != nil {
			return err
		}
		on, err := t.repo.Descends(at, commit)
		if gitx.Interrupted(err) {
			return err
		}
		for _, j := range list[from:to] {
			i := slices.IndexFunc(lanes, func(r *run) bool { return r.task.ID == j.Task && r.landedAt == "" })
			ok := on && i >= 0
			if ok {
				r := lanes[i]
				r.hash, r.view = hash, view
				ev, err := t.s.LoadEvidence(j.Task, j.Attempt)
				done := r.st.Status == store.Accepted || r.st.Status == store.Verifying && commit != base // stopped before it was saved
				ok = done && r.st.Attempt == j.Attempt && err == nil && ev.Kind == "task" && ev.Proves(commit, hash) && r.lets(commit)
				// With this, close saves again what an agent can write over.
				r.taskEv, r.proven, r.moved, r.held, r.landedAt = ev, true, true, true, commit
				r.st.Status, r.st.Reason, r.st.Base = store.Accepted, "", ""
				t.fates[j.Task] = joined
			}
			if !ok {
				bad := needsApproval{fmt.Errorf("task %s is marked done, but what is saved about it does not prove branch draoi/%s: run \"draoi approve %s\"", j.Task, t.g.ID, t.g.ID)}
				if from >= sure {
					return t.void(bad)
				}
				return bad
			}
		}
	}
	t.joined = store.Joined{List: list}
	if t.rec.Tip != "" {
		t.rec.Tip = at
	}
	return nil
}

// recollect finds what the task, which has not joined, had when an earlier run stopped.
func (r *run) recollect() error {
	switch {
	case r.st.Status == store.Blocked:
		r.team.fates[r.task.ID], r.why = stuck, r.st.Reason
	case r.st.Status == store.Accepted:
		r.say("It was marked done, but branch draoi/%s does not have its work, so it is open again", r.g.ID)
		r.st.Status = store.Pending
	case r.st.Baseline:
		r.say("The baseline check of an earlier run was interrupted.")
		r.st.Status, r.st.Baseline = store.Pending, false
	}
	if err := r.remember(); err != nil {
		return err
	}
	if r.cutShort() && r.commits[r.st.Attempt] != "" {
		if ev, err := r.s.LoadEvidence(r.task.ID, r.st.Attempt); err == nil && r.passing(ev) {
			r.taskEv, r.proven = ev, true
		}
	}
	return nil
}

// holds requires the goal branch to have only the work of the tasks that have joined, with
// their approved proof, and to pass their checks. Before any lane starts.
func (t *team) holds(ctx context.Context) error {
	if len(t.joined.List) == 0 {
		return nil
	}
	at, base := t.branch.at(), t.approval.BaseCommit
	view := t.g.View(t.ids(t.joined.List), false)
	files := only(t.files, view)
	hash, err := sum(files, view)
	if err != nil {
		return err
	}
	changed, err := t.repo.ChangedFiles(base, at)
	if err != nil {
		return err
	}
	var since contract.Task
	for _, r := range t.lanes {
		if r.landedAt != "" && r.landedAt != base {
			since.Owns = append(since.Owns, r.task.Owns...)
			since.Proof = append(since.Proof, r.task.Proof...)
		}
	}
	changed = slices.DeleteFunc(changed, func(p string) bool { return slices.Contains(since.Proof, p) }) // verify looks at those
	if err = gate.Scope(changed, t.g, since, t.cfg); err == nil {
		if err = verify(t.repo, view, at, hash, files, t.modes); err != nil && !errors.Is(err, ErrNeedsApproval) && !errors.Is(err, gate.ErrCheckout) {
			return err
		}
	}
	if err != nil {
		return t.void(needsApproval{fmt.Errorf("branch draoi/%s holds more or other than the work of %s and its approved tests: %w", t.g.ID, names(t.ids(t.joined.List)), err)})
	}
	for _, r := range t.lanes {
		if r.landedAt == "" {
			continue
		}
		r.say("Checking that it still passes")
		r.hash, r.view = hash, view
		_, v, err := r.judge(ctx, "joined", "check of task "+r.task.ID, r.task.Check, at, filepath.Join(t.s.AttemptDir(r.task.ID, r.st.Attempt), "check.log"))
		if err != nil {
			return err
		}
		if v.why == "" {
			v.log.Close()
			continue
		}
		output := ""
		if v.log != nil {
			output, err = tail(v.log)
			v.log.Close()
		}
		return errors.Join(fmt.Errorf("%w: task %s is done, but on branch draoi/%s, commit %s, %s. The command of that check: %s. Draoi's saved state says that it passed there. So look at what changed on this computer, and at branch draoi/%s. If a tool or the computer is why, repair that and run \"draoi run %s\" again. If not, change %s or its tests and run \"draoi approve %s\", which opens the task again. The output of the check:\n%s",
			gate.ErrEnvironment, r.task.ID, t.g.ID, at, v.why, name(r.task.Check), t.g.ID, t.g.ID, taskFile(t.g.ID, r.task.ID), t.g.ID, block([]byte(output))), err)
	}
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
	// Finished work first: it can still join when a limit is reached, which ends the run once
	// a task needs an agent.
	turn := slices.Clone(t.lanes)
	slices.SortStableFunc(turn, func(a, b *run) int {
		if a.proven == b.proven {
			return 0
		} else if a.proven {
			return -1
		}
		return 1
	})
	limit, why := t.purse.spent()
	for _, r := range t.lanes {
		if t.fates[r.task.ID] == stuck {
			t.blocked(r)
		}
	}
	for {
		over := 0 // tasks that take no place any more
		for _, f := range t.fates {
			if f == stuck || f == barred || f == joined {
				over++
			}
		}
		t.purse.share(min(t.g.Parallel, len(t.lanes)-over))
		if first == nil && t.limit == "" && ctx.Err() == nil {
			for _, r := range turn {
				if t.fates[r.task.ID] != waiting {
					continue
				}
				var missing []string
				for _, d := range r.task.DependsOn {
					if t.fates[d] != joined {
						missing = append(missing, d)
					}
				}
				if len(missing) == 0 && running < t.g.Parallel && (limit == "" || r.proven || running == 0) {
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
					switch {
					case len(missing) > 0:
						r.say("Waiting for %s", names(missing))
					case limit != "":
						r.say("Waiting until finished work has joined: %s", why)
					default:
						r.say("Waiting for a free place")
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
			t.blocked(e.r)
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

func (t *team) blocked(r *run) {
	line, _, _ := strings.Cut(r.why, "\n")
	r.say("Blocked: %s", name(line))
	t.bar(r.task.ID)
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
	if outcome, err := r.goOn(ctx); outcome != "" || err != nil {
		return r.ended(outcome, err)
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
// the goal branch was at and the task's approved proof.
func (r *run) regain() (bool, error) {
	if r.st.Base == "" {
		return false, nil
	}
	tip, err := r.repo.Resolve(r.st.Base + "^")
	if err != nil {
		if gitx.Interrupted(err) {
			return false, err
		}
		return false, nil
	}
	if _, err := r.repo.Resolve(r.st.Base + "^2"); !errors.Is(err, gitx.ErrNoRef) {
		if gitx.Interrupted(err) {
			return false, err
		}
		return false, nil // a merge
	}
	r.team.mu.Lock()
	list := slices.Clone(r.team.joined.List)
	r.team.mu.Unlock()
	// Those that an approval kept come first.
	last := -1
	for i, j := range list {
		if j.Commit == tip {
			last = i
		}
	}
	if last < 0 && tip != r.approval.BaseCommit {
		return false, nil
	}
	if err := r.found(tip, r.team.ids(list[:last+1])); err != nil {
		return false, err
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
	again := fmt.Sprintf("run \"draoi run %s\"", t.g.ID)
	approve := fmt.Sprintf("run \"draoi approve %[1]s\" and then \"draoi run %[1]s\". Tasks that are done stay so, the others start again", t.g.ID)
	var next string
	switch {
	case errors.Is(failed, ErrVoided):
		outcome, next = "error", fmt.Sprintf("read the files and agents again, and what branch draoi/%[1]s holds, then run \"draoi approve %[1]s\"", t.g.ID)
	case errors.Is(failed, context.Canceled):
		outcome, next = "error", again+" to continue it"
	case failed != nil && !errors.Is(failed, ErrNeedsApproval) && !errors.Is(failed, store.ErrNotApproved):
		outcome, next = "error", "fix the problem below, then "+again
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
		if r.st.Base == "" {
			return "not started"
		}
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
