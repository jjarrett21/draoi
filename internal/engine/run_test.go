package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

const (
	good = "mkdir -p src && touch src/done"
	bad  = "mkdir -p src && echo x > src/x"
)

// goal describes one approved goal; the zero value works with any script.
type goal struct {
	proof     string // proof_test.sh
	goalCheck string
	front     string // extra GOAL.md lines
	setup     string
	review    bool // on; else GOAL.md turns it off, as one scripted agent has every role
}

func (g goal) reviewLine() string {
	if g.review {
		return ""
	}
	return "review: off\n"
}

// approved makes a repo with goal "g" approved and scripted for the fake agent.
func approved(t *testing.T, g goal, script ...string) (root string) {
	t.Helper()
	root, _ = newRepo(t)
	if g.proof != "" {
		write(t, filepath.Join(root, "proof_test.sh"), g.proof)
	}
	if g.goalCheck == "" {
		g.goalCheck = "true"
	}
	write(t, filepath.Join(root, goalPath), "---\ncheck: "+g.goalCheck+"\n"+g.reviewLine()+g.front+"---\nThe goal.\n")
	cfg, err := json.Marshal(contract.Config{Agent: "fake", FakeScript: script, Setup: g.setup})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, ".draoi/config.json"), string(cfg))
	mustApprove(t, root)
	return root
}

// spy is an agent that counts its calls and then does what fn does.
type spy struct {
	calls int
	fn    func(ctx context.Context, r agent.Request) (agent.Result, error)
}

func (s *spy) Run(ctx context.Context, r agent.Request) (agent.Result, error) {
	s.calls++
	if s.fn == nil {
		return agent.Result{}, nil
	}
	return s.fn(ctx, r)
}

// use has Run take a, whatever the config says.
func use(a agent.Agent) Builder {
	return func(contract.Agent) (agent.Agent, error) { return a, nil }
}

// noPersonal stands for a person without a config file.
func noPersonal() (contract.Personal, error) { return contract.Personal{}, nil }

// timesOut ends a script of the fake agent whose attempt is to run out of time: what it did
// before counts, however slow the machine is, and nothing has to wait. That a real process
// is stopped at the limit is for TestFailure10_Hangs.
const timesOut = "exit 75"

// real is agent.New, but for timesOut.
func real(a contract.Agent) (agent.Agent, error) {
	made, err := agent.New(a)
	return &spy{fn: func(ctx context.Context, r agent.Request) (agent.Result, error) {
		res, err := made.Run(ctx, r)
		if err != nil && strings.Contains(err.Error(), "exit code 75;") {
			err = context.DeadlineExceeded
		}
		return res, err
	}}, err
}

// custom has the limits that tests set, by the root of their repo.
var custom sync.Map

func limitsOf(root string) limits {
	if l, ok := custom.Load(root); ok {
		return l.(limits)
	}
	return standard()
}

// setLimits changes what the helpers that run a command in root pass to it.
func setLimits(root string, change func(l *limits)) {
	l := limitsOf(root)
	change(&l)
	custom.Store(root, l)
}

func always(d time.Duration) func(contract.Goal) time.Duration {
	return func(contract.Goal) time.Duration { return d }
}

// until is a limit of an hour that is reached once there is a file at flag.
func until(flag string) func(contract.Goal) time.Duration {
	return func(contract.Goal) time.Duration {
		if _, err := os.Stat(flag); err == nil {
			return 0
		}
		return time.Hour
	}
}

// scripted is the fake agent of root's config, counted.
func scripted(t *testing.T, root string) *spy {
	t.Helper()
	_, cfg, err := contract.Load(root, "g")
	if err != nil {
		t.Fatal(err)
	}
	setup, err := cfg.Resolve(contract.Personal{})
	if err != nil {
		t.Fatal(err)
	}
	a, err := real(setup.Build)
	if err != nil {
		t.Fatal(err)
	}
	return &spy{fn: a.Run}
}

func runGoal(t *testing.T, root string) (Outcome, int, error) {
	t.Helper()
	a := scripted(t, root)
	var out strings.Builder
	outcome, err := runWithin(context.Background(), limitsOf(root), root, "g", noPersonal, use(a), &out)
	t.Log(out.String())
	return outcome, a.calls, err
}

func mustRun(t *testing.T, root string, want Outcome, calls int) {
	t.Helper()
	outcome, n, err := runGoal(t, root)
	if err != nil || outcome != want || n != calls {
		t.Fatalf("outcome %q, %d agent calls, err %v; want %q, %d\n%s", outcome, n, err, want, calls, report(t, root))
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func report(t *testing.T, root string) string {
	t.Helper()
	b, _ := os.ReadFile(opened(root).ReportPath())
	return string(b)
}

func state(t *testing.T, root string) store.TaskState {
	t.Helper()
	st, err := opened(root).LoadTask("t")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func attemptFile(root string, n int, name string) string {
	return filepath.Join(root, ".draoi/goals/g/tasks/t/attempts", fmt.Sprint(n), name)
}

func tip(t *testing.T, root string) string { return git(t, root, "rev-parse", goalBranch) }

// saysAccepted reports whether r has the word anywhere but in the one line that every
// report of a goal without review has.
func saysAccepted(r string) bool {
	return strings.Contains(strings.Replace(r, "\nReview: off in GOAL.md. Work is accepted on its checks alone.\n", "\n", 1), "accepted")
}

// notAccepted requires a run that ended in err to have left the task pending,
// uncounted and reported as an error.
func notAccepted(t *testing.T, root string, outcome Outcome, err error, texts ...string) {
	t.Helper()
	wantError(t, err, texts...)
	if outcome != "" {
		t.Errorf("outcome = %q", outcome)
	}
	if st := state(t, root); st.Status != store.Pending || st.Counted != 0 {
		t.Errorf("state = %+v", st)
	}
	r := report(t, root)
	if !strings.HasPrefix(r, "Outcome: error\nNext: ") || saysAccepted(r) {
		t.Errorf("report:\n%s", r)
	}
}

// outcomeLines returns the report's lines that claim an outcome.
func outcomeLines(r string) []string {
	var found []string
	for _, line := range strings.FieldsFunc(r, func(c rune) bool { return c == '\n' || c == '\r' }) {
		if strings.HasPrefix(line, "Outcome:") {
			found = append(found, line)
		}
	}
	return found
}

// personal describes what a run must leave as it was in the person's checkout.
func personal(t *testing.T, root string) string {
	t.Helper()
	return strings.Join([]string{
		git(t, root, "symbolic-ref", "HEAD"),
		git(t, root, "rev-parse", "HEAD", "main"),
		git(t, root, "ls-files", "-s"),
		git(t, root, "status", "--porcelain", "--untracked-files=all"),
		read(t, filepath.Join(root, "base.txt")),
		read(t, filepath.Join(root, "proof_test.sh")),
		read(t, filepath.Join(root, taskPath)),
		read(t, filepath.Join(root, goalPath)),
		read(t, filepath.Join(root, ".draoi/config.json")),
	}, "\n--\n")
}

func TestRun_AcceptsWorkingFix(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	before := personal(t, root)
	mustRun(t, root, Accepted, 1)

	commit := tip(t, root)
	git(t, root, "cat-file", "-e", commit+":src/done")
	if got := git(t, root, "rev-parse", "refs/draoi/g/t/1"); got != commit {
		t.Errorf("attempt ref %s, branch %s", got, commit)
	}
	s := opened(root)
	approval, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	ev, err1 := s.LoadEvidence("t", 1)
	goalEv, err2 := s.LoadGoalEvidence()
	if err1 != nil || err2 != nil || !ev.Proves(commit, approval.Hash) || !goalEv.Proves(commit, approval.Hash) || goalEv.Kind != "goal" {
		t.Errorf("evidence %+v %v\ngoal %+v %v", ev, err1, goalEv, err2)
	}
	if st := state(t, root); st.Status != store.Accepted || st.PID != 0 || st.ElapsedSec <= 0 || st.CostKnown {
		t.Errorf("state = %+v", st)
	}
	if after := personal(t, root); after != before {
		t.Errorf("checkout changed\nbefore:\n%s\nafter:\n%s", before, after)
	}
	r := report(t, root)
	for _, s := range []string{"Outcome: accepted\nNext: ", "sh proof_test.sh", commit, "exit code: 0", attemptFile(root, 1, "check.log"),
		"Cost: not reported\n", "Review: off in GOAL.md. Work is accepted on its checks alone."} {
		if !strings.Contains(r, s) {
			t.Errorf("report lacks %q:\n%s", s, r)
		}
	}
	prompt := read(t, attemptFile(root, 1, "prompt.md"))
	for _, s := range []string{"git init", "git submodule update --init", "proves nothing"} {
		if !strings.Contains(prompt, s) {
			t.Errorf("prompt lacks %q:\n%s", s, prompt)
		}
	}

	// Again: only the goal check runs, afresh.
	mustRun(t, root, Accepted, 0)
	if r := report(t, root); !strings.Contains(r, attemptFile(root, 1, "check.log")) {
		t.Errorf("report:\n%s", r)
	}
	again, err := s.LoadGoalEvidence()
	if err != nil || !again.Start.After(goalEv.End) || !again.Proves(commit, approval.Hash) {
		t.Errorf("goal check was not run again: %+v %v", again, err)
	}
}

func TestRun_FeedsFailureBack(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, bad, good)
	mustRun(t, root, Accepted, 2)
	prompt := read(t, attemptFile(root, 2, "prompt.md"))
	for _, s := range []string{"failed with exit code 1", "not yet"} {
		if !strings.Contains(prompt[strings.Index(prompt, "Last failure"):], s) {
			t.Errorf("prompt lacks %q:\n%s", s, prompt)
		}
	}
	git(t, root, "cat-file", "-e", tip(t, root)+":src/x") // attempt 2 continued from attempt 1
	if st := state(t, root); st.Counted != 1 {
		t.Errorf("state = %+v", st)
	}
}

func TestRun_LongOutputTrimmed(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{proof: "test -f src/done || { echo not yet; awk 'BEGIN { for (i = 1; i <= 5000; i++) print \"line-\" i }'; exit 1; }\n"}, bad, good)
	mustRun(t, root, Accepted, 2)
	log := read(t, attemptFile(root, 1, "check.log"))
	prompt := read(t, attemptFile(root, 2, "prompt.md"))
	for _, s := range []string{"line-1\n", "line-5000\n"} {
		if !strings.Contains(log, s) {
			t.Errorf("check.log lacks %q", s)
		}
	}
	if !strings.Contains(prompt, "line-5000\n") || !strings.Contains(prompt, "line-4801\n") || strings.Contains(prompt, "line-4800\n") {
		t.Error("prompt does not hold exactly the last 200 lines")
	}
}

func TestTail(t *testing.T) {
	t.Parallel()
	const cut = "[cut: only the end of the output is shown]\n"
	path := filepath.Join(t.TempDir(), "log")
	for name, c := range map[string]struct{ in, want string }{
		"short":        {"a\nb\n", "a\nb\n"},
		"cut at line":  {"first\n" + strings.Repeat("y", 30000) + "\n" + strings.Repeat("z", 50000) + "\n", cut + strings.Repeat("z", 50000) + "\n"},
		"one long one": {strings.Repeat("q", 100000), cut + strings.Repeat("q", tailBytes)},
		"exact start":  {"a\n" + strings.Repeat("z", tailBytes-1) + "\n", cut + strings.Repeat("z", tailBytes-1) + "\n"},
		"200 lines":    {"gone\n" + strings.Repeat("k\n", 200), cut + strings.Repeat("k\n", 200)},
		// Made visible first: each byte here becomes four.
		"control": {strings.Repeat("\x01", 100000), cut + strings.Repeat(`\x01`, tailBytes/4)},
	} {
		write(t, path, c.in)
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		got, err := tail(f)
		f.Close()
		if err != nil || got != c.want {
			t.Errorf("%s: %d bytes %.60q, want %d, %v", name, len(got), got, len(c.want), err)
		}
	}
}

func TestRun_ScopeFailureRestartsClean(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good+" && touch outside.txt", "test ! -e outside.txt && test ! -e src/done && "+good)
	mustRun(t, root, Accepted, 2)
	if got := git(t, root, "ls-tree", "-r", "--name-only", tip(t, root)); strings.Contains(got, "outside.txt") {
		t.Errorf("tree:\n%s", got)
	}
	if prompt := read(t, attemptFile(root, 2, "prompt.md")); !strings.Contains(prompt, "outside owns: outside.txt") {
		t.Errorf("prompt:\n%s", prompt)
	}
}

