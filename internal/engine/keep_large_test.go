package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/store"
)

const (
	keptWork    = "\nTask a: attempt 1 passed its check before a limit ended the run. A yes keeps its work, commit "
	droppedWork = "\nTask a: attempt 1 passed its check before a limit ended the run. A yes does not use its work, because "
)

// limited is a goal whose time is up when a has passed its check, but not its review. The
// limits are higher by then, and wait for an approval. scripts are as in ab. b has joined if
// it has one, and else has not started.
func limited(t *testing.T, tasks map[string]string, scripts map[string][]string, change func(root string)) (root string, c *squad) {
	t.Helper()
	front := "review: on\nparallel: 1\n" // so b does not start
	if scripts["b"] != nil {
		front = "review: on\n"
	}
	root, dir := large(t, tasks, front, change)
	setLimits(root, func(l *limits) { l.goal = until(dir + "/late") })
	c = ab(scripts)
	before := ""
	if scripts["b"] != nil { // it joins while a is worked on
		before = "wait_for " + dir + "/b-Done\n"
	}
	c.scripts["a"][0] = before + c.scripts["a"][0] + "touch " + dir + "/late\n"
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, OutOfBudget, err)
	if st := taskState(t, root, "a"); st.Status != store.Verifying || !st.OverLimit || st.Base == "" || c.starts("a") != 1 || c.starts("a review") != 0 {
		t.Fatalf("a: %+v, %d builders, %d reviews", st, c.starts("a"), c.starts("a review"))
	}
	for _, r := range []string{report(t, root), status(t, root)} {
		wantAll(t, r, "Next: raise goal_minutes in GOAL.md", ". What passed its check is kept, to be judged again: a")
	}
	setLimits(root, func(l *limits) { l.goal = always(time.Hour) })
	edit(t, goalPath, "check: \"true\"\n", "check: \"true\"\ngoal_minutes: 90\n")(root)
	return root, c
}

// holdsKept requires attempt n of a to be work that an approval kept, on a base of its own.
func holdsKept(t *testing.T, root string, n int) {
	t.Helper()
	st := taskState(t, root, "a")
	if st.Status != store.Verifying || st.Attempt != n || st.Counted != 0 || !st.OverLimit || st.KeptAs != n {
		t.Fatalf("a: %+v", st)
	}
	if at := attemptAt(t, root, "a", fmt.Sprint(n)); at != st.Kept || git(t, root, "rev-parse", at+"^") != st.Base || git(t, root, "rev-parse", st.Base+"^") != tip(t, root) {
		t.Errorf("attempt %d is at %s, which is not on the branch: %+v", n, at, st)
	}
}

func finishes(t *testing.T, root string, c *squad, want ...string) string {
	t.Helper()
	outcome, out, err := runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, want...)
	return out
}

func TestKeepLarge_LimitBeforeReview(t *testing.T) {
	t.Parallel()
	root, c := limited(t, map[string]string{"a": "", "b": ""}, map[string][]string{"b": nil}, nil)
	c.scripts["b"], c.scripts["0"], c.scripts["0 review"] = []string{makes("b")}, []string{makes("0")}, []string{finds(t)}
	work := attemptAt(t, root, "a", "1")
	edit(t, taskFile("g", "a"), "owns:\n", "uses:\n  - keep-large\nowns:\n")(root)
	before := snapshot(t, root)
	if _, err := approve(root, "n\n"); !errors.Is(err, ErrDeclined) {
		t.Fatal(err)
	}
	unchanged(t, root, before)
	addTask(t, root, "0", "") // comes before a, but a is judged first
	out := mustApprove(t, root)
	wantAll(t, out, keptWork+work+". The next run judges it again, before it starts a builder for the task.\n",
		"\nThe work of these tasks is kept, to be judged again by the next run: a (attempt 1 as attempt 2)\n")
	lacks(t, out, "A yes starts these tasks over from the goal branch: a")
	holdsKept(t, root, 2)
	wantAll(t, status(t, root), "\n  a: attempt 2 holds work kept from before the approval, and is to be judged again\n")
	inOrder(t, finishes(t, root, c, "0", "a", "b"), "[a] Starting", "[0] Starting")
	if st := taskState(t, root, "a"); c.starts("a") != 1 || c.starts("a review") != 1 || st.Attempt != 2 || st.Counted != 0 {
		t.Errorf("a: %+v, %d builders, %d reviews", st, c.starts("a"), c.starts("a review"))
	}
	wantAll(t, report(t, root), "- attempt 2: passed\n  agent: fake (fake), before the approval\n")
}

