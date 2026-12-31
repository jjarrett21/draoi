package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// waitScript has a script wait for files that others make. If none comes the script fails, and
// with it the run.
const waitScript = `wait_for() { for f in "$@"; do i=0; while [ ! -e "$f" ]; do i=$((i+1)); [ $i -gt 6000 ] && { echo "no $f"; exit 9; }; sleep 0.02; done; done; }
`

// squad is the agents of a goal with several tasks: a script for each attempt at each task,
// the last one also for all later attempts. "a review" is what reviews a, and "final review"
// what reviews all of it, which finds nothing if it has no script.
type squad struct {
	scripts map[string][]string
	cost    func(task string, r agent.Request) (agent.Result, error) // after the script, unless nil
	started func(task string)                                        // once its process runs, unless nil

	mu      sync.Mutex
	prompts map[string][]string // of each start, by the same names
}

func (c *squad) Run(ctx context.Context, r agent.Request) (agent.Result, error) {
	who := ""
	for name := range c.scripts {
		if strings.Contains(r.Prompt, "Make "+strings.TrimSuffix(name, " review")+".\n") && strings.HasSuffix(name, " review") == strings.Contains(r.Prompt, "## Your job") {
			who = name
		}
	}
	list := c.scripts[who]
	if strings.Contains(r.Prompt, "\nEach task was reviewed alone") {
		if who, list = "final review", c.scripts["final review"]; list == nil {
			list = []string{"echo '{\"findings\": []}' > " + findingsFile}
		}
	}
	if who == "" {
		return agent.Result{}, fmt.Errorf("no script for this prompt:\n%s", r.Prompt)
	}
	c.mu.Lock()
	if c.prompts == nil {
		c.prompts = map[string][]string{}
	}
	c.prompts[who] = append(c.prompts[who], r.Prompt)
	script := list[min(len(c.prompts[who]), len(list))-1]
	c.mu.Unlock()
	a, err := agent.New(contract.Agent{Name: "fake", Use: "fake", FakeScript: []string{waitScript + script}})
	if err != nil {
		return agent.Result{}, err
	}
	if start := r.OnStart; c.started != nil {
		r.OnStart = func(pid int) { start(pid); c.started(who) }
	}
	res, err := a.Run(ctx, r)
	if err == nil && c.cost != nil {
		return c.cost(who, r)
	}
	return res, err
}

func (c *squad) starts(who string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.prompts[who])
}

// prompt is that of start n, from 0. A panic here would leave the processes of other tests.
func (c *squad) prompt(t *testing.T, who string, n int) string {
	t.Helper()
	if c.starts(who) <= n {
		t.Fatalf("%s started %d times", who, c.starts(who))
	}
	return c.prompts[who][n]
}

func makes(task string) string { return "mkdir -p " + task + " && touch " + task + "/done\n" }

// signs makes a file in dir for each line "[a] Done" of a run's output, named "a-Done".
type signs struct {
	dir string
	mu  sync.Mutex
	b   strings.Builder
}

func (s *signs) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, line := range strings.Split(string(p), "\n") {
		if task, rest, ok := strings.Cut(strings.TrimPrefix(line, "["), "] "); ok {
			word, _, _ := strings.Cut(rest, " ")
			os.WriteFile(filepath.Join(s.dir, task+"-"+strings.TrimSuffix(word, ":")), nil, 0o600)
		}
	}
	return s.b.Write(p)
}

// large is an approved goal with these tasks. front goes into GOAL.md, and change can edit
// the files before the approval. In dir, files show how a run goes: see signs.
func large(t *testing.T, tasks map[string]string, front string, change func(root string)) (root, dir string) {
	t.Helper()
	root, _ = largeRepo(t, tasks)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"]}`)
	if !strings.Contains(front, "review: ") {
		front += "review: off\n"
	}
	write(t, filepath.Join(root, goalPath), "---\ncheck: \"true\"\n"+strings.Replace(front, "review: on\n", "", 1)+"---\nAll.\n")
	if change != nil {
		change(root)
	}
	mustApprove(t, root)
	return root, t.TempDir()
}

func runLarge(t *testing.T, ctx context.Context, root, dir string, c *squad) (Outcome, string, error) {
	t.Helper()
	out := &signs{dir: dir}
	outcome, err := runWithin(ctx, limitsOf(root), root, "g", noPersonal, use(c), out)
	t.Logf("%s\n%v\n%s", out.b.String(), err, report(t, root))
	return outcome, out.b.String(), err
}

func taskState(t *testing.T, root, task string) store.TaskState {
	t.Helper()
	st, err := opened(root).LoadTask(task)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// sound requires that these tasks, in any order, have joined, that at every step the checks
// of all that had joined pass, and that all that is saved fits the branch.
func sound(t *testing.T, root string, want ...string) []store.Join {
	t.Helper()
	s := opened(root)
	j, err := s.LoadJoined()
	if err != nil || j.Next != nil {
		t.Fatalf("joined: %+v, %v", j, err)
	}
	g, _, err := contract.Load(root, "g")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.LoadApproval()
	at := a.BaseCommit
	var ids []string
	for _, one := range j.List {
		ids = append(ids, one.Task)
		at = one.Commit
		dir := filepath.Join(t.TempDir(), "at")
		git(t, root, "worktree", "add", "-q", "--detach", dir, at)
		for _, task := range g.Tasks {
			_, err := os.Stat(filepath.Join(dir, task.Proof[0]))
			in := slices.Contains(ids, task.ID)
			if at != a.BaseCommit && in != (err == nil) {
				t.Errorf("%s has the proof of %s: %v", at, task.ID, err == nil)
			}
			if at == a.BaseCommit || !in {
				continue // accepted before
			}
			cmd := exec.Command("sh", "-c", task.Check)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("the check of %s fails once %s joined: %s", task.ID, one.Task, out)
			}
		}
		git(t, root, "worktree", "remove", "--force", dir)
		if at != a.BaseCommit {
			hash := hashAt(t, root, at, g.View(ids, false))
			if ev, err := s.LoadEvidence(one.Task, one.Attempt); err != nil || ev.Kind != "task" || !ev.Proves(at, hash) {
				t.Errorf("evidence of %s: %+v, %v", one.Task, ev, err)
			}
			if rs, err := s.LoadReviews(one.Task); !g.ReviewOff && (err != nil || settled(rs, at) < 0) {
				t.Errorf("reviews of %s: %+v, %v", one.Task, rs, err)
			}
			if ref := git(t, root, "rev-parse", fmt.Sprintf("refs/draoi/g/%s/%d", one.Task, one.Attempt)); ref != at {
				t.Errorf("attempt %d of %s is at %s", one.Attempt, one.Task, ref)
			}
		}
		if st := taskState(t, root, one.Task); st.Status != store.Accepted || st.Attempt != one.Attempt {
			t.Errorf("state of %s: %+v", one.Task, st)
		}
	}
	if len(g.Proof) > 0 && taskState(t, root, store.Final).Status == store.Accepted {
		if git(t, root, "rev-parse", goalBranch+"^") != at {
			t.Errorf("the goal's proof is not on top of %s", at)
		}
		at = tip(t, root)
	}
	if tip(t, root) != at || recordedTip(t, root) != at {
		t.Errorf("the branch is at %s, recorded %s, the last join at %s", tip(t, root), recordedTip(t, root), at)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, want) {
		t.Fatalf("joined %v, want %v", ids, want)
	}
	for _, task := range g.Tasks {
		st := taskState(t, root, task.ID)
		if st.PID != 0 || st.Settings != "" || st.Status == store.Running || !slices.Contains(ids, task.ID) && st.Status == store.Accepted {
			t.Errorf("state of %s: %+v", task.ID, st)
		}
	}
	return j.List
}