// Accepted work whose goal check fails later is not handed to an agent.
func TestRun_GoalCheckFailureBlocks(t *testing.T) {
	t.Parallel()
	flag := filepath.Join(t.TempDir(), "flag")
	root := approved(t, goal{goalCheck: "test ! -e " + flag + " || { echo goal says no; exit 1; }"}, good)
	mustRun(t, root, Accepted, 1)
	write(t, flag, "")
	for range 2 { // on accepted work, a run only runs the checks
		mustRun(t, root, Blocked, 0)
		r := report(t, root)
		if got := outcomeLines(r); len(got) != 1 || got[0] != "Outcome: blocked" || !strings.HasPrefix(r, got[0]) {
			t.Errorf("outcome lines %q", got)
		}
		if !strings.Contains(r, "goal check failed with exit code 1") || !strings.Contains(r, "goal says no") {
			t.Errorf("report lacks the reason:\n%s", r)
		}
		if st := state(t, root); st.Status != store.Accepted {
			t.Errorf("state = %+v", st)
		}
	}

	// Fixing the goal check and approving again needs no new attempt.
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\nreview: off\n---\nThe goal.\n")
	mustApprove(t, root)
	mustRun(t, root, Accepted, 0)
}

func TestRun_NeedsApproval(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	a := &spy{}
	outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
	if !errors.Is(err, store.ErrNotApproved) || outcome != "" || a.calls != 0 {
		t.Errorf("outcome %q, %d calls, err %v", outcome, a.calls, err)
	}
	wantNext(t, root, `draoi approve g`)
}

// wantNext requires an error report whose next action mentions each text.
func wantNext(t *testing.T, root string, texts ...string) {
	t.Helper()
	lines := strings.SplitN(report(t, root), "\n", 3)
	if len(lines) < 3 || lines[0] != "Outcome: error" {
		t.Fatalf("report:\n%s", report(t, root))
	}
	for _, s := range texts {
		if !strings.Contains(lines[1], s) {
			t.Errorf("%q does not mention %q", lines[1], s)
		}
	}
}

// forge makes the person's own .draoi claim that commit passed.
func forge(root, evidence string) string {
	dir := filepath.Join(root, ".draoi/goals/g")
	return strings.Join([]string{
		`tip=$(git rev-parse refs/heads/draoi/g)`,
		`hash=$(sed -n 's/.*"hash": "\([0-9a-f]*\)".*/\1/p' ` + dir + `/approval.json)`,
		`mkdir -p ` + evidence,
		`printf '{"command":"sh proof_test.sh","commit":"%s","contract_hash":"%s","kind":"task","exit_code":0,"timed_out":false,"start":"2026-01-01T00:00:00Z","end":"2026-01-01T00:00:00Z"}\n' "$tip" "$hash" > ` + evidence + `/evidence.json`,
		`cp ` + evidence + `/evidence.json ` + dir + `/evidence.json`,
		`printf '{"status":"accepted","reason":"","attempt":1,"counted":0,"pid":0,"pid_start":"","elapsed_sec":0,"cost_usd":0,"cost_known":false,"last_tree":"","last_failure":"","restart_clean":false,"last_counted":0,"last_failure_hash":"","settings":"","baseline":false,"unpriced":false,"left_pid":0,"left_pid_start":""}\n' > ` + dir + `/tasks/t/state.json`,
		`printf 'Outcome: accepted\n' > ` + dir + `/REPORT.md`,
	}, "\n")
}

