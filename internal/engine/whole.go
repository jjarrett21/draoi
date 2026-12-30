package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// whole is what a run has once for its goal, however many tasks it works on. While they are
// worked on, only out, branch, purse, looks and rec change.
//
// The locks of a run, in the order in which they are taken. A task that has one may take
// only those further down:
//
//  1. team.joining: one join at a time, from reading the tip to moving the branch. Held
//     while checks run. Waiting for it ends with the context.
//  2. The names that tasks list under "uses", shared by all runs on the computer: see hold.
//  3. team.mu: which tasks have joined, together with the tip that has their work.
//  4. branch.mu: the goal branch in git and where Draoi left it. Held while git runs.
//  5. gitx has one for the list of the repo's worktrees, held while git adds or removes one.
//
// Nothing else is locked while one of these is held: purse.mu for time and money, looks.mu
// for what was seen of git's settings, terminal.mu for the output, and recMu for rec and
// team.final. Only recMu can have purse.mu taken under it.
type whole struct {
	limits limits
	repo   gitx.Repo
	s      *store.Store
	build  Builder
	out    *terminal
	branch *branch
	purse  *purse
	// Reads the personal config afresh. An agent can write to that file, so it is
	// used only where it gives the approved agents.
	personal func() (contract.Personal, error)

	// From one copy of the files, verified against the approval.
	g      contract.Goal
	cfg    contract.Config
	files  []file
	agents contract.Setup
	dogma  []byte

	approval store.Approval
	saved    store.Seen       // the approval file as this run loaded it
	atStart  map[string]other // the other goals, before anything ran
	config   contract.Seen    // the personal config, before anything ran
	settings string           // git's settings before anything untrusted ran
	looks    looks
	recMu    sync.Mutex
	rec      store.Record
	recorded bool // where HEAD was is in rec

	warnings []string // of other goals
	headNote string   // that HEAD moved, or ""
	confNote string   // that the personal config changed, or ""
}

// terminal is where a run tells the person how it goes. Several tasks can use it at once.
type terminal struct {
	mu  sync.Mutex
	out io.Writer
}

// say writes whole lines, in one write, so that no other line ends up inside them. What
// agents or files gave has to go through name, names, block or Visible first.
func (t *terminal) say(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if text == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.out.Write([]byte(strings.TrimSuffix(text, "\n") + "\n"))
}

// looks remembers what was last seen of git's settings, which belong to the repo: any
// task's process can change them.
type looks struct {
	mu      sync.Mutex
	running int // tasks with a process that can change them
	changes int // how often a process started or ended
	looked  bool
	err     error // what was seen, if looked
}

func (l *looks) started() { l.process(1) }
func (l *looks) ended()   { l.process(-1) }

func (l *looks) process(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running += n
	l.changes++
	l.looked = false
}

// at returns what look says, or said if no process has been there since. git can take long
// to say, so nothing is locked meanwhile.
func (l *looks) at(look func() error) error {
	l.mu.Lock()
	changes, looked, err := l.changes, l.looked, l.err
	l.mu.Unlock()
	if looked {
		return err
	}
	err = look()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running == 0 && l.changes == changes {
		l.looked, l.err = true, err
	}
	return err
}

// branch is the branch of a goal, as git has it and as Draoi left it. Several tasks can use
// it at once: while one moves it, no other sees it moved in one of the two alone.
type branch struct {
	repo gitx.Repo
	goal string

	mu  sync.Mutex
	tip string // where it is, as far as this run has moved it
}

func (b *branch) ref() string { return "refs/heads/draoi/" + b.goal }

// find takes the branch to be where it is now. Only before anything untrusted has run.
func (b *branch) find() (err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tip, err = b.repo.Resolve(b.ref())
	return err
}

// at is where Draoi left the branch.
func (b *branch) at() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tip
}

// look returns where git has the branch, and where Draoi left it.
func (b *branch) look() (at, tip string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	at, err = b.repo.Resolve(b.ref())
	return at, b.tip, err
}

