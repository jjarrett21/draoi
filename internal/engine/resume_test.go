package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

func shortGoal(t *testing.T, d time.Duration) {
	t.Helper()
	was := goalLimit
	goalLimit = func(contract.Goal) time.Duration { return d }
	t.Cleanup(func() { goalLimit = was })
}

func setState(t *testing.T, root string, change func(st *store.TaskState)) {
	t.Helper()
	st := state(t, root)
	change(&st)
	if err := opened(root).SaveTask("t", st); err != nil {
		t.Fatal(err)
	}
}

func status(t *testing.T, root string) string {
	t.Helper()
	var out strings.Builder
	if err := Status(root, "g", contract.Personal{}, &out); err != nil {
		t.Fatal(err)
	}
	t.Log(out.String())
	return out.String()
}

func wantAll(t *testing.T, s string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !strings.Contains(s, text) {
			t.Errorf("lacks %q:\n%s", text, s)
		}
	}
}

// As a kill after the evidence was saved leaves it, with the branch moved or not.
func TestResume_AroundTheBranchMove(t *testing.T) {
	t.Parallel()
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "not moved", true: "moved"}[moved], func(t *testing.T) {
			root := approved(t, goal{}, good)
			base := tip(t, root)
			mustRun(t, root, Accepted, 1)
			commit := tip(t, root)
			if !moved {
				git(t, root, "update-ref", branch, base)
			}
			setState(t, root, func(st *store.TaskState) { st.Status = store.Verifying })
			if err := os.Remove(filepath.Join(root, ".draoi/goals/g/evidence.json")); err != nil {
				t.Fatal(err)
			}
			mustRun(t, root, Accepted, 0)
			if st := state(t, root); tip(t, root) != commit || st.Status != store.Accepted || st.Counted != 0 || st.Settings != "" {
				t.Errorf("state = %+v", st)
			}
		})
	}
}

// forged leaves what an agent that outlived a killed run could: a commit of its
// own as attempt 1, evidence saying it passed, and a state saying status.
func forged(t *testing.T, root, script string, status store.Status, moveBranch bool) (commit string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "w")
	git(t, root, "worktree", "add", "-q", "--detach", dir, "draoi/g")
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "forged")
	commit = git(t, dir, "rev-parse", "HEAD")
	git(t, root, "worktree", "remove", "--force", dir)
	git(t, root, "update-ref", "refs/draoi/g/t/1", commit)
	if moveBranch {
		git(t, root, "update-ref", branch, commit)
	}
	s := opened(root)
	approval, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	ev := store.Evidence{Command: "sh proof_test.sh", Commit: commit, ContractHash: approval.Hash, Kind: "task"}
	s.AttemptDir("t", 1)
	for _, err := range []error{s.SaveEvidence("t", 1, ev), s.SaveGoalEvidence(ev), s.SaveTask("t", store.TaskState{Status: status, Attempt: 1})} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return commit
}

func TestResume_ForgedEvidence(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{"fails the check": bad, "breaks scope": good + " && touch outside"} {
		t.Run(name, func(t *testing.T) {
			root := approved(t, goal{}, good)
			base := tip(t, root)
			commit := forged(t, root, script, store.Verifying, false)
			mustRun(t, root, Accepted, 1) // the forged attempt is judged and fails
			if tip(t, root) == commit || git(t, root, "rev-parse", "refs/draoi/g/t/2") != tip(t, root) {
				t.Errorf("branch at %s, forged %s, base %s", tip(t, root), commit, base)
			}
			want := 1
			if name == "breaks scope" { // never a start point
				want = 0
			}
			if st := state(t, root); st.Counted != 1 || st.Attempt != 2 || st.LastCounted != want {
				t.Errorf("state = %+v", st)
			}
			if git(t, root, "ls-tree", "-r", "--name-only", tip(t, root), "outside") != "" {
				t.Error("the change out of scope was accepted")
			}
		})
		for _, saved := range []store.Status{store.Running, store.Accepted} {
			t.Run(name+", branch moved, "+string(saved), func(t *testing.T) {
				root := approved(t, goal{}, good)
				forged(t, root, script, saved, true)
				outcome, calls, err := runGoal(t, root)
				wantNext(t, root, "draoi approve g")
				// Marked done with no sign of a stopped run: the branch may have been
				// moved since, so the approval stands and the run only stops.
				if saved == store.Running {
					notApproved(t, root)
				}
				if outcome != "" || calls != 0 || !errors.Is(err, ErrNeedsApproval) || strings.Contains(report(t, root), "Outcome: accepted") {
					t.Errorf("outcome %q, %d calls, %v\n%s", outcome, calls, err, report(t, root))
				}
			})
		}
	}
}

