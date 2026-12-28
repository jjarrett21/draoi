package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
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
	if err := store.Open(root, "g").SaveTask("t", st); err != nil {
		t.Fatal(err)
	}
}

func status(t *testing.T, root string) string {
	t.Helper()
	var out strings.Builder
	if err := Status(root, "g", &out); err != nil {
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
	s := store.Open(root, "g")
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
	for name, script := range map[string]string{"fails the check": bad, "breaks scope": good + " && touch outside"} {
		t.Run(name, func(t *testing.T) {
			root := approved(t, goal{}, good)
			base := tip(t, root)
			commit := forged(t, root, script, store.Verifying, false)
			mustRun(t, root, Accepted, 1) // the attempt was only interrupted
			if tip(t, root) == commit || git(t, root, "rev-parse", "refs/draoi/g/t/2") != tip(t, root) {
				t.Errorf("branch at %s, forged %s, base %s", tip(t, root), commit, base)
			}
			if st := state(t, root); st.Counted != 0 || st.Attempt != 2 || st.LastCounted != 0 {
				t.Errorf("state = %+v", st)
			}
		})
		for _, saved := range []store.Status{store.Running, store.Accepted} {
			t.Run(name+", branch moved, "+string(saved), func(t *testing.T) {
				root := approved(t, goal{}, good)
				forged(t, root, script, saved, true)
				outcome, calls, err := runGoal(t, root)
				wantNext(t, root, "draoi approve g")
				if outcome != "" || calls != 0 || !errors.Is(err, ErrNeedsApproval) || strings.Contains(report(t, root), "Outcome: accepted") {
					t.Errorf("outcome %q, %d calls, %v\n%s", outcome, calls, err, report(t, root))
				}
			})
		}
	}
}

func TestResume_ChangedSettings(t *testing.T) {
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
	root := approved(t, goal{front: "budget_usd: 1\n"}, bad)
	a := &spy{fn: func(_ context.Context, r agent.Request) (agent.Result, error) {
		write(t, filepath.Join(r.Dir, "src/x"), "x")
		return agent.Result{CostUSD: 1.5, CostKnown: true}, nil
	}}
	outcome, err := Run(context.Background(), root, "g", use(a), &strings.Builder{})
	if err != nil || outcome != OutOfBudget || a.calls != 1 {
		t.Fatalf("outcome %q, %d calls, %v", outcome, a.calls, err)
	}
	wantAll(t, report(t, root), "raise budget_usd in GOAL.md", "Cost: $1.50")
	wantAll(t, status(t, root), "$1.50 of $1.00")
}

func TestLimit_UnknownCost(t *testing.T) {
	root := approved(t, goal{front: "budget_usd: 1\n"}, good)
	var out strings.Builder
	outcome, err := Run(context.Background(), root, "g", use(scripted(t, root)), &out)
	if err != nil || outcome != Accepted {
		t.Fatal(outcome, err)
	}
	for _, s := range []string{out.String(), report(t, root), status(t, root)} {
		wantAll(t, s, "budget could not be enforced")
	}
}

func TestStatus(t *testing.T) {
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
	notAccepted("goal check", "draoi run g")
	write(t, goalEvidence, saved)

	write(t, filepath.Join(root, taskPath), task("Something else."))
	notAccepted("changed since approval", "draoi approve g")
}

func TestVerify_ContractDiffersFromHead(t *testing.T) {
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
	outcome, err := Run(context.Background(), root, "g", use(a), &strings.Builder{})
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