var errMoved = errors.New("moved during the run")

// stayed fails if something else moved the branch.
func (b *branch) stayed() error {
	at, tip, err := b.look()
	if err == nil && at != tip {
		err = fmt.Errorf("it is now at %s: Draoi did not put it there", at)
	}
	if err != nil {
		return needsApproval{fmt.Errorf("branch draoi/%s %w: it was at %s: %w: look at it, then run \"draoi approve %s\"", b.goal, errMoved, tip, err, b.goal)}
	}
	return nil
}

// move has the branch at commit, unless it is there already. It fails if something else
// moved it.
func (b *branch) move(commit string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tip == commit {
		return nil
	}
	err := b.repo.MoveRef(b.ref(), commit, b.tip)
	if err != nil {
		// git can report a failure for a move that it made.
		if at, e := b.repo.Resolve(b.ref()); e != nil || at != commit {
			return err
		}
	}
	b.tip = commit
	return err
}

// purse is the time and money that a goal has, for all agents that work on it. What a task
// is said to have cost is in its own state.
type purse struct {
	limits limits
	began  time.Time // of this run

	mu       sync.Mutex
	g        contract.Goal // for its goal_minutes and budget_usd
	before   float64       // seconds spent since approval, up to this run
	cost     float64       // dollars that agents said they spent since approval
	reserved float64       // dollars that agents which still run may spend
	holding  int           // how many agents those are
	places   int           // how many can run at once; 0 is 1
	most     int           // the most that places was
	settled  chan struct{} // closed when one of them ends, if something waits for that
}

// waitedOut is the error of a wait for a name that goal_minutes ended.
type waitedOut struct{ why, name string }

func (e waitedOut) Error() string { return e.why }

// waited returns err as a waitedOut, if nothing else went wrong.
func waited(err error) (over waitedOut, ok bool) {
	for {
		if over, ok = err.(waitedOut); ok {
			return over, true
		}
		joined, many := err.(interface{ Unwrap() []error })
		if !many || len(joined.Unwrap()) != 1 {
			return over, false
		}
		err = joined.Unwrap()[0]
	}
}

// hold takes the names that one step of the task uses, for the caller to free as soon as
// the step's processes are gone. The wait for them ends with ctx or the goal's time.
//
// They are taken last: a lane has its place by then, an agent its share of the money, and a
// join team.joining. Whoever has a name waits for nothing but further names, which everybody
// takes in the same order, and for its own step, which has a time limit. So nobody can wait
// for somebody who waits for them, in this run or in another. Setup has none.
func (r *run) hold(ctx context.Context, uses []string) (free func(), err error) {
	timed, cancel := context.WithTimeout(ctx, r.left())
	defer cancel()
	who := "task " + r.task.ID
	if r.isFinal() {
		who = "the last checks"
	}
	free, err = store.Use(timed, uses, waits(r.say, who))
	if taken := (store.Taken{}); errors.As(err, &taken) && ctx.Err() == nil {
		err = waitedOut{fmt.Sprintf("the time limit goal_minutes (%s) was reached while %s waited for %s", r.limits.goal(r.g), who, name(taken.Name)), taken.Name}
	}
	return free, err
}

// waits says that who waits for a name.
func waits(say func(format string, args ...any), who string) func(string) {
	return func(use string) {
		say("Waiting for %s for %s: another task on this computer uses it", name(use), who)
	}
}

// everyUse is the names of all tasks, which a step has that looks at the whole goal.
func everyUse(g contract.Goal) []string {
	var uses []string
	for _, t := range g.Tasks {
		uses = append(uses, t.Uses...)
	}
	slices.Sort(uses)
	return slices.Compact(uses)
}

// left is the time that the goal has left.
func (w *whole) left() time.Duration {
	return w.limits.goal(w.g) - time.Duration(w.purse.elapsed()*float64(time.Second))
}