// endsAs requires how a run ended. "" is an error.
func endsAs(t *testing.T, outcome, want Outcome, err error) {
	t.Helper()
	if outcome != want || (err != nil) != (want == "") {
		t.Fatalf("outcome %q, %v; want %q", outcome, err, want)
	}
}

func TestLarge_RunsInParallel(t *testing.T) {
	t.Parallel()
	t.Run("two at once", func(t *testing.T) {
		t.Parallel()
		root, dir := large(t, map[string]string{"a": "", "b": ""}, "", nil)
		meet := func(me, other string) string {
			return "touch " + dir + "/" + me + "-here; wait_for " + dir + "/" + other + "-here\n" + makes(me)
		}
		outcome, out, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{"a": {meet("a", "b")}, "b": {meet("b", "a")}}})
		endsAs(t, outcome, Accepted, err)
		sound(t, root, "a", "b")
		wantAll(t, out, "[a] Starting\n", "[b] Starting\n", "[a] Attempt 1\n", "[b] Done: its work is on branch draoi/g, commit ", "\nOutcome: accepted\n")
		// All of it stays accepted, and there is nothing left to do, also after an approval.
		for range 2 {
			outcome, _, err = runLarge(t, context.Background(), root, dir, &squad{})
			endsAs(t, outcome, Accepted, err)
			sound(t, root, "a", "b")
			mustApprove(t, root)
		}
	})
	t.Run("one at a time", func(t *testing.T) {
		t.Parallel()
		root, dir := large(t, map[string]string{"a": "", "b": "", "c": ""}, "parallel: 1\n", nil)
		alone := func(me string) []string {
			return []string{"mkdir " + dir + "/alone || exit 8\nsleep 0.05\n" + makes(me) + "rmdir " + dir + "/alone\n"}
		}
		outcome, out, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{"a": alone("a"), "b": alone("b"), "c": alone("c")}})
		endsAs(t, outcome, Accepted, err)
		sound(t, root, "a", "b", "c")
		wantAll(t, out, "[b] Waiting for a free place\n")
	})
}

func TestLarge_DependsOn(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": afterA}, "", nil)
	c := &squad{scripts: map[string][]string{
		"a": {"test ! -e " + dir + "/b-Starting || exit 8\n" + makes("a")},
		"b": {"test -f a/done && test -f a_test.sh && test -e " + dir + "/a-Done || exit 8\n" + makes("b")},
	}}
	outcome, out, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	if list := sound(t, root, "a", "b"); list[0].Task != "a" {
		t.Errorf("order: %+v", list)
	}
	wantAll(t, out, "[b] Waiting for a\n")
	if strings.Contains(out, "on top of") {
		t.Error("b was replayed though nothing moved")
	}
}

// pickyA has a's check fail if b/bad is there.
func pickyA(t *testing.T) func(root string) {
	return func(root string) {
		write(t, filepath.Join(root, "a_test.sh"), proofOf("a")+"if test -f b/bad; then echo a cannot stand b/bad; exit 1; fi\n")
	}
}

func TestLarge_BreakTogether(t *testing.T) {
	t.Parallel()
	for name, lines := range map[string]string{"side by side": "", "after the other": afterA} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, dir := large(t, map[string]string{"a": "", "b": lines}, "", pickyA(t))
			c := &squad{scripts: map[string][]string{
				"a": {makes("a")},
				"b": {
					"wait_for " + dir + "/a-Done\n" + makes("b") + "touch b/bad\n",
					"git --git-dir=" + root + "/.git rev-parse " + goalBranch + " > " + dir + "/tip\ntest -f a/done && test -f b/bad || exit 8\nrm b/bad\n",
				},
			}}
			outcome, out, err := runLarge(t, context.Background(), root, dir, c)
			endsAs(t, outcome, Accepted, err)
			list := sound(t, root, "a", "b")
			if c.starts("b") != 2 || list[1].Attempt != 2 {
				t.Fatalf("b started %d times: %+v", c.starts("b"), list)
			}
			wantAll(t, c.prompt(t, "b", 1), "## Last failure\n", "breaks task a", "sh a_test.sh", "  | a cannot stand b/bad\n")
			if at := strings.TrimSpace(read(t, filepath.Join(dir, "tip"))); at != list[0].Commit {
				t.Errorf("the branch moved to %s for work that breaks a", at)
			}
			if replayed := strings.Contains(out, "[b] Joining attempt 1 on top of the work of a"); replayed != (lines == "") {
				t.Errorf("replayed: %v", replayed)
			}
		})
	}
}

// Its own check fails too once the work is on top of the others'.
func TestLarge_OwnCheckFailsAfterReplay(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "", func(root string) {
		write(t, filepath.Join(root, "b_test.sh"), proofOf("b")+"if test -f a/done && ! test -f b/ready; then echo b is not ready for a; exit 1; fi\n")
	})
	c := &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {"wait_for " + dir + "/a-Done\n" + makes("b"), "touch b/ready"}}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	wantAll(t, c.prompt(t, "b", 1), "on top of the work of other tasks (a)", "  | b is not ready for a\n")
	if st := taskState(t, root, "b"); st.Attempt != 2 || st.Counted != 1 {
		t.Errorf("state: %+v", st)
	}
}

func TestLarge_JoinedOneAtATime(t *testing.T) {
	t.Parallel()
	tasks := map[string]string{"a": "", "b": "", "c": "", "d": ""}
	root, dir := large(t, tasks, "parallel: 4\nreview: on\n", nil)
	scripts := map[string][]string{}
	for task := range tasks {
		scripts[task] = []string{"touch " + dir + "/" + task + "-here; wait_for " + dir + "/a-here " + dir + "/b-here " + dir + "/c-here " + dir + "/d-here\n" + makes(task)}
		scripts[task+" review"] = []string{finds(t)}
	}
	c := &squad{scripts: scripts}
	outcome, out, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	list := sound(t, root, "a", "b", "c", "d")
	if n := strings.Count(out, "Joining attempt 1 on top of"); n != 3 {
		t.Errorf("%d replays", n)
	}
	for i, one := range list {
		if c.starts(one.Task) != 1 || c.starts(one.Task+" review") != 1 {
			t.Errorf("%s: %d starts, %d reviews", one.Task, c.starts(one.Task), c.starts(one.Task+" review"))
		}
		rs, err := opened(root).LoadReviews(one.Task)
		if err != nil {
			t.Fatal(err)
		}
		if from := rs.List[len(rs.List)-1].From; (from == "") != (i == 0) || i > 0 && from != rs.List[0].Commit {
			t.Errorf("%s joined number %d, reviewed as %q: %+v", one.Task, i, from, rs.List)
		}
		if i > 0 && git(t, root, "rev-parse", one.Commit+"~2") != list[i-1].Commit {
			t.Errorf("%s is not on top of %s", one.Task, list[i-1].Task)
		}
	}
	if !strings.Contains(report(t, root), " as commit ") {
		t.Error("the report does not say which commit was reviewed")
	}
	// An approval believes all of it.
	if out := mustApprove(t, root); !strings.Contains(out, "so these tasks stay accepted: ") || strings.Contains(out, "without a review") {
		t.Errorf("approve: %s", out)
	}
}

