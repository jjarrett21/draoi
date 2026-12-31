package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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

	// What the agents of lanes run under. A limit ends it, with the limit's name as the cause,
	// but not the checks and joins of other lanes.
	forAgents context.Context

	mu     sync.Mutex
	joined store.Joined // List: the tasks whose work the tip has

	doubt      bool     // of mark: the last run was killed, so the next believes no review: see disbelieve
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
	t.doubt = t.killed()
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
	return r.g.ReviewOff || !r.team.doubt && i >= 0 && r.reviews.List[i].ContractHash == r.taskEv.ContractHash
}

// unjudged reports whether the last attempt is work that an approval kept, and that has not
// passed its check since.
func (r *run) unjudged() bool {
	return r.st.Kept != "" && r.landedAt == "" && !r.proven && r.commits[r.st.Attempt] == r.st.Kept
}

// keepable reports whether the next approval keeps the work of the last attempt if only limits
// change: see finishedPart.
func (r *run) keepable() bool {
	return (r.proven || r.unjudged()) && r.landedAt == "" && !r.isFinal() && r.st.Status == store.Verifying && r.st.Base != "" &&
		(r.st.OverLimit || r.reached(r.team.final.st) != "") && len(against(r.reviews, r.st.Attempt)) == 0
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
// can start. What ends the run stops all lanes, but a limit only their agents. It returns the
// first cause.
func (t *team) work(ctx context.Context) (Outcome, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	forAgents, stopAgents := context.WithCancelCause(ctx)
	defer stopAgents(nil)
	t.forAgents = forAgents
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
	// Work that an approval kept comes next: it may need no builder.
	rank := func(r *run) int {
		switch {
		case r.proven:
			return 0
		case r.unjudged():
			return 1
		}
		return 2
	}
	turn := slices.Clone(t.lanes)
	slices.SortStableFunc(turn, func(a, b *run) int {
		return rank(a) - rank(b)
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
			stopAgents(errors.New(e.r.limit))
		case first == nil:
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