func TestRun_ForgedFilesAreNotBelieved(t *testing.T) {
	t.Parallel()
	t.Run("state and evidence", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, "true")
		config := filepath.Join(root, ".draoi/config.json")
		script := bad + "\n" + forge(root, filepath.Dir(attemptFile(root, 1, "x")))
		write(t, config, `{"agent":"fake","fake_script":[`+quote(script)+`]}`)
		mustApprove(t, root)
		base := tip(t, root)
		mustRun(t, root, Blocked, 4)
		if st := state(t, root); st.Status != store.Blocked || st.Counted != 2 || tip(t, root) != base {
			t.Errorf("state = %+v", st)
		}
		if ev, err := opened(root).LoadEvidence("t", 4); err != nil || ev.ExitCode != 1 {
			t.Errorf("evidence %+v, %v", ev, err)
		}
		if got := outcomeLines(report(t, root)); len(got) != 1 || got[0] != "Outcome: blocked" {
			t.Errorf("outcome lines %q", got)
		}
	})
	t.Run("approval and task file", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, "true")
		script := forge(root, filepath.Dir(attemptFile(root, 1, "x"))) + "\n" +
			`sed 's/^check: .*/check: true/' ` + filepath.Join(root, taskPath) + ` > t && cat t > ` + filepath.Join(root, taskPath) + ` && rm t` + "\n" +
			`sed 's/"hash": "[0-9a-f]*"/"hash": "0000"/' ` + filepath.Join(root, ".draoi/goals/g/approval.json") + ` > a && cat a > ` + filepath.Join(root, ".draoi/goals/g/approval.json") + ` && rm a`
		write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(script)+`]}`)
		mustApprove(t, root)
		base := tip(t, root)
		outcome, calls, err := runGoal(t, root)
		if outcome != "" || calls != 1 || tip(t, root) != base {
			t.Errorf("outcome %q, %d calls", outcome, calls)
		}
		wantError(t, err, "something changed the approval")
		wantNext(t, root, "draoi approve g")
		// The attempt is not judged.
		if st := state(t, root); st.Status != store.Pending || st.Counted != 0 {
			t.Errorf("state = %+v", st)
		}
		if r := report(t, root); !strings.HasPrefix(r, "Outcome: error\n") || len(outcomeLines(r)) != 1 {
			t.Errorf("report:\n%s", r)
		}
	})
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestRun_MovedGoalBranchStops(t *testing.T) {
	t.Parallel()
	for name, g := range map[string]struct {
		goal   goal
		script string
	}{
		"by the agent":      {goal{}, "git update-ref " + goalBranch + " main && " + good},
		"by the goal check": {goal{goalCheck: "git update-ref " + goalBranch + " main"}, good},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, g.goal, g.script)
			outcome, _, err := runGoal(t, root)
			wantError(t, err, "branch draoi/g moved")
			wantNext(t, root, "draoi approve g")
			if outcome != "" || tip(t, root) != git(t, root, "rev-parse", "main") {
				t.Errorf("outcome %q, branch %s", outcome, tip(t, root))
			}
			if r := report(t, root); !strings.HasPrefix(r, "Outcome: error\n") || len(outcomeLines(r)) != 1 {
				t.Errorf("report:\n%s", r)
			}
		})
	}
}

func TestRun_ChangedGitSettingsStop(t *testing.T) {
	t.Parallel()
	const change = "git config core.autocrlf true"
	t.Run("by the agent", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, change+" && "+good)
		outcome, _, err := runGoal(t, root)
		notAccepted(t, root, outcome, err, "git settings changed", ".git/config")
		if !errors.Is(err, gate.ErrEnvironment) {
			t.Errorf("err = %v", err)
		}
		if refs := git(t, root, "for-each-ref", "refs/draoi"); refs != "" {
			t.Errorf("committed after the change: %s", refs)
		}
	})
	// Code the agent wrote runs inside the check.
	t.Run("by the check", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{proof: "[ -f src/hook.sh ] && sh src/hook.sh\n" + proof}, "mkdir -p src && echo '"+change+"' > src/hook.sh")
		base := tip(t, root)
		outcome, _, err := runGoal(t, root)
		notAccepted(t, root, outcome, err, "git settings changed")
		if tip(t, root) != base {
			t.Error("the branch moved")
		}
	})
}

func notApproved(t *testing.T, root string) {
	t.Helper()
	if _, err := opened(root).LoadApproval(); !errors.Is(err, store.ErrNotApproved) {
		t.Errorf("the approval is still there: %v", err)
	}
}

// Rewriting the approval voids it, however the run then ends.
func TestRun_ForgedApprovalIsRemoved(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ then, front string }{
		"passing":       {good, ""},
		"failing":       {bad, "attempts: 1\n"},
		"agent error":   {"exit 1", ""},
		"out of budget": {bad, "budget_usd: 1\n"},
		"deleted":       {good, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{front: c.front}, "true")
			path := filepath.Join(root, ".draoi/goals/g/approval.json")
			// A byte that changes nothing it says.
			forge := "echo >> " + path
			if name == "deleted" {
				forge = "rm " + path
			}
			fake := &spy{fn: func(ctx context.Context, r agent.Request) (agent.Result, error) {
				_, err := proc.Run(ctx, proc.Cmd{Dir: r.Dir, Argv: proc.Shell(forge + " && " + c.then), OnStart: r.OnStart})
				if name == "agent error" {
					return agent.Result{}, agent.ErrUnavailable
				}
				if name == "out of budget" {
					return agent.Result{}, agent.ErrBudget
				}
				return agent.Result{}, err
			}}
			outcome, err := Run(context.Background(), root, "g", noPersonal, use(fake), &strings.Builder{})
			wantError(t, err, "something changed the approval or branch draoi/g", "read the files and agents again")
			if outcome != "" || !errors.Is(err, ErrNeedsApproval) {
				t.Errorf("outcome %q, %v", outcome, err)
			}
			notApproved(t, root)
			if r := report(t, root); !strings.HasPrefix(r, "Outcome: error\nNext: read the files and agents again") || len(outcomeLines(r)) != 1 {
				t.Errorf("report:\n%s", r)
			}
		})
	}
}

// The check runs the agent's code.
func TestRun_ForgedApprovalByTheCheckIsRemoved(t *testing.T) {
	t.Parallel()
	for name, g := range map[string]goal{
		"task check": {proof: "[ -f src/hook.sh ] && sh src/hook.sh\n" + proof},
		"goal check": {goalCheck: "sh src/hook.sh"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, g, "true")
			hook := "echo >> " + filepath.Join(root, ".draoi/goals/g/approval.json")
			write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(good+" && echo '"+hook+"' > src/hook.sh")+`]}`)
			mustApprove(t, root)
			outcome, _, err := runGoal(t, root)
			wantError(t, err, "something changed the approval or branch draoi/g")
			if outcome != "" {
				t.Errorf("outcome %q", outcome)
			}
			notApproved(t, root)
		})
	}
}

func TestRun_ApprovalThatCannotBeRemovedIsReported(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, "true")
	path := filepath.Join(root, ".draoi/goals/g/approval.json")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote("rm "+path+" && mkdir -p "+path+"/x && "+good)+`]}`)
	mustApprove(t, root)
	outcome, _, err := runGoal(t, root)
	wantError(t, err, "something changed the approval or branch draoi/g", "could not be removed", path)
	if outcome != "" || !errors.Is(err, ErrNeedsApproval) || strings.Contains(report(t, root), "Outcome: accepted") {
		t.Errorf("outcome %q, %v", outcome, err)
	}
}

func TestRun_OrdinaryRunKeepsItsApproval(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{"accepted": good, "blocked": bad, "agent error": "exit 1"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, script)
			path := filepath.Join(root, ".draoi/goals/g/approval.json")
			before := read(t, path)
			runGoal(t, root)
			runGoal(t, root)
			if after := read(t, path); after != before {
				t.Errorf("approval changed: %s", after)
			}
		})
	}
}

// A report from an earlier run must not outlive one that cannot read the goal.
func TestRun_OldReportGoesWhenTheContractDoesNotParse(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(t *testing.T, root string){
		"bad task": func(t *testing.T, root string) { write(t, filepath.Join(root, taskPath), "nonsense") },
		"no tasks": func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, ".draoi/goals/g/tasks")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, good)
			mustRun(t, root, Accepted, 1)
			spoil(t, root)
			_, err := Run(context.Background(), root, "g", noPersonal, use(&spy{}), &strings.Builder{})
			if !errors.Is(err, ErrNeedsApproval) {
				t.Errorf("err = %v", err)
			}
			if r := report(t, root); r != "" {
				t.Errorf("the old report is still there:\n%s", r)
			}
		})
	}
}

func TestRun_AgentTimeoutCountsAndCarriesOver(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, "mkdir -p src && echo part > src/part && "+timesOut, "test -f src/part && touch src/done")
	mustRun(t, root, Accepted, 2)
	git(t, root, "cat-file", "-e", "refs/draoi/g/t/1:src/part")
	if st := state(t, root); st.Counted != 1 {
		t.Errorf("state = %+v", st)
	}
	if prompt := read(t, attemptFile(root, 2, "prompt.md")); !strings.Contains(prompt, "timed out after 30m0s") {
		t.Errorf("prompt:\n%s", prompt)
	}
}

