package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// goalSays puts lines into GOAL.md in place of its check.
func goalSays(t *testing.T, root, lines string) {
	t.Helper()
	edit(t, goalPath, "check: \"true\"\n", lines)(root)
}

// allOf is what a goal of a and b is done with: a test of the whole, which its own proof is.
// It passes only if nothing named bad is there.
const allOf = "check: sh all_test.sh\nproof:\n  - all_test.sh\n"

func withProof(t *testing.T) func(root string) {
	return func(root string) {
		goalSays(t, root, allOf)
		write(t, filepath.Join(root, "all_test.sh"), "echo all of it; ls */bad 2>/dev/null && exit 1; test -f a/done && test -f b/done\n")
	}
}

// ab builds a and b.
func ab(more map[string][]string) *squad {
	s := map[string][]string{"a": {makes("a")}, "b": {makes("b")}, "a review": {`echo '{"findings": []}' > ` + findingsFile}, "b review": {`echo '{"findings": []}' > ` + findingsFile}}
	for who, scripts := range more {
		s[who] = scripts
	}
	return &squad{scripts: s}
}

// finalAt requires how far the last checks are, in which attempt.
func finalAt(t *testing.T, root string, status store.Status, attempt int) store.TaskState {
	t.Helper()
	st := taskState(t, root, store.Final)
	if st.Status != status || st.Attempt != attempt || st.PID != 0 || st.Settings != "" {
		t.Errorf("the last checks: %+v; want %s, attempt %d", st, status, attempt)
	}
	return st
}

// again runs g once more, and requires that this starts no agent.
func again(t *testing.T, root string, want Outcome) string {
	t.Helper()
	c := &squad{}
	outcome, out, err := runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, want, err)
	if len(c.prompts) > 0 {
		t.Errorf("agents were started: %d", len(c.prompts))
	}
	return out
}

func TestLarge_Accepted(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "covers:\n  - R1\n", "b": "covers:\n  - R2\n", "c": afterA + "covers:\n  - R2\n"},
		"review: on\nrequirements:\n  - R1: the first\n  - R2: the second\n", func(root string) { goalSays(t, root, "check: echo it all works\n") })
	base := tip(t, root)
	c := ab(map[string][]string{
		"c": {makes("c")}, "c review": {finds(t)},
		"final review": {"cp -R .draoi-review " + dir + "/given; pwd > " + dir + "/where; ls > " + dir + "/has\n" + finds(t)},
	})
	outcome, out, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	list := sound(t, root, "a", "b", "c")
	at := finalAt(t, root, store.Accepted, 1)
	if list[2].Commit != tip(t, root) || c.starts("final review") != 1 || at.Base != tip(t, root) {
		t.Errorf("%+v, %d reviews of the whole, %+v", list, c.starts("final review"), at)
	}
	if ref := git(t, root, "rev-parse", "refs/draoi/g/_final/1"); ref != tip(t, root) {
		t.Errorf("the ref is at %s", ref)
	}
	if ev, err := opened(root).LoadGoalEvidence(); err != nil || ev.Kind != "goal" || ev.Commit != tip(t, root) {
		t.Errorf("evidence: %+v, %v", ev, err)
	}
	wantAll(t, out, "[final] Checking all tasks together, on commit "+tip(t, root)+"\n", "[final] Review of the whole goal\n", "\nOutcome: accepted\n")
	inOrder(t, c.prompt(t, "final review", 0), "## Your job\n", "Each task was reviewed alone", "between", "no task did", "twice",
		"## The goal\nAll.\n", "- R1: the first\n- R2: the second\n", "## Task a\nMake a.\n", "## Requirements that task a covers\n- R1: the first\n", "- a/\n", "  | sh a_test.sh\n", "## Task b\nMake b.\n", "## Task c\nMake c.\n",
		"## The goal check\n  | echo it all works\n", "from commit "+base+" to commit "+tip(t, root), "does not count")
	diff := read(t, filepath.Join(dir, "given/changes.diff"))
	wantAll(t, diff, "a/done", "b/done", "c/done", "c_test.sh")
	lacks(t, diff, "GOAL.md")
	wantAll(t, read(t, filepath.Join(dir, "given/check.log")), "it all works\n")
	wantAll(t, again(t, root, Accepted), "[a] Checking that it still passes\n")
	sound(t, root, "a", "b", "c")
	finalAt(t, root, store.Accepted, 1)
}

func TestFinal_GoalProof(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", withProof(t))
	c := ab(nil)
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	list := sound(t, root, "a", "b")
	a, err := opened(root).LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(onBranch(t, root), "all_test.sh") || tip(t, root) == list[1].Commit || hashAt(t, root, tip(t, root), mustLoad(t, root)) != a.Hash {
		t.Error("the branch does not have the goal's proof on top")
	}
	at := tip(t, root)
	again(t, root, Accepted)
	if sound(t, root, "a", "b"); tip(t, root) != at {
		t.Error("a second run made another commit")
	}

	// An approval takes it off again, and the next run makes up for it.
	mustApprove(t, root)
	if st := taskState(t, root, store.Final); st != (store.TaskState{Status: store.Pending, Attempt: 1}) {
		t.Errorf("after the approval: %+v", st)
	}
	c = &squad{}
	outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	if finalAt(t, root, store.Accepted, 2); len(c.prompts) != 1 || c.starts("final review") != 1 {
		t.Errorf("prompts: %v", c.prompts)
	}
}

