package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// copyOf is a repo as root is now, with all that Draoi has saved: what a kill at this moment
// leaves. What runs in root does not touch it.
func copyOf(t *testing.T, root string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(dir, "r")
	if out, err := exec.Command("cp", "-Rp", root, to).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// The fingerprint of git's settings has the paths of their files in it.
	was, err := mustFind(t, root).SettingsFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	now, err := mustFind(t, to).SettingsFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range append(mustLoad(t, to).Tasks, contract.Task{ID: store.Final}) {
		if taskState(t, to, task.ID).Settings == was {
			changes(t, to, task.ID, func(st *store.TaskState) { st.Settings = now })
		}
	}
	rec, err := opened(root).LoadRecord()
	if err == nil {
		err = opened(to).SaveRecord(rec)
	}
	if err != nil {
		t.Fatal(err)
	}
	return to
}

// changes edits the saved state of a task.
func changes(t *testing.T, root, task string, change func(st *store.TaskState)) {
	t.Helper()
	st := taskState(t, root, task)
	change(&st)
	if err := opened(root).SaveTask(task, st); err != nil {
		t.Fatal(err)
	}
}

// withPID waits until a process of task is on record, which is just after it has started.
func withPID(t *testing.T, root, task string) store.TaskState {
	t.Helper()
	for range 6000 {
		if st := taskState(t, root, task); st.PID != 0 {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no process of %s is on record", task)
	return store.TaskState{}
}

func attemptAt(t *testing.T, root, task, n string) string {
	return git(t, root, "rev-parse", "refs/draoi/g/"+task+"/"+n)
}

// b joins on top of a's work, and Draoi is gone after each thing that this saves.
func TestLarge_KilledInJoin(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": "", "c": "depends_on:\n  - b\n"}, "review: on\n", nil)
	steps := []string{"evidence", "reviews", "base", "ref", "next", "branch", "list", "task"}
	var at []string
	n := 0
	setLimits(root, func(l *limits) {
		l.step = func() {
			if n++; n > len(steps) && n <= 2*len(steps) {
				at = append(at, copyOf(t, root))
			}
		}
	})
	c := &squad{scripts: map[string][]string{
		"a": {makes("a")}, "b": {"wait_for " + dir + "/a-Done\n" + makes("b")}, "c": {makes("c")},
		"a review": {finds(t)}, "b review": {finds(t)}, "c review": {finds(t)},
	}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	list := sound(t, root, "a", "b", "c")
	if n < 3*len(steps) || len(at) != len(steps) {
		t.Fatalf("%d steps, %d copies", n, len(at))
	}
	rs, err := opened(root).LoadReviews("b")
	if err != nil || rs.List[len(rs.List)-1].From == "" {
		t.Fatalf("b was not replayed: %+v, %v", rs, err)
	}
	joined := list[1].Commit
	for i, root := range at {
		name := steps[i]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			moved := i >= 5
			if (tip(t, root) == joined) != moved || taskState(t, root, "b").Settings == "" {
				t.Fatalf("not the state after %s: %+v", name, taskState(t, root, "b"))
			}
			c := &squad{scripts: map[string][]string{"b review": {finds(t)}, "c": {makes("c")}, "c review": {finds(t)}}}
			outcome, _, err := runLarge(t, context.Background(), root, t.TempDir(), c)
			endsAs(t, outcome, Accepted, err)
			list := sound(t, root, "a", "b", "c")
			if list[1].Task != "b" || list[1].Attempt != 1 || taskState(t, root, "b").Counted != 0 {
				t.Errorf("joined: %+v, b: %+v", list, taskState(t, root, "b"))
			}
			if reviewed := c.starts("b review") == 1; reviewed == moved {
				t.Errorf("%d reviews of b", c.starts("b review"))
			}
			if moved && list[1].Commit != joined {
				t.Errorf("b joined again, as %s", list[1].Commit)
			}
		})
	}
}

// The program is killed with three agents at work.
func TestLarge_KilledWithThreeRunning(t *testing.T) {
	t.Parallel()
	root, _ := largeRepo(t, map[string]string{"a": "", "b": afterA, "c": afterA, "d": afterA})
	dir := t.TempDir()
	hold := filepath.Join(dir, "hold")
	write(t, hold, "")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["for f in *_test.sh; do t=${f%_test.sh}; test -e $t/done || { test $t = a || test ! -e `+hold+` || { touch `+dir+`/$t; sleep 600; }; mkdir -p $t; touch $t/done; }; done"]}`)
	mustApprove(t, root)
	cmd := draoi(t, root, "run", "g")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, task := range []string{"b", "c", "d"} {
		waitFor(t, filepath.Join(dir, task))
		st := withPID(t, root, task) // it can be on record a little later than it runs
		t.Cleanup(func() { proc.KillGroup(st.PID, st.PIDStart) })
		pids = append(pids, st.PID)
	}
	cmd.Process.Kill()
	cmd.Wait()
	pid, start := orphan(t)
	changes(t, root, store.Final, func(st *store.TaskState) { st.PID, st.PIDStart = pid, start })
	for _, pid := range append(pids, pid) {
		if !alive(pid) {
			t.Fatalf("process %d is gone already", pid)
		}
	}

	// Also if the goal does not even load.
	file := filepath.Join(root, goalPath)
	was := read(t, file)
	write(t, file, "no goal")
	wantExit(t, draoi(t, root, "run", "g"), 2)
	for _, pid := range append(pids, pid) {
		hasStopped(t, pid)
	}
	write(t, file, was)
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	wantExit(t, draoi(t, root, "run", "g"), 0, "[a] Checking that it still passes\n", "[b] Attempt 1 was interrupted\n")
	for _, one := range sound(t, root, "a", "b", "c", "d") {
		want := 2
		if one.Task == "a" {
			want = 1
		}
		if st := taskState(t, root, one.Task); one.Attempt != want || st.Counted != 0 {
			t.Errorf("%+v, %+v", one, st)
		}
	}
}

// interrupted is a goal in which a has joined, b was stopped in its join, and c in its second
// attempt. The checks of a and b fail once there is a file broken in the repo's git folder.
func interrupted(t *testing.T) (root string) {
	t.Helper()
	breaks := "if test -e \"$(git rev-parse --git-common-dir)/broken\"; then echo the tool is broken; exit 1; fi\n"
	var dir string
	root, _ = large(t, map[string]string{"a": "", "b": "", "c": ""}, "budget_usd: 10\n", func(root string) {
		dir = t.TempDir()
		write(t, filepath.Join(root, "a_test.sh"), breaks+proofOf("a")+"if test -f b/done && ! test -f "+dir+"/free; then\n"+stays(dir, "check")+"fi\n")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for range 6000 {
			_, err := os.Stat(filepath.Join(dir, "check-pid"))
			if _, cerr := os.Stat(filepath.Join(dir, "c-pid")); err == nil && cerr == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	c := &squad{scripts: map[string][]string{
		"a": {"wait_for " + dir + "/c-pid\n" + makes("a")},
		"b": {"wait_for " + dir + "/a-Done\n" + makes("b")},
		"c": {"mkdir c; touch c/part", stays(dir, "c")},
	}}
	outcome, _, err := runLarge(t, ctx, root, dir, c)
	endsAs(t, outcome, "", err)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	wantAll(t, report(t, root), "Next: run \"draoi run g\" to continue it\n")
	sound(t, root, "a")
	b, st := taskState(t, root, "b"), taskState(t, root, "c")
	if b.Status != store.Verifying || st.Status != store.Pending || st.Counted != 1 || st.Attempt != 2 {
		t.Fatalf("b: %+v\nc: %+v", b, st)
	}
	write(t, filepath.Join(dir, "free"), "")
	return root
}

func TestLarge_InterruptThenRun(t *testing.T) {
	t.Parallel()
	stopped := interrupted(t)
	goes := func(name string, f func(t *testing.T, root string)) {
		root := copyOf(t, stopped)
		t.Run(name, func(t *testing.T) { t.Parallel(); f(t, root) })
	}
	goOn := func() *squad {
		return &squad{scripts: map[string][]string{"c": {"test -f c/part || exit 8\n" + makes("c")}}}
	}
	goes("goes on", func(t *testing.T, root string) {
		outcome, out, err := runLarge(t, context.Background(), root, t.TempDir(), goOn())
		endsAs(t, outcome, Accepted, err)
		sound(t, root, "a", "b", "c") // no agent was started for a or b: there is no script
		if b, c := taskState(t, root, "b"), taskState(t, root, "c"); b.Attempt != 1 || b.Counted != 0 || c.Attempt != 3 || c.Counted != 1 {
			t.Errorf("b: %+v\nc: %+v", b, c)
		}
		wantAll(t, out, "[b] Joining attempt 1 on top of the work of a")
	})
	goes("a joined task fails", func(t *testing.T, root string) {
		at := tip(t, root)
		write(t, filepath.Join(root, ".git/broken"), "")
		outcome, out, err := runLarge(t, context.Background(), root, t.TempDir(), &squad{})
		endsAs(t, outcome, "", err)
		if !errors.Is(err, gate.ErrEnvironment) || errors.Is(err, ErrNeedsApproval) || strings.Contains(out, "] Starting") || tip(t, root) != at {
			t.Errorf("%v\n%s", err, out)
		}
		wantAll(t, err.Error(), "task a is done", "sh a_test.sh", "  | the tool is broken\n", "Draoi's saved state says that it passed there",
			"look at what changed on this computer, and at branch draoi/g", "run \"draoi run g\" again", "change "+taskFile("g", "a")+" or its tests and run \"draoi approve g\"")
		lacks(t, err.Error(), "so something on this computer changed")
		wantAll(t, report(t, root), "fix the problem below, then run \"draoi run g\"")
		if err := os.Remove(filepath.Join(root, ".git/broken")); err != nil {
			t.Fatal(err)
		}
		outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), goOn())
		endsAs(t, outcome, Accepted, err)
		sound(t, root, "a", "b", "c")
	})
	// Only c's own state has what was spent, as after a kill before the goal's was saved. What
	// rounding left is nothing.
	goes("the money is spent", func(t *testing.T, root string) {
		changes(t, root, "c", func(st *store.TaskState) { st.CostUSD, st.CostKnown, st.ElapsedSec = 10-1e-9, true, 5000 })
		outcome, out, err := runLarge(t, context.Background(), root, t.TempDir(), &squad{})
		endsAs(t, outcome, OutOfBudget, err)
		sound(t, root, "a", "b") // finished work costs nothing
		wantAll(t, out, "[c] Waiting until finished work has joined: the money limit budget_usd ($10.00) was reached\n")
		lacks(t, out, "free place")
		if all := taskState(t, root, store.Final); all.CostUSD != 10 || all.ElapsedSec < 5000 {
			t.Errorf("saved for the goal: %+v", all)
		}
	})
	for name, base := range map[string]string{"no base": "", "an unknown base": strings.Repeat("ab", 20), "text for a base": "text"} {
		goes(name, func(t *testing.T, root string) {
			for _, task := range []string{"b", "c"} {
				changes(t, root, task, func(st *store.TaskState) { st.Base = base })
			}
			c := &squad{scripts: map[string][]string{"b": {"test ! -e b/done || exit 8\n" + makes("b")}, "c": {"test ! -e c/part || exit 8\n" + makes("c")}}}
			outcome, out, err := runLarge(t, context.Background(), root, t.TempDir(), c)
			endsAs(t, outcome, Accepted, err)
			sound(t, root, "a", "b", "c")
			wantAll(t, out, "[b] What is saved about its work does not fit branch draoi/g, so it starts again", "[c] What is saved about its work does not fit branch draoi/g, so it starts again")
			if b, c := taskState(t, root, "b"), taskState(t, root, "c"); b.Attempt != 2 || b.Counted != 0 || c.Attempt != 3 || c.Counted != 1 {
				t.Errorf("b: %+v\nc: %+v", b, c)
			}
		})
	}
}

// What an agent that outlives a killed run can write. b has not joined.
func TestLarge_ForgedState(t *testing.T) {
	t.Parallel()
	stopped := interrupted(t)
	const bad, good = "mkdir -p b; touch b/x", "mkdir -p b; touch b/done"
	// makesCommit is what script makes of the files of from, as a commit on top of it.
	makesCommit := func(t *testing.T, root, from, script string) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "w")
		git(t, root, "worktree", "add", "-q", "--detach", dir, from)
		defer git(t, root, "worktree", "remove", "--force", dir)
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-qm", "forged")
		return git(t, dir, "rev-parse", "HEAD")
	}
	// says has the saved files say that attempt 1 of b passed as commit.
	says := func(t *testing.T, root, commit string, status store.Status, tasks ...string) {
		t.Helper()
		view := mustLoad(t, root).View(tasks, false)
		hash, err := contract.Hash(root, view) // that of the approved files, whatever commit has
		if err == nil {
			err = opened(root).SaveEvidence("b", 1, store.Evidence{Kind: "task", Commit: commit, ContractHash: hash})
		}
		if err != nil {
			t.Fatal(err)
		}
		git(t, root, "update-ref", "refs/draoi/g/b/1", commit)
		settings, err := mustFind(t, root).SettingsFingerprint() // as after a kill
		if err != nil {
			t.Fatal(err)
		}
		changes(t, root, "b", func(st *store.TaskState) { st.Status, st.Attempt, st.Settings = status, 1, settings })
	}
	// joins has the files say that b joined as commit, and the branch be there.
	joins := func(t *testing.T, root, commit string, next bool) {
		t.Helper()
		says(t, root, commit, store.Accepted, "a", "b")
		j, err := opened(root).LoadJoined()
		if err != nil {
			t.Fatal(err)
		}
		if one := (store.Join{Task: "b", Attempt: 1, Commit: commit}); next {
			j.Next = &one
		} else {
			j.List = append(j.List, one)
		}
		if err := opened(root).SaveJoined(j); err != nil {
			t.Fatal(err)
		}
		git(t, root, "update-ref", goalBranch, commit)
	}
	proof := "cp " + stopped + "/b_test.sh .; "
	for name, c := range map[string]struct {
		forge func(t *testing.T, root string)
		want  error // nil: the run does all of b's work, and ends well
	}{
		"joined, and fails its check": {func(t *testing.T, root string) {
			joins(t, root, makesCommit(t, root, tip(t, root), proof+bad), false)
		}, gate.ErrEnvironment},
		"joined, with more than it owns": {func(t *testing.T, root string) {
			joins(t, root, makesCommit(t, root, tip(t, root), proof+good+"; touch outside"), false)
		}, ErrVoided},
		"joined, with other tests": {func(t *testing.T, root string) {
			joins(t, root, makesCommit(t, root, tip(t, root), bad+"; echo true > b_test.sh"), true)
		}, ErrVoided},
		"joined, but the branch did not move": {func(t *testing.T, root string) {
			joins(t, root, tip(t, root), false)
		}, ErrNeedsApproval},
		"next, with evidence for another commit": {func(t *testing.T, root string) {
			at := makesCommit(t, root, tip(t, root), proof+good)
			joins(t, root, at, true)
			says(t, root, attemptAt(t, root, "a", "1"), store.Verifying, "a", "b")
		}, ErrVoided},
		"nothing joined": {func(t *testing.T, root string) {
			if err := opened(root).SaveJoined(store.Joined{}); err != nil {
				t.Fatal(err)
			}
		}, ErrVoided},
		"a is not done": {func(t *testing.T, root string) {
			changes(t, root, "a", func(st *store.TaskState) { st.Status = store.Pending })
		}, ErrNeedsApproval},
		"only the state says done": {func(t *testing.T, root string) {
			changes(t, root, "b", func(st *store.TaskState) { st.Status = store.Accepted })
		}, nil},
		"passed, and does not": {func(t *testing.T, root string) {
			says(t, root, makesCommit(t, root, taskState(t, root, "b").Base, bad), store.Verifying, "b")
		}, nil},
		"passed, with more than it owns": {func(t *testing.T, root string) {
			says(t, root, makesCommit(t, root, taskState(t, root, "b").Base, good+"; touch outside"), store.Verifying, "b")
		}, nil},
		"a base with other tests": {func(t *testing.T, root string) {
			base := makesCommit(t, root, tip(t, root), "echo true > b_test.sh")
			says(t, root, makesCommit(t, root, base, bad), store.Verifying, "a", "b")
			changes(t, root, "b", func(st *store.TaskState) { st.Base = base })
		}, nil},
		"a base with more than tests": {func(t *testing.T, root string) {
			base := makesCommit(t, root, tip(t, root), proof+"touch outside")
			says(t, root, makesCommit(t, root, base, good), store.Verifying, "a", "b")
			changes(t, root, "b", func(st *store.TaskState) { st.Base = base })
		}, nil},
		"a base that the branch never was at": {func(t *testing.T, root string) {
			base := makesCommit(t, root, makesCommit(t, root, tip(t, root), "touch outside"), proof)
			says(t, root, makesCommit(t, root, base, good), store.Verifying, "a", "b")
			changes(t, root, "b", func(st *store.TaskState) { st.Base = base })
		}, nil},
		"a base that is a merge": {func(t *testing.T, root string) {
			at := tip(t, root)
			base := git(t, root, "commit-tree", makesCommit(t, root, at, proof)+"^{tree}", "-p", at, "-p", makesCommit(t, root, at, "touch outside"), "-m", "forged")
			says(t, root, makesCommit(t, root, base, good), store.Verifying, "a", "b")
			changes(t, root, "b", func(st *store.TaskState) { st.Base = base })
		}, nil},
		"other settings of git": {func(t *testing.T, root string) {
			changes(t, root, "c", func(st *store.TaskState) { st.Settings = "x" })
		}, gate.ErrEnvironment},
	} {
		root := copyOf(t, stopped)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c.forge(t, root)
			at := tip(t, root)
			s := &squad{scripts: map[string][]string{"b": {"rm -rf outside b/x\n" + makes("b")}, "c": {makes("c")}}}
			outcome, _, err := runLarge(t, context.Background(), root, t.TempDir(), s)
			if c.want != nil {
				endsAs(t, outcome, "", err)
				if !errors.Is(err, c.want) || errors.Is(err, ErrVoided) != (c.want == ErrVoided) || len(s.prompts) > 0 || tip(t, root) != at {
					t.Errorf("%d agents, branch at %s: %v", len(s.prompts), tip(t, root), err)
				}
				return
			}
			endsAs(t, outcome, Accepted, err)
			sound(t, root, "a", "b", "c")
			if s.starts("b") != 1 {
				t.Errorf("b started %d times", s.starts("b"))
			}
			if has := git(t, root, "ls-tree", "-r", "--name-only", goalBranch, "outside"); has != "" {
				t.Error("a change out of scope is on the branch")
			}
		})
	}
}

// A raised limit needs an approval, which keeps what is accepted and starts the rest over.
func TestLarge_ApproveAgain(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 2\nparallel: 1\n", nil)
	var s spends
	c := &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {"mkdir b; touch b/part"}}}
	c.cost = s.by(func(string, int, float64) (float64, error) { return 1, nil })
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, OutOfBudget, err)
	list := sound(t, root, "a")
	// Without one, no agent is started.
	outcome, _, err = runLarge(t, context.Background(), root, dir, &squad{})
	endsAs(t, outcome, OutOfBudget, err)
	wantAll(t, report(t, root), "raise budget_usd in GOAL.md, then run \"draoi approve g\"")
	if b := taskState(t, root, "b"); b.Counted != 1 || b.Attempt != 1 {
		t.Errorf("b: %+v", b)
	}

	write(t, filepath.Join(root, goalPath), strings.Replace(read(t, filepath.Join(root, goalPath)), "budget_usd: 2", "budget_usd: 3", 1))
	wantAll(t, mustApprove(t, root), "so these tasks stay accepted: a\n")
	if b := taskState(t, root, "b"); b != (store.TaskState{Status: store.Pending, Attempt: 1}) {
		t.Errorf("b: %+v", b)
	}
	c = &squad{scripts: map[string][]string{"b": {"test ! -e b/part || exit 8\n" + makes("b")}}}
	outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, Accepted, err)
	if now := sound(t, root, "a", "b"); now[0].Attempt != list[0].Attempt || now[1].Attempt != 2 {
		t.Errorf("joined: %+v", now)
	}
}

// Draoi cannot save the reviews of b's join, and is gone while it ends for that.
func TestLarge_KilledAfterAFailedLand(t *testing.T) {
	t.Parallel()
	skipRoot(t)
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", nil)
	folder := filepath.Join(root, ".draoi/goals/g/tasks/b")
	t.Cleanup(func() { os.Chmod(folder, 0o755) })
	var at []string
	n := 0
	setLimits(root, func(l *limits) {
		l.step = func() {
			switch n++; {
			case n == 9: // b's evidence is saved, for the commit on top of a's work
				os.Chmod(folder, 0o555)
			case n > 9: // the run ends
				os.Chmod(folder, 0o755)
				at = append(at, copyOf(t, root))
			}
		}
	})
	c := &squad{scripts: map[string][]string{
		"a": {makes("a")}, "b": {"wait_for " + dir + "/a-Done\n" + makes("b")}, "a review": {finds(t)}, "b review": {finds(t)},
	}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, "", err)
	sound(t, root, "a")
	if len(at) == 0 {
		t.Fatal("nothing was saved at the end")
	}
	for i, root := range at {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			outcome, out, err := runLarge(t, context.Background(), root, t.TempDir(), &squad{scripts: map[string][]string{"b review": {finds(t)}}})
			endsAs(t, outcome, Accepted, err)
			if list := sound(t, root, "a", "b"); list[1].Attempt != 1 {
				t.Errorf("joined: %+v", list)
			}
			lacks(t, out, "does not fit")
		})
	}
}

// b breaks a, and Draoi is gone once the ref of its attempt has the joined commit.
func TestLarge_KilledInAFailedJoin(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "", pickyA(t))
	at, n := "", 0
	setLimits(root, func(l *limits) {
		l.step = func() {
			if n++; n == 9 {
				at = copyOf(t, root)
			}
		}
	})
	c := &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {"wait_for " + dir + "/a-Done\n" + makes("b") + "touch b/bad\n", "rm b/bad"}}}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	if ev, err := opened(at).LoadEvidence("b", 1); err != nil || ev.Commit == attemptAt(t, at, "b", "1") || taskState(t, at, "b").Status != store.Verifying {
		t.Fatalf("not in the middle of a failed join: %+v, %v, %+v", ev, err, taskState(t, at, "b"))
	}
	c = &squad{scripts: map[string][]string{"b": {"test -f b/bad || exit 8\nrm b/bad"}}}
	outcome, out, err := runLarge(t, context.Background(), at, t.TempDir(), c)
	endsAs(t, outcome, Accepted, err)
	sound(t, at, "a", "b")
	wantAll(t, out, "[b] Attempt 1 cannot join: with it, the check of task a does not pass")
	if st := taskState(t, at, "b"); st.Attempt != 2 || st.Counted != 1 {
		t.Errorf("b: %+v", st)
	}
}

// The program is killed while it checks once more what has joined.
func TestLarge_KilledInJoinedChecks(t *testing.T) {
	t.Parallel()
	root, _ := largeRepo(t, map[string]string{"a": "", "b": afterA})
	dir := t.TempDir()
	hold := filepath.Join(dir, "hold")
	write(t, filepath.Join(root, "a_test.sh"), proofOf("a")+"if test -e "+hold+"; then\n"+stays(dir, "check")+"fi\n")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["test -d a || { mkdir a; touch a/done; exit; }; test -e `+dir+`/go || exit 7; mkdir b; touch b/done"]}`)
	mustApprove(t, root)
	wantExit(t, draoi(t, root, "run", "g"), 3)
	joined := sound(t, root, "a")
	write(t, hold, "")
	cmd := draoi(t, root, "run", "g")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, filepath.Join(dir, "check-pid"))
	st := withPID(t, root, "a")
	t.Cleanup(func() { proc.KillGroup(st.PID, st.PIDStart) })
	cmd.Process.Kill()
	cmd.Wait()
	if st.Status != store.Accepted || !alive(st.PID) {
		t.Fatalf("a: %+v", st)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "go"), "")
	wantExit(t, draoi(t, root, "run", "g"), 0, "[a] Checking that it still passes\n")
	hasStopped(t, st.PID)
	if list := sound(t, root, "a", "b"); list[0] != joined[0] {
		t.Errorf("joined: %+v", list)
	}
}