func TestLarge_Conflict(t *testing.T) {
	t.Parallel()
	// Neither owns what the other does, and yet lib cannot be a file and a folder.
	own := func(path string) string { return "  - " + path + "\n" }
	root, dir := large(t, map[string]string{"a": own("lib/a"), "b": own("lib")}, "", nil)
	c := &squad{scripts: map[string][]string{
		"a": {makes("a") + "mkdir lib; touch lib/a"},
		"b": {"wait_for " + dir + "/a-Done\n" + makes("b") + "echo x > lib", "test -f lib/a && test ! -e b/done || exit 8\n" + makes("b")},
	}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	wantAll(t, c.prompt(t, "b", 1), "the work conflicts with that of other tasks, which joined first (a). Both changed: lib")
}

// Two tasks have tests in one folder, and one of the files was there before.
func TestLarge_ProofExtendsATest(t *testing.T) {
	t.Parallel()
	root, _ := largeRepo(t, map[string]string{"a": "", "b": ""})
	write(t, filepath.Join(root, "a_test.sh"), "echo old\n")
	git(t, root, "add", "a_test.sh")
	git(t, root, "commit", "-qm", "old test")
	write(t, filepath.Join(root, "a_test.sh"), "echo old\n"+proofOf("a"))
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"]}`)
	mustApprove(t, root)
	dir := t.TempDir()
	c := &squad{scripts: map[string][]string{
		"a": {"wait_for " + dir + "/b-Done\ngrep -q missing a_test.sh || exit 8\n" + makes("a")},
		"b": {"test \"$(cat a_test.sh)\" = 'echo old' || exit 8\n" + makes("b")},
	}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	j, err := opened(root).LoadJoined()
	if err != nil || len(j.List) != 2 {
		t.Fatalf("%+v, %v", j, err)
	}
	if first := git(t, root, "show", j.List[0].Commit+":a_test.sh"); first != "echo old" {
		t.Errorf("b joined with a's test:\n%s", first)
	}
	if now := git(t, root, "show", goalBranch+":a_test.sh"); now != strings.TrimSpace("echo old\n"+proofOf("a")) {
		t.Errorf("a's test on the branch:\n%s", now)
	}
}

func TestLarge_StuckTaskLeavesOthers(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": afterA, "c": "depends_on:\n  - b\n", "d": ""}, "attempts: 2\n", nil)
	c := &squad{scripts: map[string][]string{
		"a": {"true"},
		"d": {"wait_for " + dir + "/a-Blocked " + dir + "/b-Does " + dir + "/c-Does\n" + makes("d")},
	}}
	outcome, out, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Blocked, err)
	sound(t, root, "d")
	wantAll(t, out, "[a] Taking over: ", "[a] Blocked: ", "[b] Does not start: it needs the work of a, which is blocked\n", "[c] Does not start: it needs the work of a, which is blocked\n")
	wantAll(t, report(t, root), "Outcome: blocked\n", "\n## Task a\nblocked\n  | ", "\n## Task b\nnot started: it needs the work of a", "\n## Task d\ndone, commit ")
	if a := taskState(t, root, "a"); a.Status != store.Blocked || !a.Takeover {
		t.Errorf("a: %+v", a)
	}
	if b := taskState(t, root, "b"); b.Status != store.Pending || b.Attempt != 0 {
		t.Errorf("b: %+v", b)
	}
	// A blocked task stays so until an approval, and no agent is started.
	outcome, out, err = runLarge(t, context.Background(), root, dir, &squad{})
	endsAs(t, outcome, Blocked, err)
	sound(t, root, "d")
	wantAll(t, out, "[a] Blocked: ", "[c] Does not start: it needs the work of a, which is blocked\n")
	wantAll(t, report(t, root), "\n## Task a\nblocked\n  | ", "\n## Task d\ndone, commit ")
}

func TestLarge_BaselineAtStart(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": afterA, "c": afterA, "d": "depends_on:\n  - b\n"}, "", nil)
	c := &squad{scripts: map[string][]string{
		"a": {makes("a")}, "c": {makes("c")},
	}}
	// b's check passes as soon as a's work is there, before any work of its own.
	write(t, filepath.Join(root, "b_test.sh"), "test -f a/done || { echo b is missing; exit 1; }\n")
	mustApprove(t, root)
	outcome, out, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Blocked, err)
	sound(t, root, "a", "c")
	wantAll(t, out, "[b] Blocked: baseline: expected ", "[d] Does not start: ")
	b := taskState(t, root, "b")
	wantAll(t, b.Reason, "already passes before any work", "the work of a", "no agent was started", taskFile("g", "b"))
	if b.Status != store.Blocked || b.Attempt != 0 {
		t.Errorf("b: %+v", b)
	}
}

// stays notes its process in dir and stays until it is stopped.
func stays(dir, me string) string {
	file := filepath.Join(dir, me+"-pid")
	return "sleep 600 & echo $! > " + file + ".tmp; mv " + file + ".tmp " + file + "; wait\n"
}

// hasStopped requires that a process is gone. One that was killed gets a moment to be reaped.
func hasStopped(t *testing.T, pid int) {
	t.Helper()
	for range 6000 {
		if !alive(pid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("process %d is still alive", pid)
}

// stoppedClean requires that the lane of task was stopped and not counted, and that no lane
// left a worktree.
func stoppedClean(t *testing.T, root, dir, task string) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(read(t, filepath.Join(dir, task+"-pid"))))
	if err != nil {
		t.Fatal(err)
	}
	hasStopped(t, pid)
	if list := git(t, root, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Errorf("worktrees are left:\n%s", list)
	}
	if st := taskState(t, root, task); st.Status != store.Pending || st.Counted != 0 || st.PID != 0 {
		t.Errorf("state of %s: %+v", task, st)
	}
}

func TestLarge_EnvironmentStopsAll(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": "", "c": ""}, "", nil)
	c := &squad{scripts: map[string][]string{
		"a": {makes("a")}, "b": {stays(dir, "b")},
		"c": {"wait_for " + dir + "/a-Done " + dir + "/b-pid\nexit 7"},
	}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, "", err)
	if !errors.Is(err, agent.ErrUnavailable) || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "task c: ") {
		t.Errorf("err = %v", err)
	}
	stoppedClean(t, root, dir, "b")
	sound(t, root, "a")
	if strings.Contains(report(t, root), "after that") {
		t.Error("the stop itself is reported as a problem")
	}
}

func TestLarge_BranchTouched(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "", nil)
	main := git(t, root, "rev-parse", "main")
	c := &squad{scripts: map[string][]string{
		"a": {"wait_for " + dir + "/b-pid\n" + makes("a") + "git --git-dir=" + root + "/.git update-ref " + goalBranch + " " + main},
		"b": {stays(dir, "b")},
	}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, "", err)
	if !errors.Is(err, ErrVoided) || !errors.Is(err, errMoved) {
		t.Errorf("err = %v", err)
	}
	stoppedClean(t, root, dir, "b")
	if _, err := opened(root).LoadApproval(); !errors.Is(err, store.ErrNotApproved) {
		t.Errorf("approval: %v", err)
	}
	if j, err := opened(root).LoadJoined(); err != nil || len(j.List) > 0 {
		t.Errorf("joined %+v, %v", j, err)
	}
}

func TestLarge_ApprovalChangedForTwo(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "", nil)
	file := filepath.Join(root, ".draoi/goals/g/approval.json")
	both := func(me, other string) []string {
		return []string{"touch " + dir + "/" + me + "-here; wait_for " + dir + "/" + other + "-here\necho >> " + file + "\ntouch " + dir + "/" + me + "-wrote; wait_for " + dir + "/" + other + "-wrote\n" + makes(me)}
	}
	outcome, _, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{"a": both("a", "b"), "b": both("b", "a")}})
	endsAs(t, outcome, "", err)
	if !errors.Is(err, ErrVoided) || strings.Contains(err.Error(), "could not be removed") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("approval: %v", err)
	}
	for _, task := range []string{"a", "b"} {
		if st := taskState(t, root, task); st.Status != store.Pending || st.Counted != 0 {
			t.Errorf("%s: %+v", task, st)
		}
	}
	if tip(t, root) != recordedTip(t, root) {
		t.Error("the branch moved")
	}
}