// The goal's proof fails, in the way that the goal check does.
func TestFinal_GoalCheckFails(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(root string){
		"proof": withProof(t),
		"check": func(root string) { goalSays(t, root, "check: echo all of it; ! ls */bad\n") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", change)
			c := ab(map[string][]string{"b": {makes("b") + "touch b/bad"}})
			outcome, _, err := runLarge(t, context.Background(), root, dir, c)
			endsAs(t, outcome, Blocked, err)
			sound(t, root, "a", "b") // and the branch is at the last of them
			st := finalAt(t, root, store.Blocked, 1)
			wantAll(t, st.Reason, "the goal check failed with exit code 1")
			wantAll(t, report(t, root), "Outcome: blocked\nNext: ", "add a task that repairs it", "draoi plan --goal g \"...\"", "draoi approve g", "\n  | the goal check failed", "  | all of it\n")
			lacks(t, report(t, root), "waive")
			if c.starts("final review") != 0 {
				t.Error("it was reviewed all the same")
			}
			wantAll(t, again(t, root, Blocked), "[final] Checking all tasks together")
			finalAt(t, root, store.Blocked, 1)

			// A task that repairs it. The others stay as they are.
			addTask(t, root, "c", "  - b/bad\ndepends_on:\n  - b\n")
			mustApprove(t, root)
			c = &squad{scripts: map[string][]string{"c": {makes("c") + "rm b/bad"}, "c review": {finds(t)}, "final review": {"cp .draoi-review/changes.diff " + dir + "/diff\n" + finds(t)}}}
			outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), c)
			endsAs(t, outcome, Accepted, err)
			sound(t, root, "a", "b", "c")
			finalAt(t, root, store.Accepted, 2)
			if a := taskState(t, root, "a"); a.Attempt != 1 || c.starts("final review") != 1 {
				t.Errorf("a: %+v, %d reviews of the whole", a, c.starts("final review"))
			}
			wantAll(t, read(t, filepath.Join(dir, "diff")), "a/done", "b/done", "c/done") // all of it, not only the repair
		})
	}
}

// The goal's own proof, which no lane has seen, breaks the check of a task.
func TestFinal_TaskCheckFails(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "", func(root string) {
		withProof(t)(root)
		write(t, filepath.Join(root, "a_test.sh"), proofOf("a")+"if test -e all_test.sh; then echo they clash; exit 1; fi\n")
	})
	outcome, _, err := runLarge(t, context.Background(), root, dir, ab(nil))
	endsAs(t, outcome, Blocked, err)
	list := sound(t, root, "a", "b")
	finalAt(t, root, store.Blocked, 1)
	wantAll(t, report(t, root), "  | with the work of all tasks together, the check failed with exit code 1. It is the check of task a: sh a_test.sh\n", "  | they clash\n")
	wantAll(t, status(t, root), "Status: blocked by the last checks\n", "\n  final: blocked\n    | with the work of all")
	if tip(t, root) != list[1].Commit {
		t.Error("the branch moved")
	}
}

func bugInAll(situation string) store.Finding {
	f := aBug(situation, "")
	f.File = "a/done"
	return f
}

func TestFinal_ReviewBlocks(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", withProof(t))
	c := ab(map[string][]string{"final review": {finds(t, bugInAll("one"), bugInAll("two"))}})
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Blocked, err)
	sound(t, root, "a", "b")
	finalAt(t, root, store.Blocked, 1)
	const next = "or, if a finding is wrong, run \"draoi waive g final/1-1\", and the same for final/1-2"
	wantAll(t, report(t, root), next, "add a task that repairs it", "- finding final/1-1: blocking, wrong-result, open\n", "final/1-2 (wrong-result in a/done)")

	// The checks run again, and nobody reviews the same work twice.
	out := again(t, root, Blocked)
	wantAll(t, out, "[final] Checking all tasks together")
	lacks(t, out, "Review of")
	wantAll(t, report(t, root), next, "- goal check: passed\n")

	mustWaive(t, root, "final/1-1")
	again(t, root, Blocked)
	out = mustWaive(t, root, "final/1-2")
	wantAll(t, out, "Finding final/1-2 is waived", "Next: run \"draoi run g\"")
	again(t, root, Accepted)
	sound(t, root, "a", "b")
	finalAt(t, root, store.Accepted, 1)
	wantAll(t, report(t, root), "- finding final/1-1: blocking, wrong-result, waived\n", "it is right")
	again(t, root, Accepted)
	if _, err := waive(root, "final/1-1", "x\n"); err == nil || !strings.Contains(err.Error(), "already accepted") {
		t.Errorf("err = %v", err)
	}
}