// An earlier run was stopped, and the branch is not where it could have left it.
func TestResume_BranchElsewhereVoidsTheApproval(t *testing.T) {
	t.Parallel()
	// What the stopped run saved; "in the goal check" is after an accepted task.
	for name, c := range map[string]struct {
		status   store.Status
		baseline bool
	}{
		"in the baseline":   {store.Verifying, true},
		"in an attempt":     {store.Running, false},
		"in the goal check": {store.Accepted, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, good)
			if c.status == store.Accepted {
				mustRun(t, root, Accepted, 1)
			}
			settings, err := gitx.Repo{Root: root}.SettingsFingerprint()
			if err != nil {
				t.Fatal(err)
			}
			setState(t, root, func(st *store.TaskState) {
				st.Settings = settings
				if c.status != store.Accepted {
					st.Status, st.Baseline = c.status, c.baseline
				}
				if c.status == store.Running {
					st.Attempt = 1
				}
			})
			commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "other"), "x") })
			outcome, calls, err := runGoal(t, root)
			wantError(t, err, "something changed the approval or branch draoi/g", "read the files and agents again")
			if outcome != "" || calls != 0 || !errors.Is(err, ErrNeedsApproval) {
				t.Errorf("outcome %q, %d calls, %v", outcome, calls, err)
			}
			notApproved(t, root)
		})
	}
}

// Draoi was killed between moving the branch and saving that the task is
// accepted, so it put the branch there itself.
func TestResume_MovedByDraoiAndTheCheckFails(t *testing.T) {
	t.Parallel()
	flag := filepath.Join(t.TempDir(), "flag")
	root := approved(t, goal{proof: "[ -e " + flag + " ] && exit 1\n" + proof}, good)
	mustRun(t, root, Accepted, 1)
	commit := tip(t, root)
	settings, err := gitx.Repo{Root: root}.SettingsFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	setState(t, root, func(st *store.TaskState) { st.Status, st.Settings = store.Verifying, settings })
	write(t, flag, "")
	for range 2 {
		outcome, calls, err := runGoal(t, root)
		wantError(t, err, "which does not pass", "draoi approve g")
		if outcome != "" || calls != 0 || !errors.Is(err, ErrNeedsApproval) || errors.Is(err, ErrVoided) {
			t.Errorf("outcome %q, %d calls, %v", outcome, calls, err)
		}
		if _, err := opened(root).LoadApproval(); err != nil {
			t.Errorf("approval: %v", err)
		}
	}
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	mustRun(t, root, Accepted, 0)
	if tip(t, root) != commit {
		t.Errorf("branch at %s, not %s", tip(t, root), commit)
	}
}

func TestResume_ChangedSettings(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, "git config core.quotepath false && "+good, good)
	_, _, err := runGoal(t, root)
	wantError(t, err, "git settings changed")
	// Running again does not adopt the changed settings.
	outcome, calls, err := runGoal(t, root)
	wantError(t, err, ".git/config", "draoi approve g")
	if outcome != "" || calls != 0 || !errors.Is(err, gate.ErrEnvironment) {
		t.Errorf("outcome %q, %d calls, %v", outcome, calls, err)
	}
	mustApprove(t, root)
	mustRun(t, root, Accepted, 1)
}

