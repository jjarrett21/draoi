package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/store"
)

// crewOf makes a repo with goal "g", not approved, that agent "first" builds and
// "second" takes over. Both are scripted.
func crewOf(t *testing.T, g goal, first, second []string) (root string) {
	t.Helper()
	root, _ = newRepo(t)
	if g.proof != "" {
		write(t, filepath.Join(root, "proof_test.sh"), g.proof)
	}
	if g.goalCheck == "" {
		g.goalCheck = "true"
	}
	write(t, filepath.Join(root, goalPath), "---\ncheck: "+g.goalCheck+"\n"+g.reviewLine()+g.front+"---\nThe goal.\n")
	cfg, err := json.Marshal(map[string]any{
		"agents": map[string]any{
			"first":  map[string]any{"use": "fake", "fake_script": first},
			"second": map[string]any{"use": "fake", "fake_script": second},
		},
		"roles": map[string]string{"build": "first", "takeover": "second"},
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, ".draoi/config.json"), string(cfg))
	return root
}

func crew(t *testing.T, g goal, first, second []string) (root string) {
	t.Helper()
	root = crewOf(t, g, first, second)
	mustApprove(t, root)
	return root
}

// runCrew runs "g" with the approved agents, and counts the calls of each.
func runCrew(t *testing.T, ctx context.Context, root string) (outcome Outcome, calls map[string]int, out string, err error) {
	t.Helper()
	calls = map[string]int{}
	build := func(a contract.Agent) (agent.Agent, error) {
		worker, err := real(a)
		return &spy{fn: func(ctx context.Context, r agent.Request) (agent.Result, error) {
			calls[a.Name]++
			return worker.Run(ctx, r)
		}}, err
	}
	var b strings.Builder
	outcome, err = runWithin(ctx, limitsOf(root), root, "g", noPersonal, build, &b)
	t.Log(b.String())
	return outcome, calls, b.String(), err
}

func mustRunCrew(t *testing.T, root string, want Outcome, first, second int) (out string) {
	t.Helper()
	outcome, calls, out, err := runCrew(t, context.Background(), root)
	if err != nil || outcome != want || calls["first"] != first || calls["second"] != second {
		t.Fatalf("outcome %q, calls %v, err %v; want %q, %d and %d\n%s", outcome, calls, err, want, first, second, report(t, root))
	}
	return out
}

func freshStart(t *testing.T, root string, n int) bool {
	t.Helper()
	return strings.Contains(read(t, attemptFile(root, n, "prompt.md")), "\n## Fresh start\n")
}

// changing fails differently each time, under a check that prints src/n.
const (
	changing      = "mkdir -p src && echo $$ > src/n"
	changingProof = "test -f src/done || { echo not yet; cat src/n; exit 1; } 2>&1\n"
)

func TestTakeover_SameFailureTwice(t *testing.T) {
	t.Parallel()
	started := filepath.Join(t.TempDir(), "started")
	root := crew(t, goal{front: "attempts: 5\n"}, []string{bad}, []string{"test ! -e src && git rev-parse HEAD > " + started + " && " + good})
	base := tip(t, root)
	out := mustRunCrew(t, root, Accepted, 2, 1)
	wantAll(t, out, "Attempt 2 failed\nTaking over: second starts again from the approved work (two attempts in a row got nowhere)\nAttempt 3\n")
	if got := strings.TrimSpace(read(t, started)); got != base {
		t.Errorf("the takeover started at %s, not %s", got, base)
	}
	if files := git(t, root, "ls-tree", "-r", "--name-only", tip(t, root)); strings.Contains(files, "src/x") {
		t.Errorf("the builder's file is in the accepted work:\n%s", files)
	}
	if freshStart(t, root, 2) || !freshStart(t, root, 3) {
		t.Error("the fresh start is not in the prompt of attempt 3 alone")
	}
	wantAll(t, read(t, attemptFile(root, 3, "prompt.md")), "## Last failure\n", "  | not yet")
	wantAll(t, report(t, root), "- attempt 2: failed\n  agent: first (fake)\n", "- attempt 3: passed\n  agent: second (fake)\n")
}