// b's agent writes to all that is saved about a while a works. Memory wins.
func TestLarge_SavedStateIsNotBelieved(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": "", "c": "", "d": ""}, "review: on\nparallel: 4\nattempts: 1\n", nil)
	goal := filepath.Join(root, ".draoi/goals/g")
	wreck := "echo '{}' > " + goal + "/joined.json; for f in $(find " + goal + "/tasks -name '*.json'); do echo '{}' > $f; done\n"
	c := &squad{scripts: map[string][]string{
		"a": {makes("a")}, "a review": {finds(t)}, "b review": {finds(t)}, "c review": {finds(t)},
		"b": {"wait_for " + dir + "/a-Done " + dir + "/c-Attempt\n" + makes("b") + wreck + "touch " + dir + "/b-wrote"},
		"c": {"wait_for " + dir + "/b-wrote\n" + makes("c")},
		// The last to write, and it never joins.
		"d": {"wait_for " + dir + "/b-Done " + dir + "/c-Done\n" + wreck},
	}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Blocked, err)
	sound(t, root, "a", "b", "c")
}

func TestLarge_SettingsChangedBesideAnother(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "", nil)
	// b's agent still runs when a goes from its agent to its check, and from attempt to attempt.
	c := &squad{scripts: map[string][]string{
		"a": {"true", "wait_for " + dir + "/b-pid\n" + makes("a")},
		"b": {"wait_for " + dir + "/a-Attempt\ngit config --file " + root + "/.git/config core.autocrlf true\n" + stays(dir, "b")},
	}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, "", err)
	if !errors.Is(err, gate.ErrEnvironment) || !strings.Contains(err.Error(), "git settings changed during the run") || !strings.Contains(err.Error(), "task a: ") {
		t.Errorf("err = %v", err)
	}
	stoppedClean(t, root, dir, "b")
	if j, err := opened(root).LoadJoined(); err != nil || len(j.List) > 0 {
		t.Errorf("joined %+v, %v", j, err)
	}
}

func TestLooks(t *testing.T) {
	t.Parallel()
	l, asked := &looks{}, 0
	look := func(want int) {
		t.Helper()
		if l.at(func() error { asked++; return nil }); asked != want {
			t.Errorf("asked %d times, want %d", asked, want)
		}
	}
	look(1)
	look(1)
	l.started()
	look(2)
	look(3) // it can change them at any time
	l.ended()
	look(4)
	look(4)
	l.at(func() error { return nil })
	l.started()
	l.ended()
	l.at(func() error { asked++; l.started(); l.ended(); return nil }) // what it saw can be old
	look(6)
}

// a was accepted under an earlier approval. No lane works on it, but its check counts.
func TestLarge_KeptTaskStillCounts(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "attempts: 1\nreview: on\n", pickyA(t))
	c := &squad{scripts: map[string][]string{"a": {makes("a")}, "a review": {finds(t)}, "b": {"wait_for " + dir + "/a-Done\nexit 0"}}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Blocked, err)
	sound(t, root, "a")
	if out := mustApprove(t, root); !strings.Contains(out, "stay accepted: a\n") {
		t.Fatalf("approve: %s", out)
	}
	c = &squad{scripts: map[string][]string{"b": {makes("b") + "touch b/bad", makes("b")}, "b review": {finds(t)}}}
	outcome, out, err := runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	wantAll(t, out, "with it, the check of task a does not pass", "[b] Taking over: ")
	wantAll(t, c.prompt(t, "b", 1), "breaks task a", "  | a cannot stand b/bad\n")
	if a := taskState(t, root, "a"); a.Attempt != 1 {
		t.Errorf("a: %+v", a)
	}
}

func TestLarge_Money(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": "", "c": ""}, "budget_usd: 9\n", nil)
	here := func(me string) string {
		return "touch " + dir + "/" + me + "-here; wait_for " + dir + "/a-here " + dir + "/b-here " + dir + "/c-here\n"
	}
	var mu sync.Mutex
	shares := map[string][]float64{}
	c := &squad{scripts: map[string][]string{
		"a": {here("a") + "mkdir -p a; echo half > a/half", "test -f a/half || exit 8\n" + makes("a")},
		"b": {here("b") + makes("b")}, "c": {here("c") + makes("c")},
	}}
	c.cost = func(task string, r agent.Request) (agent.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		shares[task] = append(shares[task], r.BudgetUSD)
		if task == "a" && len(shares[task]) == 1 {
			return agent.Result{CostUSD: r.BudgetUSD, CostKnown: true}, agent.ErrBudget
		}
		return agent.Result{CostUSD: 1, CostKnown: true}, nil
	}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b", "c")
	if shares["a"][0] != 3 || shares["b"][0] != 3 || shares["c"][0] != 3 {
		t.Errorf("shares: %v", shares)
	}
	a := taskState(t, root, "a")
	if a.Counted != 1 || a.CostUSD != 4 {
		t.Errorf("a: %+v", a)
	}
	wantAll(t, c.prompt(t, "a", 1), "used up its share ($3.00) of budget_usd")
}

// The goal's money ends the run for all, and is not a failed attempt.
func TestLarge_MoneyGone(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 2\n", nil)
	c := &squad{scripts: map[string][]string{"a": {"wait_for " + dir + "/b-pid"}, "b": {stays(dir, "b")}}}
	c.cost = func(string, agent.Request) (agent.Result, error) {
		return agent.Result{CostUSD: 5, CostKnown: true}, nil
	}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, OutOfBudget, err)
	stoppedClean(t, root, dir, "b")
	wantAll(t, report(t, root), "Outcome: out_of_budget\nNext: raise budget_usd in GOAL.md", "the money limit budget_usd ($2.00) was reached")
}