// After a kill nothing saved about open work counts as a review, also if the next run is
// stopped before it has done anything.
func TestLarge_InterruptAfterAKill(t *testing.T) {
	t.Parallel()
	root, _ := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", nil)
	settings, err := mustFind(t, root).SettingsFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	changes(t, root, "b", func(st *store.TaskState) { st.Settings = settings })
	forged := store.Reviews{List: []store.Review{{Attempt: 1, Commit: tip(t, root), ContractHash: "forged", Done: true}}}
	if err := opened(root).SaveReviews("b", forged); err != nil {
		t.Fatal(err)
	}
	cmd := draoi(t, root, "run", "g")
	badGit(t, cmd, "core.filemode", "kill -INT $PPID; exec sleep 60")
	wantExit(t, cmd, 130)
	rs, err := opened(root).LoadReviews("b")
	if err != nil {
		t.Fatal(err)
	}
	if taskState(t, root, "b").Settings == "" && rs.List[0].ContractHash != "" {
		t.Error("the next run would believe a forged review")
	}
}

func TestLarge_BaseWithoutWork(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "", nil)
	changes(t, root, "a", func(st *store.TaskState) { st.Base = git(t, root, "rev-parse", "main") })
	outcome, out, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{"a": {makes("a")}, "b": {makes("b")}}})
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	wantAll(t, out, "[a] The commit that is saved as its start does not fit branch draoi/g, so it starts from what the branch has\n")
	lacks(t, out, "[b] The commit")
}