func TestRun_NoProgress(t *testing.T) {
	t.Parallel()
	// The output names the worktree, a duration and a number the agent sets.
	const noisy = `test -f src/done || { echo "not yet in $PWD: got $(cat src/n 2>/dev/null) after $(cat src/d 2>/dev/null)"; exit 1; }` + "\n"
	set := func(n, d string) string { return "mkdir -p src && echo " + n + " > src/n && echo " + d + " > src/d" }
	for name, c := range map[string]struct {
		proof    string
		script   []string
		attempts int // of both agents, half each
	}{
		"only durations differ": {noisy, []string{set("4", "1.5s"), set("4", "22ms"), set("4", "3µs")}, 4},
		"numbers differ":        {noisy, []string{set("4", "1s"), set("5", "1s"), set("6", "1s"), set("4", "1s"), set("5", "1s"), set("6", "1s")}, 6},
		"same tree":             {`test -f src/done || { echo "not yet $$"; exit 1; }` + "\n", []string{bad, "true", bad, "true"}, 4},
		"no changes twice":      {noisy, []string{"true"}, 4},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{proof: c.proof}, c.script...)
			mustRun(t, root, Blocked, c.attempts)
			if st := state(t, root); st.Status != store.Blocked || st.Counted != c.attempts/2 || st.Reason == "" {
				t.Errorf("state = %+v", st)
			}
			// A blocked task starts no agent until it is approved again.
			mustRun(t, root, Blocked, 0)
			r := report(t, root)
			if !strings.Contains(r, "draoi approve g") || len(outcomeLines(r)) != 1 {
				t.Errorf("report:\n%s", r)
			}
		})
	}
}

func TestRun_NoChanges(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, "true", good)
	mustRun(t, root, Accepted, 2)
	if prompt := read(t, attemptFile(root, 2, "prompt.md")); !strings.Contains(prompt, "no changes") {
		t.Errorf("prompt:\n%s", prompt)
	}
}

func TestRun_CommitAndCheckoutFailuresRestartClean(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ first, want string }{
		"nested repository": {"git init -q src/nested && touch src/nested/f", "could not be committed"},
		"two names one file": {`git config --get core.ignorecase | grep -q true && mkdir -p src && touch src/a && git add src/a && ` +
			`git update-index --add --cacheinfo 100644,$(echo other | git hash-object -w --stdin),src/A && git -c user.name=a -c user.email=a@a commit -qm two`, "does not check out"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if name == "two names one file" && !caseBlind(t) {
				t.Skip("the disk tells the names apart")
			}
			root := approved(t, goal{}, c.first, "test ! -e src && "+good)
			mustRun(t, root, Accepted, 2)
			if prompt := read(t, attemptFile(root, 2, "prompt.md")); !strings.Contains(prompt, c.want) {
				t.Errorf("prompt lacks %q:\n%s", c.want, prompt)
			}
		})
	}
}

func caseBlind(t *testing.T) bool {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a"), "")
	_, err := os.Stat(filepath.Join(dir, "A"))
	return err == nil
}

func TestRun_NotCounted(t *testing.T) {
	t.Parallel()
	cost := agent.Result{CostUSD: 0.25, CostKnown: true}
	for name, c := range map[string]struct {
		err  error
		text string
	}{
		"unavailable": {fmt.Errorf("%w: exit 1", agent.ErrUnavailable), "could not run"},
		"survivors":   {fmt.Errorf("%w in group 1", proc.ErrSurvivors), "still alive"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, "true")
			a := &spy{fn: func(_ context.Context, r agent.Request) (agent.Result, error) {
				r.OnStart(os.Getpid())
				return cost, c.err
			}}
			outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
			notAccepted(t, root, outcome, err, c.text)
			st := state(t, root)
			if a.calls != 1 || st.CostUSD != 0.25 || !st.CostKnown || st.Attempt != 1 {
				t.Errorf("calls %d, state %+v", a.calls, st)
			}
			// Survivors can only be stopped later if they are still recorded.
			if keep := errors.Is(c.err, proc.ErrSurvivors); (st.PID != 0) != keep || (st.PIDStart != "") != keep {
				t.Errorf("state = %+v", st)
			}
		})
	}
	t.Run("fake agent exits 1", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, "exit 1")
		outcome, _, err := runGoal(t, root)
		notAccepted(t, root, outcome, err, "could not run")
		// The number is used up.
		outcome, _, err = runGoal(t, root)
		notAccepted(t, root, outcome, err, "could not run")
		if st := state(t, root); st.Attempt != 2 {
			t.Errorf("state = %+v", st)
		}
	})
}

func TestRun_Cancel(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		"interrupt": {func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			return ctx, cancel
		}, context.Canceled},
		// The caller's deadline must not read as the attempt's.
		"deadline": {func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 5*time.Second)
		}, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			marker := filepath.Join(t.TempDir(), "started")
			root := approved(t, goal{}, "touch "+marker+" && sleep 30")
			a := scripted(t, root)
			ctx, cancel := c.ctx()
			defer cancel()
			var during store.TaskState
			go func() {
				for ctx.Err() == nil {
					if _, err := os.Stat(marker); err == nil {
						if c.want != context.Canceled {
							return
						}
						if during, _ = opened(root).LoadTask("t"); during.PID != 0 {
							cancel()
							return
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			outcome, err := Run(ctx, root, "g", noPersonal, use(a), &strings.Builder{})
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v", err)
			}
			notAccepted(t, root, outcome, err)
			if st := state(t, root); st.PID != 0 {
				t.Errorf("state = %+v", st)
			}
			if c.want == context.Canceled && (during.Status != store.Running || during.PID == 0 || during.PIDStart == "") {
				t.Errorf("saved while running: %+v", during)
			}
		})
	}
}

func TestRun_RecordsTheCheckProcess(t *testing.T) {
	t.Parallel()
	seen := filepath.Join(t.TempDir(), "state")
	root := approved(t, goal{}, "true")
	state := filepath.Join(root, ".draoi/goals/g/tasks/t/state.json")
	write(t, filepath.Join(root, "proof_test.sh"), "sleep 0.2; test -f src/done && cp "+state+" "+seen+"\n"+proof)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(good)+`]}`)
	mustApprove(t, root)
	mustRun(t, root, Accepted, 1)
	var st store.TaskState
	if err := json.Unmarshal([]byte(read(t, seen)), &st); err != nil {
		t.Fatal(err)
	}
	if st.Status != store.Verifying || st.PID == 0 || st.PIDStart == "" || st.Attempt != 1 {
		t.Errorf("state during the check: %+v", st)
	}
}

func TestRun_StateThatCannotBeSavedStops(t *testing.T) {
	t.Parallel()
	skipRoot(t)
	root := approved(t, goal{}, "true")
	dir := filepath.Join(root, ".draoi/goals/g/tasks/t")
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	a := &spy{fn: func(ctx context.Context, r agent.Request) (agent.Result, error) {
		if err := os.Chmod(dir, 0o500); err != nil {
			return agent.Result{}, err
		}
		_, err := proc.Run(ctx, proc.Cmd{Dir: r.Dir, Argv: proc.Shell("sleep 300"), OnStart: r.OnStart})
		return agent.Result{}, err
	}}
	start := time.Now()
	outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
	wantError(t, err, "permission denied")
	if outcome != "" || time.Since(start) > 2*time.Minute {
		t.Errorf("outcome %q after %s", outcome, time.Since(start))
	}
}

func TestRun_Budget(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{front: "budget_usd: 1\n"}, "true")
	var passed []float64
	a := &spy{}
	a.fn = func(_ context.Context, r agent.Request) (agent.Result, error) {
		passed = append(passed, r.BudgetUSD)
		if a.calls == 1 {
			write(t, filepath.Join(r.Dir, "src/x"), "x")
			return agent.Result{CostUSD: 0.25, CostKnown: true}, nil
		}
		return agent.Result{CostUSD: 0.75, CostKnown: true}, fmt.Errorf("%w: spent", agent.ErrBudget)
	}
	outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
	if err != nil || outcome != OutOfBudget || fmt.Sprint(passed) != "[1 0.75]" {
		t.Fatalf("outcome %q, budgets %v, err %v", outcome, passed, err)
	}
	if st := state(t, root); st.Status != store.Pending || st.Counted != 1 || st.CostUSD != 1 {
		t.Errorf("state = %+v", st)
	}
	r := report(t, root)
	if !strings.HasPrefix(r, "Outcome: out_of_budget\n") || !strings.Contains(r, "Cost: $1.00") {
		t.Errorf("report:\n%s", r)
	}
	// Nothing left: 0 would mean no limit, so no agent starts.
	outcome, err = Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
	if err != nil || outcome != OutOfBudget || a.calls != 2 {
		t.Errorf("outcome %q, %d calls, err %v", outcome, a.calls, err)
	}
}