// b reaches a limit while a's check runs and c's agent does. The agent is cut short, the check
// is not, and no agent starts any more: not d's, which waits for a, nor a's reviewer.
func TestLarge_LimitLeavesChecks(t *testing.T) {
	t.Parallel()
	for _, limit := range []string{"goal_minutes", "budget_usd"} {
		for _, review := range []string{"off", "on"} {
			t.Run(limit+", review "+review, func(t *testing.T) {
				t.Parallel()
				var dir string
				root, _ := large(t, map[string]string{"a": "", "b": "", "c": "", "d": afterA}, "budget_usd: 9\nreview: "+review+"\n", func(root string) {
					dir = t.TempDir()
					write(t, filepath.Join(root, "a_test.sh"), proofOf("a")+waitScript+"touch "+dir+"/a-checks\nwait_for "+dir+"/c-pid "+dir+"/b-the\n"+
						"i=0; while kill -0 $(cat "+dir+"/c-pid) 2>/dev/null; do i=$((i+1)); [ $i -gt 6000 ] && exit 9; sleep 0.02; done\n")
				})
				late := "wait_for " + dir + "/a-checks " + dir + "/c-pid\n"
				if limit == "goal_minutes" {
					setLimits(root, func(l *limits) { l.goal = until(dir + "/late") })
					late += "touch " + dir + "/late\n"
				}
				c := ab(map[string][]string{"b": {late}, "c": {stays(dir, "c")}, "d": {makes("d")}})
				c.cost = func(who string, _ agent.Request) (agent.Result, error) {
					if who == "b" && limit == "budget_usd" {
						return agent.Result{CostUSD: 9, CostKnown: true}, nil
					}
					return agent.Result{CostUSD: 0.5, CostKnown: true}, nil
				}
				outcome, out, err := runLarge(t, context.Background(), root, dir, c)
				endsAs(t, outcome, OutOfBudget, err)
				stoppedClean(t, root, dir, "c")
				if len(c.prompts) != 3 || c.starts("a") != 1 || c.starts("b") != 1 || c.starts("c") != 1 {
					t.Errorf("agents started: %d of a, %d of b, %d of c, %d kinds", c.starts("a"), c.starts("b"), c.starts("c"), len(c.prompts))
				}
				lacks(t, out, "This went wrong too")
				wantAll(t, out, "[c] the limit "+limit+" was reached before attempt 1 was done, which is not counted\n")
				lacks(t, report(t, root), "went wrong")
				rs := []string{report(t, root), status(t, root)}
				if limit == "goal_minutes" { // status has the limit of GOAL.md too
					wantAll(t, rs[1], "out of budget: goal_minutes is reached\n")
				}
				if review == "off" {
					sound(t, root, "a")
					for _, r := range rs {
						wantAll(t, r, "Next: raise "+limit+" in GOAL.md", "What is done stays done: a. What starts again from nothing: ")
					}
					return
				}
				sound(t, root)
				if a := taskState(t, root, "a"); a.Status != store.Verifying || a.Counted != 0 || !a.OverLimit {
					t.Errorf("a: %+v", a)
				}
				for _, r := range rs {
					wantAll(t, r, "Next: raise "+limit+" in GOAL.md", "\". What passed its check is kept, to be judged again: a. What starts again from nothing: b, c, d")
				}
				const keeps = "The next approval keeps it if you change only limits, agents and \"review\""
				wantAll(t, out, "[a] the ", ". Attempt 1 passed its check but its review is not finished. "+keeps)
				wantAll(t, rs[0], "\n| a | waits for its review |", "Attempt 1 passed its check but did not join. "+keeps)
				wantAll(t, rs[1], "\n  a: attempt 1 passed its check, waits for its review\n")
				again(t, root, OutOfBudget) // the check runs again, and ends at once
				if a := taskState(t, root, "a"); a.Status != store.Verifying || a.Counted != 0 {
					t.Errorf("a: %+v", a)
				}
				wantAll(t, mustApprove(t, root), "A yes starts these tasks over from the goal branch: b (1 attempts so far), c (1 attempts so far)\n", keptWork, "a (attempt 1 as attempt 2)\n")
				holdsKept(t, root, 2)
			})
		}
	}
}

// An agent that still waits for a name when a limit is reached does not get to start.
func TestLarge_LimitEndsAnAgentsWait(t *testing.T) {
	t.Parallel()
	var dir string
	root, runs := large(t, map[string]string{"a": "", "b": "", "c": usesLine("limit-wait")}, "budget_usd: 9\n", func(root string) {
		dir = t.TempDir()
		// Between c's first check and its agent, something else takes the name.
		usesConfig(t, root, "if test -f c_test.sh; then "+ambush(dir)+"; fi")
		write(t, filepath.Join(root, "c_test.sh"), "touch "+dir+"/arm\n"+proofOf("c"))
	})
	os.Remove(filepath.Join(dir, "arm")) // of the approval
	free := make(chan func(), 1)
	go func() {
		defer close(free)
		waitFor(t, filepath.Join(dir, "want"))
		f, err := store.Use(context.Background(), []string{"limit-wait"}, func(string) {})
		if err != nil {
			t.Error(err)
			return
		}
		free <- f
		os.WriteFile(filepath.Join(dir, "held"), nil, 0o600)
	}()
	c := &squad{scripts: map[string][]string{"a": {stays(runs, "a")}, "b": {"wait_for " + runs + "/a-pid " + runs + "/c-Waiting"}, "c": {makes("c")}}}
	c.cost = func(string, agent.Request) (agent.Result, error) {
		return agent.Result{CostUSD: 9, CostKnown: true}, nil
	}
	outcome, _, err := runLarge(t, context.Background(), root, runs, c)
	if f := <-free; f != nil {
		f()
	}
	endsAs(t, outcome, OutOfBudget, err)
	stoppedClean(t, root, runs, "a")
	if st := taskState(t, root, "c"); c.starts("c") != 0 || st.Status != store.Pending || st.Counted != 0 {
		t.Errorf("c started %d times: %+v", c.starts("c"), st)
	}
}

func TestPurse_Shares(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := newPurse(standard(), contract.Goal{GoalTimeout: time.Hour, BudgetUSD: 9})
	p.share(3)
	var mu sync.Mutex
	held, most := 0.0, 0.0
	together(3, func(int) {
		for range 200 {
			share, _, ok, err := p.claim(ctx)
			if !ok || err != nil {
				t.Errorf("nothing given: %v", err)
				return
			}
			mu.Lock()
			held += share
			most = max(most, held)
			held -= share
			mu.Unlock()
			p.settle(share, agent.Result{})
		}
	})
	if most > 9.0001 {
		t.Errorf("$%v given out at once", most)
	}

	// One spent more than its share, so that the others hold all there is.
	first, _, _, _ := p.claim(ctx)
	second, _, _, _ := p.claim(ctx)
	p.settle(first, agent.Result{CostUSD: 7, CostKnown: true})
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, ok, err := p.claim(stopped); ok {
		t.Fatal("the money of another is given out")
	} else if !errors.Is(err, context.Canceled) {
		t.Errorf("a wait outlasts its context: %v", err)
	}
	got := make(chan float64)
	go func() {
		share, _, _, _ := p.claim(ctx)
		got <- share
	}()
	p.settle(second, agent.Result{CostUSD: 1, CostKnown: true})
	if share := <-got; share <= 0 || share > 1 {
		t.Errorf("after the wait $%v", share)
	}
}

// Money that is left over from another share is no share.
func TestPurse_WaitsForMore(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p := newPurse(standard(), contract.Goal{GoalTimeout: time.Hour, BudgetUSD: 9})
	p.share(3)
	var shares []float64
	for range 3 {
		share, part, ok, err := p.claim(ctx)
		if share != 3 || !part || !ok || err != nil {
			t.Fatalf("$%v, a part: %v, %v, %v", share, part, ok, err)
		}
		shares = append(shares, share)
	}
	p.settle(shares[0], agent.Result{CostUSD: 2.9, CostKnown: true})
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if share, _, _, err := p.claim(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got $%v, %v", share, err)
	}

	// Several wait, and then nobody holds any: one after the other gets all that is left.
	const waiters = 4
	got := make(chan error, waiters)
	for range waiters {
		go func() {
			share, part, ok, err := p.claim(ctx)
			if err == nil && ok && part {
				err = fmt.Errorf("$%v is all there is, but said to be a part", share)
			}
			if ok {
				p.settle(share, agent.Result{CostUSD: 0.09, CostKnown: true})
			}
			got <- err
		}()
	}
	p.settle(shares[1], agent.Result{CostUSD: 3, CostKnown: true})
	p.settle(shares[2], agent.Result{CostUSD: 2.9, CostKnown: true})
	for range waiters {
		if err := <-got; err != nil {
			t.Error(err)
		}
	}
	if limit, _ := p.spent(); limit != "budget_usd" {
		t.Errorf("limit = %q with $0.36 asked of $0.20", limit)
	}
}

// saved is where the file of an attempt is.
func saved(root, task string, n int, file string) string {
	return filepath.Join(opened(root).AttemptDir(task, n), file)
}