func TestTakeover_AttemptsUsedUp(t *testing.T) {
	t.Parallel()
	root := crew(t, goal{proof: changingProof, front: "attempts: 2\n"}, []string{changing}, []string{changing, changing, changing, good})
	out := mustRunCrew(t, root, Accepted, 2, 2)
	wantAll(t, out, "Taking over: second starts again from the approved work (the attempts are used up)\n")
	// Later, the last failure is the takeover agent's own.
	if !freshStart(t, root, 3) || freshStart(t, root, 4) {
		t.Error("the fresh start is not in the prompt of attempt 3 alone")
	}
	if st := state(t, root); !st.Takeover || st.Counted != 1 {
		t.Errorf("state = %+v", st)
	}
}

func TestTakeover_AlsoStuck(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		g     goal
		work  string
		tries int
		why   string
	}{
		"nowhere":    {goal{front: "attempts: 5\n"}, bad, 2, "two attempts in a row got nowhere: the check failed with exit code 1"},
		"goal check": {goal{goalCheck: "false"}, good, 2, "two attempts in a row got nowhere: the goal check failed with exit code 1; its command: false"},
		"used up":    {goal{proof: changingProof}, changing, 3, "the attempts are used up: the check failed with exit code 1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := crew(t, c.g, []string{c.work}, []string{c.work})
			base := tip(t, root)
			wantExit(t, draoi(t, root, "run", "g"), 1, "goal g is blocked")
			why := "first got stuck, and so did second after a fresh start: " + c.why
			st := state(t, root)
			if st.Status != store.Blocked || st.Attempt != 2*c.tries || st.Counted != c.tries || st.Reason != why {
				t.Errorf("state = %+v", st)
			}
			wantAll(t, report(t, root), "Outcome: blocked\nNext: read why in REPORT.md, change the task or the checks", why)
			wantAll(t, status(t, root), "Status: blocked", "(takeover)")
			notTaken(t, root, base)
			mustRunCrew(t, root, Blocked, 0, 0)
			// Approving again gives the first agent its turn back.
			mustApprove(t, root)
			if st := state(t, root); st.Takeover || st.Counted != 0 {
				t.Errorf("state = %+v", st)
			}
		})
	}
}

func TestTakeover_OneAgent(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, bad, bad, "test ! -e src && "+good)
	mustRun(t, root, Accepted, 3)
	if !freshStart(t, root, 3) {
		t.Error("the prompt does not say that it is a fresh start")
	}
}

func TestTakeover_SharesLimits(t *testing.T) {
	t.Parallel()
	t.Run("budget_usd", func(t *testing.T) {
		t.Parallel()
		root := crew(t, goal{front: "budget_usd: 1\n"}, []string{"true"}, []string{"true"})
		var left []string
		a := &spy{fn: func(_ context.Context, r agent.Request) (agent.Result, error) {
			left = append(left, fmt.Sprintf("%.2f", r.BudgetUSD))
			write(t, filepath.Join(r.Dir, "src/x"), "x")
			return agent.Result{CostUSD: 0.35, CostKnown: true}, nil
		}}
		outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), io.Discard)
		if err != nil || outcome != OutOfBudget || fmt.Sprint(left) != "[1.00 0.65 0.30]" {
			t.Errorf("outcome %q, left %v, %v", outcome, left, err)
		}
		if st := state(t, root); !st.Takeover || st.Counted != 1 || st.CostUSD < 1 {
			t.Errorf("state = %+v", st)
		}
	})
	t.Run("goal_minutes", func(t *testing.T) {
		t.Parallel()
		// The takeover's attempt fits in the whole limit, but not in what is left.
		flag := filepath.Join(t.TempDir(), "flag")
		root := crew(t, goal{}, []string{bad}, []string{"touch " + flag + "; " + timesOut})
		setLimits(root, func(l *limits) { l.goal = until(flag) })
		stopAt(t, root, "Taking over")
		setState(t, root, func(st *store.TaskState) { st.ElapsedSec = (45 * time.Minute).Seconds() })
		mustRunCrew(t, root, OutOfBudget, 0, 1)
		if st := state(t, root); !st.Takeover {
			t.Errorf("state = %+v", st)
		}
		wantAll(t, report(t, root), "cut attempt 3 short")
		mustRunCrew(t, root, OutOfBudget, 0, 0)
	})
}