// With the review off the last checks are the checks, which cost nothing.
func TestFinal_ReviewOff(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 10\n", withProof(t))
	c := ab(nil)
	c.cost = func(string, agent.Request) (agent.Result, error) {
		return agent.Result{CostUSD: 5, CostKnown: true}, nil
	}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	if finalAt(t, root, store.Accepted, 1); c.starts("final review") != 0 {
		t.Error("it was reviewed")
	}
	wantAll(t, report(t, root), "not reviewed, as review is off in GOAL.md")
	wantAll(t, status(t, root), "Status: accepted, ", "Next: look over branch draoi/g")
}

// The program is gone after each thing that the last checks save.
func TestFinal_KilledAtEachStep(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", withProof(t))
	steps := []string{"attempt", "ref", "reviewed", "evidence", "moved", "accepted", "ending"}
	var at []string
	setLimits(root, func(l *limits) {
		l.step = func() {
			if taskState(t, root, store.Final).Base != "" && len(at) < len(steps) {
				at = append(at, copyOf(t, root))
			}
		}
	})
	outcome, _, err := runLarge(t, context.Background(), root, dir, ab(nil))
	endsAs(t, outcome, Accepted, err)
	if len(at) != len(steps) {
		t.Fatalf("%d steps", len(at))
	}
	joined := sound(t, root, "a", "b")[1].Commit
	for i, root := range at {
		t.Run(steps[i], func(t *testing.T) {
			t.Parallel()
			moved := i >= 4
			if (tip(t, root) != joined) != moved {
				t.Fatalf("the branch is at %s", tip(t, root))
			}
			c := &squad{}
			outcome, _, err := runLarge(t, context.Background(), root, t.TempDir(), c)
			endsAs(t, outcome, Accepted, err)
			sound(t, root, "a", "b")
			finalAt(t, root, store.Accepted, 1)
			// An agent can have written the review, and moved the branch too.
			if c.starts("final review") != 1 || len(c.prompts) != 1 {
				t.Errorf("%d reviews, prompts: %v", c.starts("final review"), c.prompts)
			}
		})
	}
}

// The person stops the run. Nothing of what was done is done again.
func TestFinal_Interrupt(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", withProof(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := ab(map[string][]string{"final review": {stays(dir, "review")}})
	go func() {
		waitFor(t, filepath.Join(dir, "review-pid"))
		cancel()
	}()
	outcome, _, err := runLarge(t, ctx, root, dir, c)
	if endsAs(t, outcome, "", err); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	stoppedClean(t, root, dir, "review")
	list := sound(t, root, "a", "b")
	finalAt(t, root, store.Verifying, 1)
	wantAll(t, report(t, root), "Next: run \"draoi run g\" to continue it", "## The goal as a whole\nall checks passed, but the review is not finished")
	wantAll(t, status(t, root), "Status: the work of all tasks is on the branch, the last checks are not finished\n", "Next: run \"draoi run g\"")

	// Now after the review.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	setLimits(root, func(l *limits) {
		l.step = func() {
			if rs, err := opened(root).LoadReviews(store.Final); err == nil && len(rs.List) > 0 {
				cancel()
			}
		}
	})
	c = &squad{}
	outcome, _, err = runLarge(t, ctx, root, t.TempDir(), c)
	if endsAs(t, outcome, "", err); !errors.Is(err, context.Canceled) || len(c.prompts) != 1 || c.starts("final review") != 1 {
		t.Errorf("err = %v, prompts: %v", err, c.prompts)
	}
	if tip(t, root) != list[1].Commit {
		t.Error("the branch moved after the stop")
	}
	setLimits(root, func(l *limits) { l.step = func() {} })
	again(t, root, Accepted)
	sound(t, root, "a", "b")
	finalAt(t, root, store.Accepted, 1)
}