// spends has each start cost what of says, and notes the shares by who got them. An error
// of of is that of the agent.
type spends struct {
	mu     sync.Mutex
	shares map[string][]float64
}

func (s *spends) by(of func(who string, n int, share float64) (float64, error)) func(string, agent.Request) (agent.Result, error) {
	s.shares = map[string][]float64{}
	return func(who string, r agent.Request) (agent.Result, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.shares[who] = append(s.shares[who], r.BudgetUSD)
		usd, err := of(who, len(s.shares[who]), r.BudgetUSD)
		return agent.Result{CostUSD: usd, CostKnown: true}, err
	}
}

// a's builder leaves ten cents of its share, while the others hold theirs.
func TestLarge_ReviewerWaitsForMoney(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": "", "c": ""}, "budget_usd: 15\nreview: on\n", nil)
	hold := func(me string) []string {
		return []string{"touch " + dir + "/" + me + "-here; wait_for " + saved(root, "a", 1, "review.md") + "\nsleep 0.1\n" + makes(me)}
	}
	var s spends
	c := &squad{scripts: map[string][]string{
		"a": {"wait_for " + dir + "/b-here " + dir + "/c-here\n" + makes("a")}, "b": hold("b"), "c": hold("c"),
		"a review": {finds(t)}, "b review": {finds(t)}, "c review": {finds(t)},
	}}
	c.cost = s.by(func(who string, _ int, share float64) (float64, error) {
		switch {
		case share < 0.2:
			return share, agent.ErrBudget
		case who == "a":
			return 4.90, nil
		}
		return 0.5, nil
	})
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b", "c")
	for who, shares := range s.shares {
		if len(shares) != 1 || shares[0] < 1.25 {
			t.Errorf("%s got %v", who, shares)
		}
	}
}

// a's first attempt leaves ten cents of its share, and its second has work to do.
func TestLarge_BuilderWaitsForMoney(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 10\n", nil)
	var s spends
	c := &squad{scripts: map[string][]string{
		"a": {"wait_for " + dir + "/b-here\nmkdir a; touch a/half", makes("a")},
		"b": {"touch " + dir + "/b-here; wait_for " + saved(root, "a", 2, "prompt.md") + "\nsleep 0.1\n" + makes("b")},
	}}
	c.cost = s.by(func(who string, n int, share float64) (float64, error) {
		switch {
		case share < 0.2:
			return share, agent.ErrBudget
		case who == "a" && n == 1:
			return 4.90, nil
		}
		return 1, nil
	})
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	if got := s.shares["a"]; len(got) != 2 || got[1] < 1.25 {
		t.Errorf("a got %v", got)
	}
	if st := taskState(t, root, "a"); st.Counted != 1 || st.Takeover {
		t.Errorf("a: %+v", st)
	}
}

// A reviewer that its share cuts off twice fails the attempt, not the run.
func TestLarge_ReviewerCutOffTwice(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 10\nreview: on\n", nil)
	var s spends
	c := &squad{scripts: map[string][]string{
		"a":        {"wait_for " + dir + "/b-here\n" + makes("a"), "test -f a/done || exit 8"},
		"b":        {"touch " + dir + "/b-here; wait_for " + saved(root, "a", 2, "prompt.md") + "\n" + makes("b")},
		"a review": {finds(t)}, "b review": {finds(t)},
	}}
	c.cost = s.by(func(who string, n int, _ float64) (float64, error) {
		if who == "a review" && n <= 2 {
			return 0.1, agent.ErrBudget
		}
		return 0.1, nil
	})
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	wantAll(t, c.prompt(t, "a", 1), "the review used up its share ($", "also when it was tried once more")
	if st := taskState(t, root, "a"); st.Counted != 1 || st.Attempt != 2 || c.starts("a review") != 3 {
		t.Errorf("a: %+v, %d reviews", st, c.starts("a review"))
	}
}

// An attempt that its share cut off counts, but says nothing of whether the work goes on.
func TestLarge_CutOffIsNotNowhere(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 10\nattempts: 9\n", nil)
	var s spends
	c := &squad{scripts: map[string][]string{
		"a": {"wait_for " + dir + "/b-here", "true", "true", "true", "true", makes("a")},
		"b": {"touch " + dir + "/b-here; wait_for " + saved(root, "a", 6, "prompt.md") + "\n" + makes("b")},
	}}
	// Fails, is cut off, fails in the same way, and is cut off twice.
	c.cost = s.by(func(who string, n int, _ float64) (float64, error) {
		if who == "a" && (n == 2 || n == 4 || n == 5) {
			return 0.1, agent.ErrBudget
		}
		return 0.1, nil
	})
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	if st := taskState(t, root, "a"); st.Counted != 5 || st.Takeover || st.Attempt != 6 {
		t.Errorf("a: %+v", st)
	}
}

// b's last agent uses up a part of the money, and by then a has spent the rest and joined. No
// lane may wait for money then: it would end the run first, and b would only be stopped.
func TestLarge_CutOffWithTheMoneyGone(t *testing.T) {
	t.Parallel()
	t.Run("builder", func(t *testing.T) {
		t.Parallel()
		root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 10\nattempts: 1\n", nil)
		var s spends
		c := &squad{scripts: map[string][]string{
			"a": {"touch " + dir + "/a-here; wait_for " + dir + "/b-second\n" + makes("a")},
			"b": {"wait_for " + dir + "/a-here", "touch " + dir + "/b-second; wait_for " + dir + "/a-Done"},
		}}
		c.cost = s.by(func(who string, n int, share float64) (float64, error) {
			if who == "a" {
				return share, nil
			} else if n == 1 {
				return 0.25, agent.ErrBudget
			}
			return share, agent.ErrBudget
		})
		outcome, _, err := runLarge(t, context.Background(), root, dir, c)
		endsAs(t, outcome, OutOfBudget, err)
		sound(t, root, "a")
		if st := taskState(t, root, "b"); st.Status != store.Pending || st.Counted != 0 || !st.Takeover {
			t.Errorf("b: %+v", st)
		}
		wantAll(t, report(t, root), "Next: raise budget_usd in GOAL.md", "the money limit budget_usd ($10.00) was reached")
	})
	t.Run("reviewer", func(t *testing.T) {
		t.Parallel()
		root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 10\nattempts: 1\nreview: on\n", nil)
		var s spends
		c := &squad{scripts: map[string][]string{
			"a":        {"touch " + dir + "/a-here; wait_for " + dir + "/b-second\n" + makes("a")},
			"b":        {"wait_for " + dir + "/a-here", makes("b")},
			"b review": {"true", "touch " + dir + "/b-second; wait_for " + dir + "/a-Done"},
			"a review": {finds(t)},
		}}
		c.cost = s.by(func(who string, n int, share float64) (float64, error) {
			switch {
			case who == "a":
				return 1, nil
			case who == "a review": // all that is free
				return share, nil
			case who == "b":
				return 0.25, nil
			case who == "b review" && n == 1:
				return 0.25, agent.ErrBudget
			}
			return share, agent.ErrBudget
		})
		outcome, _, err := runLarge(t, context.Background(), root, dir, c)
		endsAs(t, outcome, OutOfBudget, err)
		sound(t, root, "a")
		if st := taskState(t, root, "b"); st.Status != store.Verifying || st.Counted != 0 || !st.OverLimit || c.starts("b review") != 2 {
			t.Errorf("b: %+v, %d reviews", st, c.starts("b review"))
		}
	})
}