func TestTakeover_SurvivesAKill(t *testing.T) {
	t.Parallel()
	marker, flag := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "flag")
	root := crew(t, goal{}, []string{bad}, []string{"if rm " + flag + " 2>/dev/null; then mkdir src; touch " + marker + "; sleep 30; fi; test ! -e src && " + good})
	write(t, flag, "")
	killedAt(t, root, marker, draoi(t, root, "run", "g"))
	before := state(t, root)
	if !before.Takeover || before.Counted != 0 || before.Status != store.Running || before.Attempt != 3 {
		t.Fatalf("state = %+v", before)
	}
	wantAll(t, status(t, root), "0 of 3 failed since the fresh start (takeover)")
	mustRunCrew(t, root, Accepted, 0, 1)
	if !freshStart(t, root, 4) {
		t.Error("the prompt after the kill does not say that it is a fresh start")
	}
	if st := state(t, root); st.ElapsedSec <= before.ElapsedSec || st.Attempt != 4 {
		t.Errorf("state = %+v, was %+v", st, before)
	}
	wantAll(t, report(t, root), "- attempt 3: interrupted\n  agent: second (fake)\n")
}

// What guards a run against the builder guards it against the second agent.
func TestTakeover_IsGuardedLikeTheBuilder(t *testing.T) {
	t.Parallel()
	const top = `top=$(dirname "$(git rev-parse --path-format=absolute --git-common-dir)") && `
	for name, c := range map[string]struct {
		attack string
		want   error
	}{
		"approval": {top + `echo >> "$top/.draoi/goals/g/approval.json" && ` + good, ErrVoided},
		"branch":   {"git update-ref " + goalBranch + " main && " + good, ErrVoided},
		"settings": {"git config core.autocrlf true && " + good, gate.ErrEnvironment},
		"contract": {top + `echo more >> "$top/` + goalPath + `" && ` + bad, ErrNeedsApproval},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := crew(t, goal{}, []string{bad}, []string{c.attack})
			outcome, calls, _, err := runCrew(t, context.Background(), root)
			if outcome != "" || !errors.Is(err, c.want) || calls["second"] != 1 {
				t.Errorf("outcome %q, calls %v, %v", outcome, calls, err)
			}
			if c.want == ErrVoided {
				notApproved(t, root)
			}
		})
	}
}

// Not parallel, because it changes the environment.
func TestTakeover_IsShownAndMustBeInstalled(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tool := filepath.Join(bin, "my-agent")
	root, marker := newRepo(t)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agents":{"first":{"use":"fake","fake_script":["true"]},`+
		`"second":{"command":["my-agent"],"env":["DRAOI_TEST_SECOND"]}},"roles":{"build":"first","takeover":"second"},"setup":"touch `+marker+`"}`)
	const missing = `agent second: "my-agent" was not found on your PATH`
	const unset = "variables that are not set here, so nothing gets them: DRAOI_TEST_SECOND\n"
	out, err := approve(root, "y\n")
	wantError(t, err, missing)
	if strings.Contains(out, "[y/N]") {
		t.Errorf("asked:\n%s", out)
	}
	notRun(t, marker)
	if err := os.Symlink("/bin/sh", tool); err != nil {
		t.Fatal(err)
	}
	wantAll(t, mustApprove(t, root), "  takeover: second (command, from the repo's config)\n  agent command: [\"my-agent\"]\n",
		"attempts 3, then 3 more for the takeover, ", unset)
	if err := errors.Join(os.Remove(tool), os.Remove(marker)); err != nil {
		t.Fatal(err)
	}
	wantExit(t, draoi(t, root, "run", "g"), 3, missing, unset)
	notRun(t, marker)
}

// The branch never holds work that fails the goal check, and work that passes is
// not checked twice.
func TestGoalCheck_FailureIsRepaired(t *testing.T) {
	t.Parallel()
	seen := filepath.Join(t.TempDir(), "seen")
	root := approved(t, goal{goalCheck: "git rev-parse " + goalBranch + " >> " + seen + "; test ! -e src/extra || { echo goal says no; exit 1; }"},
		good+" && touch src/extra", "test -f src/done && rm src/extra")
	base := tip(t, root)
	mustRun(t, root, Accepted, 2)
	if got := read(t, seen); got != base+"\n"+base+"\n" {
		t.Errorf("the branch during each goal check, want twice %s:\n%s", base, got)
	}
	_, failure, _ := strings.Cut(read(t, attemptFile(root, 2, "prompt.md")), "\n## Last failure\n")
	wantAll(t, failure, "the goal check failed with exit code 1; its command: git rev-parse "+goalBranch, "  | goal says no")
	wantAll(t, read(t, attemptFile(root, 1, "goal.log")), "goal says no")
	if st := state(t, root); st.Counted != 1 || st.Status != store.Accepted {
		t.Errorf("state = %+v", st)
	}
	s := opened(root)
	approval, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	if ev, err := s.LoadGoalEvidence(); err != nil || ev.Kind != "goal" || !ev.Proves(tip(t, root), approval.Hash) {
		t.Errorf("goal evidence %+v, %v", ev, err)
	}
	wantAll(t, report(t, root), "- goal check: failed\n", "- goal check: passed\n", attemptFile(root, 2, "goal.log"))
	wantAll(t, status(t, root), "Status: accepted")
}

