package engine

import (
	"cmp"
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
	modes bool // whether git records the executable bit here
	final *run // the last checks. Its state also has what all tasks spent since approval

	// Every task, in Order. A lane that works is only looked at by its own goroutine.
	lanes []*run
	fates map[string]fateOf // by task; only the coordinator uses it

	joining chan struct{} // holds one token while a lane joins

	mu     sync.Mutex
	joined store.Joined // List: the tasks whose work the tip has

	why, limit string   // the limit that ended the run
	busy       string   // as in run, of any lane
	passed     string   // where the checks of all joined tasks passed before any lane started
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
	return slices.ContainsFunc(t.all(), func(r *run) bool { return unpriced(r.st) })
}

// total is the state of the last checks, which has what all tasks spent, and whether that is
// all of it.
func (t *team) total() store.TaskState {
	st := t.final.st
	st.Uncosted = slices.ContainsFunc(t.all(), func(r *run) bool { return r.st.Uncosted })
	return st
}

// mark takes the work that is saved as joined for done, and that of an attempt which passed for
// passing, for a command that only shows it.
func (t *team) mark() {
	for _, j := range t.joined.List {
		for _, r := range t.lanes {
			if r.task.ID == j.Task {
				r.landedAt = j.Commit
			}
		}
	}
	if t.killed() && !t.g.ReviewOff {
		return // the next run believes no review: see disbelieve
	}
	for _, r := range t.lanes {
		if r.landedAt == "" && r.remember() == nil { // what cannot be read is for a run to say
			r.believe()
		}
	}
}

// killed reports whether the last run was killed, or still runs: a run that ends takes its
// settings off every state.
func (t *team) killed() bool {
	return slices.ContainsFunc(t.all(), func(r *run) bool { return r.st.Settings != "" })
}

// all is every lane and the last checks, once their states are loaded.
func (t *team) all() []*run {
	if len(t.lanes) == 0 {
		return nil
	}
	return append(slices.Clone(t.lanes), t.final)
}

func (t *team) again() string {
	return fmt.Sprintf("\"draoi run %s\" continues it", t.g.ID)
}