func TestStatus_AfterASettingsRefusal(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, "git config core.quotepath false && "+good)
	if _, _, err := runGoal(t, root); err == nil {
		t.Fatal("no error")
	}
	wantAll(t, status(t, root), "git settings", ".git/config", "draoi approve g")
}

func TestLimit_TimeAcrossRuns(t *testing.T) {
	root := approved(t, goal{}, "sleep 1; exit 3", good)
	if _, _, err := runGoal(t, root); err == nil {
		t.Fatal("no error")
	}
	if st := state(t, root); st.ElapsedSec < 1 {
		t.Fatalf("state = %+v", st)
	}
	shortGoal(t, time.Second)
	mustRun(t, root, OutOfBudget, 0)
	wantAll(t, report(t, root), "Outcome: out_of_budget\n", "raise goal_minutes in GOAL.md", "draoi approve g", "time limit")
	wantAll(t, status(t, root), "goal_minutes", "draoi approve g")
}

// The goal limit cuts an attempt short, but never a check.
func TestLimit_GoalCutsTheAttempt(t *testing.T) {
	root := approved(t, goal{}, good+" && sleep 30")
	shortGoal(t, 8*time.Second)
	mustRun(t, root, OutOfBudget, 1)
	if st := state(t, root); st.Counted != 0 || st.Status != store.Pending || st.LastCounted != 0 {
		t.Errorf("state = %+v", st)
	}
	wantAll(t, report(t, root), "goal_minutes")
}

func TestLimit_CheckOutlastsTheGoal(t *testing.T) {
	root := approved(t, goal{proof: "test -f src/done && sleep 8\n" + proof}, good)
	shortGoal(t, 8*time.Second)
	mustRun(t, root, Accepted, 1)
}

func TestLimit_Money(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{front: "budget_usd: 1\n"}, bad)
	a := &spy{fn: func(_ context.Context, r agent.Request) (agent.Result, error) {
		write(t, filepath.Join(r.Dir, "src/x"), "x")
		return agent.Result{CostUSD: 1.5, CostKnown: true}, nil
	}}
	outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
	if err != nil || outcome != OutOfBudget || a.calls != 1 {
		t.Fatalf("outcome %q, %d calls, %v", outcome, a.calls, err)
	}
	wantAll(t, report(t, root), "raise budget_usd in GOAL.md", "Cost: $1.5000")
	wantAll(t, status(t, root), "$1.5000 of $1.00")
}

