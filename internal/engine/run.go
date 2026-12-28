package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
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

// run is one Run. What it holds in memory is the truth: an agent can write to
// the user's .draoi, so nothing saved there is read back once one has run.
type run struct {
	repo  gitx.Repo
	s     *store.Store
	agent agent.Agent
	out   io.Writer

	g        contract.Goal
	cfg      contract.Config
	task     contract.Task
	approval store.Approval
	ref      string // the goal branch
	tip      string // where the goal branch is, as far as this run has moved it
	st       store.TaskState
	settings string // git's settings before anything untrusted ran
	start    time.Time
	before   float64 // seconds spent before this run

	moved bool   // the goal branch holds passing work: the task is not pending again
	prev  string // the last attempt's commit
	cache string // the folder that holds the worktrees

	checks []checked
	tries  []tried
	why    string // what a blocked goal check said
}

// Run loops a on the approved task of goalID until its check passes on a commit
// that the goal branch is then moved to, and the goal check passes there too.
// An outcome is returned only with a nil error.
func Run(ctx context.Context, root, goalID string, a agent.Agent, out io.Writer) (Outcome, error) {
	repo, err := gitx.Find(root)
	if err != nil {
		return "", err
	}
	// Validates goalID before it is used in a path.
	g, cfg, err := contract.Load(repo.Root, goalID)
	if err != nil {
		return "", err
	}
	s := store.Open(repo.Root, goalID)
	unlock, err := s.Lock()
	if err != nil {
		return "", err
	}
	defer unlock()

	r := &run{repo: repo, s: s, agent: a, out: out, g: g, cfg: cfg, task: g.Tasks[0], ref: "refs/heads/draoi/" + goalID, start: time.Now()}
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
	if err == nil {
		fmt.Fprintf(out, "Outcome: %s\n", outcome)
	}
	fmt.Fprintf(out, "Report: %s\n", name(s.ReportPath()))
	return outcome, err
}

func (r *run) do(ctx context.Context) (Outcome, error) {
	var err error
	if r.approval, err = r.s.LoadApproval(); err != nil {
		return "", err
	}
	if err := r.reload(); err != nil {
		return "", err
	}
	again := fmt.Sprintf("run \"draoi approve %s\"", r.g.ID)
	if r.tip, err = r.repo.Resolve(r.ref); err != nil {
		return "", fmt.Errorf("branch draoi/%s: %w: %s", r.g.ID, err, again)
	}
	if r.st, err = r.s.LoadTask(r.task.ID); err != nil {
		return "", err
	}
	r.before = r.st.ElapsedSec
	if r.settings, err = r.repo.SettingsFingerprint(); err != nil {
		return "", err
	}

	switch r.st.Status {
	case store.Blocked:
		r.why = r.st.Reason
		return Blocked, nil
	case store.Running, store.Verifying:
		return "", fmt.Errorf("the last run was interrupted during attempt %d (process %d): %s to start over", r.st.Attempt, r.st.PID, again)
	case store.Accepted:
		ev, err := r.s.LoadEvidence(r.task.ID, r.st.Attempt)
		if err != nil || ev.Kind != "task" || !ev.Proves(r.tip, r.approval.Hash) {
			return "", errors.Join(fmt.Errorf("task %s is marked done, but its saved evidence does not prove branch draoi/%s: %s", r.task.ID, r.g.ID, again), err)
		}
		// Re-approval keeps no log: an attempt's is of the attempt's commit.
		var log string
		if c, err := r.repo.Resolve(r.attemptRef(r.st.Attempt)); err == nil && c == r.tip {
			log = filepath.Join(r.s.AttemptDir(r.task.ID, r.st.Attempt), "check.log")
		}
		r.checks = append(r.checks, checked{"task check (saved)", ev, log})
		r.moved = true
		return r.finish(ctx)
	}

	if r.tip != r.approval.BaseCommit {
		return "", fmt.Errorf("branch draoi/%s is not at the approved commit %s: %s", r.g.ID, r.approval.BaseCommit, again)
	}
	// MoveRef would refuse too, but only after the work is done.
	if at, err := r.repo.CheckedOut(r.ref); err != nil {
		return "", err
	} else if at != "" {
		return "", fmt.Errorf("branch draoi/%s is checked out in %s: switch that folder to another branch", r.g.ID, name(at))
	}
	outcome, err := r.work(ctx)
	if err != nil && !r.moved {
		// Nothing is counted against the task for a run that stopped. A PID is
		// still recorded only if its processes may be alive.
		r.st.Status = store.Pending
		err = errors.Join(err, r.save())
	}
	return outcome, err
}