// The look at a's work, before the question, has git run and download nothing.
func TestKeepLarge_RunsNothingBeforeTheYes(t *testing.T) {
	t.Parallel()
	root, _ := limited(t, map[string]string{"a": "", "b": ""}, nil, nil)
	fetches := copyOf(t, root)
	ran := withFilters(t, root)
	if out, err := approve(root, "n\n"); !errors.Is(err, ErrDeclined) || !strings.Contains(out, keptWork) {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Errorf("ran before the yes: %q", read(t, ran))
	}
	ran = planted(t, fetches)
	changes(t, fetches, "a", func(st *store.TaskState) { st.Base = missing })
	if out, err := approve(fetches, "n\n"); !errors.Is(err, ErrDeclined) || !strings.Contains(out, droppedWork+"its changes cannot be read: ") {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("git downloads before the yes")
	}
}

func TestKeepLarge_OnTopOfOthers(t *testing.T) {
	t.Parallel()
	root, c := limited(t, map[string]string{"a": "", "b": ""}, map[string][]string{"b": {makes("b")}}, nil)
	sound(t, root, "b")
	if git(t, root, "rev-parse", taskState(t, root, "a").Base+"^") == tip(t, root) {
		t.Fatal("a was built on the work of b")
	}
	wantAll(t, mustApprove(t, root), keptWork, "so these tasks stay accepted: b\n", "a (attempt 1 as attempt 2)")
	holdsKept(t, root, 2)
	finishes(t, root, c, "a", "b")
	if c.starts("a") != 1 || c.starts("b") != 1 || c.starts("a review") != 1 {
		t.Errorf("%d builders of a, %d of b, %d reviews of a", c.starts("a"), c.starts("b"), c.starts("a review"))
	}
}