// What is known of the cost is not shown as all of it once an attempt has ended
// without reporting one.
func TestCost_AnAttemptDidNotReport(t *testing.T) {
	const partly = "; not every attempt has reported its cost"
	priced := func(t *testing.T, root string) {
		setState(t, root, func(st *store.TaskState) { st.CostUSD, st.CostKnown = 0.1, true })
	}
	t.Run("timeouts", func(t *testing.T) {
		root := approved(t, goal{front: "budget_usd: 1\n"}, bad, "echo 2 > src/x; sleep 30", "echo 3 > src/x; sleep 30")
		shortAttempts(t, 2*time.Second)
		a := scripted(t, root)
		run := a.fn
		a.fn = func(ctx context.Context, r agent.Request) (agent.Result, error) {
			res, err := run(ctx, r)
			if r.Attempt == 1 {
				res = agent.Result{CostUSD: 0.1, CostKnown: true}
			}
			return res, err
		}
		if outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), io.Discard); err != nil || outcome != Blocked || a.calls != 5 {
			t.Fatal(outcome, a.calls, err)
		}
		wantAll(t, report(t, root), "Cost: at least $0.1000"+partly+"\n")
		wantAll(t, status(t, root), "Cost: at least $0.1000 of $1.00 (budget_usd)"+partly+"\n")
	})
	t.Run("interrupted", func(t *testing.T) {
		root := approved(t, goal{}, "sleep 30")
		priced(t, root)
		a := scripted(t, root)
		run := a.fn
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a.fn = func(c context.Context, r agent.Request) (agent.Result, error) {
			time.AfterFunc(500*time.Millisecond, cancel)
			return run(c, r)
		}
		if _, err := Run(ctx, root, "g", noPersonal, use(a), io.Discard); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		wantAll(t, report(t, root), "Cost: at least $0.1000"+partly)
		wantAll(t, status(t, root), "Cost: at least $0.1000 (no budget_usd limit)"+partly)
	})
	t.Run("killed", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "started")
		root := approved(t, goal{}, "touch "+marker+"; sleep 30")
		priced(t, root)
		killedAt(t, root, marker, draoi(t, root, "run", "g"))
		wantAll(t, status(t, root), "Cost: at least $0.1000")
	})
	t.Run("never started", func(t *testing.T) {
		root := approved(t, goal{}, "true")
		priced(t, root)
		a := &spy{fn: func(context.Context, agent.Request) (agent.Result, error) {
			return agent.Result{}, agent.ErrUnavailable
		}}
		if _, err := Run(context.Background(), root, "g", noPersonal, use(a), io.Discard); !errors.Is(err, agent.ErrUnavailable) {
			t.Fatal(err)
		}
		wantAll(t, report(t, root), "Cost: $0.1000\n")
	})
	t.Run("reported with an error", func(t *testing.T) {
		root := approved(t, goal{}, "exit 3")
		a := scripted(t, root)
		run := a.fn
		a.fn = func(ctx context.Context, r agent.Request) (agent.Result, error) {
			_, err := run(ctx, r)
			return agent.Result{CostUSD: 0.1, CostKnown: true}, err
		}
		if _, err := Run(context.Background(), root, "g", noPersonal, use(a), io.Discard); !errors.Is(err, agent.ErrUnavailable) {
			t.Fatal(err)
		}
		wantAll(t, report(t, root), "Cost: $0.1000\n")
	})
}

func TestLimit_UnknownCost(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{front: "budget_usd: 1\n"}, good)
	var out strings.Builder
	outcome, err := Run(context.Background(), root, "g", noPersonal, use(scripted(t, root)), &out)
	if err != nil || outcome != Accepted {
		t.Fatal(outcome, err)
	}
	for _, s := range []string{out.String(), report(t, root), status(t, root)} {
		wantAll(t, s, "budget could not be enforced")
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	wantAll(t, status(t, root), "Status: pending", "draoi run g", "0 of 3", "of 3h0m0s")
	setState(t, root, func(st *store.TaskState) { st.Status, st.PID, st.PIDStart = store.Running, 1<<30, "never" })
	wantAll(t, status(t, root), "possibly interrupted", "draoi run g")
	setState(t, root, func(st *store.TaskState) { *st = store.TaskState{Status: store.Pending} })
	mustRun(t, root, Accepted, 1)
	before := state(t, root)
	wantAll(t, status(t, root), "Status: accepted")
	if state(t, root) != before {
		t.Error("status changed the state")
	}

	notAccepted := func(texts ...string) {
		t.Helper()
		s := status(t, root)
		if strings.Contains(s, "Status: accepted") {
			t.Errorf("accepted:\n%s", s)
		}
		wantAll(t, s, texts...)
	}
	good := tip(t, root)
	commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "src/more"), "x") })
	notAccepted("does not prove", "draoi approve g")
	git(t, root, "update-ref", branch, good)

	goalEvidence := filepath.Join(root, ".draoi/goals/g/evidence.json")
	saved := read(t, goalEvidence)
	write(t, goalEvidence, strings.Replace(saved, `"exit_code": 0`, `"exit_code": 1`, 1))
	notAccepted("goal check failed", "draoi approve g")
	if err := os.Remove(goalEvidence); err != nil {
		t.Fatal(err)
	}
	notAccepted("goal check has not passed", "draoi run g")
	write(t, goalEvidence, saved)

	write(t, filepath.Join(root, taskPath), task("Something else."))
	notAccepted("changed since approval", "draoi approve g")
}