// Work whose task check passed is kept when the goal check is cut short.
func TestGoalCheck_CutShortKeepsTheWork(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"killed", "interrupted"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			marker, flag := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "flag")
			root := approved(t, goal{goalCheck: "if rm " + flag + " 2>/dev/null; then touch " + marker + "; sleep 30; fi"}, good)
			base := tip(t, root)
			write(t, flag, "")
			if how == "killed" {
				killedAt(t, root, marker, draoi(t, root, "run", "g"))
			} else {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(marker); err == nil {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
				if outcome, err := Run(ctx, root, "g", noPersonal, agent.New, io.Discard); outcome != "" || !errors.Is(err, context.Canceled) {
					t.Fatalf("outcome %q, %v", outcome, err)
				}
				wantNext(t, root, `run "draoi run g" to continue it`)
			}
			notTaken(t, root, base)
			if st := state(t, root); st.Status != store.Verifying || st.Attempt != 1 {
				t.Errorf("state = %+v", st)
			}
			mustRun(t, root, Accepted, 0)
			if st := state(t, root); st.Attempt != 1 || st.Counted != 0 {
				t.Errorf("state = %+v", st)
			}
		})
	}
}

// Work that the next run judges and refuses is a failed attempt like any other, and
// has the same hash as one that no run was stopped in.
func TestGoalCheck_CutShortThenFails(t *testing.T) {
	t.Parallel()
	marker, flag := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "flag")
	root := approved(t, goal{front: "attempts: 5\n", goalCheck: "if rm " + flag + " 2>/dev/null; then touch " + marker + "; sleep 30; fi; echo goal says no in $PWD; false"},
		good+" && echo $$ >> src/n")
	base := tip(t, root)
	write(t, flag, "")
	killedAt(t, root, marker, draoi(t, root, "run", "g"))
	mustRun(t, root, Blocked, 3) // attempts 1 and 2 got nowhere, and then 3 and 4
	notTaken(t, root, base)
	_, failure, _ := strings.Cut(read(t, attemptFile(root, 2, "prompt.md")), "\n## Last failure\n")
	wantAll(t, failure, "the goal check failed with exit code 1", "  | goal says no in ")
	git(t, root, "merge-base", "--is-ancestor", "refs/draoi/g/t/1", "refs/draoi/g/t/2")
	wantAll(t, report(t, root), "- attempt 1: failed\n")
}

// Runs that are always stopped in the goal check still use up the attempts.
func TestGoalCheck_CutShortEachTime(t *testing.T) {
	t.Parallel()
	marker, seen := filepath.Join(t.TempDir(), "started"), t.TempDir()
	// It hangs the first time it sees some work, and then refuses it.
	root := approved(t, goal{front: "attempts: 2\n", goalCheck: "if mkdir " + seen + "/$(cat src/n) 2>/dev/null; then touch " + marker + "; sleep 30; fi; echo no to $(cat src/n); false"},
		good+" && echo $$ > src/n")
	base := tip(t, root)
	for i, want := range []store.TaskState{{Counted: 0}, {Counted: 1}, {Counted: 0, Takeover: true}, {Counted: 1, Takeover: true}} {
		os.Remove(marker)
		killedAt(t, root, marker, draoi(t, root, "run", "g"))
		if st := state(t, root); st.Attempt != i+1 || st.Counted != want.Counted || st.Takeover != want.Takeover {
			t.Fatalf("stopped %d times: state = %+v", i+1, st)
		}
	}
	mustRun(t, root, Blocked, 0)
	if st := state(t, root); st.Attempt != 4 || st.Counted != 2 || !strings.Contains(st.Reason, "the attempts are used up") {
		t.Errorf("state = %+v", st)
	}
	notTaken(t, root, base)
}