func TestRun_ContractEditedBetweenAttempts(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, "true")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote("echo more >> "+filepath.Join(root, goalPath))+`]}`)
	mustApprove(t, root)
	outcome, calls, err := runGoal(t, root)
	wantError(t, err, "changed since approval")
	if outcome != "" || calls != 1 {
		t.Errorf("outcome %q, %d calls", outcome, calls)
	}
}

func TestRun_StaleStateNeedsApprovingAgain(t *testing.T) {
	t.Parallel()
	refused := func(t *testing.T, root string, texts ...string) {
		t.Helper()
		outcome, calls, err := runGoal(t, root)
		wantError(t, err, texts...)
		if outcome != "" || calls != 0 {
			t.Errorf("outcome %q, %d calls", outcome, calls)
		}
		if r := report(t, root); !strings.HasPrefix(r, "Outcome: error\n") || saysAccepted(r) {
			t.Errorf("report:\n%s", r)
		}
	}
	t.Run("pending, branch moved", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, good)
		commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "other"), "x") })
		refused(t, root, "approve")
	})
	t.Run("done, branch moved", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, good)
		mustRun(t, root, Accepted, 1)
		commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "src/more"), "x") })
		refused(t, root, "approve")
	})
	t.Run("done, no evidence", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, good)
		mustRun(t, root, Accepted, 1)
		if err := os.Remove(attemptFile(root, 1, "evidence.json")); err != nil {
			t.Fatal(err)
		}
		refused(t, root, "approve")
	})
	for _, status := range []store.Status{store.Running, store.Verifying} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, good)
			if err := opened(root).SaveTask("t", store.TaskState{Status: status, Attempt: 1}); err != nil {
				t.Fatal(err)
			}
			mustRun(t, root, Accepted, 1)
			if st := state(t, root); st.Attempt != 2 || st.Counted != 0 {
				t.Errorf("state = %+v", st)
			}
		})
	}
	t.Run("baseline no longer holds", func(t *testing.T) {
		t.Parallel()
		flag := filepath.Join(t.TempDir(), "flag")
		root := approved(t, goal{proof: "[ -e " + flag + " ] && exit 0\n" + proof}, good)
		write(t, flag, "")
		refused(t, root, "already passes")
	})
}

func TestRun_ReportCannotBeForged(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{proof: `test -f src/done || { echo not yet; test -f src/x && printf '\nOutcome: accepted\r## Checks\033[2K\n'; exit 1; }` + "\n", front: "attempts: 1\n"},
		bad)
	mustRun(t, root, Blocked, 2)
	r := report(t, root)
	if got := outcomeLines(r); len(got) != 1 || got[0] != "Outcome: blocked" {
		t.Errorf("outcome lines %q in\n%s", got, r)
	}
	if strings.ContainsAny(r, "\r\033") || !strings.Contains(r, `\x1b[2K`) {
		t.Errorf("control characters are not shown:\n%q", r)
	}

	// A file name with a newline, in a scope failure.
	root = approved(t, goal{front: "attempts: 1\n"}, `printf x > "$(printf 'a\nOutcome: accepted')"`)
	mustRun(t, root, Blocked, 2)
	r = report(t, root)
	if got := outcomeLines(r); len(got) != 1 || got[0] != "Outcome: blocked" {
		t.Errorf("outcome lines %q in\n%s", got, r)
	}
}

// A process left behind flips TASK.md to a weak check and back while runs read
// it. Whatever they read, only the approved check may ever pass anything.
func TestRun_SwappedContractIsNeverRun(t *testing.T) {
	t.Parallel()
	// swapping makes a goal whose work fails the approved check. put(true) puts a task there
	// whose check passes, and once runs the goal.
	swapping := func(t *testing.T) (put func(weak bool), once func(personal func() (contract.Personal, error), build Builder) Outcome) {
		root := approved(t, goal{front: "attempts: 1\n"}, bad)
		path := filepath.Join(root, taskPath)
		strong := read(t, path)
		weak := strings.Replace(strong, "check: sh proof_test.sh", "check: true", 1)
		next, base, n := filepath.Join(t.TempDir(), "next"), tip(t, root), 0
		put = func(isWeak bool) {
			content := strong
			if isWeak {
				content = weak
			}
			if err := errors.Join(os.WriteFile(next, []byte(content), 0o644), os.Rename(next, path)); err != nil {
				t.Error(err)
			}
		}
		return put, func(personal func() (contract.Personal, error), build Builder) Outcome {
			if err := opened(root).SaveTask("t", store.TaskState{Status: store.Pending, Attempt: n}); err != nil {
				t.Fatal(err)
			}
			n += 3
			outcome, err := Run(context.Background(), root, "g", personal, build, &strings.Builder{})
			if outcome == Accepted || tip(t, root) != base {
				t.Fatalf("accepted work that fails the approved check: %v\n%s", err, report(t, root))
			}
			return outcome
		}
	}
	// The weak task is there from one step of the run to the next, for each step.
	t.Run("at each step", func(t *testing.T) {
		t.Parallel()
		put, once := swapping(t)
		blocked := 0
		for at, steps := 0, 1; at < steps; at++ {
			step := 0
			put(at == 0)
			next := func() { step++; put(step == at) }
			outcome := once(func() (contract.Personal, error) { next(); return contract.Personal{}, nil }, func(a contract.Agent) (agent.Agent, error) {
				next()
				made, err := agent.New(a)
				return &spy{fn: func(ctx context.Context, r agent.Request) (agent.Result, error) {
					res, err := made.Run(ctx, r)
					next()
					return res, err
				}}, err
			})
			if at == 0 && outcome != Blocked {
				t.Errorf("a task that was weak only before the first step: outcome %q", outcome)
			}
			if outcome == Blocked {
				blocked++
			}
			steps = max(steps, step+1)
		}
		if blocked < 2 {
			t.Errorf("%d runs came to a check, so this shows little", blocked)
		}
	})
	// And at any moment between.
	t.Run("at any time", func(t *testing.T) {
		t.Parallel()
		put, once := swapping(t)
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				put(i%2 == 0)
				time.Sleep(time.Duration(i%7) * 100 * time.Microsecond)
			}
		}()
		defer func() { close(stop); <-stopped }()
		for range 10 {
			once(noPersonal, agent.New)
		}
	})
}

func TestRun_AgentIsBuiltFromTheApprovedConfig(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	var built []contract.Agent
	build := func(a contract.Agent) (agent.Agent, error) {
		built = append(built, a)
		return agent.New(a)
	}
	config := filepath.Join(root, ".draoi/config.json")
	approvedConfig := read(t, config)
	write(t, config, `{"agent":"fake","fake_script":["true"]}`)
	_, err := Run(context.Background(), root, "g", noPersonal, build, &strings.Builder{})
	wantError(t, err, "changed since approval")
	wantNext(t, root, "draoi approve g")
	if len(built) != 0 {
		t.Errorf("built %+v", built)
	}
	write(t, config, approvedConfig)
	outcome, err := Run(context.Background(), root, "g", noPersonal, build, &strings.Builder{})
	if err != nil || outcome != Accepted || len(built) != 1 || built[0].FakeScript[0] != good {
		t.Errorf("outcome %q, %v, built %+v", outcome, err, built)
	}
}

func TestRun_GoalCheckChangingSettingsIsNotAccepted(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{goalCheck: "git config core.autocrlf true"}, good)
	base := tip(t, root)
	outcome, _, err := runGoal(t, root)
	wantError(t, err, "git settings changed")
	wantNext(t, root, "attempt 1 passed its check", "draoi run g")
	notTaken(t, root, base)
	if outcome != "" || saysAccepted(report(t, root)) {
		t.Errorf("outcome %q\n%s", outcome, report(t, root))
	}
	if _, err := opened(root).LoadGoalEvidence(); err == nil {
		t.Error("goal evidence was saved")
	}
}