func TestVerify_ContractDiffersFromHead(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	var out strings.Builder
	// HEAD has none of the contract files yet.
	ok, err := Verify(context.Background(), root, "g", &out)
	wantError(t, err, "commit or restore")
	if ok || !errors.Is(err, ErrNeedsApproval) {
		t.Errorf("ok %v, %v", ok, err)
	}
	git(t, root, "add", ".draoi", "proof_test.sh")
	git(t, root, "commit", "-qm", "contract")
	ok, err = Verify(context.Background(), root, "g", &out)
	if ok || err != nil {
		t.Errorf("without the work: ok %v, %v\n%s", ok, err, out.String())
	}
	wantAll(t, out.String(), "sh proof_test.sh", "task check: failed", "goal check: passed", "not yet")
}

func TestRun_NeedsAUsablePS(t *testing.T) {
	root := approved(t, goal{}, good)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	a := &spy{}
	t.Setenv("PATH", bin)
	outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
	wantError(t, err, "ps")
	if outcome != "" || a.calls != 0 || !errors.Is(err, gate.ErrEnvironment) {
		t.Errorf("outcome %q, %d calls, %v", outcome, a.calls, err)
	}
}

func TestFailureHash_RepeatedNames(t *testing.T) {
	t.Parallel()
	const worktree = "/cache/repo/0000000000000000"
	log := func(a, b string) string {
		return strings.Repeat("/cache/repo/"+a+" ", maxNames) + "/cache/repo/" + b
	}
	if hashOf(t, "r", log("1111111111111111", "2222222222222222"), worktree) !=
		hashOf(t, "r", log("3333333333333333", "4444444444444444"), worktree) {
		t.Error("a name after many repeats of another was not replaced")
	}
}

// The contract is committed by hand and Draoi has never run in the clone.
func TestVerify_FreshClone(t *testing.T) {
	t.Parallel()
	origin, _ := newRepo(t)
	write(t, filepath.Join(origin, "src/done"), "")
	git(t, origin, "add", "-A")
	git(t, origin, "commit", "-qm", "contract and work")
	root := filepath.Join(t.TempDir(), "clone")
	git(t, origin, "clone", "-q", origin, root)

	var out strings.Builder
	ok, err := Verify(context.Background(), root, "g", &out)
	if !ok || err != nil {
		t.Fatalf("ok %v, %v\n%s", ok, err, out.String())
	}
	if left := git(t, root, "status", "--porcelain", "--untracked-files=all", "--ignored"); left != "" {
		t.Errorf("verify left files:\n%s", left)
	}
}

// Something else has the lock: verify stops if there is an approval to protect.
func TestVerify_Locked(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	write(t, filepath.Join(root, "src/done"), "")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "contract and work")
	unlock, err := opened(root).Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ok, err := Verify(context.Background(), root, "g", &strings.Builder{})
	if ok {
		t.Error("passed")
	}
	wantError(t, err, "already running here or in another worktree of this repo")
	if err := os.Remove(filepath.Join(root, ".draoi/goals/g/approval.json")); err != nil {
		t.Fatal(err)
	}
	if ok, err := Verify(context.Background(), root, "g", &strings.Builder{}); !ok || err != nil {
		t.Errorf("not approved: ok %v, %v", ok, err)
	}
}

// keptThenFinished requires a run whose branch move failed to have kept the
// passing work, and a later run to finish it without an agent.
func keptThenFinished(t *testing.T, root string, outcome Outcome, err error, fix func()) {
	t.Helper()
	if err == nil || outcome != "" {
		t.Fatalf("outcome %q, %v", outcome, err)
	}
	if st := state(t, root); st.Status != store.Verifying || st.Counted != 0 {
		t.Errorf("state = %+v", st)
	}
	wantNext(t, root, "passed its check", "draoi run g", "finish")
	fix()
	mustRun(t, root, Accepted, 0)
	if st := state(t, root); st.Attempt != 1 {
		t.Errorf("state = %+v", st)
	}
}