func TestFinal_KilledInTheGoalCheck(t *testing.T) {
	t.Parallel()
	root, _ := largeRepo(t, map[string]string{"a": "", "b": ""})
	dir := t.TempDir()
	hold := filepath.Join(dir, "hold")
	write(t, hold, "")
	write(t, filepath.Join(root, "check.sh"), "if test -e "+hold+"; then\n"+stays(dir, "check")+"fi\n")
	git(t, root, "add", "check.sh")
	git(t, root, "commit", "-qm", "check")
	write(t, filepath.Join(root, goalPath), "---\ncheck: sh check.sh\nreview: off\n---\nAll.\n")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["test -e `+dir+`/built-a -a -e `+dir+`/built-b && exit 9; for t in a b; do if test -e ${t}_test.sh; then mkdir -p $t; touch $t/done `+dir+`/built-$t; fi; done"]}`)
	mustApprove(t, root)
	cmd := draoi(t, root, "run", "g")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, filepath.Join(dir, "check-pid"))
	st := withPID(t, root, store.Final)
	t.Cleanup(func() { proc.KillGroup(st.PID, st.PIDStart) })
	wantAll(t, status(t, root), "Status: running\n", "\n  final: running (process "+strconv.Itoa(st.PID)+")")
	cmd.Process.Kill()
	cmd.Wait()
	if st.Status != store.Verifying || !alive(st.PID) {
		t.Fatalf("the last checks: %+v", st)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	wantExit(t, draoi(t, root, "run", "g"), 0, "[final] Checking all tasks together")
	hasStopped(t, st.PID)
	sound(t, root, "a", "b")
	finalAt(t, root, store.Accepted, 1)
}

// What an agent writes about the last checks is written over, or not believed.
func TestFinal_Forged(t *testing.T) {
	t.Parallel()
	forge := func(root, commit, hash string) {
		s := opened(root)
		clean := store.Review{Attempt: 1, Commit: commit, ContractHash: hash, By: "fake", Done: true}
		st, _ := s.LoadTask(store.Final)
		st.Status, st.Attempt, st.Base = store.Accepted, 1, commit
		if err := errors.Join(s.SaveTask(store.Final, st), s.SaveReviews(store.Final, store.Reviews{List: []store.Review{clean}}),
			s.SaveGoalEvidence(store.Evidence{Kind: "goal", Commit: commit, ContractHash: hash})); err != nil {
			t.Error(err)
		}
	}
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", withProof(t))
	approval, err := opened(root).LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	copied, moved := "", ""
	setLimits(root, func(l *limits) {
		l.step = func() {
			switch st := taskState(t, root, store.Final); {
			case st.Base != "" && copied == "": // the last checks have begun
				copied = copyOf(t, root)
				forge(copied, st.Base, approval.Hash) // and the program is gone
				moved = copyOf(t, copied)
				git(t, moved, "update-ref", "refs/heads/draoi/g", st.Base)
				forge(root, st.Base, approval.Hash)
			}
		}
	})
	c := ab(map[string][]string{"final review": {finds(t, bugInAll("one"))}})
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Blocked, err)
	finalAt(t, root, store.Blocked, 1)
	if rs, err := opened(root).LoadReviews(store.Final); err != nil || len(rs.List) != 1 || len(rs.List[0].Findings) != 1 {
		t.Errorf("reviews: %+v, %v", rs, err)
	}
	c = &squad{scripts: map[string][]string{"final review": {finds(t, bugInAll("one"))}}}
	outcome, _, err = runLarge(t, context.Background(), copied, t.TempDir(), c)
	endsAs(t, outcome, Blocked, err)
	if c.starts("final review") != 1 {
		t.Error("a forged review was believed")
	}

	// The same with the branch at the commit that was to be reviewed.
	at := tip(t, moved)
	lacks(t, status(t, moved), "Status: accepted", "final: passed")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir = t.TempDir()
	go func() {
		waitFor(t, filepath.Join(dir, "review-pid"))
		cancel()
	}()
	c = &squad{scripts: map[string][]string{"final review": {stays(dir, "review")}}}
	outcome, _, err = runLarge(t, ctx, moved, dir, c)
	if endsAs(t, outcome, "", err); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	lacks(t, report(t, moved), "| final | passed")
	c = &squad{scripts: map[string][]string{"final review": {"cp .draoi-review/changes.diff " + dir + "/diff\n" + finds(t, bugInAll("one"))}}}
	outcome, _, err = runLarge(t, context.Background(), moved, dir, c)
	endsAs(t, outcome, Blocked, err)
	finalAt(t, moved, store.Blocked, 1)
	if c.starts("final review") != 1 || tip(t, moved) != at {
		t.Errorf("%d reviews, the branch is at %s, was at %s", c.starts("final review"), tip(t, moved), at)
	}
	wantAll(t, read(t, filepath.Join(dir, "diff")), "a/done", "b/done")
	wantAll(t, report(t, moved), "blocked, though branch draoi/g is at this commit already\n")
	wantAll(t, status(t, moved), "Status: blocked by the last checks\n")
	again(t, moved, Blocked)

	repaired := copyOf(t, moved)
	addTask(t, repaired, "c", "")
	mustApprove(t, repaired)
	c = &squad{scripts: map[string][]string{"c": {makes("c")}, "c review": {finds(t)}}}
	outcome, _, err = runLarge(t, context.Background(), repaired, t.TempDir(), c)
	endsAs(t, outcome, Accepted, err)
	sound(t, repaired, "a", "b", "c")

	mustWaive(t, moved, "final/1-1")
	again(t, moved, Accepted)
	sound(t, moved, "a", "b")
}

// a is stuck. What status says is what a run would come to.
func TestStatus_LargeStuck(t *testing.T) {
	t.Parallel()
	t.Run("others can go on", func(t *testing.T) {
		t.Parallel()
		root, dir := large(t, map[string]string{"a": "", "b": "", "c": afterA}, "attempts: 1\n", nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			waitFor(t, filepath.Join(dir, "a-Blocked"))
			waitFor(t, filepath.Join(dir, "b-pid"))
			cancel()
		}()
		outcome, _, err := runLarge(t, ctx, root, dir, &squad{scripts: map[string][]string{"a": {"true"}, "b": {stays(dir, "b")}}})
		endsAs(t, outcome, "", err)
		wantAll(t, status(t, root), "Status: pending, but a is blocked\n", "\n  b: ready to start\n", "\n  c: waits for a, which is blocked\n", "\nNext: run \"draoi run g\" to go on with the other tasks\n")
		outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), &squad{scripts: map[string][]string{"b": {makes("b")}}})
		endsAs(t, outcome, Blocked, err)
		sound(t, root, "b")
		wantAll(t, status(t, root), "Status: blocked\n", "What starts again from nothing: a, c")
	})
	t.Run("the money is gone too", func(t *testing.T) {
		t.Parallel()
		root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 10\nattempts: 1\n", nil)
		var s spends
		c := &squad{scripts: map[string][]string{"a": {"true"}, "b": {"wait_for " + dir + "/a-Blocked\n" + makes("b")}}}
		c.cost = s.by(func(who string, _ int, _ float64) (float64, error) {
			if who == "a" {
				return 1, nil
			}
			return 8, nil
		})
		outcome, _, err := runLarge(t, context.Background(), root, dir, c)
		endsAs(t, outcome, Blocked, err)
		sound(t, root, "b")
		wantAll(t, status(t, root), "Status: blocked\n")
		again(t, root, Blocked)
	})
}

func TestFinal_Money(t *testing.T) {
	t.Parallel()
	for name, part := range map[string]float64{"gone before": 5, "gone in the review": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 12\nreview: on\n", withProof(t))
			var s spends
			c := ab(nil)
			c.cost = s.by(func(who string, _ int, share float64) (float64, error) {
				switch {
				case who == "final review":
					return share, agent.ErrBudget
				case strings.HasSuffix(who, " review"):
					return 1, nil
				}
				return part, nil
			})
			outcome, _, err := runLarge(t, context.Background(), root, dir, c)
			endsAs(t, outcome, OutOfBudget, err)
			sound(t, root, "a", "b")
			finalAt(t, root, store.Verifying, 1)
			if got := s.shares["final review"]; part == 5 && len(got) > 0 || part == 1 && (len(got) != 1 || got[0] != 8) {
				t.Errorf("the last reviewer got %v", got)
			}
			wantAll(t, report(t, root), "Outcome: out_of_budget\nNext: raise budget_usd in GOAL.md", "What is done stays done: a, b", "the review of the whole goal is not finished")
			lacks(t, report(t, root), "starts again")
			wantAll(t, status(t, root), "out of budget: budget_usd is reached\n", "Next: raise budget_usd in GOAL.md", "What is done stays done: a, b\n")
			again(t, root, OutOfBudget)
		})
	}
}

func TestFinal_Time(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "review: on\n", nil)
	setLimits(root, func(l *limits) { l.goal = until(dir + "/late") })
	c := ab(map[string][]string{"final review": {"touch " + dir + "/late"}}) // so it would be asked again
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, OutOfBudget, err)
	if sound(t, root, "a", "b"); c.starts("final review") != 1 {
		t.Errorf("%d reviews", c.starts("final review"))
	}
	wantAll(t, report(t, root), "Next: raise goal_minutes in GOAL.md", "What is done stays done: a, b")
}

// b is stuck because it only had a share, and at the end there is no money left at all.
func TestLarge_StuckWithTheMoneyGone(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "budget_usd: 10\nattempts: 1\n", nil)
	var s spends
	c := &squad{scripts: map[string][]string{
		"a": {"touch " + dir + "/a-here; wait_for " + dir + "/b-Blocked\n" + makes("a")},
		"b": {"wait_for " + dir + "/a-here"},
	}}
	c.cost = s.by(func(who string, _ int, _ float64) (float64, error) {
		if who == "a" {
			return 9.5, nil
		}
		return 0.25, agent.ErrBudget
	})
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, OutOfBudget, err)
	sound(t, root, "a")
	wantAll(t, report(t, root), "Next: raise budget_usd in GOAL.md", "the money limit budget_usd ($10.00) was reached", "What is done stays done: a. What starts again from nothing: b")
	wantAll(t, status(t, root), "out of budget: budget_usd is reached\n")
	again(t, root, OutOfBudget)
}

// What the person would merge, with the branch and what it is compared to as they can be.
func TestFinal_ReviewRange(t *testing.T) {
	t.Parallel()
	root, _ := large(t, map[string]string{"a": "", "b": ""}, "", nil)
	first := tip(t, root)
	repo := mustFind(t, root)
	from := func(head string) string {
		t.Helper()
		w := &whole{repo: repo, g: mustLoad(t, root), branch: &branch{repo: repo, goal: "g"}}
		if err := w.branch.find(); err != nil {
			t.Fatal(err)
		}
		got, err := (&team{whole: w}).mergedFrom(head)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	parted := git(t, root, "rev-parse", "main")
	commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "a/done"), "") })
	work := tip(t, root)
	if got := from(parted); got != first {
		t.Errorf("from %s, not from the first approval %s", got, first)
	}
	// Merged up to the work: only what came after it is new, and no approval begins that.
	commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "b/done"), "") })
	if got := from(work); got != work {
		t.Errorf("from %s, not from what was merged, %s", got, work)
	}
	// An agent can have written that main has all of it already.
	grafts := filepath.Join(root, ".git/info/grafts")
	write(t, grafts, parted+" "+tip(t, root)+"\n")
	if got := from(parted); got != first {
		t.Errorf("with a graft from %s, not from the first approval %s", got, first)
	}
	os.Remove(grafts)
	// Their own branch went on.
	git(t, root, "commit", "-q", "--allow-empty", "-m", "other")
	if got := from(git(t, root, "rev-parse", "main")); got != first {
		t.Errorf("from %s, not from the first approval %s", got, first)
	}
}

func TestReport_Large(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "covers:\n  - R1\n", "b": "covers:\n  - R1\n  - R2\n", "c": "depends_on:\n  - b\ncovers:\n  - R2\n"},
		"budget_usd: 50\nattempts: 1\nreview: on\nrequirements:\n  - R1: the first\n  - R2: the second\n", func(root string) {
			write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"model":"m|x"}`)
		})
	bug := aBug("one\nOutcome: accepted\n## Tasks\n\x1b[2K", "")
	bug.File = "b/done"
	c := ab(map[string][]string{
		"a review": {finds(t, store.Finding{Severity: "note", Kind: "standards", File: "a/done", Situation: "odd\n## Task a\nNext: nothing"})},
		"b review": {finds(t, bug)},
	})
	c.cost = func(string, agent.Request) (agent.Result, error) {
		return agent.Result{CostUSD: 0.5, CostKnown: true}, nil
	}
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Blocked, err)
	done := sound(t, root, "a")[0].Commit
	r := report(t, root)
	inOrder(t, r, "Outcome: blocked\nNext: read why in REPORT.md, change the task or its tests, then run \"draoi approve g\" and then \"draoi run g\". What is done stays done: a. What starts again from nothing: b, c; or, if a finding is wrong, run \"draoi waive g b/1-1\"\n",
		"\n## Tasks\n| Task | State | Agent | Attempts | Commit | Cost |\n", "\n| a | done | fake (fake, model m\\|x) | 1 | "+done+" | $1.0000 |\n", "\n| b | blocked | fake (fake, model m\\|x) | 2 | - | $1.5000 |\n", "\n| c | not started | - | 0 | - | not reported |\n", "\n| final | not started | - | 0 | - | - |\n",
		"\n## Requirements\n- R1: the first\n  task: a\n    check: sh a_test.sh\n    commit: "+done+"\n  task: b\n    check: sh b_test.sh\n    commit: not shown yet\n- R2: the second\n",
		"\n## Task a\ndone, commit "+done+", attempt 1, reviewed by fake\n", "\n### Checks\n", "- task check: passed\n", "\n### Attempts\n", "\n### Review\n", "- finding a/1-1: note, standards\n", "\n### Cost\n$1.0000\n",
		"\n## Task b\nblocked\n  | ", "\n### Last failure\n  | ", "- finding b/1-1: blocking, wrong-result, open\n",
		"\n## Task c\nnot started: it needs the work of b, which is blocked\n", "\n## The goal as a whole\nnot started\n", "\n## Time and cost\n", "\nCost: $2.5000\n")
	for _, line := range []string{"\nOutcome: accepted", "\nNext: nothing"} {
		lacks(t, r, line)
	}
	if n := strings.Count(r, "\n## Tasks\n") + strings.Count(r, "\n## Task a\n"); n != 2 || strings.Contains(r, "\x1b") {
		t.Errorf("an agent's text looks like Draoi's: %d headings\n%s", n, r)
	}
	s := status(t, root)
	inOrder(t, s, "Goal g, 3 tasks\nStatus: blocked\n", "\n  a: done, commit "+done+"\n", "\n  b: blocked\n", "\n  c: waits for b, which is blocked\n", "\n  final: waits for all tasks\n",
		"\nCost: $2.5000 of $50.00 (budget_usd)\n", "Open findings:\n  b/1-1: wrong-result in b/done\n", "\nNext: read ")
	lacks(t, s, "\x1b", "\nOutcome")
}