// do has the goal's tasks worked on, and then looks at what that did to the rest.
func (t *team) do(ctx context.Context) (Outcome, error) {
	outcome, err := t.proceed(ctx)
	if over, ok := waited(err); ok { // before any lane started, else the lane says so
		t.limit, t.why = "goal_minutes", over.why
		last := len(t.joined.List) == len(t.lanes) && t.final.lets(t.final.st.Base) // as standing has it
		if last || t.final.st.Status == store.Accepted || slices.ContainsFunc(t.lanes, (*run).joinable) {
			t.busy = over.name
		}
		t.out.say("%s", over.why)
		outcome, err = OutOfBudget, nil
	}
	return t.close(ctx, t.all(), func() error { return t.s.SaveJoined(t.joined) }, outcome, err)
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
	if t.killed() {
		if t.final.st.Status == store.Accepted {
			t.final.st.Status = store.Verifying
		}
		for _, r := range t.all() {
			if r.landedAt != "" && !r.isFinal() {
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
	for _, r := range t.all() {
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
	for _, r := range t.all() {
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
// suggests how far the tasks are: joined work is checked again, and so is that of other tasks
// before it joins. Saved reviews are trusted, though, if the run before ended cleanly: see
// spares, and disbelieve for a run that was killed. It voids the approval if the branch is not
// where a run left it.
func (t *team) load() error {
	lanes, err := t.read()
	if err != nil {
		return err
	}
	if err := t.loadJoined(lanes); err != nil {
		return err
	}
	seconds, cost := t.final.st.ElapsedSec, 0.0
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
	t.purse.earlier(seconds, max(t.final.st.CostUSD, cost))
	if t.purse.gone() { // no agent may get what rounding left
		t.purse.earlier(seconds, max(t.final.st.CostUSD, cost, t.g.BudgetUSD))
	}
	t.lanes = lanes
	return nil
}

// read takes in what is saved about g as it is, without a look at whether it can be believed.
func (t *team) read() ([]*run, error) {
	var err error
	if t.joined, err = t.s.LoadJoined(); err != nil {
		return nil, err
	}
	var lanes []*run
	t.fates = map[string]fateOf{}
	for _, task := range append(t.g.Order(), contract.Task{ID: store.Final, Uses: everyUse(t.g)}) {
		r := &run{whole: t.whole, team: t, task: task, commits: map[int]string{}, trees: map[string]string{}}
		if r.st, err = t.s.LoadTask(task.ID); err != nil {
			return nil, err
		}
		if !t.g.ReviewOff {
			if r.reviews, err = t.s.LoadReviews(task.ID); err != nil {
				return nil, err
			}
		}
		settle(&r.st, r.reviews)
		if t.final = r; !r.isFinal() {
			lanes = append(lanes, r)
		}
	}
	t.final.hash = t.approval.Hash
	if len(t.joined.List) < len(lanes) { // they start only once all tasks have joined
		t.final.st.Status = store.Pending
	}
	return lanes, nil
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
	if at != last && len(list) == sure && len(list) == len(lanes) && t.final.wasAt(at) {
		last = at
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
	r.believe()
	return nil
}

// believe takes the work of an attempt that was cut short for passing if the saved evidence
// says so. After remember.
func (r *run) believe() {
	if r.cutShort() && r.commits[r.st.Attempt] != "" {
		if ev, err := r.s.LoadEvidence(r.task.ID, r.st.Attempt); err == nil && r.passing(ev) {
			r.taskEv, r.proven = ev, true
		}
	}
}

// joinable reports whether the task's work lacks nothing but to join, which needs no agent, so
// that a run has it join also once a limit is reached.
func (r *run) joinable() bool {
	if !r.proven || r.landedAt != "" || r.isFinal() {
		return false
	}
	i := settled(r.reviews, r.commits[r.st.Attempt])
	return r.g.ReviewOff || i >= 0 && r.reviews.List[i].ContractHash == r.taskEv.ContractHash
}

// holds requires the goal branch to have only the work of the tasks that have joined, with
// their approved proof, and to pass their checks. Before any lane starts.
func (t *team) holds(ctx context.Context) error {
	if len(t.joined.List) == 0 {
		return nil
	}
	at, base := t.branch.at(), t.approval.BaseCommit
	view := t.g.View(t.ids(t.joined.List), t.final.landedAt != "")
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
	if t.final.landedAt != "" {
		since.Proof = append(since.Proof, t.g.Proof...)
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
		_, v, err := r.judge(ctx, "joined", "check of task "+r.task.ID, r.task.Uses, r.task.Check, at, t.s.LastCheckLog(r.task.ID, 0))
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
	t.passed = at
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
	// Finished work first: it can still join when a limit is reached, one task after the other,
	// as none has time left to wait for a name that another has. What cannot join then does not
	// keep the rest from it. The run ends once a task needs an agent.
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
		if first == nil && (t.limit == "" || limit != "") && ctx.Err() == nil {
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
				if len(missing) == 0 && running < t.g.Parallel && (limit == "" || running == 0 && (r.proven || t.limit == "")) {
					r.say("Starting")
					t.fates[r.task.ID], t.passed = working, ""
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
		ending := first != nil || t.limit != "" && limit == ""
		switch {
		case e.outcome == Accepted:
			t.fates[id] = joined
			e.r.say("Done: its work is on branch draoi/%s, commit %s", t.g.ID, e.r.landedAt)
		case e.outcome == Blocked:
			t.fates[id] = stuck
			t.blocked(e.r)
		case e.outcome == OutOfBudget:
			t.busy = cmp.Or(t.busy, e.r.busy)
			if t.limit == "" && first == nil {
				t.limit, t.why = e.r.limit, e.r.why
			}
			if limit == "" { // else no other lane runs
				cancel()
			}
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
	case slices.ContainsFunc(t.lanes, func(r *run) bool { return t.fates[r.task.ID] == stuck && r.short() }) && t.purse.gone():
		// It had only a share while others held money, and now nobody has any.
		if t.limit, t.why = t.purse.spent(); t.limit == "" { // but for what rounding left
			t.limit, t.why = "budget_usd", fmt.Sprintf("all the money of budget_usd ($%.2f) is spent", t.g.BudgetUSD)
		}
		return OutOfBudget, nil
	case slices.ContainsFunc(t.lanes, func(r *run) bool { return t.fates[r.task.ID] == stuck }):
		return Blocked, nil
	}
	return t.finish(ctx)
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
	return r.rebase()
}

// rebase has r build on its saved base in place of the one that found has just made, if the
// two are the same but for when they were made.
func (r *run) rebase() (bool, error) {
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
		if next = t.raise(t.limit); t.busy != "" { // first, as an approval would drop finished work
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

// anew is how to have the tasks that are not done start over.
func (t *team) anew() string {
	var done, open []string
	for _, r := range t.lanes {
		if r.landedAt != "" {
			done = append(done, r.task.ID)
		} else {
			open = append(open, r.task.ID)
		}
	}
	s := fmt.Sprintf("run \"draoi approve %[1]s\" and then \"draoi run %[1]s\"", t.g.ID)
	if len(done) > 0 {
		s += ". What is done stays done: " + names(done)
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
		return fmt.Sprintf("run \"draoi run %[1]s\" again first: the work of these tasks is finished, but not on branch draoi/%[1]s yet, and approving now would drop it: %[2]s. After that, raise %[3]s in GOAL.md if the goal needs more", t.g.ID, names(finished), limit)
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
	case r.proven:
		return "waits to join"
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
		s += fmt.Sprintf(". Attempt %d passed its check but did not join. Its work is kept as %s", r.st.Attempt, r.attemptRef(r.st.Attempt))
	}
	if r.st.Attempt > 0 {
		s += ". Its files are in " + name(filepath.Dir(r.s.AttemptDir(r.task.ID, r.st.Attempt)))
	}
	return s
}