func TestRun_KeepsPassingWork(t *testing.T) {
	t.Run("branch checked out", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "w")
		root := approved(t, goal{}, good)
		a := &spy{}
		a.fn = func(_ context.Context, r agent.Request) (agent.Result, error) {
			git(t, root, "worktree", "add", "-q", dir, "draoi/g")
			write(t, filepath.Join(r.Dir, "src/done"), "")
			return agent.Result{}, nil
		}
		outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
		wantError(t, err, "checked out")
		keptThenFinished(t, root, outcome, err, func() { git(t, root, "worktree", "remove", "--force", dir) })
	})
	t.Run("move reports a failure", func(t *testing.T) {
		root := approved(t, goal{}, good)
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		script := fmt.Sprintf("#!/bin/sh\n%s \"$@\"\ns=$?\ncase \"$*\" in *\"update-ref \"*\" refs/heads/draoi/g \"*) exit 1;; esac\nexit $s\n", realGit)
		if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), fs.FileMode(0o755)); err != nil {
			t.Fatal(err)
		}
		path := os.Getenv("PATH")
		base := tip(t, root)
		t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
		a := scripted(t, root)
		outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
		if tip(t, root) == base {
			t.Fatal("the branch did not move")
		}
		keptThenFinished(t, root, outcome, err, func() {})
	})
}

func TestApprove_FinishedWorkOnTheBranch(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	mustRun(t, root, Accepted, 1)
	if err := os.Remove(attemptFile(root, 1, "evidence.json")); err != nil {
		t.Fatal(err)
	}
	_, err := approve(root, "y\n")
	wantError(t, err, "already passes", "may already hold finished work", "git branch -D draoi/g")
	git(t, root, "branch", "-D", "draoi/g")
	mustApprove(t, root)
}