// What attempt 1 passed says nothing of attempt 2.
func TestGoalCheck_FailureThenABrokenAgent(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{goalCheck: "test -e src/more"}, good, "exit 1")
	outcome, calls, err := runGoal(t, root)
	wantError(t, err, "could not run")
	if st := state(t, root); outcome != "" || calls != 2 || st.Status != store.Pending || st.Counted != 1 || st.Attempt != 2 {
		t.Errorf("outcome %q, %d calls, state %+v", outcome, calls, st)
	}
	wantNext(t, root, "fix the problem below", "draoi run g")
	if r := report(t, root); strings.Contains(r, "passed its check") {
		t.Errorf("report:\n%s", r)
	}
}

// A stopped run's work passes the task check again but not the goal check.
func TestGoalCheck_ResumeRunsIt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ moved, evidence, voided bool }{
		"not moved":           {false, true, false},
		"moved by Draoi":      {true, true, false},
		"moved, not by Draoi": {true, false, true}, // Draoi saves the goal's evidence first
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			flag := filepath.Join(t.TempDir(), "flag")
			root := approved(t, goal{goalCheck: "test ! -e " + flag + " || test -e src/more"}, good, good+" && touch src/more")
			base := tip(t, root)
			mustRun(t, root, Accepted, 1)
			first := tip(t, root)
			if !c.moved {
				git(t, root, "update-ref", goalBranch, base)
			}
			if !c.evidence {
				if err := os.Remove(filepath.Join(root, ".draoi/goals/g/evidence.json")); err != nil {
					t.Fatal(err)
				}
			}
			setState(t, root, func(st *store.TaskState) { st.Status = store.Verifying })
			write(t, flag, "")
			if !c.moved {
				mustRun(t, root, Accepted, 1)
				if st := state(t, root); tip(t, root) == first || st.Attempt != 2 || st.Counted != 1 {
					t.Errorf("branch at %s, state %+v", tip(t, root), st)
				}
				return
			}
			outcome, calls, err := runGoal(t, root)
			wantError(t, err, "does not pass: the goal check failed")
			if outcome != "" || calls != 0 || !errors.Is(err, ErrNeedsApproval) || errors.Is(err, ErrVoided) != c.voided {
				t.Errorf("outcome %q, %d calls, %v", outcome, calls, err)
			}
		})
	}
}

func TestRun_OlderApprovalNeedsApproval(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	_, cfg, err := contract.Load(root, "g")
	if err != nil {
		t.Fatal(err)
	}
	setup, err := cfg.Resolve(contract.Personal{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(setup)
	if err != nil {
		t.Fatal(err)
	}
	s := opened(root)
	approval, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	approval.Setup = fmt.Sprintf("%x", sha256.Sum256(b))
	if err := s.SaveApproval(approval); err != nil {
		t.Fatal(err)
	}
	const said = "the agents changed since approval, or this version of Draoi uses more or fewer of them"
	wantExit(t, draoi(t, root, "run", "g"), 2, said, "draoi approve g")
	if st := state(t, root); st.Attempt != 0 {
		t.Errorf("an agent was started: %+v", st)
	}
	wantAll(t, status(t, root), said, "draoi approve g")
}

func TestLoadTask_OlderState(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	setState(t, root, func(st *store.TaskState) { st.Attempt, st.Counted = 4, 2 })
	path := filepath.Join(root, ".draoi/goals/g/tasks/t/state.json")
	var keys map[string]any
	if err := json.Unmarshal([]byte(read(t, path)), &keys); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"takeover", "last_findings", "waived", "used"} {
		if _, ok := keys[key]; !ok {
			t.Errorf("no %q in %v", key, keys)
		}
		delete(keys, key)
	}
	b, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(b))
	if st := state(t, root); st.Attempt != 4 || st.Counted != 2 || st.Takeover || st.LastFindings != "" {
		t.Errorf("state = %+v", st)
	}
}

// A finding of the same kind in the same file is the same trouble, whatever else
// changed.
func TestTakeover_CommonFinding(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		last, now string
		want      bool
	}{
		{"", "", false},
		{"unsafe\x00a\nwrong-result\x00b", "crash\x00a\nwrong-result\x00b", true},
		{"unsafe\x00a", "unsafe\x00ab", false},
	} {
		if got := common(c.last, c.now); got != c.want {
			t.Errorf("common(%q, %q) = %v", c.last, c.now, got)
		}
	}
}
