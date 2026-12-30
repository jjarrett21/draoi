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
// the last one also for all later attempts. "a review" is what reviews a.
type squad struct {
	scripts map[string][]string
	cost    func(task string, r agent.Request) (agent.Result, error) // after the script, unless nil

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
	if who == "" {
		return agent.Result{}, fmt.Errorf("no script for this prompt:\n%s", r.Prompt)
	}
	c.mu.Lock()
	if c.prompts == nil {
		c.prompts = map[string][]string{}
	}
	c.prompts[who] = append(c.prompts[who], r.Prompt)
	list := c.scripts[who]
	script := list[min(len(c.prompts[who]), len(list))-1]
	c.mu.Unlock()
	a, err := agent.New(contract.Agent{Name: "fake", Use: "fake", FakeScript: []string{waitScript + script}})
	if err != nil {
		return agent.Result{}, err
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
		endsAs(t, outcome, Unchecked, err)
		sound(t, root, "a", "b")
		wantAll(t, out, "[a] Starting\n", "[b] Starting\n", "[a] Attempt 1\n", "[b] Done: its work is on branch draoi/g, commit ", "\nOutcome: unchecked\n")
		if r := report(t, root); saysAccepted(r) || !strings.Contains(r, "nothing has checked it as a whole") {
			t.Errorf("report:\n%s", r)
		}
		// It is not a fresh approval any more.
		_, _, err = runLarge(t, context.Background(), root, dir, &squad{})
		if !errors.Is(err, ErrNeedsApproval) || !strings.Contains(err.Error(), "draoi approve g") {
			t.Errorf("again: %v", err)
		}
		// All of it stays accepted, and there is nothing left to do.
		mustApprove(t, root)
		outcome, _, err = runLarge(t, context.Background(), root, dir, &squad{})
		endsAs(t, outcome, Unchecked, err)
		sound(t, root, "a", "b")
	})
	t.Run("one at a time", func(t *testing.T) {
		t.Parallel()
		root, dir := large(t, map[string]string{"a": "", "b": "", "c": ""}, "parallel: 1\n", nil)
		alone := func(me string) []string {
			return []string{"mkdir " + dir + "/alone || exit 8\nsleep 0.05\n" + makes(me) + "rmdir " + dir + "/alone\n"}
		}
		outcome, out, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{"a": alone("a"), "b": alone("b"), "c": alone("c")}})
		endsAs(t, outcome, Unchecked, err)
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
	endsAs(t, outcome, Unchecked, err)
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
			endsAs(t, outcome, Unchecked, err)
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
	endsAs(t, outcome, Unchecked, err)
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
	endsAs(t, outcome, Unchecked, err)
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
	endsAs(t, outcome, Unchecked, err)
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
	endsAs(t, outcome, Unchecked, err)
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
	wantAll(t, report(t, root), "Outcome: blocked\n", "\n- a: blocked\n  | ", "\n- b: not started: it needs the work of a", "\n- d: done, commit ")
	if a := taskState(t, root, "a"); a.Status != store.Blocked || !a.Takeover {
		t.Errorf("a: %+v", a)
	}
	if b := taskState(t, root, "b"); b.Status != store.Pending || b.Attempt != 0 {
		t.Errorf("b: %+v", b)
	}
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

// stoppedClean requires that the lane of task was stopped and not counted.
func stoppedClean(t *testing.T, root, dir, task string) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(read(t, filepath.Join(dir, task+"-pid"))))
	if err != nil {
		t.Fatal(err)
	}
	hasStopped(t, pid)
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
	endsAs(t, outcome, Unchecked, err)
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
	endsAs(t, outcome, Unchecked, err)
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

func TestPurse_Shares(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := newPurse(standard(), contract.Goal{GoalTimeout: time.Hour, BudgetUSD: 9})
	p.share(3)
	var mu sync.Mutex
	held, most := 0.0, 0.0
	together(3, func(int) {
		for range 200 {
			share, ok, err := p.claim(ctx)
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
	first, _ := p.reserve()
	second, _ := p.reserve()
	p.settle(first, agent.Result{CostUSD: 7, CostKnown: true})
	if _, ok := p.reserve(); ok {
		t.Fatal("the money of another is given out")
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := p.claim(stopped); !errors.Is(err, context.Canceled) {
		t.Errorf("a wait outlasts its context: %v", err)
	}
	got := make(chan float64)
	go func() {
		share, _, _ := p.claim(ctx)
		got <- share
	}()
	p.settle(second, agent.Result{CostUSD: 1, CostKnown: true})
	if share := <-got; share <= 0 || share > 1 {
		t.Errorf("after the wait $%v", share)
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
	wantAll(t, out, "Interrupted: \"draoi approve g\" and then \"draoi run g\" go on")
	// What it says is true.
	mustApprove(t, root)
	c = &squad{scripts: map[string][]string{"b": {makes("b")}, "c": {makes("c")}, "d": {makes("d")}}}
	outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, Unchecked, err)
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
	wantAll(t, report(t, root), "Attempt 1 passed its check but did not join. Its work is kept as refs/draoi/g/b/1")
	write(t, filepath.Join(dir, "free"), "")
	mustApprove(t, root)
	outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), &squad{scripts: map[string][]string{"b": {makes("b")}, "c": {makes("c")}, "b review": {finds(t)}, "c review": {finds(t)}}})
	endsAs(t, outcome, Unchecked, err)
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
			_, _, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {makes("b")}}})
			if task != store.Final && !errors.Is(err, ErrNeedsApproval) {
				t.Errorf("continued: %v", err)
			}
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
	endsAs(t, outcome, Unchecked, err)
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
	wantExit(t, draoi(t, root, "run", "g"), 1, "goal g is unchecked")
	sound(t, root, "a", "b", "c")
	wantExit(t, draoi(t, root, "run", "g"), 2, "draoi approve g")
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