// The next run ends too before a has its review. Its work is there for the approval after that.
func TestKeepLarge_Twice(t *testing.T) {
	t.Parallel()
	twice := func(t *testing.T, root string, c *squad) {
		t.Helper()
		for _, r := range []string{report(t, root), status(t, root)} {
			lacks(t, r, "starts again from nothing: a")
		}
		wantAll(t, mustApprove(t, root), "\nTask a: attempt 2 holds work kept from an earlier approval. A yes keeps its work", "a (attempt 2 as attempt 3)")
		holdsKept(t, root, 3)
		c.scripts["b"] = []string{makes("b")}
		setLimits(root, func(l *limits) { l.goal = always(time.Hour) })
		finishes(t, root, c, "a", "b")
		if c.starts("a") != 1 || c.starts("a review") != 1 {
			t.Errorf("%d builders of a, %d reviews", c.starts("a"), c.starts("a review"))
		}
	}
	out := func(t *testing.T, root string) {
		t.Helper()
		setLimits(root, func(l *limits) { l.goal = always(0) })
		again(t, root, OutOfBudget)
	}
	t.Run("after its check", func(t *testing.T) {
		t.Parallel()
		root, c := limited(t, map[string]string{"a": "", "b": ""}, map[string][]string{"b": nil}, nil)
		mustApprove(t, root)
		out(t, root)
		if ev, err := opened(root).LoadEvidence("a", 2); err != nil || ev.Commit != attemptAt(t, root, "a", "2") {
			t.Fatalf("evidence: %+v, %v", ev, err)
		}
		twice(t, root, c)
	})
	t.Run("before its turn", func(t *testing.T) {
		t.Parallel()
		var dir string
		root, _ := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", func(root string) {
			dir = t.TempDir()
			write(t, filepath.Join(root, "b_test.sh"), proofOf("b")+waitScript+"touch "+dir+"/b-checks\nwait_for "+dir+"/late\n")
		})
		setLimits(root, func(l *limits) { l.goal = until(dir + "/late") })
		c := ab(map[string][]string{"a": {"wait_for " + dir + "/b-checks\n" + makes("a") + "touch " + dir + "/late\n"}})
		outcome, _, err := runLarge(t, context.Background(), root, dir, c)
		endsAs(t, outcome, OutOfBudget, err)
		wantAll(t, mustApprove(t, root), "the next run: a (attempt 1 as attempt 2), b (attempt 1 as attempt 2)\n")
		again(t, root, OutOfBudget) // a meets the limit, and b does not start
		if _, err := opened(root).LoadEvidence("b", 2); err == nil {
			t.Fatal("b was judged")
		}
		wantAll(t, report(t, root), "Attempt 2 holds work kept from before the approval, and is to be judged again. The next approval keeps it if you change only limits, agents and \"review\"", "What passed its check is kept, to be judged again: a, b\n")
		wantAll(t, mustApprove(t, root), "the next run: a (attempt 2 as attempt 3), b (attempt 2 as attempt 3)\n")
		setLimits(root, func(l *limits) { l.goal = always(time.Hour) })
		finishes(t, root, c, "a", "b")
		if c.starts("a") != 1 || c.starts("b") != 1 || c.starts("a review") != 1 || c.starts("b review") != 1 {
			t.Errorf("agents started: %d, %d, %d, %d", c.starts("a"), c.starts("b"), c.starts("a review"), c.starts("b review"))
		}
	})
	t.Run("while it waits for a name", func(t *testing.T) {
		t.Parallel()
		root, c := limited(t, map[string]string{"a": usesLine("keep-large-wait"), "b": ""}, map[string][]string{"b": nil}, nil)
		mustApprove(t, root)
		free := holdsName(t, "keep-large-wait")
		out(t, root)
		free()
		holdsKept(t, root, 2)
		twice(t, root, c)
	})
	t.Run("interrupted in its check", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		root, c := limited(t, map[string]string{"a": "", "b": ""}, map[string][]string{"b": nil}, func(root string) {
			write(t, filepath.Join(root, "a_test.sh"), proofOf("a")+"if test -e "+dir+"/hold; then\n"+stays(dir, "check")+"fi\n")
		})
		mustApprove(t, root)
		write(t, dir+"/hold", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			waitFor(t, dir+"/check-pid")
			cancel()
		}()
		c.scripts["b"] = []string{"exec sleep 60"}
		outcome, _, err := runLarge(t, ctx, root, t.TempDir(), c)
		endsAs(t, outcome, "", err)
		os.Remove(dir + "/hold")
		holdsKept(t, root, 2)
		twice(t, root, c)
	})
}