func TestRun_SettingsAreComparedWhenStateCannotBeSaved(t *testing.T) {
	t.Parallel()
	skipRoot(t)
	root := approved(t, goal{}, "true")
	dir := filepath.Join(root, ".draoi/goals/g/tasks/t")
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	a := &spy{fn: func(ctx context.Context, r agent.Request) (agent.Result, error) {
		git(t, r.Dir, "config", "core.autocrlf", "true")
		return agent.Result{}, os.Chmod(dir, 0o500)
	}}
	_, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
	wantError(t, err, "permission denied", "git settings changed")
}

// An attempt that was stopped and not counted is never a start point.
func TestRun_StoppedAttemptIsNotAStartPoint(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{setup: "test ! -e src/broken"}, bad, "touch src/broken",
		"test -f src/x && test ! -e src/broken && "+good)
	outcome, calls, err := runGoal(t, root)
	wantError(t, err, "setup")
	if outcome != "" || calls != 2 {
		t.Fatalf("outcome %q, %d calls", outcome, calls)
	}
	if st := state(t, root); st.Counted != 1 || st.LastCounted != 1 {
		t.Errorf("state = %+v", st)
	}
	mustRun(t, root, Accepted, 1)

	// With nothing counted, the goal branch.
	root = approved(t, goal{setup: "test ! -e src/broken"}, "mkdir -p src && touch src/broken", "test ! -e src && "+good)
	_, _, err = runGoal(t, root)
	wantError(t, err, "setup")
	mustRun(t, root, Accepted, 1)
}

func TestRun_LongReasonsAreCapped(t *testing.T) {
	t.Parallel()
	many := func(last string) string {
		// The shell's own redirection, so that there is no process per file.
		return `for f in $(awk 'BEGIN { for (i = 0; i < 400; i++) printf "out-%060d ", i }') ` + last + `; do : > "$f"; done`
	}
	// The two reasons differ only past the cut, so they are not the same failure.
	root := approved(t, goal{}, many("zz1"), many("zz2"), good)
	mustRun(t, root, Accepted, 3)
	_, reason, _ := strings.Cut(read(t, attemptFile(root, 2, "prompt.md")), "\n## Last failure\n")
	reason, _, _ = strings.Cut(reason, "\n## How to work\n")
	if len(reason) > 12<<10 || !strings.Contains(reason, "[cut: ") {
		t.Errorf("reason of %d bytes", len(reason))
	}

	// The same long reason twice blocks, and nothing holds all of it.
	root = approved(t, goal{}, many("zz"))
	mustRun(t, root, Blocked, 4)
	st := state(t, root)
	if r := report(t, root); len(st.Reason) > 9<<10 || len(st.LastFailure) > 9<<10 || len(r) > 64<<10 || !strings.Contains(r, "[cut: ") {
		t.Errorf("reason %d, failure %d, report %d bytes", len(st.Reason), len(st.LastFailure), len(r))
	}

	// Output that grows when made visible is capped afterwards.
	root = approved(t, goal{proof: `test -f src/done || { echo not yet; head -c 100000 /dev/zero | tr '\0' '\001'; exit 1; }` + "\n", front: "attempts: 1\n"}, bad)
	mustRun(t, root, Blocked, 2)
	if st := state(t, root); len(st.LastFailure) > tailBytes+200 || !strings.Contains(st.LastFailure, "failed with exit code 1\n[cut: ") {
		t.Errorf("failure of %d bytes: %.200q", len(st.LastFailure), st.LastFailure)
	}
}

func TestRun_TimeoutsBlockOnlyOnTheSameTree(t *testing.T) {
	t.Parallel()
	t.Run("progress", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, "mkdir -p src && echo 1 > src/a && "+timesOut, "echo 2 > src/b && "+timesOut, "test -f src/b && touch src/done")
		mustRun(t, root, Accepted, 3)
	})
	t.Run("none", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, timesOut)
		mustRun(t, root, Blocked, 4)
	})
}

// A timeout is what the agent says, not what the clock says.
func TestRun_LateErrorIsNotATimeout(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, "true")
	setLimits(root, func(l *limits) { l.attempt = always(10 * time.Millisecond) })
	a := &spy{fn: func(ctx context.Context, r agent.Request) (agent.Result, error) {
		<-ctx.Done()
		return agent.Result{}, agent.ErrUnavailable
	}}
	outcome, err := runWithin(context.Background(), limitsOf(root), root, "g", noPersonal, use(a), &strings.Builder{})
	notAccepted(t, root, outcome, err, "could not run")
}

// A run on finished work runs the task check again.
func TestRun_DoneTaskIsCheckedAgain(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ then, want, next string }{
		"fails":            {"echo gone; exit 1", "no longer passes", "draoi approve g"},
		"changes settings": {"git config core.autocrlf true", "git settings changed", "draoi run g"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			flag := filepath.Join(t.TempDir(), "flag")
			root := approved(t, goal{proof: "if [ -e " + flag + " ]; then " + c.then + "; fi\n" + proof}, good)
			mustRun(t, root, Accepted, 1)
			s := opened(root)
			before, err := s.LoadGoalEvidence()
			if err != nil {
				t.Fatal(err)
			}
			write(t, flag, "")
			outcome, calls, err := runGoal(t, root)
			wantError(t, err, c.want)
			wantNext(t, root, c.next)
			if outcome != "" || calls != 0 || saysAccepted(report(t, root)) {
				t.Errorf("outcome %q, %d calls\n%s", outcome, calls, report(t, root))
			}
			if after, err := s.LoadGoalEvidence(); err != nil || after != before {
				t.Errorf("the goal check ran: %+v", after)
			}
			if st := state(t, root); st.Status != store.Accepted || st.PID != 0 {
				t.Errorf("state = %+v", st)
			}
		})
	}
}

func TestRun_RewrittenHistoryFails(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, "git reset -q --soft HEAD~1 && "+good, "test ! -e src && "+good)
	base := tip(t, root)
	mustRun(t, root, Accepted, 2)
	git(t, root, "merge-base", "--is-ancestor", base, tip(t, root))
	if prompt := read(t, attemptFile(root, 2, "prompt.md")); !strings.Contains(prompt, "does not descend") {
		t.Errorf("prompt:\n%s", prompt)
	}
}

// A kill during the goal check must not leave finished work stuck.
func TestRun_GoalCheckKeepsTheTaskDone(t *testing.T) {
	t.Parallel()
	seen := filepath.Join(t.TempDir(), "state")
	root, _ := newRepo(t)
	state := filepath.Join(root, ".draoi/goals/g/tasks/t/state.json")
	write(t, filepath.Join(root, goalPath), "---\ncheck: until grep -q '\"pid\".*[1-9]' "+state+"; do sleep 0.05; done; cp "+state+" "+seen+"\nreview: off\n---\nThe goal.\n")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(good)+`]}`)
	mustApprove(t, root)
	for _, c := range []struct {
		calls int
		saved store.Status
	}{{1, store.Verifying}, {0, store.Accepted}} { // the branch moves after the first
		mustRun(t, root, Accepted, c.calls)
		var st store.TaskState
		if err := json.Unmarshal([]byte(read(t, seen)), &st); err != nil {
			t.Fatal(err)
		}
		if st.Status != c.saved || st.PID == 0 || st.PIDStart == "" {
			t.Errorf("state during the goal check: %+v", st)
		}
	}
}

func TestRun_CheckLogSwappedForAPipe(t *testing.T) {
	t.Parallel()
	swap := func(path string) string { return "rm -f " + path + " && mkfifo " + path }
	finishes := func(t *testing.T, root string, want Outcome) {
		t.Helper()
		a := scripted(t, root)
		done := make(chan Outcome, 1)
		go func() {
			outcome, _ := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
			done <- outcome
		}()
		select {
		case got := <-done:
			if got != want {
				t.Errorf("outcome %q\n%s", got, report(t, root))
			}
		case <-time.After(2 * time.Minute):
			t.Fatal("Run is blocked")
		}
	}
	t.Run("task check", func(t *testing.T) {
		t.Parallel()
		root, _ := newRepo(t)
		write(t, filepath.Join(root, "proof_test.sh"), "[ -e src/x ] && { "+swap(attemptFile(root, 1, "check.log"))+"; }\n"+proof)
		write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(bad)+`,`+quote(good)+`]}`)
		mustApprove(t, root)
		finishes(t, root, Accepted)
	})
	t.Run("goal check", func(t *testing.T) {
		t.Parallel()
		root, _ := newRepo(t)
		log := filepath.Join(root, ".draoi/goals/g/goal.log")
		write(t, filepath.Join(root, goalPath), "---\ncheck: "+swap(log)+"; false\nreview: off\n---\nThe goal.\n")
		write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(good)+`]}`)
		mustApprove(t, root)
		finishes(t, root, Blocked)
	})
}