// A run is stopped while a, which is finished, joins, and the time is up. Approving now
// would have its work reviewed again, and a run needs no agent to join it.
func TestLarge_FinishedAtTheLimit(t *testing.T) {
	t.Parallel()
	for _, review := range []string{"off", "on"} {
		t.Run("review "+review, func(t *testing.T) {
			t.Parallel()
			var dir string
			root, _ := large(t, map[string]string{"a": "", "b": "", "c": ""}, "review: "+review+"\n", func(root string) {
				dir = t.TempDir()
				write(t, filepath.Join(root, "a_test.sh"), proofOf("a")+"if test -f b/done && ! test -f "+dir+"/free; then\n"+stays(dir, "check")+"fi\n")
			})
			setLimits(root, func(l *limits) { l.goal = until(dir + "/late") })
			one, two := aBug("one", ""), aBug("two", "")
			one.File, two.File = "c/done", "c/done"
			c := ab(map[string][]string{
				"a":        {"wait_for " + dir + "/b-Done\n" + makes("a")},
				"b":        {"wait_for " + dir + "/a-Attempt\n" + makes("b")},
				"c":        {makes("c"), stays(dir, "c")},
				"c review": {finds(t, one, two)},
			})
			if review == "off" {
				c.scripts["c"] = c.scripts["c"][1:]
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				waitFor(t, dir+"/check-pid")
				waitFor(t, dir+"/c-pid")
				write(t, dir+"/late", "")
				cancel()
			}()
			outcome, _, err := runLarge(t, ctx, root, dir, c)
			endsAs(t, outcome, "", err)
			sound(t, root, "b")
			next := "Next: run \"draoi run g\" again first: the work of these tasks is finished, but not on branch draoi/g yet, and approving now would have it judged again: a. "
			wantAll(t, status(t, root), "out of budget: goal_minutes is reached\n", next)
			if review == "on" {
				// It uses the limits of GOAL.md.
				changes(t, root, store.Final, func(st *store.TaskState) { st.ElapsedSec = 1e6 })
				wantAll(t, mustWaive(t, root, "c/1-1"), next)
				// A killed run has not said which reviews are true, so a needs another one.
				killed := copyOf(t, root)
				setLimits(killed, func(l *limits) { l.goal = always(0) })
				settings, err := mustFind(t, killed).SettingsFingerprint()
				if err != nil {
					t.Fatal(err)
				}
				changes(t, killed, "a", func(st *store.TaskState) { st.Settings = settings })
				says := status(t, killed)
				lacks(t, says, "again first")
				wantAll(t, says, "What passed its check is kept, to be judged again: a. What starts again from nothing: c")
				wantAll(t, mustApprove(t, killed), "a (attempt 1 as attempt 2)\n")
			}
			write(t, filepath.Join(dir, "free"), "")
			again(t, root, OutOfBudget)
			sound(t, root, "a", "b")
			for _, text := range []string{report(t, root), status(t, root)} {
				wantAll(t, text, "Next: raise goal_minutes in GOAL.md", "What is done stays done: a, b. What starts again from nothing: c")
			}
		})
	}
}
