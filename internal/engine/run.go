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

// attemptLimit is a variable so that tests need not wait whole minutes.
var attemptLimit = func(g contract.Goal) time.Duration { return g.AttemptTimeout }

// checkLimit is a variable for the same reason.
var checkLimit = func(g contract.Goal) time.Duration { return g.CheckTimeout }

// goalLimit is a variable for the same reason.
var goalLimit = func(g contract.Goal) time.Duration { return g.GoalTimeout }

// Builder makes an approved agent ready to run; agent.New is one.
type Builder func(contract.Agent) (agent.Agent, error)

// run is one Run. What it holds in memory is the truth: an agent can write to
// the user's .draoi, so nothing saved there is read back once one has run.
type run struct {
	repo  gitx.Repo
	s     *store.Store
	build Builder
	agent agent.Agent
	out   io.Writer
	// Reads the personal config afresh. An agent can write to that file, so it is
	// used only where it gives the approved agents.
	personal func() (contract.Personal, error)

	// From one copy of the files, verified against the approval.
	g     contract.Goal
	cfg   contract.Config
	entry contract.Agent // the config of agent
	task  contract.Task
	dogma []byte

	approval store.Approval
	saved    store.Seen       // the approval file as this run loaded it
	atStart  map[string]other // the other goals, before anything ran
	config   contract.Seen    // the personal config, before anything ran
	warnings []string
	ran      bool   // setup, an agent or a check may have run
	ref      string // the goal branch
	tip      string // where the goal branch is, as far as this run has moved it
	st       store.TaskState
	rec      store.Record
	settings string // git's settings before anything untrusted ran
	looked   bool   // lookErr is what unchanged found since the last process
	lookErr  error
	start    time.Time
	before   float64 // seconds spent before this run

	moved    bool   // the goal branch holds passing work: the task is not pending again
	proven   bool   // an attempt's commit passed every gate: the task is not pending again
	held     bool   // the goal branch holds work that passed the task check
	judging  bool   // a resume is judging an attempt that approving would drop
	dir      string // the current attempt's worktree
	limit    string // the GOAL.md limit that ended the run
	recorded bool   // where HEAD was is in rec
	headNote string // that HEAD moved, or ""
	confNote string // that the personal config changed, or ""
	note     string // what an earlier run left that the report should mention

	checks []checked
	tries  []tried
	why    string // what blocked the goal, or which limit was reached
}