// What each task waits for, before, in and after a run.
func TestStatus_Large(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": afterA, "c": afterA + "  - b\n"}, "review: on\n", nil)
	before := everything(t, root)
	wantAll(t, status(t, root), "Goal g, 3 tasks\nStatus: pending\n", "\n  a: ready to start\n", "\n  b: waits for a\n", "\n  c: waits for a, b\n", "\n  final: waits for all tasks\n", "\nNext: run \"draoi run g\"\n")
	if everything(t, root) != before {
		t.Error("status changed something")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := ab(map[string][]string{"b": {stays(dir, "b")}, "c": {makes("c")}, "c review": {finds(t)}})
	seen := ""
	go func() {
		defer cancel()
		waitFor(t, filepath.Join(dir, "b-pid"))
		withPID(t, root, "b")
		var out strings.Builder
		if err := statusWithin(limitsOf(root), root, "g", contract.Personal{}, &out); err != nil {
			t.Error(err)
		}
		seen = out.String()
	}()
	outcome, _, err := runLarge(t, ctx, root, dir, c)
	endsAs(t, outcome, "", err)
	at := sound(t, root, "a")[0].Commit
	wantAll(t, seen, "Status: running\n", "\n  a: done, commit "+at+"\n", "\n  b: running (attempt 1, process ", "\n  c: waits for b\n", "\nNext: wait for it to finish; if no run is going, run \"draoi run g\"")
	wantAll(t, status(t, root), "Status: pending\n", "\n  b: ready to start\n", "\n  c: waits for b\n")
	c = &squad{scripts: map[string][]string{"b": {makes("b")}, "b review": {finds(t)}, "c": {makes("c")}, "c review": {finds(t)}}}
	outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, Accepted, err)
	wantAll(t, status(t, root), "Status: accepted, by the saved evidence", "\n  final: passed, commit "+tip(t, root)+"\n", "\nNext: look over branch draoi/g, then merge it")

	// It believes nothing that does not fit, and has git run nothing.
	moved := copyOf(t, root)
	commitOnBranch(t, moved, func(dir string) { write(t, filepath.Join(dir, "a/more"), "") })
	wantAll(t, status(t, moved), "Status: branch draoi/g is not where the saved state has it\n", "Next: run \"draoi approve g\"")
	ran := planted(t, root)
	write(t, filepath.Join(root, ".git", goalBranch), missing+"\n")
	var out strings.Builder
	if err := statusWithin(limitsOf(root), root, "g", contract.Personal{}, &out); err == nil {
		t.Errorf("no error:\n%s", out.String())
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("git ran a program for status")
	}
	write(t, filepath.Join(moved, "a_test.sh"), "true\n")
	wantAll(t, status(t, moved), "the goal's files changed since approval\n")
}