func TestKeepLarge_NotKept(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(t *testing.T, root string)
		why    string // or "" if the work is not mentioned
	}{
		"its test": {func(t *testing.T, root string) { write(t, filepath.Join(root, "a_test.sh"), "# more\n"+proofOf("a")) }, "changed: a_test.sh"},
		"its task file": {func(t *testing.T, root string) {
			edit(t, taskFile("g", "a"), "Make a.", "Make a.\nWell.")(root)
		}, "changed: " + taskFile("g", "a")},
		"a requirement": {func(t *testing.T, root string) {
			edit(t, goalPath, "requirements:\n  - R1: One", "requirements:\n  - R1: Two")(root)
		}, "changed: " + goalPath},
		"the setup": {func(t *testing.T, root string) {
			edit(t, ".draoi/config.json", `"agent":"fake"`, `"agent":"fake","setup":"true"`)(root)
		}, "changed: .draoi/config.json"},
		"a finding": {func(t *testing.T, root string) {
			f := aBug("empty", "")
			f.ID = "1-1"
			rs := store.Reviews{List: []store.Review{{Attempt: 1, Commit: attemptAt(t, root, "a", "1"), Done: true, Findings: []store.Finding{f}}}}
			if err := opened(root).SaveReviews("a", rs); err != nil {
				t.Fatal(err)
			}
		}, "these findings speak against it: 1-1"},
		"a dependency is open again": {func(t *testing.T, root string) {
			write(t, filepath.Join(root, "b_test.sh"), proofOf("b")+"test -f b/more || { echo b is missing; exit 1; }\n")
		}, "these tasks that it depends on are open again: b"},
		"the ref is out of scope": {func(t *testing.T, root string) {
			dir := filepath.Join(t.TempDir(), "w")
			git(t, root, "worktree", "add", "-q", "--detach", dir, "refs/draoi/g/a/1")
			write(t, filepath.Join(dir, "stray"), "")
			git(t, dir, "add", "-A")
			git(t, dir, "commit", "-qm", "x")
			at := git(t, dir, "rev-parse", "HEAD")
			git(t, root, "worktree", "remove", "--force", dir)
			git(t, root, "update-ref", "refs/draoi/g/a/1", at)
			ev, err := opened(root).LoadEvidence("a", 1)
			if ev.Commit = at; err == nil {
				err = opened(root).SaveEvidence("a", 1, ev)
			}
			if err != nil {
				t.Fatal(err)
			}
		}, "stray"},
		"no evidence": {func(t *testing.T, root string) {
			if err := os.Remove(saved(root, "a", 1, "evidence.json")); err != nil {
				t.Fatal(err)
			}
		}, "the saved evidence does not show that refs/draoi/g/a/1 passed"},
		"no approval": {func(t *testing.T, root string) {
			if err := opened(root).RemoveApproval(); err != nil {
				t.Fatal(err)
			}
		}, "the approval that it was made under is not in force any more"},
		"the approved files are gone": {func(t *testing.T, root string) {
			git(t, root, "update-ref", "refs/draoi/g/_approved", "main")
		}, "the files approved before cannot be read: they are not the ones that were approved"},
		"no base": {func(t *testing.T, root string) {
			changes(t, root, "a", func(st *store.TaskState) { st.Base = "" })
		}, "the commit that it is built on is not on record"},
		"the branch was dropped": {func(t *testing.T, root string) {
			git(t, root, "branch", "-D", "draoi/g")
		}, "branch draoi/g is gone"},
		"no limit": {func(t *testing.T, root string) {
			changes(t, root, "a", func(st *store.TaskState) { st.OverLimit = false })
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lines := ""
			scripts := map[string][]string{"b": nil}
			if name == "a dependency is open again" {
				lines, scripts = "depends_on:\n  - b\n", map[string][]string{"b": {makes("b")}}
			}
			root, c := limited(t, map[string]string{"a": lines + "covers:\n  - R1\n", "b": ""}, scripts, func(root string) {
				edit(t, goalPath, "check: \"true\"\n", "check: \"true\"\nrequirements:\n  - R1: One\n")(root)
			})
			tc.change(t, root)
			out := mustApprove(t, root)
			_, said, found := strings.Cut(out, droppedWork)
			said, _, _ = strings.Cut(said, "\n")
			if found != (tc.why != "") || !strings.Contains(said, tc.why) {
				t.Errorf("approve does not say that a starts over because of %q: %q\n%s", tc.why, said, out)
			}
			wantAll(t, out, "\nA yes starts these tasks over from the goal branch: a (1 attempts so far)")
			lacks(t, out, "is kept, to be judged")
			if st := taskState(t, root, "a"); st != (store.TaskState{Status: store.Pending, Attempt: 1}) {
				t.Errorf("a: %+v", st)
			}
			c.scripts["a"], c.scripts["b"] = []string{makes("a")}, []string{makes("b") + "touch b/more\n"}
			outcome, _, err := runLarge(t, context.Background(), root, t.TempDir(), c)
			endsAs(t, outcome, Accepted, err)
			if name != "a dependency is open again" { // the branch has b's older test from the start
				sound(t, root, "a", "b")
			}
			if c.starts("a") != 2 || taskState(t, root, "a").Attempt != 2 {
				t.Errorf("%d builders of a: %+v", c.starts("a"), taskState(t, root, "a"))
			}
		})
	}
}

func TestKeepLarge_OtherTaskAdded(t *testing.T) {
	t.Parallel()
	root, c := limited(t, map[string]string{"a": "", "b": ""}, map[string][]string{"b": {makes("b")}}, nil)
	addTask(t, root, "c", afterA)
	wantAll(t, mustApprove(t, root), keptWork, "a (attempt 1 as attempt 2)")
	c.scripts["c"], c.scripts["c review"] = []string{makes("c")}, []string{finds(t)}
	finishes(t, root, c, "a", "b", "c")
	if c.starts("a") != 1 {
		t.Errorf("%d builders of a", c.starts("a"))
	}
}