// Shares are fractions, so all of them together can come to a little less.
func TestPurse_GoneButForRounding(t *testing.T) {
	t.Parallel()
	p := newPurse(standard(), contract.Goal{GoalTimeout: time.Hour, BudgetUSD: 1})
	for range 10 {
		if p.gone() {
			t.Fatalf("$%v is all", p.cost)
		}
		p.settle(0, agent.Result{CostUSD: 0.1, CostKnown: true})
	}
	if !p.gone() {
		t.Errorf("$%v of $1 is not all", p.cost)
	}
}

// What was spent before an approval does not count after it, also not that of a task which
// stays accepted.
func TestLarge_LimitsSinceApproval(t *testing.T) {
	t.Parallel()
	again := func(t *testing.T, root string, want store.TaskState, c *squad) {
		t.Helper()
		sound(t, root, "a")
		if st := taskState(t, root, store.Final); st.CostUSD != want.CostUSD || st.ElapsedSec < want.ElapsedSec {
			t.Errorf("saved for the goal: %+v", st)
		}
		if out := mustApprove(t, root); !strings.Contains(out, "stay accepted: a\n") {
			t.Fatalf("approve: %s", out)
		}
		if st := taskState(t, root, store.Final); st != (store.TaskState{Status: store.Pending}) {
			t.Errorf("after the approval: %+v", st)
		}
		outcome, _, err := runLarge(t, context.Background(), root, t.TempDir(), c)
		endsAs(t, outcome, Accepted, err)
		sound(t, root, "a", "b")
	}
	t.Run("budget_usd", func(t *testing.T) {
		t.Parallel()
		root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 2\nparallel: 1\n", nil)
		var s spends
		c := &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {makes("b")}}}
		c.cost = s.by(func(who string, _ int, _ float64) (float64, error) {
			if who == "a" {
				return 2, nil
			}
			return 1, nil
		})
		outcome, _, err := runLarge(t, context.Background(), root, dir, c)
		endsAs(t, outcome, OutOfBudget, err)
		again(t, root, store.TaskState{CostUSD: 2}, c)
		if a, all := taskState(t, root, "a"), taskState(t, root, store.Final); a.CostUSD != 2 || all.CostUSD != 1 {
			t.Errorf("a cost $%v, all since the approval $%v", a.CostUSD, all.CostUSD)
		}
	})
	t.Run("goal_minutes", func(t *testing.T) {
		t.Parallel()
		root, dir := large(t, map[string]string{"a": "", "b": ""}, "parallel: 1\n", nil)
		// As if a run before this one had taken that long.
		if err := opened(root).SaveTask(store.Final, store.TaskState{Status: store.Pending, ElapsedSec: 3000}); err != nil {
			t.Fatal(err)
		}
		setLimits(root, func(l *limits) { l.goal = until(filepath.Join(dir, "a-Done")) })
		c := &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {makes("b")}}}
		outcome, _, err := runLarge(t, context.Background(), root, dir, c)
		endsAs(t, outcome, OutOfBudget, err)
		setLimits(root, func(l *limits) { l.goal = always(30 * time.Minute) })
		again(t, root, store.TaskState{ElapsedSec: 3000}, c)
	})
}

// A bug in Draoi itself, in one lane, while its agent and another's run. The agent goes on
// making files, so that its worktree can be removed only once it is stopped.
func TestLarge_PanicStopsAll(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "", nil)
	c := &squad{scripts: map[string][]string{"a": {"while :; do i=$((i+1)); mkdir d$i; touch d$i/f; done &\n" + stays(dir, "a")}, "b": {stays(dir, "b")}}}
	c.started = func(task string) {
		for range 6000 {
			_, a := os.Stat(filepath.Join(dir, "a-pid"))
			_, b := os.Stat(filepath.Join(dir, "b-pid"))
			if task != "a" || a == nil && b == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if task == "a" {
			panic("boom")
		}
	}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, "", err)
	wantAll(t, err.Error(), "task a: ", "boom", "large_test.go:")
	stoppedClean(t, root, dir, "a")
	stoppedClean(t, root, dir, "b")
	sound(t, root)
	wantAll(t, report(t, root), "Outcome: error\n", "  | ", "boom")
}

// Setting the task back can panic too. The lane then still reports the first.
func TestLarge_PanicTwice(t *testing.T) {
	t.Parallel()
	w := &whole{out: &terminal{out: &strings.Builder{}}} // no branch, and no purse for save
	r := &run{whole: w, team: &team{whole: w}}
	outcome, err := r.lane(context.Background())
	endsAs(t, outcome, "", err)
	wantAll(t, err.Error(), "Draoi itself failed", "(*team).now(")
}

// The branch has a's work, but Draoi cannot save that.
func TestLarge_NotSavedAfterTheMove(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	root, _ := large(t, map[string]string{"a": "", "b": ""}, "", nil)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	repo, err := gitx.Find(root)
	must(err)
	g, cfg, err := contract.Load(root, "g")
	must(err)
	w := &whole{limits: standard(), repo: repo, s: opened(root), personal: noPersonal, out: &terminal{out: &strings.Builder{}}, g: g, cfg: cfg, branch: &branch{repo: repo, goal: "g"}, purse: newPurse(standard(), g)}
	tm := &team{whole: w, joining: make(chan struct{}, 1)}
	must(w.begin(context.Background()))
	must(w.branch.find())
	must(tm.load())
	w.settings, err = repo.SettingsFingerprint()
	must(err)
	r := tm.lanes[0]
	must(r.found(tm.now()))
	work := git(t, root, "commit-tree", r.base+"^{tree}", "-p", r.base, "-m", "x")
	r.st.Attempt, r.proven, r.tries = 1, true, []tried{{n: 1}}
	ev := store.Evidence{Kind: "task", Commit: work, ContractHash: r.hash}
	must(w.s.SaveEvidence("a", 1, ev))
	folder := filepath.Join(root, ".draoi/goals/g/tasks/a")
	steps := 0
	w.limits.step = func() {
		if steps++; steps == 5 { // the next is the move
			must(os.Chmod(folder, 0o555))
		}
	}
	t.Cleanup(func() { os.Chmod(folder, 0o755) })
	if _, err = r.land(1, work, work, ev); err == nil || tip(t, root) != work {
		t.Fatalf("the branch is at %s, %v", tip(t, root), err)
	}
	tm.fates["a"] = stopped
	must(tm.report("", err))
	wantAll(t, report(t, root), "\n## Task a\ndone, commit "+work+", attempt 1")
}