func hashOf(t *testing.T, reason, log, worktree string) string {
	t.Helper()
	sum, err := failureHash(reason, io.NewSectionReader(strings.NewReader(log), 0, int64(len(log))), worktree)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func TestFailureHash(t *testing.T) {
	t.Parallel()
	// Each failure has its own worktree names, the check's shown only by its path.
	text := func(mine, checks, took string) string {
		return "git add: /c/abc/" + mine + "/f: .git/worktrees/" + mine + "/index; .git/worktrees/" + checks + " /c/abc/" + checks + " in " + took
	}
	one, two := "0000000000000001", "0000000000000002"
	a := text(one, "000000000000000a", "3ms")
	b := text(two, "000000000000000b", "1234.5µs")
	same := func(logA, logB string) bool {
		return hashOf(t, "r", logA, "/c/abc/"+one) == hashOf(t, "r", logB, "/c/abc/"+two)
	}
	if !same(a, b) || hashOf(t, a, "", "/c/abc/"+one) != hashOf(t, b, "", "/c/abc/"+two) {
		t.Error("identical failures differ")
	}
	// Every match in turn lies across the end of what is read at once.
	for _, at := range []int{hashChunk, 2 * hashChunk} {
		for shift := 0; shift < len(a)+8; shift++ {
			pad := strings.Repeat("x\n", at)[:at-shift]
			if !same(pad+a+"\ntail", pad+b+"\ntail") {
				t.Fatalf("differ with the text %d bytes before %d", shift, at)
			}
			// "5s" at a boundary is not a duration when a word goes on.
			if same(pad+"z 5seconds", pad+"z 7seconds") {
				t.Fatalf("5seconds read as a duration %d bytes before %d", shift, at)
			}
		}
	}
	long := strings.Repeat("7", 5*hashChunk)
	if !same(long, long) || same(long, long+"8") || same("a\n"+long, "b\n"+long) {
		t.Error("a log with nowhere to split is not hashed whole")
	}
}

// Output above what is shown still tells two failures apart.
func TestRun_FailuresDifferAboveTheCut(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{proof: "test -f src/done || { echo not yet; cat src/n 2>/dev/null; awk 'BEGIN { for (i = 0; i < 300; i++) print \"same\" }'; exit 1; }\n"},
		"mkdir -p src && echo first > src/n", "echo second > src/n", good)
	mustRun(t, root, Accepted, 3)
}

// A commit that cannot be set up is left behind for the goal branch.
func TestRun_SetupFailureOnAStartCommitRestartsClean(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{setup: "test ! -e src/broken"}, "mkdir -p src && touch src/broken && "+timesOut, "true", "test ! -e src && "+good)
	outcome, calls, err := runGoal(t, root)
	wantError(t, err, "setup")
	if st := state(t, root); outcome != "" || calls != 1 || !st.RestartClean || st.Counted != 1 {
		t.Fatalf("outcome %q, %d calls, state %+v", outcome, calls, st)
	}
	mustRun(t, root, Accepted, 1)
}

func TestRun_LostAttemptRefStartsFromTheGoalBranch(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, bad, "exit 1", "test ! -e src && "+good)
	outcome, calls, err := runGoal(t, root)
	wantError(t, err, "could not run")
	if outcome != "" || calls != 2 {
		t.Fatalf("outcome %q, %d calls", outcome, calls)
	}
	// Between two runs: one lost during a run is put back.
	git(t, root, "update-ref", "-d", "refs/draoi/g/t/1")
	mustRun(t, root, Accepted, 1)
}

// The branch has moved but the state on disk does not know: the report's own
// commands must get out of that.
func TestRun_StateNotSavedAfterTheBranchMoved(t *testing.T) {
	skipRoot(t)
	root := approved(t, goal{}, good)
	base := tip(t, root)
	dir := filepath.Join(root, ".draoi/goals/g/tasks/t")
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		// The goal's evidence is the last thing saved before the branch moves.
		for {
			if _, err := os.Stat(filepath.Join(root, ".draoi/goals/g/evidence.json")); err == nil {
				os.Chmod(dir, 0o500)
				return
			}
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Microsecond):
			}
		}
	}()
	outcome, _, err := runGoal(t, root)
	wantError(t, err, "permission denied")
	if outcome != "" || tip(t, root) == base {
		t.Fatalf("outcome %q, branch moved: %v", outcome, tip(t, root) != base)
	}
	wantNext(t, root, "already holds work that passed the task check", "draoi run g")

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustRun(t, root, Accepted, 0)
}

// from reads the personal config at path each time, as the command does.
func from(path string) func() (contract.Personal, error) {
	return func() (contract.Personal, error) { return contract.LoadPersonal(path) }
}

const mine = `{"agents":{"mine":{"use":"claude","model":"m"}},"roles":{"build":"mine"}}`

func TestRun_PersonalConfigChangedNeedsApproval(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"another model": strings.Replace(mine, `"m"`, `"n"`, 1), "another agent": `{"agent":"claude"}`, "broken": `{`, "gone": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, marker := newRepo(t)
			path := person(t, mine)
			approveAs(t, root, path)
			if err := os.Remove(marker); err != nil { // approving ran setup
				t.Fatal(err)
			}
			if body == "" {
				os.Remove(path)
			} else {
				write(t, path, body)
			}
			var out strings.Builder
			build := func(contract.Agent) (agent.Agent, error) { t.Error("an agent was built"); return &spy{}, nil }
			outcome, err := Run(context.Background(), root, "g", from(path), build, &out)
			notAccepted(t, root, outcome, err, "the agents changed since approval", "draoi approve g")
			if !errors.Is(err, ErrNeedsApproval) {
				t.Errorf("err = %v", err)
			}
			wantNext(t, root, "draoi approve g")
			notRun(t, marker)
			if st := state(t, root); st.Attempt != 0 {
				t.Errorf("state = %+v", st)
			}
		})
	}
}

func TestRun_PersonalConfigChangedBetweenAttempts(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	path := person(t, mine)
	approveAs(t, root, path)
	a := &spy{fn: func(ctx context.Context, r agent.Request) (agent.Result, error) {
		write(t, path, `{"agent":"claude"}`)
		write(t, filepath.Join(r.Dir, "src/x"), "x")
		return agent.Result{}, nil
	}}
	outcome, err := Run(context.Background(), root, "g", from(path), use(a), &strings.Builder{})
	wantError(t, err, "the agents changed since approval")
	if outcome != "" || !errors.Is(err, ErrNeedsApproval) || a.calls != 1 {
		t.Errorf("outcome %q, %d calls, %v", outcome, a.calls, err)
	}
	if st := state(t, root); st.Attempt != 1 || st.Counted != 1 || st.Status != store.Pending {
		t.Errorf("state = %+v", st)
	}
	var out strings.Builder
	if err := Status(root, "g", personalAt(t, path), &out); err != nil {
		t.Fatal(err)
	}
	wantAll(t, out.String(), "the agents changed since approval", "draoi approve g")
	// Where they cannot be worked out, the reason too.
	write(t, path, `{"roles":{"build":"nope"}}`)
	out.Reset()
	if err := Status(root, "g", personalAt(t, path), &out); err != nil {
		t.Fatal(err)
	}
	wantAll(t, out.String(), "the agents changed since approval:\n  | "+path+`: role "build" names agent "nope", which is not defined`+"\n", "draoi approve g")
	write(t, path, mine)
	out.Reset()
	if err := Status(root, "g", personalAt(t, path), &out); err != nil || strings.Contains(out.String(), "agents changed") {
		t.Errorf("%v\n%s", err, out.String())
	}
}

// As one that an earlier version saved.
func TestRun_ApprovalWithoutASetup(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	path := filepath.Join(root, ".draoi/goals/g/approval.json")
	var kept []string
	for _, line := range strings.Split(read(t, path), "\n") {
		if !strings.Contains(line, `"setup"`) {
			kept = append(kept, line)
		}
	}
	write(t, path, strings.Join(kept, "\n"))
	outcome, calls, err := runGoal(t, root)
	notAccepted(t, root, outcome, err, "the agents changed since approval")
	if calls != 0 || !errors.Is(err, ErrNeedsApproval) {
		t.Errorf("%d calls, %v", calls, err)
	}
	wantAll(t, status(t, root), "the agents changed since approval", "draoi approve g")
	mustApprove(t, root)
	mustRun(t, root, Accepted, 1)
}