// Without tests of its own, a builds on the goal branch as it is. b joins before a's turn.
func TestKeepLarge_NoProof(t *testing.T) {
	t.Parallel()
	root, c := limited(t, map[string]string{"a": "", "b": ""}, nil, func(root string) {
		edit(t, taskFile("g", "a"), "proof:\n  - a_test.sh\n", "no_proof_reason: it is small\n")(root)
		edit(t, taskFile("g", "a"), "check: sh a_test.sh", "check: test -f a/done || { echo a is missing; exit 1; }")(root)
	})
	wantAll(t, mustApprove(t, root), keptWork)
	if st := taskState(t, root, "a"); st.Base != tip(t, root) {
		t.Fatalf("a: %+v", st)
	}
	joins := copyOf(t, root)
	setLimits(joins, func(l *limits) { l.goal = always(time.Hour) })
	for _, root := range []string{root, joins} {
		if root == joins { // as if b had been first
			changes(t, root, "a", func(st *store.TaskState) { st.Status = store.Blocked })
			outcome, _, err := runLarge(t, context.Background(), root, t.TempDir(), c)
			endsAs(t, outcome, Blocked, err)
			changes(t, root, "a", func(st *store.TaskState) { st.Status = store.Verifying })
		}
		before := c.starts("a review")
		outcome, out, err := runLarge(t, context.Background(), root, t.TempDir(), c)
		endsAs(t, outcome, Accepted, err)
		lacks(t, out, "does not fit")
		if c.starts("a") != 1 || c.starts("a review") != before+1 || taskState(t, root, "a").Attempt != 2 {
			t.Errorf("%d builders of a, %d reviews: %+v", c.starts("a"), c.starts("a review"), taskState(t, root, "a"))
		}
	}
}

func TestKeepLarge_Conflict(t *testing.T) {
	t.Parallel()
	root, c := limited(t, map[string]string{"a": "", "b": ""}, map[string][]string{"a": {makes("a") + "echo its > a/part\n"}, "b": nil}, nil)
	c.scripts["b"] = []string{makes("b")}
	commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "a/part"), "mine\n") })
	out := mustApprove(t, root)
	wantAll(t, out, keptWork, "\nwarning: the work of task a, attempt 1, could not be kept, so the task starts over: it conflicts with what the goal branch has now. Both changed: a/part\n", "\nApproved.")
	lacks(t, out, "is kept, to be judged")
	if st := taskState(t, root, "a"); st != (store.TaskState{Status: store.Pending, Attempt: 1}) {
		t.Errorf("a: %+v", st)
	}
	c.scripts["a"] = []string{makes("a")}
	finishes(t, root, c, "a", "b")
	if c.starts("a") != 2 {
		t.Errorf("%d builders of a", c.starts("a"))
	}
}

func TestKeepLarge_Refused(t *testing.T) {
	t.Parallel()
	for name, reviews := range map[string][]string{
		"by its check":  {finds(t)},
		"by its review": {finds(t, aBug("it is empty", "")), finds(t)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			root, c := limited(t, map[string]string{"a": "", "b": ""}, map[string][]string{"b": nil, "a review": reviews}, func(root string) {
				write(t, filepath.Join(root, "a_test.sh"), proofOf("a")+"test ! -e "+dir+"/strict || test -f a/more\n")
			})
			mustApprove(t, root)
			if name == "by its check" {
				write(t, dir+"/strict", "")
			}
			c.scripts["a"] = []string{"exit 7", "test -f a/done && touch a/more\n"} // the work so far is there
			c.scripts["b"] = []string{makes("b")}
			finishes(t, root, c, "a", "b")
			if st := taskState(t, root, "a"); c.starts("a") != 2 || st.Attempt != 3 || st.Counted != 1 || st.Kept != "" {
				t.Errorf("%d builders of a: %+v", c.starts("a"), st)
			}
		})
	}
}