// Joined work can keep git from taking the tests of a later task as they are.
func TestLarge_JoinedWorkHitsLaterTests(t *testing.T) {
	t.Parallel()
	own := func(path string) string { return "  - " + path + "\n" }
	for name, one := range map[string]struct {
		tasks   map[string]string
		scripts func(dir string) map[string][]string
		says    []string
		fix     string // as it says
	}{
		"ignored": {
			map[string]string{"a": own(".gitignore"), "b": afterA},
			func(string) map[string][]string {
				return map[string][]string{"a": {makes("a") + "echo /b_test.sh > .gitignore"}}
			},
			[]string{"task b cannot start", "does not take b_test.sh", "The work of a did that", "change .gitignore or .gitattributes"},
			"echo > .gitignore; git add .gitignore",
		},
		"ignored in a join": {
			map[string]string{"a": own(".gitignore"), "b": ""},
			func(dir string) map[string][]string {
				return map[string][]string{"a": {"wait_for " + dir + "/b-Attempt\n" + makes("a") + "echo /b_test.sh > .gitignore"}, "b": {"wait_for " + dir + "/a-Done\n" + makes("b")}}
			},
			[]string{"task b cannot join", "does not take b_test.sh", "The work of a did that"},
			"echo > .gitignore; git add .gitignore",
		},
		"not normalized": {
			map[string]string{"a": own(".gitattributes"), "b": afterA + "  - c\n", "c": own("win.txt")},
			func(dir string) map[string][]string {
				return map[string][]string{
					"a": {"wait_for " + dir + "/c-Done\n" + makes("a") + "echo '*.txt text' > .gitattributes"},
					"c": {"test ! -e .gitattributes || exit 8\n" + makes("c") + "printf 'x\\r\\n' > win.txt"},
				}
			},
			[]string{"task b cannot start", "would change win.txt", "The work of one of these did that: ", "git add --renormalize ."},
			"git add --renormalize .",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, dir := large(t, one.tasks, "", nil)
			outcome, _, err := runLarge(t, context.Background(), root, dir, &squad{scripts: one.scripts(dir)})
			endsAs(t, outcome, "", err)
			if !errors.Is(err, ErrNeedsApproval) {
				t.Errorf("err = %v", err)
			}
			wantAll(t, err.Error(), append(one.says, "branch draoi/g", "draoi approve g")...)

			// It helps.
			at := filepath.Join(t.TempDir(), "at")
			git(t, root, "worktree", "add", "-q", at, "draoi/g")
			cmd := exec.Command("sh", "-c", one.fix)
			cmd.Dir = at
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			git(t, at, "commit", "-qm", "fix")
			git(t, root, "worktree", "remove", "--force", at)
			mustApprove(t, root)
			outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {makes("b")}, "c": {makes("c") + "echo x > win.txt"}}})
			endsAs(t, outcome, Accepted, err)
		})
	}
}

func TestLarge_Interrupt(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": "", "c": "", "d": afterA + "  - b\n"}, "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for range 6000 {
			if _, err := os.Stat(filepath.Join(dir, "c-pid")); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	c := &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {stays(dir, "b")}, "c": {"wait_for " + dir + "/a-Done " + dir + "/b-pid\n" + stays(dir, "c")}}}
	outcome, out, err := runLarge(t, ctx, root, dir, c)
	endsAs(t, outcome, "", err)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	stoppedClean(t, root, dir, "b")
	stoppedClean(t, root, dir, "c")
	sound(t, root, "a")
	wantAll(t, out, "Interrupted: \"draoi run g\" continues it")
	c = &squad{scripts: map[string][]string{"b": {makes("b")}, "c": {makes("c")}, "d": {makes("d")}}}
	outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b", "c", "d")
}

// One lane is stopped in the middle of a join, and one while it waits to join.
func TestLarge_InterruptedJoin(t *testing.T) {
	t.Parallel()
	var dir string
	root, _ := large(t, map[string]string{"a": "", "b": "", "c": ""}, "review: on\n", func(root string) {
		dir = t.TempDir()
		write(t, filepath.Join(root, "a_test.sh"), proofOf("a")+"if test -f b/done && ! test -f "+dir+"/free; then\n"+stays(dir, "check")+"fi\n")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for range 6000 {
			if _, err := os.Stat(filepath.Join(dir, "c-Waiting")); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	c := &squad{scripts: map[string][]string{
		"a": {makes("a")}, "b": {"wait_for " + dir + "/a-Done\n" + makes("b")}, "c": {"wait_for " + dir + "/check-pid\n" + makes("c")},
		"a review": {finds(t)}, "b review": {finds(t)}, "c review": {finds(t)},
	}}
	outcome, _, err := runLarge(t, ctx, root, dir, c)
	endsAs(t, outcome, "", err)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	sound(t, root, "a")
	for _, task := range []string{"b", "c"} {
		st := taskState(t, root, task)
		ev, err := opened(root).LoadEvidence(task, 1)
		if st.Status != store.Verifying || st.Counted != 0 || err != nil || ev.Commit != git(t, root, "rev-parse", "refs/draoi/g/"+task+"/1") {
			t.Errorf("%s: %+v, %+v, %v", task, st, ev, err)
		}
	}
	wantAll(t, report(t, root), "Attempt 1 passed its check but did not join. The next approval drops its work, and refs/draoi/g/b/1 stays only for you to look at")
	write(t, filepath.Join(dir, "free"), "")
	mustApprove(t, root)
	outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), &squad{scripts: map[string][]string{"b": {makes("b")}, "c": {makes("c")}, "b review": {finds(t)}, "c review": {finds(t)}}})
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b", "c")
}

// What a killed run left alive is stopped before any lane starts, whoever it was for.
func TestLarge_LeftoversOfEveryTask(t *testing.T) {
	t.Parallel()
	for _, task := range []string{"a", "b", store.Final} {
		t.Run(task, func(t *testing.T) {
			t.Parallel()
			root, dir := large(t, map[string]string{"a": "", "b": ""}, "", nil)
			pid, start := orphan(t)
			st := taskState(t, root, task)
			st.Status, st.PID, st.PIDStart = store.Running, pid, start
			if err := opened(root).SaveTask(task, st); err != nil {
				t.Fatal(err)
			}
			outcome, _, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {makes("b")}}})
			endsAs(t, outcome, Accepted, err)
			hasStopped(t, pid)
			if st := taskState(t, root, task); st.PID != 0 {
				t.Errorf("state: %+v", st)
			}
		})
	}
}

// The script of a finding still runs after a join that failed.
func TestLarge_FindingOutlastsAFailedJoin(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\nattempts: 5\n", pickyA(t))
	c := &squad{scripts: map[string][]string{
		"a": {makes("a")}, "a review": {finds(t)},
		"b":        {"wait_for " + dir + "/a-Done\n" + makes("b") + "touch b/bug", "rm b/bug; touch b/bad", "rm b/bad; touch b/bug", "rm b/bug"},
		"b review": {finds(t, aBug("b/bug is there", "test ! -e b/bug")), finds(t)},
	}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	wantAll(t, c.prompt(t, "b", 2), "breaks task a")
	wantAll(t, c.prompt(t, "b", 3), "the scripts of earlier findings still fail")
	if n := c.starts("b review"); n != 3 {
		t.Errorf("%d reviews of b", n)
	}
}

// The program itself: what it says and exits with.
func TestLarge_Program(t *testing.T) {
	t.Parallel()
	root, _ := largeRepo(t, map[string]string{"a": "", "b": afterA, "c": ""})
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["for f in *_test.sh; do t=${f%_test.sh}; test -e $t/done || { mkdir -p $t; touch $t/done; }; done"]}`)
	mustApprove(t, root)
	wantExit(t, draoi(t, root, "run", "g"), 0, "Outcome: accepted")
	sound(t, root, "a", "b", "c")
	wantExit(t, draoi(t, root, "run", "g"), 0, "Outcome: accepted")
}

func TestReplay_NamesConflicts(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	r := gitx.Repo{Root: root}
	from := git(t, root, "rev-parse", "HEAD")
	change := func(text string) string {
		git(t, root, "checkout", "-q", "--detach", from)
		write(t, filepath.Join(root, "base.txt"), text)
		git(t, root, "commit", "-qam", "x")
		return git(t, root, "rev-parse", "HEAD")
	}
	_, err := r.Replay(change("one"), from, change("two"), "m")
	var both gitx.Conflict
	if !errors.As(err, &both) || !slices.Equal(both.Paths, []string{"base.txt"}) {
		t.Errorf("%v: %+v", err, both)
	}
}

// orphan starts a process group like one that a killed run left behind.
func orphan(t *testing.T) (pid int, start string) {
	t.Helper()
	cmd := exec.Command("sleep", "600")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { cmd.Wait(); close(gone) }()
	t.Cleanup(func() { cmd.Process.Kill(); <-gone })
	start, err := proc.StartTime(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid, start
}