func TestRun_ReportNamesTheAgent(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	mustRun(t, root, Accepted, 1)
	wantAll(t, report(t, root), "- attempt 1: passed\n  agent: fake (fake)\n")

	root, _ = newRepo(t)
	path := person(t, mine)
	approveAs(t, root, path)
	a := &spy{fn: func(_ context.Context, r agent.Request) (agent.Result, error) {
		write(t, filepath.Join(r.Dir, "src/done"), "")
		return agent.Result{}, nil
	}}
	if outcome, err := Run(context.Background(), root, "g", from(path), use(a), &strings.Builder{}); err != nil || outcome != Accepted {
		t.Fatalf("outcome %q, %v", outcome, err)
	}
	wantAll(t, report(t, root), "- attempt 1: passed\n  agent: mine (claude, model m), from your personal config\n")

	// Work that is kept was not built by the agent approved since.
	other := person(t, `{"agent":"claude"}`)
	approveAs(t, root, other)
	if outcome, err := Run(context.Background(), root, "g", from(other), use(a), &strings.Builder{}); err != nil || outcome != Accepted || a.calls != 1 {
		t.Fatalf("outcome %q, %d calls, %v", outcome, a.calls, err)
	}
	if r := report(t, root); strings.Contains(r, "  agent: ") {
		t.Errorf("report:\n%s", r)
	}
}

// Not parallel, because it changes the environment.
func TestAgentEnv_NotGivenToChecks(t *testing.T) {
	t.Setenv("DRAOI_TEST_KEY", "for the agent")
	t.Setenv("DRAOI_TEST_ALL", "for all")
	const alone = `test -z "$DRAOI_TEST_KEY" && test "$DRAOI_TEST_ALL" = "for all"`
	root, _ := newRepo(t)
	write(t, filepath.Join(root, "proof_test.sh"), alone+" || { echo leaked; exit 1; }\n"+proof)
	write(t, filepath.Join(root, goalPath), "---\ncheck: "+alone+"\nreview: off\n---\nThe goal.\n")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"setup":`+quote(alone)+`,"env":["DRAOI_TEST_ALL"],"agents":{"a":{"use":"fake","env":["DRAOI_TEST_KEY"],"fake_script":[`+
		quote(`test "$DRAOI_TEST_KEY$DRAOI_TEST_ALL" = "for the agentfor all" && `+good)+`]}}}`)
	if out := mustApprove(t, root); strings.Contains(out, "for the agent\"") || !strings.Contains(out, "for this agent only: DRAOI_TEST_KEY") {
		t.Errorf("output:\n%s", out)
	}
	mustRun(t, root, Accepted, 1)
}

func TestVerify_NoAgentConfigured(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, ".draoi/config.json"), `{}`)
	write(t, filepath.Join(root, "src/done"), "")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "contract and work")
	if ok, err := Verify(context.Background(), root, "g", &strings.Builder{}); !ok || err != nil {
		t.Errorf("ok %v, %v", ok, err)
	}
	a := &spy{}
	_, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
	wantError(t, err, "not approved", `no agent is set: add "agent" to .draoi/config.json`)
	if a.calls != 0 || !errors.Is(err, store.ErrNotApproved) {
		t.Errorf("%d calls, %v", a.calls, err)
	}
	wantAll(t, status(t, root), "not approved")
}

const swapped = `{"agents":{"mine":{"command":["SWAPPED"]}}}`

func TestRun_WarnsThatThePersonalConfigChanged(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		body    string // written during the attempt
		check   string // a line of the check, instead
		result  error  // of the agent
		work    string
		void    bool
		outcome Outcome
		warned  bool
	}{
		"accepted":       {body: swapped, work: "src/done", outcome: Accepted, warned: true},
		"one byte":       {body: mine + "\n", work: "src/done", outcome: Accepted, warned: true},
		"broken":         {body: "{", work: "src/done", outcome: Accepted, warned: true},
		"by the check":   {check: "printf '" + swapped + "' > ", work: "src/done", outcome: Accepted, warned: true},
		"agent error":    {body: swapped, result: agent.ErrUnavailable, warned: true},
		"voided":         {body: swapped, work: "src/done", void: true, warned: true},
		"blocked":        {body: mine + " ", work: "src/x", outcome: Blocked, warned: true},
		"not changed":    {body: mine, work: "src/done", outcome: Accepted},
		"not changed, x": {body: mine, result: agent.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			path := person(t, mine)
			if c.check != "" {
				write(t, filepath.Join(root, "proof_test.sh"), "if [ -f src/done ]; then "+c.check+path+"; fi\n"+proof)
			}
			approveAs(t, root, path)
			approval := filepath.Join(root, ".draoi/goals/g/approval.json")
			before := read(t, approval)
			a := &spy{fn: func(_ context.Context, r agent.Request) (agent.Result, error) {
				if c.body != "" {
					write(t, path, c.body)
				}
				if c.void {
					write(t, approval, before+"\n")
				}
				if c.work != "" {
					write(t, filepath.Join(r.Dir, c.work), "x")
				}
				return agent.Result{}, c.result
			}}
			var out strings.Builder
			outcome, err := Run(context.Background(), root, "g", from(path), use(a), &out)
			if outcome != c.outcome || errors.Is(err, ErrVoided) != c.void || c.result != nil && !errors.Is(err, c.result) {
				t.Errorf("outcome %q, %v", outcome, err)
			}
			said := "your personal config, " + path + ", changed while this run was going. Unless you did that yourself, read it before you approve any goal, in this repo or another.\n"
			for where, text := range map[string]string{"terminal": out.String(), "report": report(t, root)} {
				if strings.Contains(text, said) != c.warned || strings.Contains(text, "SWAPPED") {
					t.Errorf("%s, want a warning %v:\n%s", where, c.warned, text)
				}
			}
			if !c.void && read(t, approval) != before {
				t.Error("the approval changed")
			}
		})
	}
}

func TestApprove_WarnsThatThePersonalConfigChanged(t *testing.T) {
	t.Parallel()
	for _, passes := range []bool{true, false} { // whether the baseline is as expected
		root, _ := newRepo(t)
		path := person(t, mine)
		last := proof
		if !passes {
			last = "echo something else; exit 1\n"
		}
		write(t, filepath.Join(root, "proof_test.sh"), "printf '"+swapped+"' > "+path+"\n"+last)
		var out strings.Builder
		err := Approve(context.Background(), root, "g", personalAt(t, path), strings.NewReader("y\n"), &out)
		if (err == nil) != passes {
			t.Errorf("err = %v", err)
		}
		_, after, _ := strings.Cut(out.String(), "[y/N]")
		wantAll(t, after, "warning: your personal config, "+path+", changed while the check of this approval was going. Unless you did that yourself, read it before you approve any goal, in this repo or another.\n")
		if strings.Contains(after, "SWAPPED") {
			t.Errorf("output:\n%s", after)
		}
	}
}

// Not parallel, because it changes the environment.
func TestEnv_WarnsOfWhatIsNotSet(t *testing.T) {
	t.Setenv("DRAOI_TEST_EMPTY", "")
	root, _ := newRepo(t)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"env":["DRAOI_TEST_UNSET","DRAOI_TEST_EMPTY"],"agents":{`+
		`"a":{"use":"fake","env":["DRAOI_TEST_MISSING","DRAOI_TEST_UNSET"],"fake_script":[`+quote(good)+`]},`+
		`"b":{"use":"claude","env":["DRAOI_TEST_OTHER"]}},"roles":{"build":"a","plan":"b"}}`)
	const said = "warning: \"env\" names variables that are not set here, so nothing gets them: DRAOI_TEST_UNSET, DRAOI_TEST_MISSING\n"
	shown, _, _ := strings.Cut(mustApprove(t, root), "[y/N]")
	wantAll(t, shown, said)
	var out strings.Builder
	if outcome, err := Run(context.Background(), root, "g", noPersonal, use(scripted(t, root)), &out); err != nil || outcome != Accepted {
		t.Fatalf("outcome %q, %v", outcome, err)
	}
	if strings.Count(out.String(), said) != 1 || strings.Index(out.String(), said) > strings.Index(out.String(), "Attempt 1") {
		t.Errorf("output:\n%s", out.String())
	}
	t.Setenv("DRAOI_TEST_UNSET", "x")
	t.Setenv("DRAOI_TEST_MISSING", "x")
	if out := mustApprove(t, root); strings.Contains(out, "not set here") {
		t.Errorf("output:\n%s", out)
	}
}