// work runs attempts until one decides the outcome.
func (r *run) work(ctx context.Context) (Outcome, error) {
	if r.st.Counted == 0 {
		if err := r.baseline(ctx); err != nil {
			return "", err
		}
	}
	for n := r.st.Attempt; n > 0 && r.prev == ""; n-- {
		var err error
		if r.prev, err = r.repo.Resolve(r.attemptRef(n)); err != nil && !errors.Is(err, gitx.ErrNoRef) {
			return "", err
		}
	}
	for {
		if outcome, err := r.attempt(ctx); outcome != "" || err != nil {
			return outcome, err
		}
	}
}

// reload requires the contract in the checkout to still be the approved one.
func (r *run) reload() error {
	g, cfg, err := contract.Load(r.repo.Root, r.g.ID)
	var hash string
	if err == nil {
		hash, err = contract.Hash(r.repo.Root, g)
	}
	if err == nil && hash == r.approval.Hash {
		r.g, r.cfg, r.task = g, cfg, g.Tasks[0]
		return nil
	}
	return errors.Join(fmt.Errorf("the goal's files changed since approval: run \"draoi approve %s\"", r.g.ID), err)
}

func (r *run) baseline(ctx context.Context) error {
	log, err := os.CreateTemp("", "draoi-baseline-*")
	if err != nil {
		return err
	}
	defer os.Remove(log.Name())
	defer log.Close()
	ev, checkErr := r.check(ctx, "baseline", r.task.Check, r.tip, log)
	output, err := os.ReadFile(log.Name())
	if err == nil {
		err = replace(r.s.BaselineLog(r.task.ID), string(output))
	}
	if checkErr != nil || err != nil {
		return errors.Join(checkErr, err)
	}
	r.checks = append(r.checks, checked{"baseline", ev, r.s.BaselineLog(r.task.ID)})
	if ev.ContractHash != r.approval.Hash {
		return fmt.Errorf("branch draoi/%s does not hold the approved files: run \"draoi approve %s\"", r.g.ID, r.g.ID)
	}
	if err := gate.Baseline(ev, string(output), r.task); err != nil {
		return fmt.Errorf("%w; no agent was started", err)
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
	if err := r.reload(); err != nil {
		return "", err
	}
	var budget float64 // 0 = no limit
	if r.g.BudgetUSD > 0 {
		if budget = r.g.BudgetUSD - r.st.CostUSD; budget <= 0 {
			r.st.Status = store.Pending
			return OutOfBudget, r.save()
		}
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
	if r.st.Counted > 0 && !r.st.RestartClean && r.prev != "" {
		start = r.prev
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
	r.cache = filepath.Dir(dir)

	files := r.s.AttemptDir(r.task.ID, n)
	log, err := create(filepath.Join(files, "agent.log"))
	if err != nil {
		return "", err
	}
	defer log.Close()
	if err := r.setup(ctx, dir, log); err != nil {
		return "", err
	}
	text, err := prompt(r.repo.Root, r.task, r.st.LastFailure)
	if err != nil {
		return "", err
	}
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

	watched, onStart, done := r.watch(ctx, store.Running)
	limit := attemptLimit(r.g)
	timed, cancel := context.WithTimeout(watched, limit)
	defer cancel()
	res, agentErr := r.agent.Run(timed, agent.Request{
		Dir: dir, Prompt: text, Attempt: n, Env: proc.Env(r.cfg.Env),
		BudgetUSD: budget, Log: log, OnStart: onStart,
	})
	timedOut := agentErr != nil && errors.Is(timed.Err(), context.DeadlineExceeded)
	if res.CostKnown {
		r.st.CostUSD += res.CostUSD
		r.st.CostKnown = true
	}
	if err := done(agentErr); err != nil {
		return "", err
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
		r.st.Status = store.Pending
		return OutOfBudget, r.save()
	case agentErr != nil && !timedOut:
		return "", agentErr
	}

	commit, err := r.repo.CommitAll(dir, start, fmt.Sprintf("draoi: goal %s task %s attempt %d", r.g.ID, r.task.ID, n))
	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}
	if err != nil {
		return r.fail("the work could not be committed: "+err.Error(), "", "", true)
	}
	if err := r.repo.MoveRef(r.attemptRef(n), commit, ""); err != nil {
		return "", err
	}
	r.prev = commit
	tree, err := r.repo.Tree(commit)
	if err != nil {
		return "", err
	}
	if timedOut {
		return r.fail(fmt.Sprintf("the agent timed out after %s", limit), "", tree, false)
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
		return r.fail("no changes", "", tree, false)
	}
	if err := gate.Scope(changed, r.g, r.task, r.cfg); err != nil {
		return r.fail(err.Error(), "", tree, true)
	}
	checkLog := filepath.Join(files, "check.log")
	cl, err := create(checkLog)
	if err != nil {
		return "", err
	}
	defer cl.Close()
	ev, checkErr := r.check(ctx, "task", r.task.Check, commit, cl)
	// The check runs the agent's code.
	if err := r.unchanged(); err != nil {
		return "", errors.Join(err, checkErr)
	}
	if err := r.stayed(); err != nil {
		return "", errors.Join(err, checkErr)
	}
	if errors.Is(checkErr, gate.ErrCheckout) && !errors.Is(checkErr, gate.ErrEnvironment) {
		return r.fail(checkErr.Error(), "", tree, true)
	}
	if checkErr != nil {
		return "", checkErr
	}
	r.checks = append(r.checks, checked{"task check", ev, checkLog})
	if err := r.s.SaveEvidence(r.task.ID, n, ev); err != nil {
		return "", err
	}
	if !ev.Proves(commit, r.approval.Hash) {
		output, err := tail(checkLog)
		if err != nil {
			return "", err
		}
		return r.fail("the check "+describe(ev, r.approval.Hash), output, tree, false)
	}

	if err := r.repo.MoveRef(r.ref, commit, r.tip); err != nil {
		return "", err
	}
	r.moved, r.tip = true, commit
	r.tries[len(r.tries)-1].result = "passed"
	r.st.Status, r.st.Reason = store.Accepted, ""
	if err := r.save(); err != nil {
		return "", err
	}
	return r.finish(ctx)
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

// finish runs the goal check on the goal branch, which holds the task's work.
func (r *run) finish(ctx context.Context) (Outcome, error) {
	path := filepath.Join(filepath.Dir(r.s.ReportPath()), "goal.log")
	log, err := create(path)
	if err != nil {
		return "", err
	}
	defer log.Close()
	ev, checkErr := r.check(ctx, "goal", r.g.Check, r.tip, log)
	// The task stays done, however the goal check went.
	r.st.Status = store.Accepted
	if err := r.save(); err != nil {
		return "", errors.Join(err, checkErr)
	}
	if checkErr != nil {
		return "", checkErr
	}
	if err := r.stayed(); err != nil {
		return "", err
	}
	r.checks = append(r.checks, checked{"goal check", ev, path})
	if err := r.s.SaveGoalEvidence(ev); err != nil {
		return "", err
	}
	if !ev.Proves(r.tip, r.approval.Hash) {
		output, err := tail(path)
		if err != nil {
			return "", err
		}
		r.why = "the goal check " + describe(ev, r.approval.Hash) + "\n" + output
		return Blocked, nil
	}
	return Accepted, nil
}

// fail counts a failed attempt, and blocks the task when the attempts are used
// up or two in a row got nowhere.
func (r *run) fail(reason, output, tree string, clean bool) (Outcome, error) {
	text := reason
	if output != "" {
		text += "\n" + output
	}
	text = Visible(text)
	same := r.st.Counted > 0 && (tree != "" && tree == r.st.LastTree || r.comparable(text) == r.comparable(r.st.LastFailure))
	r.tries[len(r.tries)-1] = tried{r.st.Attempt, "failed", reason}
	r.st.Counted++
	r.st.Status, r.st.Reason = store.Pending, reason
	r.st.LastFailure, r.st.LastTree, r.st.RestartClean = text, tree, clean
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

var durations = regexp.MustCompile(`\d+(\.\d+)?(ms|µs|ns|s)\b`)

// comparable removes from a failure what differs between identical ones.
func (r *run) comparable(failure string) string {
	if r.cache != "" {
		failure = regexp.MustCompile(regexp.QuoteMeta(r.cache)+`/[0-9a-f]{16}`).ReplaceAllLiteralString(failure, "<worktree>")
	}
	return durations.ReplaceAllLiteralString(failure, "<duration>")
}

func (r *run) elapsed() float64 { return r.before + time.Since(r.start).Seconds() }

func (r *run) save() error {
	r.st.ElapsedSec = r.elapsed()
	return r.s.SaveTask(r.task.ID, r.st)
}

// watch records, as status, each process that starts under the returned context.
// If that cannot be saved the context ends, which stops the process. done takes
// what running it returned, and reports a failure to save.
func (r *run) watch(ctx context.Context, status store.Status) (context.Context, func(int), func(error) error) {
	ctx, cancel := context.WithCancel(ctx)
	var failed error
	onStart := func(pid int) {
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
	done := func(ran error) error {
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
	return ctx, onStart, done
}

func (r *run) setup(ctx context.Context, dir string, log *os.File) error {
	watched, onStart, done := r.watch(ctx, store.Verifying)
	timed, cancel := context.WithTimeout(watched, r.g.CheckTimeout)
	defer cancel()
	err := gate.Setup(timed, r.repo, r.cfg, dir, log, onStart)
	if serr := done(err); serr != nil {
		return serr
	}
	if cerr := ctx.Err(); cerr != nil && !errors.Is(err, proc.ErrSurvivors) {
		return cerr
	}
	return err
}

// check runs gate.Check, recording its processes. A failure to save them is the
// error, whatever the check did.
func (r *run) check(ctx context.Context, kind, command, commit string, log *os.File) (store.Evidence, error) {
	watched, onStart, done := r.watch(ctx, store.Verifying)
	ev, err := gate.Check(watched, r.repo, r.g, r.cfg, gate.CheckSpec{
		Kind: kind, Command: command, Commit: commit, Timeout: r.g.CheckTimeout, Log: log, OnStart: onStart,
	})
	if serr := done(err); serr != nil {
		return store.Evidence{}, serr
	}
	return ev, err
}

// unchanged fails if git's settings are not what they were when the run began.
func (r *run) unchanged() error {
	now, err := r.repo.SettingsFingerprint()
	if err == nil && now != r.settings {
		err = fmt.Errorf("%w: git settings changed during the run: look at .git/config, .git/config.worktree, .git/info/attributes, .git/info/exclude and the files that core.attributesFile and core.excludesFile name", gate.ErrEnvironment)
	}
	return err
}

// stayed fails if something else moved the goal branch.
func (r *run) stayed() error {
	at, err := r.repo.Resolve(r.ref)
	if err == nil && at != r.tip {
		err = fmt.Errorf("it is at %s, not %s", at, r.tip)
	}
	if err != nil {
		return fmt.Errorf("branch draoi/%s moved during the run: %w: look at it, then run \"draoi approve %s\"", r.g.ID, err, r.g.ID)
	}
	return nil
}