// newPurse is the purse of g for a run that begins now.
func newPurse(l limits, g contract.Goal) *purse {
	return &purse{limits: l, began: time.Now(), g: g}
}

// earlier says what was spent since approval before this run.
func (p *purse) earlier(seconds, cost float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.before, p.cost = seconds, cost
}

// bound has the limits of g apply.
func (p *purse) bound(g contract.Goal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.g = g
}

// elapsed is the seconds spent since approval.
func (p *purse) elapsed() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.before + time.Since(p.began).Seconds()
}

// total is what was spent since approval.
func (p *purse) total() (seconds, cost float64) {
	seconds = p.elapsed()
	p.mu.Lock()
	defer p.mu.Unlock()
	return seconds, p.cost
}

// spent names the limit of GOAL.md that is reached, if one is, and says why. Money that is
// only reserved is not spent.
func (p *purse) spent() (limit, why string) {
	elapsed := p.elapsed()
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case elapsed >= p.limits.goal(p.g).Seconds():
		return "goal_minutes", fmt.Sprintf("the time limit goal_minutes (%s) was reached", p.limits.goal(p.g))
	case p.g.BudgetUSD > 0 && p.cost >= p.g.BudgetUSD:
		return "budget_usd", fmt.Sprintf("the money limit budget_usd ($%.2f) was reached", p.g.BudgetUSD)
	}
	return "", ""
}

// gone reports whether all the money is spent. Shares are fractions, so what they add up to
// can be a little less.
func (p *purse) gone() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.g.BudgetUSD > 0 && p.g.BudgetUSD-p.cost < 1e-6
}

// share says how many agents can run at once from here on.
func (p *purse) share(places int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.places, p.most = places, max(p.most, places)
}

// claim is reserve for an agent that waits, no longer than ctx, while others hold money and
// too little is free. part is that the goal has more than the share, so that an agent which
// uses it up has not used up the goal's.
func (p *purse) claim(ctx context.Context) (share float64, part, ok bool, err error) {
	for {
		p.mu.Lock()
		share, ok = p.take()
		part = share < p.g.BudgetUSD-p.cost
		gone := p.holding == 0 || p.cost >= p.g.BudgetUSD
		if p.settled == nil {
			p.settled = make(chan struct{})
		}
		settled := p.settled
		p.mu.Unlock()
		if ok || gone {
			return share, part, ok, nil
		}
		select {
		case <-settled:
		case <-ctx.Done():
			return 0, false, false, ctx.Err()
		}
	}
}

// reserve sets aside what one agent may spend until settle: an equal share for each place
// that is free of what is left, so all of it if there is one place. 0 with ok is no limit.
// Without ok nothing is left, or others hold it or nearly all, and the agent may not start.
func (p *purse) reserve() (share float64, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.take()
}

// take is reserve for one that has the lock.
func (p *purse) take() (share float64, ok bool) {
	if p.g.BudgetUSD <= 0 {
		return 0, true
	}
	free := p.g.BudgetUSD - p.cost - p.reserved
	// What others left over is too little to work with: they may still give back more.
	least := p.g.BudgetUSD / float64(max(p.most, 1)) / 4
	if free <= 0 || free < least && p.holding > 0 {
		return 0, false
	}
	// Nor is a share smaller than that, unless it is all there is.
	share = max(free/float64(max(p.places-p.holding, 1)), min(free, least))
	p.reserved += share
	p.holding++
	return share, true
}

// settle gives back the share of an agent that ended, and counts what it said it cost, also
// if that is more than its share. One that did not say, as when it was killed, counts as
// nothing: its task's state has that the cost is not known.
func (p *purse) settle(share float64, res agent.Result) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if share > 0 {
		if p.holding--; p.holding == 0 {
			p.reserved = 0 // no rest from rounding
		} else {
			p.reserved -= share
		}
	}
	if p.settled != nil {
		close(p.settled)
		p.settled = nil
	}
	if res.CostKnown {
		p.cost += res.CostUSD
	}
}