func TestVerify_Large(t *testing.T) {
	t.Parallel()
	ran, evil := filepath.Join(t.TempDir(), "ran"), filepath.Join(t.TempDir(), "evil.sh")
	root, dir := large(t, map[string]string{"a": "depends_on:\n  - b\n", "b": ""}, "", func(root string) {
		goalSays(t, root, "check: echo goal >> "+ran+"; if test -e "+evil+"; then sh "+evil+"; fi; ! ls */bad\n")
	})
	c := ab(nil)
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Accepted, err)
	git(t, root, "stash", "-uq") // the goal's files, which the branch has too
	git(t, root, "merge", "-q", "--ff-only", "draoi/g")
	before := map[string]store.TaskState{}
	for _, task := range []string{"a", "b", store.Final} {
		before[task] = taskState(t, root, task)
	}
	for _, stray := range []string{".DS_Store", "notes", "01"} { // no attempts
		write(t, filepath.Join(root, ".draoi/goals/g/tasks/a/attempts", stray), "")
	}
	was := savedState(t, root)
	os.Remove(ran)
	verify := func(want bool) string {
		t.Helper()
		var out strings.Builder
		passed, err := Verify(context.Background(), root, "g", &out)
		if err != nil || passed != want {
			t.Errorf("passed: %v, %v\n%s", passed, err, out.String())
		}
		t.Log(out.String())
		return out.String()
	}
	inOrder(t, verify(true), "On commit "+tip(t, root)+":\n", "  check of task b: sh b_test.sh\n", "  check of task a: sh a_test.sh\n", "  goal check: echo", "\ncheck of task b: passed\n", "check of task a: passed\n", "goal check: passed\n")
	if got := read(t, ran); got != "goal\n" {
		t.Errorf("the goal check ran: %q", got)
	}
	// A check that writes what Draoi saved, and work that breaks one.
	goals := filepath.Join(root, ".draoi/goals/g")
	write(t, filepath.Join(root, "b/bad"), "")
	git(t, root, "rm", "-q", "a/done")
	git(t, root, "add", "b/bad")
	git(t, root, "commit", "-qm", "bad")
	write(t, evil, "for f in "+goals+"/tasks/*/state.json "+goals+"/tasks/.final/state.json "+goals+"/joined.json; do echo '{}' > $f; done\nrm -f "+goals+"/tasks/*/attempts/*/evidence.json\nmkdir -p "+goals+"/tasks/a/attempts/7; echo '{}' > "+goals+"/tasks/a/attempts/7/evidence.json\ngit -C '"+root+"' update-ref -d refs/draoi/g/_approved\n")
	write(t, ran, "")
	wantAll(t, verify(false), "check of task b: passed\n", "check of task a: failed with exit code 1\n  | a is missing\n", "goal check: failed with exit code 1\n")
	for task, st := range before {
		if now := taskState(t, root, task); now != st {
			t.Errorf("%s: %+v, was %+v", task, now, st)
		}
	}
	if now := savedState(t, root); now != was {
		t.Errorf("saved:\n%s\nit was:\n%s", now, was)
	}
}