// Run loops a on the approved task of goalID until its check passes on a commit
// that the goal branch is then moved to, and the goal check passes there too.
// An outcome is returned only with a nil error. personal reads the person's own
// config. build is given the approved agent, so that it cannot differ from that.
func Run(ctx context.Context, root, goalID string, personal func() (contract.Personal, error), build Builder, out io.Writer) (Outcome, error) {
	repo, err := gitx.Find(root)
	if err != nil {
		return "", err
	}
	// Validates goalID before it is used in a path. What it reads is not yet
	// verified: do adopts the contract.
	g, cfg, err := contract.Load(repo.Root, goalID)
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

	r := &run{repo: repo, s: s, build: build, personal: personal, out: out, g: g, cfg: cfg, task: g.Tasks[0], ref: "refs/heads/draoi/" + goalID, start: time.Now()}
	// An old report must not outlive a run that dies before writing its own.
	if err := os.Remove(s.ReportPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	outcome, err := r.do(ctx)
	// An interrupt also reaches git, so the cancel explains whatever git said.
	if cerr := ctx.Err(); err != nil && cerr != nil && !errors.Is(err, cerr) {
		err = errors.Join(cerr, err)
	}
	if err != nil {
		outcome = ""
	}
	if rerr := r.report(outcome, err); rerr != nil {
		return "", errors.Join(err, fmt.Errorf("write the report: %w", rerr))
	}
	if r.g.BudgetUSD > 0 && unpriced(r.st) {
		fmt.Fprintf(out, "warning: budget_usd is set%s\n", unenforced)
	}
	if err == nil {
		fmt.Fprintf(out, "Outcome: %s\n", outcome)
	}
	if errors.Is(err, context.Canceled) && !errors.Is(err, ErrVoided) {
		fmt.Fprintf(out, "Interrupted: \"draoi run %s\" continues it\n", goalID)
	}
	fmt.Fprintf(out, "Report: %s\n", name(s.ReportPath()))
	return outcome, err
}

func (r *run) do(ctx context.Context) (Outcome, error) {
	outcome, err := r.proceed(ctx)
	// The fingerprint stays saved while a process may be left, or the settings
	// are not what they were: the next run then refuses them.
	if r.st.Settings != "" && r.st.Settings == r.settings && r.st.PID == 0 && r.st.LeftPID == 0 && r.unchanged() == nil {
		r.st.Settings = ""
		if serr := r.save(); serr != nil {
			err = errors.Join(err, serr)
		}
	}
	// Last, so that every way out of the run goes through it.
	if r.ran {
		if !errors.Is(err, ErrVoided) {
			if ok, stopped := r.intact(); !ok {
				outcome, err = "", r.void(err)
			} else if stopped != nil {
				outcome, err = "", errors.Join(err, stopped)
			}
		}
		// Only now that the approval is gone: git can be made to wait.
		if errors.Is(err, ErrVoided) && !errors.Is(err, errMoved) {
			if stray := r.stayed(); !gitx.Interrupted(stray) {
				err = errors.Join(err, stray)
			}
		}
		if r.confNote = configNote(r.config, "this run"); r.confNote != "" {
			fmt.Fprintf(r.out, "warning: %s", r.confNote)
		}
		r.warnOthers(ctx) // after the approval is safe: looking at other goals can be slow
	}
	if r.recorded {
		if r.headNote = headNote(r.repo, r.g, r.cfg, noted(r.rec, r.repo.Root)); r.headNote == "" {
			note(r.rec, r.repo.Root, headAt{})
		} else {
			fmt.Fprintf(r.out, "warning: %s", r.headNote)
		}
		// From memory, after every process: an agent can write to the saved record.
		if serr := r.save(); serr != nil {
			outcome, err = "", errors.Join(err, serr)
		}
	}
	return outcome, err
}

// intact reports whether the goal branch is where this run left it and the
// approval file is what it loaded. What cannot be read is not intact, except that
// stopped is set if only an interrupt kept git from reading the branch.
func (r *run) intact() (ok bool, stopped error) {
	at, err := r.repo.Resolve(r.ref)
	if gitx.Interrupted(err) {
		stopped = err
	}
	return (stopped != nil || err == nil && at == r.tip) && r.s.SeeApproval().Same(r.saved), stopped
}

// void removes the approval, which can no longer be trusted, and returns cause
// with the reason added.
func (r *run) void(cause error) error { return void(r.s, r.g.ID, cause) }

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
	r.before = r.st.ElapsedSec
	// Saved by an earlier run that was stopped or left a process behind.
	unfinished := r.st.Settings != ""
	// First, so that nothing left from a killed run is still writing.
	if err := stopLeftover(&r.st, r.out); err != nil {
		return "", err
	}
	if r.rec, err = r.s.LoadRecord(); err != nil {
		return "", err
	}
	if err := r.repo.PruneWorktrees(); err != nil {
		return "", fmt.Errorf("%w: remove stale worktrees: %w", gate.ErrEnvironment, err)
	}
	if r.atStart = r.others(ctx, nil); r.atStart == nil {
		return "", ctx.Err()
	}
	p, _ := r.personal() // what is wrong with it is said below
	r.config = p.See()
	if r.approval, err = r.s.LoadApproval(); err != nil {
		if errors.Is(err, store.ErrNotApproved) { // say now what approving would find
			if _, _, rerr := r.resolved(r.cfg); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
		return "", err
	}
	if r.saved = r.s.SeeApproval(); r.saved.Err != nil {
		return "", r.saved.Err
	}
	g, cfg, dogma, err := r.verified()
	if err != nil {
		return "", err
	}
	r.g, r.cfg, r.task, r.dogma = g, cfg, g.Tasks[0], dogma
	setup, err := r.approved(r.cfg)
	if err != nil {
		return "", err
	}
	r.entry = setup.Build
	fmt.Fprint(r.out, unset(r.cfg, r.entry))
	again := fmt.Sprintf("run \"draoi approve %s\"", r.g.ID)
	if r.tip, err = r.repo.Resolve(r.ref); err != nil {
		return "", needsApproval{fmt.Errorf("branch draoi/%s: %w: %s", r.g.ID, err, again)}
	}
	if r.settings, err = r.repo.SettingsFingerprint(); err != nil {
		return "", err
	}
	// Before anything is checked out: an earlier run's agent may have set them.
	if r.st.Settings != "" && r.st.Settings != r.settings {
		return "", fmt.Errorf("%w: git settings are not what they were when an earlier run started: look at %s; put them back, or if you want them as they are, %s", gate.ErrEnvironment, settingsFiles, again)
	}

	if r.st.Status == store.Blocked {
		r.why = r.st.Reason
		return Blocked, nil
	}
	// Saved before any process starts, so that a kill cannot lose them. What an
	// earlier run left stands until an approval.
	r.st.Settings = r.settings
	if noted(r.rec, r.repo.Root) == (headAt{}) {
		at, err := seeHead(r.repo)
		if err != nil {
			return "", err
		}
		note(r.rec, r.repo.Root, at)
	}
	r.recorded = true
	if err := r.save(); err != nil {
		return "", err
	}
	if r.st.Baseline && (r.st.Status == store.Running || r.st.Status == store.Verifying) {
		// Not an attempt: there is nothing to judge, and it runs again if needed.
		r.note = "The baseline check of an earlier run was interrupted."
		fmt.Fprintln(r.out, r.note)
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
		if err != nil || ev.Kind != "task" || !ev.Proves(r.tip, r.approval.Hash) {
			return refuse(errors.Join(fmt.Errorf("task %s is marked done, but its saved evidence does not prove branch draoi/%s: %s", r.task.ID, r.g.ID, again), err))
		}
		if why, _, err := r.inScope(r.tip); err != nil {
			return "", err
		} else if why != "" {
			return refuse(fmt.Errorf("branch draoi/%s holds work the task may not do: %s\n%s", r.g.ID, why, again))
		}
		r.moved = true
		if err := r.recheck(ctx); err != nil {
			return "", err
		}
		return r.finish(ctx)
	}

	if r.tip != r.approval.BaseCommit {
		why := needsApproval{fmt.Errorf("branch draoi/%s is not at the approved commit %s: Draoi did not put it there: %s", r.g.ID, r.approval.BaseCommit, again)}
		if unfinished { // stopped in its baseline check, or left a process
			return "", r.void(why)
		}
		return "", why
	}
	if err := agent.Installed(r.entry); err != nil {
		return "", err
	}
	if r.agent, err = r.build(r.entry); err != nil {
		return "", err
	}
	// MoveRef would refuse too, but only after the work is done.
	if at, err := r.repo.CheckedOut(r.ref); err != nil {
		return "", err
	} else if at != "" {
		return "", fmt.Errorf("branch draoi/%s is checked out in %s: switch that folder to another branch", r.g.ID, name(at))
	}
	outcome, err := r.work(ctx)
	if err != nil && !r.moved && !r.proven {
		// Nothing is counted against the task for a run that stopped. A PID is
		// still recorded only if its processes may be alive.
		r.st.Status, r.st.Baseline = store.Pending, false
		err = errors.Join(err, r.save())
	}
	return outcome, err
}

// work runs attempts until one decides the outcome.
func (r *run) work(ctx context.Context) (Outcome, error) {
	if r.st.Counted == 0 {
		if limit, why := r.spent(); limit != "" {
			return r.outOf(limit, why)
		}
		if err := r.baseline(ctx); err != nil {
			return "", err
		}
	}
	for {
		if outcome, err := r.attempt(ctx); outcome != "" || err != nil {
			return outcome, err
		}
	}
}

// verified takes one private copy of the goal's files, parses and hashes that
// copy, and requires it to be what was approved.
func (r *run) verified() (contract.Goal, contract.Config, []byte, error) {
	var g contract.Goal
	var cfg contract.Config
	var hash string
	var dogma []byte
	files, err := readContract(r.repo.Root, r.g)
	if err == nil {
		g, cfg, hash, err = parse(files, r.g.ID)
	}
	if err == nil && hash == r.approval.Hash {
		for _, f := range files {
			if f.path == ".draoi/DOGMA.md" {
				dogma = f.data
			}
		}
		return g, cfg, dogma, nil
	}
	err = errors.Join(fmt.Errorf("the goal's files changed since approval: run \"draoi approve %s\"", r.g.ID), err)
	return g, cfg, nil, needsApproval{err}
}

func (r *run) resolved(cfg contract.Config) (contract.Setup, string, error) {
	p, err := r.personal()
	if err != nil {
		return contract.Setup{}, "", err
	}
	return resolve(cfg, p)
}

// approved returns the agents of cfg and the personal config, and requires them to
// be those that were approved.
func (r *run) approved(cfg contract.Config) (contract.Setup, error) {
	setup, hash, err := r.resolved(cfg)
	if err != nil || hash != r.approval.Setup {
		err = errors.Join(fmt.Errorf("the agents changed since approval: run \"draoi approve %s\"", r.g.ID), err)
		return contract.Setup{}, needsApproval{err}
	}
	return setup, nil
}

// unedited requires the checkout and the personal config to still hold what was
// approved. Nothing read here is adopted.
func (r *run) unedited() error {
	_, _, _, err := r.verified()
	if err == nil {
		_, err = r.approved(r.cfg)
	}
	return err
}

func (r *run) baseline(ctx context.Context) error {
	log, err := os.CreateTemp("", "draoi-baseline-*")
	if err != nil {
		return err
	}
	defer os.Remove(log.Name())
	defer func() { log.Close() }() // it can be replaced
	// Recorded, so that a kill here is not taken for an interrupted attempt. The
	// next save after the check, whoever makes it, clears it.
	r.st.Baseline = true
	ev, checkErr := r.check(ctx, "baseline", r.task.Check, r.tip, &log)
	r.st.Baseline = false
	output, err := io.ReadAll(io.NewSectionReader(log, 0, math.MaxInt64))
	if err == nil {
		err = replace(r.s.BaselineLog(r.task.ID), string(output))
	}
	if checkErr != nil || err != nil {
		return errors.Join(checkErr, err)
	}
	r.checks = append(r.checks, checked{"baseline", ev, r.s.BaselineLog(r.task.ID)})
	if ev.ContractHash != r.approval.Hash {
		return needsApproval{fmt.Errorf("branch draoi/%s does not hold the approved files: run \"draoi approve %s\"", r.g.ID, r.g.ID)}
	}
	if err := gate.Baseline(ev, string(output), r.task); err != nil {
		return needsApproval{fmt.Errorf("%w; no agent was started", err)}
	}
	return nil
}

func (r *run) attemptRef(n int) string {
	return "refs/draoi/" + r.g.ID + "/" + r.task.ID + "/" + strconv.Itoa(n)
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
	if limit, why := r.spent(); limit != "" {
		return r.outOf(limit, why)
	}
	var budget float64 // 0 = no limit
	if r.g.BudgetUSD > 0 {
		budget = r.g.BudgetUSD - r.st.CostUSD
	}
	// A number with a ref is used, even if the saved state has forgotten it.
	n := r.st.Attempt + 1
	for ; ; n++ {
		_, err := r.repo.Resolve(r.attemptRef(n))
		if errors.Is(err, gitx.ErrNoRef) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	r.st.Attempt, r.st.Status = n, store.Running
	if err := r.save(); err != nil {
		return "", err
	}
	r.tries = append(r.tries, tried{n: n, result: "stopped"})
	fmt.Fprintf(r.out, "Attempt %d\n", n)

	start := r.tip
	// Only a counted attempt's commit: a stopped one may not even set up.
	if r.st.LastCounted > 0 && !r.st.RestartClean {
		commit, err := r.repo.Resolve(r.attemptRef(r.st.LastCounted))
		switch {
		case err == nil:
			start = commit
		case !errors.Is(err, gitx.ErrNoRef): // a lost ref leaves the goal branch
			return "", err
		}
	}
	dir, remove, err := r.repo.AddWorktree(start)
	if err != nil {
		return "", fmt.Errorf("%w: add the attempt worktree: %w", gate.ErrEnvironment, err)
	}
	defer func() {
		if err := remove(); err != nil {
			fmt.Fprintf(r.out, "warning: could not remove the attempt worktree: %s\n", name(err.Error()))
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
		if start != r.tip && errors.Is(err, gate.ErrEnvironment) {
			r.st.RestartClean = true
		}
		return "", err
	}
	text := work{dogma: r.dogma, task: r.task, failure: r.st.LastFailure}.prompt()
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

	watched, onStart, onEnd, done := r.watch(ctx, store.Running)
	limit := attemptLimit(r.g)
	left := goalLimit(r.g) - time.Duration(r.elapsed()*float64(time.Second))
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
	res, agentErr := r.agent.Run(timed, agent.Request{
		Dir: dir, Prompt: text, Attempt: n, Env: proc.Env(slices.Concat(r.cfg.Env, r.entry.Env)),
		BudgetUSD: budget, Log: log, OnStart: started, OnEnd: onEnd,
	})
	timedOut := errors.Is(agentErr, context.DeadlineExceeded)
	if res.CostKnown {
		r.st.CostUSD += res.CostUSD
		r.st.CostKnown, r.st.Uncosted = true, uncosted
	} else if agentErr == nil { // one that did not finish says nothing of its cost
		r.st.Unpriced = true
	}
	if err := done(agentErr); err != nil {
		return "", errors.Join(err, r.unchanged())
	}
	// Before any other git call, which the agent's settings could steer.
	if err := r.unchanged(); err != nil {
		return "", errors.Join(err, ctx.Err())
	}
	if err := r.stayed(); err != nil {
		return "", err
	}
	switch {
	case errors.Is(agentErr, proc.ErrSurvivors):
		return "", errors.Join(ctx.Err(), agentErr)
	case ctx.Err() != nil: // before the attempt's own deadline, which looks alike
		return "", ctx.Err()
	case errors.Is(agentErr, agent.ErrBudget):
		return r.outOf("budget_usd", "the agent reached the money limit budget_usd")
	case timedOut && goalCut:
		return r.outOf("goal_minutes", fmt.Sprintf("the time limit goal_minutes (%s) cut attempt %d short, which is not counted", goalLimit(r.g), n))
	case agentErr != nil && !timedOut:
		return "", agentErr
	}

	commit, err := r.repo.CommitAll(dir, start, fmt.Sprintf("draoi: goal %s task %s attempt %d", r.g.ID, r.task.ID, n))
	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}
	if err != nil {
		return r.fail("the work could not be committed: "+err.Error(), nil, "", true, false)
	}
	if err := r.repo.MoveRef(r.attemptRef(n), commit, ""); err != nil {
		return "", err
	}
	tree, err := r.repo.Tree(commit)
	if err != nil {
		return "", err
	}
	if ok, err := r.repo.Descends(commit, r.tip); err != nil {
		return "", err
	} else if !ok {
		return r.fail("the attempt's commit does not descend from the goal branch: history was rewritten", nil, tree, true, false)
	}
	if timedOut {
		return r.fail(fmt.Sprintf("the agent timed out after %s", limit), nil, tree, false, true)
	}
	r.st.Status = store.Verifying
	if err := r.save(); err != nil {
		return "", err
	}

	changed, err := r.repo.ChangedFiles(r.tip, commit)
	if err != nil {
		return "", err
	}
	if len(changed) == 0 {
		return r.fail("no changes", nil, tree, false, false)
	}
	if err := gate.Scope(changed, r.g, r.task, r.cfg); err != nil {
		return r.fail(err.Error(), nil, tree, true, false)
	}
	checkLog := filepath.Join(files, "check.log")
	cl, err := create(checkLog)
	if err != nil {
		return "", err
	}
	defer func() { cl.Close() }() // it can be replaced
	ev, checkErr := r.check(ctx, "task", r.task.Check, commit, &cl)
	// The check runs the agent's code.
	if err := r.unchanged(); err != nil {
		return "", errors.Join(err, checkErr)
	}
	if err := r.stayed(); err != nil {
		return "", errors.Join(err, checkErr)
	}
	if errors.Is(checkErr, gate.ErrCheckout) && !errors.Is(checkErr, gate.ErrEnvironment) {
		return r.fail(checkErr.Error(), nil, tree, true, false)
	}
	if checkErr != nil {
		return "", checkErr
	}
	r.checks = append(r.checks, checked{"task check", ev, checkLog})
	if err := r.s.SaveEvidence(r.task.ID, n, ev); err != nil {
		return "", err
	}
	if !ev.Proves(commit, r.approval.Hash) {
		return r.fail("the check "+describe(ev, r.approval.Hash), cl, tree, false, false)
	}

	return r.accept(ctx, commit)
}

// spent names the limit of GOAL.md that is reached, if one is, and says why.
func (r *run) spent() (limit, why string) {
	switch {
	case r.elapsed() >= goalLimit(r.g).Seconds():
		return "goal_minutes", fmt.Sprintf("the time limit goal_minutes (%s) was reached", goalLimit(r.g))
	case r.g.BudgetUSD > 0 && r.st.CostUSD >= r.g.BudgetUSD:
		return "budget_usd", fmt.Sprintf("the money limit budget_usd ($%.2f) was reached", r.g.BudgetUSD)
	}
	return "", ""
}

// outOf ends the run because a limit of GOAL.md is reached.
func (r *run) outOf(limit, why string) (Outcome, error) {
	r.limit, r.why = limit, why
	r.st.Status = store.Pending
	fmt.Fprintln(r.out, why)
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
	ev, checkErr := r.check(ctx, "task", r.task.Check, r.tip, &log)
	if err := errors.Join(r.unchanged(), checkErr); err != nil {
		// Running again only helps with a problem outside the branch.
		if errors.Is(err, gate.ErrCheckout) && !errors.Is(err, gate.ErrEnvironment) {
			return needsApproval{err}
		}
		return err
	}
	if err := r.stayed(); err != nil {
		return err
	}
	r.checks = append(r.checks, checked{"task check", ev, path})
	if !ev.Proves(r.tip, r.approval.Hash) {
		return needsApproval{fmt.Errorf("branch draoi/%s no longer passes: the task check %s", r.g.ID, describe(ev, r.approval.Hash))}
	}
	return nil
}

// finish runs the goal check on the goal branch, which holds the task's work.
func (r *run) finish(ctx context.Context) (Outcome, error) {
	r.held = true
	path := filepath.Join(filepath.Dir(r.s.ReportPath()), "goal.log")
	log, err := create(path)
	if err != nil {
		return "", err
	}
	defer func() { log.Close() }() // it can be replaced
	ev, checkErr := r.check(ctx, "goal", r.g.Check, r.tip, &log)
	// The goal check can have changed the settings before anything is believed.
	changed := r.unchanged()
	// The task stays done, however the goal check went.
	r.st.Status = store.Accepted
	if err := errors.Join(changed, r.save(), checkErr); err != nil {
		return "", err
	}
	if err := r.stayed(); err != nil {
		return "", err
	}
	r.checks = append(r.checks, checked{"goal check", ev, path})
	if err := r.s.SaveGoalEvidence(ev); err != nil {
		return "", err
	}
	if !ev.Proves(r.tip, r.approval.Hash) {
		output, err := tail(log)
		if err != nil {
			return "", err
		}
		r.why = "the goal check " + describe(ev, r.approval.Hash) + "\n" + output
		return Blocked, nil
	}
	return Accepted, nil
}

// fail counts a failed attempt, and blocks the task when the attempts are used
// up or two in a row got nowhere. log is the failed check's, or nil. Timeouts
// all read alike, so only their trees are compared.
func (r *run) fail(reason string, log *os.File, tree string, clean, timedOut bool) (Outcome, error) {
	reason = Visible(reason)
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
	same := r.st.Counted > 0 && (tree != "" && tree == r.st.LastTree || sum != "" && sum == r.st.LastFailureHash)
	reason = head(reason)
	text := reason
	if output != "" {
		text += "\n" + output
	}
	r.tries[len(r.tries)-1] = tried{r.st.Attempt, "failed", reason}
	r.st.Counted++
	r.st.Status, r.st.Reason = store.Pending, reason
	r.st.LastFailure, r.st.LastFailureHash, r.st.LastTree = text, sum, tree
	r.st.RestartClean, r.st.LastCounted = clean, r.st.Attempt
	if clean {
		r.st.LastCounted = 0
	}
	var outcome Outcome
	if same || r.st.Counted >= r.g.Attempts {
		outcome, r.st.Status = Blocked, store.Blocked
		if same {
			r.st.Reason = "two attempts in a row got nowhere: " + reason
		}
		r.why = r.st.Reason
	}
	fmt.Fprintf(r.out, "Attempt %d failed\n", r.st.Attempt)
	return outcome, r.save()
}

func (r *run) elapsed() float64 { return r.before + time.Since(r.start).Seconds() }

func (r *run) save() error {
	r.st.ElapsedSec = r.elapsed()
	return errors.Join(r.s.SaveTask(r.task.ID, r.st), r.s.SaveRecord(r.rec))
}

// watch records, as status, each process that starts under the returned context.
// If that cannot be saved the context ends, which stops the process. onEnd voids
// an approval that the process changed, before anything that could wait on what
// it left, and ends the context. done takes what running it returned, and reports
// a failure to save or a voided approval.
func (r *run) watch(ctx context.Context, status store.Status) (_ context.Context, onStart func(int), onEnd func(), done func(error) error) {
	r.ran, r.looked = true, false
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
	timed, cancel := context.WithTimeout(watched, checkLimit(r.g))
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

// check runs gate.Check, recording its processes. Finished work stays accepted
// while it runs, so that a kill cannot leave it stuck. A failure to save them is the
// error, whatever the check did.
func (r *run) check(ctx context.Context, kind, command, commit string, log **os.File) (store.Evidence, error) {
	status := store.Verifying
	if r.st.Status == store.Accepted {
		status = store.Accepted
	}
	watched, onStart, onEnd, done := r.watch(ctx, status)
	ev, err := gate.Check(watched, r.repo, r.g, r.cfg, gate.CheckSpec{
		Kind: kind, Command: command, Commit: commit, Timeout: checkLimit(r.g), Log: log, OnStart: onStart, OnEnd: onEnd,
	})
	if serr := done(err); serr != nil {
		return store.Evidence{}, serr
	}
	return ev, err
}

// settingsFiles is where SettingsFingerprint looks.
const settingsFiles = ".git/config, .git/config.worktree, .git/info/attributes, .git/info/exclude and the files that core.attributesFile and core.excludesFile name"

// unchanged fails if git's settings are not what they were when the run began.
// They are read once after each process: git can take long to say.
func (r *run) unchanged() error {
	if r.looked {
		return r.lookErr
	}
	now, err := r.repo.SettingsFingerprint()
	if err == nil && now != r.settings {
		err = fmt.Errorf("%w: git settings changed during the run: look at %s", gate.ErrEnvironment, settingsFiles)
	}
	r.looked, r.lookErr = true, err
	return err
}

var errMoved = errors.New("moved during the run")

// stayed fails if something else moved the goal branch.
func (r *run) stayed() error {
	at, err := r.repo.Resolve(r.ref)
	if err == nil && at != r.tip {
		err = fmt.Errorf("it is now at %s: Draoi did not put it there", at)
	}
	if err != nil {
		return needsApproval{fmt.Errorf("branch draoi/%s %w: it was at %s: %w: look at it, then run \"draoi approve %s\"", r.g.ID, errMoved, r.tip, err, r.g.ID)}
	}
	return nil
}