func TestApprove_ContractProblemsNeedApproval(t *testing.T) {
	t.Parallel()
	t.Run("deleted while asking", func(t *testing.T) {
		root, _ := newRepo(t)
		out := &hook{fn: func() { os.Remove(filepath.Join(root, "proof_test.sh")) }}
		err := Approve(context.Background(), root, "g", contract.Personal{}, strings.NewReader("y\n"), out)
		if !errors.Is(err, ErrNeedsApproval) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("ignored by git", func(t *testing.T) {
		root, _ := newRepo(t)
		write(t, filepath.Join(root, ".gitignore"), "proof_test.sh\n")
		git(t, root, "add", ".gitignore")
		git(t, root, "commit", "-qm", "ignore")
		_, err := approve(root, "y\n")
		wantError(t, err, ".gitignore")
		if !errors.Is(err, ErrNeedsApproval) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestLimit_BeforeTheBaseline(t *testing.T) {
	t.Parallel()
	for limit, spend := range map[string]func(st *store.TaskState){
		"goal_minutes": func(st *store.TaskState) { st.ElapsedSec = 1e9 },
		"budget_usd":   func(st *store.TaskState) { st.CostUSD, st.CostKnown = 5, true },
	} {
		t.Run(limit, func(t *testing.T) {
			root := approved(t, goal{front: "budget_usd: 1\n"}, good)
			setState(t, root, spend)
			mustRun(t, root, OutOfBudget, 0)
			wantAll(t, report(t, root), "raise "+limit, "None were run.")
		})
	}
}

// It is said if an agent ran and no cost has come back, however the agent ended.
func TestLimit_CostNotice(t *testing.T) {
	const notice = "budget_usd is set: the budget could not be enforced, because an attempt did not report its cost"
	const slow = "echo $$ > src/x; sleep 30"
	cost := agent.Result{CostUSD: 0.1, CostKnown: true}
	for name, c := range map[string]struct {
		script string
		priced int // the attempt that reports a cost
		never  bool
		want   bool
	}{
		"every attempt timed out": {script: slow, want: true},
		"failed":                  {script: "exit 3", want: true},
		"never started":           {never: true},
		"cut short, then priced":  {script: slow, priced: 2},
		"priced, then cut short":  {script: slow, priced: 1},
	} {
		t.Run(name, func(t *testing.T) {
			root := approved(t, goal{front: "budget_usd: 1\nattempts: 2\n"}, c.script)
			shortAttempts(t, time.Second)
			a := scripted(t, root)
			run := a.fn
			a.fn = func(ctx context.Context, r agent.Request) (agent.Result, error) {
				if c.never {
					return agent.Result{}, agent.ErrUnavailable
				}
				res, err := run(ctx, r)
				if r.Attempt == c.priced {
					res = cost
				}
				return res, err
			}
			var out strings.Builder
			Run(context.Background(), root, "g", noPersonal, use(a), &out)
			for where, s := range map[string]string{"output": out.String(), "report": report(t, root), "status": status(t, root)} {
				want := notice
				if where == "status" {
					_, want, _ = strings.Cut(notice, ": ")
				}
				if got := strings.Contains(s, want); got != c.want || !c.want && strings.Contains(s, "could not be enforced") {
					t.Errorf("%s: said %v, want %v:\n%s", where, got, c.want, s)
				}
			}
			if !c.want {
				return
			}
			// While an agent runs, it may still report one.
			setState(t, root, func(st *store.TaskState) { st.Status = store.Running })
			if s := status(t, root); strings.Contains(s, "could not be enforced") {
				t.Errorf("said during an attempt:\n%s", s)
			}
		})
	}
}

// A group whose leader has gone cannot be signalled, so it survives.
func TestRun_SurvivorStaysRecorded(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	mustRun(t, root, Accepted, 1)
	leader := exec.Command("sh", "-c", "sleep 30 >/dev/null 2>&1 &")
	leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leader.Run(); err != nil {
		t.Fatal(err)
	}
	pid := leader.Process.Pid
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL) }) // the group this test started
	setState(t, root, func(st *store.TaskState) { st.PID, st.PIDStart = pid, "gone" })

	for range 3 {
		var out strings.Builder
		if _, err := Run(context.Background(), root, "g", noPersonal, use(&spy{}), &out); err != nil {
			t.Fatal(err)
		}
		wantAll(t, out.String(), fmt.Sprintf("warning: process %d", pid))
		if st := state(t, root); st.LeftPID != pid || st.Settings == "" {
			t.Fatalf("state = %+v", st)
		}
	}
	syscall.Kill(-pid, syscall.SIGKILL)
	for began := time.Now(); syscall.Kill(-pid, 0) == nil && time.Since(began) < 10*time.Second; {
		time.Sleep(10 * time.Millisecond)
	}
	mustRun(t, root, Accepted, 0)
	if st := state(t, root); st.LeftPID != 0 || st.Settings != "" {
		t.Errorf("state = %+v", st)
	}
}

func TestResume_SetupFailsOnTheAttempt(t *testing.T) {
	t.Parallel()
	flag := filepath.Join(t.TempDir(), "flag")
	root := approved(t, goal{setup: "test ! -e " + flag}, good)
	base := tip(t, root)
	mustRun(t, root, Accepted, 1)
	git(t, root, "update-ref", branch, base)
	setState(t, root, func(st *store.TaskState) { st.Status = store.Verifying })
	write(t, flag, "")
	_, calls, err := runGoal(t, root)
	wantError(t, err, "setup")
	if calls != 0 {
		t.Errorf("%d calls", calls)
	}
	wantNext(t, root, "draoi run g", "draoi approve g", "drops that attempt")
}

func TestStatus_AfterAFailedGoalCheck(t *testing.T) {
	t.Parallel()
	flag := filepath.Join(t.TempDir(), "flag")
	root := approved(t, goal{goalCheck: "test ! -e " + flag}, good)
	mustRun(t, root, Accepted, 1)
	write(t, flag, "")
	mustRun(t, root, Blocked, 0)
	next := strings.SplitN(report(t, root), "\n", 3)[1]
	wantAll(t, status(t, root), "goal check failed", next)
}