func TestWaive_Large(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": ""}, "attempts: 1\nreview: on\n", nil)
	bug := aBug("one", "")
	bug.File = "b/done"
	c := ab(map[string][]string{"b review": {finds(t, bug)}})
	outcome, _, err := runLarge(t, context.Background(), root, dir, c)
	endsAs(t, outcome, Blocked, err)
	for id, why := range map[string]string{
		"2-1":       "there is no finding 2-1; open findings: b/1-1",
		"a/2-1":     "the work is already accepted",
		"c/2-1":     "there is no finding c/2-1; open findings: b/1-1",
		"final/1-1": "there is no finding final/1-1; open findings: b/1-1",
		".final/1":  "there is no finding .final/1; open findings: b/1-1",
	} {
		if _, err := waive(root, id, "x\n"); !errors.Is(err, ErrNotWaivable) || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v", id, err)
		}
	}
	at := filepath.Join(root, ".draoi/goals/g/tasks/b/state.json")
	before := read(t, at)
	out := mustWaive(t, root, "b/1-1")
	wantAll(t, out, "Finding b/1-1 of goal g, task b: wrong-result\n", "Finding b/1-1 is waived.\n", "Next: run \"draoi run g\"\n")
	wantAll(t, status(t, root), "Waived findings:\n  b/1-1: wrong-result in b/done\n    the reason a person gave: \"it is right\"\n")
	if _, err := waive(root, "b/1-1", "x\n"); err == nil || !strings.Contains(err.Error(), "finding b/1-1 is already waived") {
		t.Errorf("err = %v", err)
	}
	write(t, at, before) // as if it was killed between the two files
	c = &squad{}
	outcome, _, err = runLarge(t, context.Background(), root, t.TempDir(), c)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b")
	if len(c.prompts) != 1 || c.starts("final review") != 1 {
		t.Errorf("prompts: %v", c.prompts)
	}
	wantAll(t, report(t, root), "- finding b/1-1: blocking, wrong-result, waived\n")
}