// What no run gets through is not kept for ever.
func TestKeepLarge_CannotBeJudged(t *testing.T) {
	t.Parallel()
	root, c := limited(t, map[string]string{"a": "", "b": afterA}, map[string][]string{"a review": {"true"}}, nil)
	mustApprove(t, root)
	outcome, _, err := runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, "", err)
	if !errors.Is(err, gate.ErrEnvironment) {
		t.Fatal(err)
	}
	lacks(t, report(t, root), "The next approval keeps it")
	wantAll(t, mustApprove(t, root), "\nTask a: attempt 2 holds work kept from an earlier approval. A yes does not use its work, because the last run could not finish judging it.\n")
}

// All that is saved says that a has work which passed. Its base has a change out of scope.
func TestKeepLarge_Forged(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", nil)
	at := map[string]string{}
	w := filepath.Join(t.TempDir(), "w")
	git(t, root, "worktree", "add", "-q", "--detach", w, "draoi/g")
	for _, path := range []string{"outside", "a/forged"} {
		write(t, filepath.Join(w, path), "")
		git(t, w, "add", "-A")
		git(t, w, "commit", "-qm", "x")
		at[path] = git(t, w, "rev-parse", "HEAD")
	}
	git(t, root, "worktree", "remove", "--force", w)
	git(t, root, "update-ref", "refs/draoi/g/a/1", at["a/forged"])
	s := opened(root)
	err := errors.Join(
		s.SaveTask("a", store.TaskState{Status: store.Verifying, Attempt: 1, OverLimit: true, Base: at["outside"]}),
		s.SaveEvidence("a", 1, store.Evidence{Kind: "task", Commit: at["a/forged"], ContractHash: "forged"}),
		s.SaveReviews("a", store.Reviews{List: []store.Review{{Attempt: 1, Commit: at["a/forged"], ContractHash: "forged", Done: true}}}))
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, mustApprove(t, root), keptWork)
	c := ab(map[string][]string{"a": {"test ! -e outside && rm a/forged && " + makes("a")}})
	outcome, out, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	wantAll(t, out, "[a] Attempt 2 failed\n")
	if st := taskState(t, root, "a"); st.Attempt != 3 || st.Counted != 1 || c.starts("a review") != 1 || taskState(t, root, "b").Counted != 0 {
		t.Errorf("a: %+v, %d reviews", st, c.starts("a review"))
	}
	if log := git(t, root, "log", "--name-only", "--format=", goalBranch); strings.Contains(log, "outside") {
		t.Errorf("on the branch: %s", log)
	}
}

// Draoi is gone after each thing that the approval saves.
func TestKeepLarge_Killed(t *testing.T) {
	t.Parallel()
	root, _ := limited(t, map[string]string{"a": "", "b": ""}, map[string][]string{"b": {makes("b")}}, nil)
	l := limitsOf(root)
	var at []string
	l.step = func() { at = append(at, copyOf(t, root)) }
	if err := approveWithin(context.Background(), l, root, "g", contract.Personal{}, strings.NewReader("y\n"), &hook{}); err != nil {
		t.Fatal(err)
	}
	holdsKept(t, root, 2)
	approved := 0
	for i, root := range at {
		if _, err := opened(root).LoadApproval(); err == nil && taskState(t, root, "a").Attempt == 2 {
			approved++
		}
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			setLimits(root, func(l *limits) { l.goal = always(time.Hour) })
			c := ab(nil)
			_, err := opened(root).LoadApproval()
			if old := taskState(t, root, "a").Attempt == 1; err != nil || old {
				if outcome, _, err := runLarge(t, context.Background(), root, t.TempDir(), c); err == nil || len(c.prompts) > 0 {
					t.Fatalf("runs without an approval: %q, %v", outcome, err)
				}
				out := mustApprove(t, root)
				if old && err == nil {
					wantAll(t, out, "a (attempt 1 as attempt 3)")
				}
			}
			kept := taskState(t, root, "a").Kept != ""
			finishes(t, root, c, "a", "b")
			if c.starts("b") != 0 || (c.starts("a") == 0) != kept {
				t.Errorf("%d builders of a, %d of b, kept %v", c.starts("a"), c.starts("b"), kept)
			}
		})
	}
	if len(at) < 10 || approved == 0 || approved == len(at) {
		t.Errorf("%d copies, %d of them approved", len(at), approved)
	}
}