// Only a damaged file says that the last checks blocked a goal which lacks work of a task.
func TestFinal_BlockedWithNothingJoined(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": afterA}, "attempts: 1\n", nil)
	changes(t, root, store.Final, func(st *store.TaskState) { st.Status, st.Reason = store.Blocked, "forged" })
	outcome, _, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{"a": {"true"}}})
	endsAs(t, outcome, Blocked, err)
	sound(t, root)
	wantAll(t, report(t, root), "change the task or its tests", "## The goal as a whole\nnot started\n")
	lacks(t, report(t, root), "forged", "add a task that repairs it")
	lacks(t, status(t, root), "last checks", "final: blocked")
}

// The log of a task's own attempt stays that of the commit it joined with.
func TestFinal_LogsOfTaskChecks(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": "", "b": afterA}, "", func(root string) {
		withProof(t)(root)
		write(t, filepath.Join(root, "a_test.sh"), "echo there: */done all*\n"+proofOf("a"))
	})
	outcome, _, err := runLarge(t, context.Background(), root, dir, ab(nil))
	endsAs(t, outcome, Accepted, err)
	own := filepath.Join(opened(root).AttemptDir("a", 1), "check.log")
	logOf := func(section, title string) string {
		t.Helper()
		_, after, _ := strings.Cut(report(t, root), "\n## "+section+"\n")
		after, _, _ = strings.Cut(after, "\n## ")
		_, after, _ = strings.Cut(after, "- "+title+": passed\n")
		_, after, _ = strings.Cut(after, "  log: ")
		path, _, ok := strings.Cut(after, "\n")
		if !ok {
			t.Fatalf("no log of %q in %q", title, section)
		}
		return path
	}
	want := func(path, what string) {
		t.Helper()
		if got := read(t, path); got != "there: "+what+"\n" {
			t.Errorf("%s: %s", path, got)
		}
	}
	if path := logOf("Task a", "task check"); path != own {
		t.Errorf("the report has %s", path)
	}
	want(own, "a/done all*")
	want(logOf("The goal as a whole", "check of task a"), "a/done b/done all_test.sh")

	again(t, root, Accepted)
	want(own, "a/done all*")
	want(logOf("Task a", "check of task a"), "a/done b/done all_test.sh")
	lacks(t, git(t, root, "status", "--porcelain", "--untracked-files=all"), ".log")
}
