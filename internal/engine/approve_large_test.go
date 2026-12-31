package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

func proofOf(task string) string {
	return "test -f " + task + "/done || { echo " + task + " is missing; exit 1; }\n"
}

// addTask gives goal "g" a task that owns the folder of its name and is done once a file
// done is there. lines go into its TASK.md.
func addTask(t *testing.T, root, task, lines string) {
	t.Helper()
	write(t, filepath.Join(root, taskFile("g", task)), "---\ncheck: sh "+task+"_test.sh\nexpect_failure: "+task+" is missing\nproof:\n  - "+task+"_test.sh\nowns:\n  - "+task+"/\n"+lines+"---\nMake "+task+".\n")
	write(t, filepath.Join(root, task+"_test.sh"), proofOf(task))
}

func dropTask(t *testing.T, root, task string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Dir(filepath.Join(root, taskFile("g", task)))); err != nil {
		t.Fatal(err)
	}
}

// largeRepo is newRepo with these tasks, by name, in place of its own.
func largeRepo(t *testing.T, tasks map[string]string) (root, marker string) {
	t.Helper()
	root, marker = newRepo(t)
	dropTask(t, root, "t")
	if err := os.Remove(filepath.Join(root, "proof_test.sh")); err != nil {
		t.Fatal(err)
	}
	for task, lines := range tasks {
		addTask(t, root, task, lines)
	}
	return root, marker
}

const afterA = "depends_on:\n  - a\n"

// joins puts work and proof of a task on the goal branch, and saves what a run would.
func joins(t *testing.T, root, task string, attempt int) store.TaskState {
	t.Helper()
	proof := read(t, filepath.Join(root, task+"_test.sh"))
	commitOnBranch(t, root, func(dir string) {
		write(t, filepath.Join(dir, task, "done"), "")
		write(t, filepath.Join(dir, task+"_test.sh"), proof)
	})
	s, at := opened(root), tip(t, root)
	st := store.TaskState{Status: store.Accepted, Attempt: attempt, ElapsedSec: 9, CostUSD: 1, CostKnown: true}
	joined, err := s.LoadJoined()
	joined.List = append(joined.List, store.Join{Task: task, Attempt: attempt, Commit: at})
	rec, rerr := s.LoadRecord()
	rec.Tip = at
	err = errors.Join(err, rerr, s.SaveRecord(rec), s.SaveJoined(joined), s.SaveTask(task, st),
		s.SaveEvidence(task, attempt, store.Evidence{Command: "sh " + task + "_test.sh", Commit: at, ContractHash: "h", Kind: "task"}))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func onBranch(t *testing.T, root string) []string {
	t.Helper()
	return strings.Split(git(t, root, "ls-tree", "-r", "--name-only", goalBranch), "\n")
}

// hashAt is the hash of g, or of a view of it, at a commit.
func hashAt(t *testing.T, root, commit string, g contract.Goal) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "at")
	git(t, root, "worktree", "add", "-q", "--detach", dir, commit)
	defer git(t, root, "worktree", "remove", "--force", dir)
	hash, err := contract.Hash(dir, g)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

// joinedAs requires what is saved about the goal's joined tasks to fit the approval.
func joinedAs(t *testing.T, root string, want ...store.Join) {
	t.Helper()
	s := opened(root)
	g, _, err := contract.Load(root, "g")
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	if a.BaseCommit != tip(t, root) || recordedTip(t, root) != a.BaseCommit {
		t.Errorf("approved %s, recorded %s, the branch is at %s", a.BaseCommit, recordedTip(t, root), tip(t, root))
	}
	if a.Hash != hashAt(t, root, "refs/draoi/g/_approved", g) {
		t.Error("the ref does not hold the approved files")
	}
	var ids []string
	for i := range want {
		want[i].Commit = a.BaseCommit
		ids = append(ids, want[i].Task)
	}
	joined, err := s.LoadJoined()
	if err != nil || !slices.Equal(joined.List, want) || joined.Next != nil {
		t.Errorf("joined %+v, %v; want %+v", joined, err, want)
	}
	view := g.View(ids, false)
	hash := hashAt(t, root, a.BaseCommit, view)
	for _, one := range want {
		if ev, err := s.LoadEvidence(one.Task, one.Attempt); err != nil || ev.Kind != "task" || !ev.Proves(a.BaseCommit, hash) {
			t.Errorf("evidence of %s: %+v, %v", one.Task, ev, err)
		}
	}
	files := onBranch(t, root)
	for _, p := range g.ProofFiles() {
		is := slices.Contains(files, p) && git(t, root, "show", goalBranch+":"+p) == strings.TrimSpace(read(t, filepath.Join(root, p)))
		if is != slices.Contains(view.ProofFiles(), p) {
			t.Errorf("%s is on the branch as approved: %v", p, is)
		}
	}
}

func TestApproveLarge_Shows(t *testing.T) {
	t.Parallel()
	root, marker := largeRepo(t, map[string]string{
		"a": "covers:\n  - R1\n", "b": "", "d": "depends_on:\n  - b\n  - a\n",
		"c": afterA + "uses:\n  - emulator\n  - port\ncovers:\n  - R2\n",
	})
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"setup":"touch `+marker+`","risky":["c/pay/"]}`)
	write(t, filepath.Join(root, goalPath), "---\ncheck: test -d a\nparallel: 2\nreview: off\nproof:\n  - goal_test.sh\nrequirements:\n  - R1: One\x1b[2K\n  - R2: Two\n---\nAll.\n")
	write(t, filepath.Join(root, "goal_test.sh"), "echo whole\n")
	write(t, filepath.Join(root, missesPath("g", "b")), `{"misses":["b can be a folder"]}`)
	before := snapshot(t, root)
	out, err := approve(root, "n\n")
	if !errors.Is(err, ErrDeclined) {
		t.Fatal(err)
	}
	t.Log(out)
	wantAll(t, out, "Goal g, 4 tasks, on top of commit ", "\n--- a_test.sh\n", "\n--- goal_test.sh\n  | echo whole\n", "\n--- "+taskFile("g", "d")+"\n",
		"  goal check, after all tasks pass: test -d a\n",
		"\nTask a\n  check, now and after every attempt: sh a_test.sh\n  owns: a/\n  covers:\n    \"R1: One\\x1b[2K\"\n",
		"\nTask c\n  check, now and after every attempt: sh c_test.sh\n  waits for: a\n  uses: emulator, port\n  owns: c/\n  RISKY: owns risky paths: c/pay/\n  covers:\n    R2: Two\n",
		"\nTask d\n  check, now and after every attempt: sh d_test.sh\n  waits for: b, a\n",
		"Order of the work: first: a, b; after a: c; after a, b: d\nAt most 2 tasks at the same time (parallel). They share the goal's time and money.\n",
		"\nWhile a task waits for others, its check may fail for any reason. When it starts, its check has to do what its TASK.md says.\n",
		"attempts 3 for each task", "WARNING: review is off", "b can be a folder",
	)
	for _, file := range []string{"a_test.sh", "goal_test.sh", taskFile("g", "c"), goalPath} {
		if n := strings.Count(out, "\n--- "+file+"\n"); n != 1 {
			t.Errorf("%s is shown %d times", file, n)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Error("raw control characters")
	}
	notRun(t, marker)
	unchanged(t, root, before)
}

func TestApproveLarge_Declined(t *testing.T) {
	t.Parallel()
	root, marker := largeRepo(t, map[string]string{"a": "", "b": afterA})
	mustApprove(t, root)
	joins(t, root, "a", 2)
	edit(t, "b_test.sh", "missing", "missing!")(root)
	os.Remove(marker)
	before := snapshot(t, root)
	if _, err := approve(root, "n\n"); !errors.Is(err, ErrDeclined) {
		t.Error(err)
	}
	notRun(t, marker)
	unchanged(t, root, before)
}

func TestApproveLarge_Baselines(t *testing.T) {
	t.Parallel()
	const pass = "baseline: pass\n"
	for name, c := range map[string]struct {
		lines, proofs map[string]string
		want          []string // problems; none is an approval
		says          []string
	}{
		"as expected": {map[string]string{"a": "", "b": afterA}, nil, nil,
			[]string{"\nBaseline of task a: fails, as expected\n", "\nBaseline of task b: fails, as expected\n"}},
		"another reason, and one passes": {map[string]string{"a": "", "b": "", "c": ""},
			map[string]string{"a": "echo boom; exit 7\n", "c": "echo fine\n"},
			[]string{`task a: baseline: expected "sh a_test.sh" to fail with "a is missing" in its output, but it fails for a different reason (exit code 7)`,
				`task c: baseline: expected "sh c_test.sh" to fail with "c is missing" in its output, but it already passes before any work`},
			[]string{"\nBaseline of task a: not as expected. Its output:\n  | boom\n", "\nBaseline of task b: fails, as expected\n", "  | fine\n"}},
		"another reason, but it waits": {map[string]string{"a": "", "b": afterA}, map[string]string{"b": "exit 7\n"}, nil,
			[]string{"\nBaseline of task b: failed with exit code 7. It waits for other tasks, so TASK.md counts when it starts\n"}},
		"waits and passes": {map[string]string{"a": "", "b": afterA}, map[string]string{"b": "true\n"}, []string{"task b: ", "already passes before any work"}, nil},
		"meant to pass":    {map[string]string{"a": pass, "b": pass}, map[string]string{"a": "true\n"}, []string{"task b: ", "to pass (baseline: pass), but it failed with exit code 1"}, nil},
		"meant to pass, but it waits": {map[string]string{"a": "", "b": afterA + pass, "c": afterA + pass}, map[string]string{"b": "true\n"}, nil,
			[]string{"\nBaseline of task b: passes, as expected\n", "\nBaseline of task c: failed with exit code 1. "}},
		// A proof is only there for its own task.
		"apart": {map[string]string{"a": "", "b": ""}, map[string]string{"a": "test ! -e b_test.sh || exit 7\n" + proofOf("a"), "b": "test ! -e a_test.sh || exit 7\n" + proofOf("b")}, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := largeRepo(t, c.lines)
			for task, body := range c.proofs {
				write(t, filepath.Join(root, task+"_test.sh"), body)
			}
			before := snapshot(t, root)
			out, err := approve(root, "y\n")
			wantAll(t, out, c.says...)
			if c.want == nil {
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				joinedAs(t, root)
				for task := range c.lines {
					if st, err := opened(root).LoadTask(task); err != nil || st != (store.TaskState{Status: store.Pending}) {
						t.Errorf("state of %s = %+v, %v", task, st, err)
					}
					if _, err := os.Stat(opened(root).BaselineLog(task)); err != nil {
						t.Error(err)
					}
				}
				return
			}
			wantError(t, err, c.want...)
			if !errors.Is(err, ErrNeedsApproval) {
				t.Errorf("err = %v", err)
			}
			unchanged(t, root, before)
		})
	}
	t.Run("environment", func(t *testing.T) {
		t.Parallel()
		root, _ := largeRepo(t, map[string]string{"a": "", "b": ""})
		write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"setup":"echo broke; exit 3"}`)
		before := snapshot(t, root)
		out, err := approve(root, "y\n")
		if !errors.Is(err, gate.ErrEnvironment) || strings.Count(out, "| broke") != 1 {
			t.Errorf("%v\n%s", err, out)
		}
		unchanged(t, root, before)
	})
	t.Run("environment, after a problem", func(t *testing.T) {
		t.Parallel()
		root, _ := largeRepo(t, map[string]string{"a": "", "b": ""})
		write(t, filepath.Join(root, "a_test.sh"), "exit 7\n")
		write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"setup":"test ! -e b_test.sh || exit 3"}`)
		_, err := approve(root, "y\n")
		wantError(t, err, "task a: baseline: ", "different reason (exit code 7)", "task b: ", "failed with exit code 3")
		if !errors.Is(err, gate.ErrEnvironment) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestApproveLarge_ProofStaysOut(t *testing.T) {
	t.Parallel()
	root, _ := largeRepo(t, map[string]string{"a": "", "b": afterA})
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\nreview: off\nproof:\n  - goal_test.sh\n---\nAll.\n")
	write(t, filepath.Join(root, "goal_test.sh"), "true\n")
	if err := os.Chmod(filepath.Join(root, "b_test.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A person can have committed it already.
	git(t, root, "add", "b_test.sh")
	git(t, root, "commit", "-qm", "test first")
	out := mustApprove(t, root)
	wantAll(t, out, "\nTests that leave the goal branch until the work they are for is accepted:\n  b_test.sh\nIf other tests need one of these files, change it without committing it.")
	joinedAs(t, root)
	if got, want := onBranch(t, root), []string{".draoi/.gitignore", ".draoi/config.json", goalPath, taskFile("g", "a"), taskFile("g", "b"), "base.txt"}; !slices.Equal(got, want) {
		t.Errorf("the branch holds %q", got)
	}
	if got := git(t, root, "ls-tree", "refs/draoi/g/_approved", "b_test.sh"); !strings.HasPrefix(got, "100755 ") {
		t.Errorf("executable bit lost: %s", got)
	}
}

// The tests of a are added to a file that the tests of b need too.
func TestApproveLarge_OlderProof(t *testing.T) {
	t.Parallel()
	const (
		helper = "helper() { echo help; }\n"
		stays  = "  a_test.sh: the version shown above comes in with the accepted work of a\n"
		off    = "until the work they are for is accepted:\n  a_test.sh\n"
	)
	setup := func(t *testing.T, tasks ...string) string {
		t.Helper()
		root, _ := largeRepo(t, nil)
		write(t, filepath.Join(root, "a_test.sh"), helper)
		git(t, root, "add", "a_test.sh")
		git(t, root, "commit", "-qm", "a helper")
		for _, task := range tasks {
			addTask(t, root, task, "")
		}
		write(t, filepath.Join(root, "a_test.sh"), helper+proofOf("a"))
		return root
	}
	addB := func(t *testing.T, root string) {
		t.Helper()
		addTask(t, root, "b", "")
		write(t, filepath.Join(root, "b_test.sh"), ". ./a_test.sh\ntest \"$(helper)\" = help || exit 9\n"+proofOf("b"))
	}
	// has requires the branch to have a_test.sh with body, or not at all.
	has := func(t *testing.T, root, body string) {
		t.Helper()
		joinedAs(t, root)
		if !slices.Contains(onBranch(t, root), "a_test.sh") {
			if body != "" {
				t.Error("a_test.sh is not on the branch")
			}
		} else if got := git(t, root, "show", goalBranch+":a_test.sh"); got != strings.TrimSpace(body) {
			t.Errorf("the branch has %q, want %q", got, body)
		}
	}
	t.Run("not committed", func(t *testing.T) {
		t.Parallel()
		root := setup(t, "a")
		addB(t, root)
		for range 2 {
			out := mustApprove(t, root)
			wantAll(t, out, stays, "Baseline of task a: fails, as expected", "Baseline of task b: fails, as expected")
			if strings.Contains(out, off) || strings.Contains(out, "Your own branch does not") {
				t.Error(out)
			}
			has(t, root, helper)
		}
		// Work on the older version is out of scope too.
		g := mustLoad(t, root)
		if err := gate.Scope([]string{"a_test.sh"}, g, g.Tasks[1], contract.Config{}); err == nil {
			t.Error("a task may change the older version")
		}
		// Only a commit with the approved version counts as accepted.
		s := opened(root)
		if err := errors.Join(s.SaveTask("a", store.TaskState{Status: store.Accepted, Attempt: 1}),
			s.SaveEvidence("a", 1, store.Evidence{Commit: tip(t, root), ContractHash: "h", Kind: "task"})); err != nil {
			t.Fatal(err)
		}
		wantAll(t, mustApprove(t, root), "open again, as TASK.md or its tests changed or its evidence is gone: a\n")
		has(t, root, helper)
	})
	t.Run("committed first", func(t *testing.T) {
		t.Parallel()
		root := setup(t, "a", "c")
		git(t, root, "commit", "-qam", "test first")
		out := mustApprove(t, root)
		wantAll(t, out, off+"If other tests need one of these files, change it without committing it. The goal branch then keeps the version from before.\n")
		has(t, root, "")
	})
	t.Run("of the goal", func(t *testing.T) {
		t.Parallel()
		root := setup(t, "b", "c")
		edit(t, goalPath, "review: off\n", "review: off\nproof:\n  - a_test.sh\n")(root)
		wantAll(t, mustApprove(t, root), "  a_test.sh: the version shown above comes in once all tasks are done\n")
		has(t, root, helper)
	})
	// The approval of one task put its failing test on the branch.
	for name, change := range map[string]func(t *testing.T, root string){
		"grown, edited":     func(t *testing.T, root string) { edit(t, "a_test.sh", "exit 1", "exit 2")(root) },
		"grown, not edited": func(*testing.T, string) {},
		"grown, approved twice": func(t *testing.T, root string) {
			edit(t, "a_test.sh", "exit 1", "exit 2")(root)
			mustApprove(t, root)
			edit(t, "a_test.sh", "exit 2", "exit 3")(root)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := setup(t, "a")
			left := git(t, root, "rev-parse", "HEAD")
			mustApprove(t, root)
			change(t, root)
			addB(t, root)
			wantAll(t, mustApprove(t, root), "in an older version for now, that of commit "+left+":\n"+stays, "Baseline of task b: fails, as expected")
			has(t, root, helper)
		})
	}
	// The failing test of a task that is gone would fail the goal's check for good.
	t.Run("split into others", func(t *testing.T) {
		t.Parallel()
		root := setup(t, "a")
		edit(t, taskFile("g", "a"), "  - a_test.sh\n", "  - a_test.sh\n  - new_test.sh\n")(root)
		write(t, filepath.Join(root, "new_test.sh"), "exit 1\n")
		left := git(t, root, "rev-parse", "HEAD")
		mustApprove(t, root)
		dropTask(t, root, "a")
		addTask(t, root, "b", "")
		addTask(t, root, "c", "")
		out := mustApprove(t, root)
		wantAll(t, out, "\nTests of the earlier approval that no task lists now, and that fail without its work:\n  a_test.sh: goes back to the version of commit "+left+"\n  new_test.sh: is taken off the goal branch\n")
		if strings.Contains(out, "WARNING") {
			t.Error(out)
		}
		has(t, root, helper)
		if slices.Contains(onBranch(t, root), "new_test.sh") {
			t.Error("new_test.sh is still on the branch")
		}
	})
	for name, c := range map[string]struct{ change, want string }{
		"and changed":     {"echo '# more' >> new_test.sh", ", and is not as approved there now"},
		"and gone":        {"rm new_test.sh && ln -s a_test.sh new_test.sh", ", and is not as approved there now"},
		"and no approval": {"", ", and no approval is left to compare it with"},
	} {
		t.Run("split into others, "+name, func(t *testing.T) {
			t.Parallel()
			root := setup(t, "a")
			edit(t, taskFile("g", "a"), "  - a_test.sh\n", "  - a_test.sh\n  - new_test.sh\n")(root)
			write(t, filepath.Join(root, "new_test.sh"), "exit 1\n")
			left := git(t, root, "rev-parse", "HEAD")
			mustApprove(t, root)
			first := c.want
			if c.change == "" {
				if err := opened(root).RemoveApproval(); err != nil {
					t.Fatal(err)
				}
			} else {
				first = ""
				commitOnBranch(t, root, func(dir string) { shellOut(t, dir, c.change) })
			}
			dropTask(t, root, "a")
			addTask(t, root, "b", "")
			addTask(t, root, "c", "")
			out, _ := approve(root, "n\n")
			wantAll(t, out, "\n  a_test.sh: goes back to the version of commit "+left+first+"\n  new_test.sh: is taken off the goal branch"+c.want+"\n")
		})
	}
	t.Run("a link", func(t *testing.T) {
		t.Parallel()
		root := setup(t, "a", "c")
		outside := filepath.Join(t.TempDir(), "outside")
		write(t, outside, "outside\n")
		body := read(t, filepath.Join(root, "a_test.sh"))
		shellOut(t, root, "ln -sf '"+outside+"' a_test.sh && git add a_test.sh && git commit -qm link && rm a_test.sh")
		write(t, filepath.Join(root, "a_test.sh"), body)
		wantAll(t, mustApprove(t, root), off)
		has(t, root, "")
		if read(t, outside) != "outside\n" {
			t.Error("wrote through the link")
		}
	})
	t.Run("grown, and there was none", func(t *testing.T) {
		t.Parallel()
		root, _ := largeRepo(t, map[string]string{"a": ""})
		mustApprove(t, root)
		edit(t, "a_test.sh", "exit 1", "exit 2")(root)
		addTask(t, root, "b", "")
		out := mustApprove(t, root)
		wantAll(t, out, off)
		if strings.Contains(out, "without committing it") {
			t.Error(out)
		}
		has(t, root, "")
	})
	t.Run("grown from accepted work", func(t *testing.T) {
		t.Parallel()
		root := setup(t, "a")
		mustApprove(t, root)
		joins(t, root, "a", 1)
		old := git(t, root, "show", goalBranch+":a_test.sh")
		write(t, filepath.Join(root, "a_test.sh"), helper+"test -f a/more || { echo a is missing; exit 1; }\n")
		addB(t, root)
		wantAll(t, mustApprove(t, root), stays, "Your own branch does not have the older one:\n  | helper()")
		has(t, root, old)
	})
}

func TestApproveLarge_KeepsAccepted(t *testing.T) {
	t.Parallel()
	three := map[string]string{"a": "", "b": "", "c": afterA}
	// ready has a and b accepted, b first, and c blocked after four attempts.
	ready := func(t *testing.T) (root string, a, b store.TaskState) {
		t.Helper()
		root, _ = largeRepo(t, three)
		mustApprove(t, root)
		b, a = joins(t, root, "b", 3), joins(t, root, "a", 2)
		if err := errors.Join(opened(root).SaveTask("c", store.TaskState{Status: store.Blocked, Attempt: 4, Counted: 3, ElapsedSec: 5}),
			opened(root).SaveTask(store.Final, store.TaskState{Status: store.Blocked, Attempt: 2, ElapsedSec: 50, CostUSD: 3, CostKnown: true})); err != nil {
			t.Fatal(err)
		}
		return root, a, b
	}
	states := func(t *testing.T, root string, want map[string]store.TaskState) {
		t.Helper()
		for task, want := range want {
			if st, err := opened(root).LoadTask(task); err != nil || st != want {
				t.Errorf("state of %s = %+v, %v; want %+v", task, st, err, want)
			}
		}
	}
	again := func(n int) store.TaskState { return store.TaskState{Status: store.Pending, Attempt: n} }

	t.Run("goal, config and an open task changed", func(t *testing.T) {
		t.Parallel()
		root, a, b := ready(t)
		edit(t, goalPath, "The goal.", "The goal, better.")(root)
		edit(t, goalPath, "review: off\n", "")(root) // so the reviews count
		edit(t, ".draoi/config.json", `"agent"`, `"risky":[],"agent"`)(root)
		edit(t, "c_test.sh", "missing", "missing!")(root)
		s := opened(root)
		reviewed := store.Reviews{List: []store.Review{{Attempt: 3, ContractHash: "h", By: "second", Done: true}}}
		ev, err := s.LoadEvidence("b", 3)
		if err != nil {
			t.Fatal(err)
		}
		reviewed.List[0].Commit = ev.Commit
		if err := s.SaveReviews("b", reviewed); err != nil {
			t.Fatal(err)
		}
		// The person's own branch went on: approving builds on the goal branch all the same.
		on := tip(t, root)
		write(t, filepath.Join(root, "base.txt"), "later\n")
		git(t, root, "commit", "-qam", "later")
		out := mustApprove(t, root)
		t.Log(out)
		wantAll(t, out, "\nAccepted already, and stays so if its check passes on the new commit: b, a\n", "accepted without a review on record: a\n",
			"\nA yes starts these tasks over from the goal branch: c (4 attempts so far)\n",
			"\nAccepted task a: its check still passes\n", "\nBaseline of task c: fails, as expected\n", "stay accepted: b, a\n")
		text := held(t, out)
		wantAll(t, text, "Files it changes that the tasks own:\n  added: a/done\n  added: b/done\n")
		wantAll(t, text, "HEAD has moved on since")
		if git(t, root, "rev-parse", goalBranch+"^") != on || git(t, root, "show", goalBranch+":base.txt") != "base" {
			t.Error("the approval is not on the accepted work")
		}
		if strings.Contains(text, "WARNING") || strings.Contains(text, "_test.sh") {
			t.Errorf("about the branch:\n%s", text)
		}
		joinedAs(t, root, store.Join{Task: "b", Attempt: 3}, store.Join{Task: "a", Attempt: 2})
		states(t, root, map[string]store.TaskState{"a": a, "b": b, "c": again(4), store.Final: again(2)})
		for task, by := range map[string]string{"a": "the person who approved", "b": "second"} {
			rs, err := s.LoadReviews(task)
			if i := settled(rs, tip(t, root)); err != nil || i < 0 || rs.List[i].By != by || rs.List[i].ContractHash != hashAt(t, root, tip(t, root), mustLoad(t, root).View([]string{"a", "b"}, false)) {
				t.Errorf("reviews of %s: %+v, %v", task, rs, err)
			}
		}
		// And once more, from what that left.
		mustApprove(t, root)
		joinedAs(t, root, store.Join{Task: "b", Attempt: 3}, store.Join{Task: "a", Attempt: 2})
	})
	t.Run("a stopped join", func(t *testing.T) {
		t.Parallel()
		root, _, b := ready(t)
		s := opened(root)
		joined, err := s.LoadJoined()
		if err != nil {
			t.Fatal(err)
		}
		joined.Next, joined.List = &joined.List[1], joined.List[:1]
		if err := errors.Join(s.SaveJoined(joined), s.SaveTask("a", store.TaskState{Status: store.Verifying, Attempt: 2})); err != nil {
			t.Fatal(err)
		}
		mustApprove(t, root)
		joinedAs(t, root, store.Join{Task: "b", Attempt: 3}, store.Join{Task: "a", Attempt: 2})
		states(t, root, map[string]store.TaskState{"a": {Status: store.Accepted, Attempt: 2}, "b": b})

		// One that did not get to the branch counts for nothing.
		joined.Next.Commit = git(t, root, "commit-tree", goalBranch+"^{tree}", "-p", goalBranch, "-m", "x")
		if err := errors.Join(s.SaveJoined(store.Joined{Next: joined.Next}), s.SaveTask("a", again(2)), s.SaveTask("b", again(3))); err != nil {
			t.Fatal(err)
		}
		_, err = approve(root, "y\n")
		wantError(t, err, "task a: ", "task b: ", "already passes", "may already hold finished work")
	})
	// The branch can have gone on from there before anything took the join into the list.
	for name, goOn := range map[string]func(t *testing.T, root string){
		"a stopped join, and a commit by hand": func(t *testing.T, root string) {
			commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "a/more"), "") })
		},
		"a stopped join, and a stopped approval": func(t *testing.T, root string) {
			edit(t, goalPath, "The goal.", "The goal, better.")(root)
			dir := filepath.Join(root, ".draoi/goals/g")
			saved := filepath.Join(t.TempDir(), "g")
			shellOut(t, root, "cp -R '"+dir+"' '"+saved+"'")
			mustApprove(t, root)
			shellOut(t, root, "rm -r '"+dir+"' && cp -R '"+saved+"' '"+dir+"' && rm '"+dir+"/approval.json'")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _, _ := ready(t)
			s := opened(root)
			joined, err := s.LoadJoined()
			if err != nil {
				t.Fatal(err)
			}
			joined.Next, joined.List = &joined.List[1], joined.List[:1]
			if err := errors.Join(s.SaveJoined(joined), s.SaveTask("a", store.TaskState{Status: store.Verifying, Attempt: 2})); err != nil {
				t.Fatal(err)
			}
			goOn(t, root)
			mustApprove(t, root)
			joinedAs(t, root, store.Join{Task: "b", Attempt: 3}, store.Join{Task: "a", Attempt: 2})
		})
	}
	// Once the branch has moved, all that is saved is of the new approval.
	t.Run("saving fails", func(t *testing.T) {
		t.Parallel()
		root, a, b := ready(t)
		edit(t, goalPath, "review: off\n", "")(root)
		s := opened(root)
		for task, n := range map[string]int{"a": 2, "b": 3} {
			ev, err := s.LoadEvidence(task, n)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SaveReviews(task, store.Reviews{List: []store.Review{{Attempt: n, Commit: ev.Commit, ContractHash: "h", By: "second", Done: true}}}); err != nil {
				t.Fatal(err)
			}
		}
		log := s.BaselineLog("c")
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(log, "x"), "")
		_, err := approve(root, "y\n")
		wantError(t, err, "baseline.log")
		notApproved(t, root)
		at := tip(t, root)
		joined, err := s.LoadJoined()
		if want := []store.Join{{Task: "b", Attempt: 3, Commit: at}, {Task: "a", Attempt: 2, Commit: at}}; err != nil || !slices.Equal(joined.List, want) {
			t.Errorf("joined %+v, %v; want %+v", joined, err, want)
		}
		if got := git(t, root, "rev-parse", "refs/draoi/g/_approved^"); got != git(t, root, "rev-parse", at+"^") {
			t.Error("the ref is not of the approval that moved the branch")
		}
		states(t, root, map[string]store.TaskState{"a": a, "b": b, "c": again(4), store.Final: again(2)})
		for task, n := range map[string]int{"a": 2, "b": 3} {
			ev, err := s.LoadEvidence(task, n)
			rs, rerr := s.LoadReviews(task)
			if err != nil || rerr != nil || ev.Commit != at || settled(rs, at) < 0 {
				t.Errorf("%s: evidence %+v, reviews %+v, %v, %v; the branch is at %s", task, ev, rs, err, rerr, at)
			}
		}
		if err := os.RemoveAll(log); err != nil {
			t.Fatal(err)
		}
		if out := mustApprove(t, root); strings.Contains(out, "without a review on record") {
			t.Error(out)
		}
	})
	t.Run("a check fails", func(t *testing.T) {
		t.Parallel()
		root, _, _ := ready(t)
		commitOnBranch(t, root, func(dir string) { os.Remove(filepath.Join(dir, "a/done")) })
		before := snapshot(t, root)
		out, err := approve(root, "y\n")
		wantError(t, err, "task a: its accepted work does not pass its check any more: the check failed with exit code 1", "If a tool or this computer is why, repair that and approve again", "change "+taskFile("g", "a")+" or its tests")
		if strings.Contains(err.Error(), "task b") || !errors.Is(err, ErrNeedsApproval) {
			t.Error(err)
		}
		wantAll(t, out, "\nAccepted task a: failed with exit code 1. Its output:\n  | a is missing\n")
		unchanged(t, root, before)
	})
	for file, from := range map[string]string{"a_test.sh": "exit 1; }", taskFile("g", "a"): "Make a."} {
		t.Run("changed "+file, func(t *testing.T) {
			t.Parallel()
			root, _, b := ready(t)
			edit(t, file, from, from+" # now")(root)
			before := snapshot(t, root)
			out, err := approve(root, "y\n")
			wantError(t, err, "task a: ", "already passes", "may already hold finished work")
			wantAll(t, out, "\nAccepted before, but open again, as TASK.md or its tests changed or its evidence is gone: a\n")
			// The old test passes with the old work, so it stays if it is not the new one.
			if older := "  a_test.sh: the version shown above comes in with the accepted work of a\n  Your own branch does not have the older one:\n  | test -f a/done"; strings.Contains(out, older) != (file == "a_test.sh") {
				t.Error(out)
			}
			unchanged(t, root, before)

			// A test that the old work does not pass.
			write(t, filepath.Join(root, "a_test.sh"), "test -f a/more || { echo a is missing; exit 1; }\n")
			for range 2 { // the second finds a open, and the old test there still
				mustApprove(t, root)
				if got := git(t, root, "show", goalBranch+":a_test.sh"); got+"\n" != proofOf("a") {
					t.Errorf("the branch has %q", got)
				}
				joinedAs(t, root, store.Join{Task: "b", Attempt: 3})
				states(t, root, map[string]store.TaskState{"a": again(2), "b": b, "c": again(4)})
			}
		})
	}
	t.Run("the branch is gone", func(t *testing.T) {
		t.Parallel()
		root, _, _ := ready(t)
		git(t, root, "branch", "-D", "draoi/g")
		mustApprove(t, root)
		joinedAs(t, root)
		states(t, root, map[string]store.TaskState{"a": again(2), "b": again(3), "c": again(4)})
	})
	t.Run("only one is left", func(t *testing.T) {
		t.Parallel()
		root, _ := largeRepo(t, map[string]string{"a": "", "b": ""})
		mustApprove(t, root)
		a := joins(t, root, "a", 2)
		dropTask(t, root, "b")
		mustApprove(t, root)
		states(t, root, map[string]store.TaskState{"a": a})
		mustRun(t, root, Accepted, 0)
		if j, err := opened(root).LoadJoined(); err != nil || j.List != nil {
			t.Errorf("joined %+v, %v", j, err)
		}
	})
}

func mustLoad(t *testing.T, root string) contract.Goal {
	t.Helper()
	g, _, err := contract.Load(root, "g")
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// The tests of a, b and c are the person's own, and committed. The approval took them off the
// goal branch. Once no task lists that of b, a merge must not delete it.
func TestApproveLarge_PutsTestBack(t *testing.T) {
	t.Parallel()
	const says = "\nTests of yours that an earlier approval took off the goal branch, and that no task lists now. They go back on it, or a merge would delete them:\n"
	setup := func(t *testing.T, tasks ...string) (root, left string) {
		t.Helper()
		root, _ = largeRepo(t, nil)
		for _, task := range tasks {
			addTask(t, root, task, "")
			git(t, root, "add", task+"_test.sh")
		}
		git(t, root, "commit", "-qm", "tests first")
		mustApprove(t, root)
		if slices.Contains(onBranch(t, root), "b_test.sh") {
			t.Fatal("the test of b is on the branch")
		}
		return root, git(t, root, "rev-parse", "HEAD")
	}
	// merged requires a merge of the goal branch to leave b_test.sh as the person has it.
	merged := func(t *testing.T, root string) {
		t.Helper()
		was := git(t, root, "show", "HEAD:b_test.sh")
		dir := filepath.Join(t.TempDir(), "at")
		git(t, root, "worktree", "add", "-q", "--detach", dir, "HEAD")
		shellOut(t, dir, "git -c user.name=T -c user.email=t@example.com merge -q -m merge draoi/g")
		if got := strings.TrimSpace(read(t, filepath.Join(dir, "b_test.sh"))); got != was {
			t.Errorf("the merge leaves %q, want %q", got, was)
		}
	}
	back := func(t *testing.T, root, left, note string) {
		t.Helper()
		out := mustApprove(t, root)
		wantAll(t, out, says+"  b_test.sh: the version of commit "+left+note+"\n")
		lacks(t, out, "WARNING")
		if git(t, root, "show", goalBranch+":b_test.sh")+"\n" != proofOf("b") {
			t.Error("the branch has another version")
		}
		merged(t, root)
	}
	silent := func(t *testing.T, root string) {
		t.Helper()
		lacks(t, mustApprove(t, root), "WARNING", "b_test.sh")
		merged(t, root)
	}
	t.Run("several left", func(t *testing.T) {
		t.Parallel()
		root, left := setup(t, "a", "b", "c")
		joins(t, root, "a", 1)
		dropTask(t, root, "b")
		back(t, root, left, "")
		joinedAs(t, root, store.Join{Task: "a", Attempt: 1})
		silent(t, root)
		// It is listed again, and then not.
		addTask(t, root, "b", "")
		wantAll(t, mustApprove(t, root), "until the work they are for is accepted:\n  b_test.sh\n")
		joinedAs(t, root, store.Join{Task: "a", Attempt: 1})
		dropTask(t, root, "b")
		back(t, root, left, "")
	})
	t.Run("one left", func(t *testing.T) {
		t.Parallel()
		root, left := setup(t, "a", "b")
		dropTask(t, root, "b")
		back(t, root, left, "")
		silent(t, root)
	})
	t.Run("changed since", func(t *testing.T) {
		t.Parallel()
		root, left := setup(t, "a", "b", "c")
		write(t, filepath.Join(root, "b_test.sh"), "true\n")
		git(t, root, "commit", "-qam", "another test")
		dropTask(t, root, "b")
		back(t, root, left, "")
	})
	t.Run("owned now", func(t *testing.T) {
		t.Parallel()
		root, left := setup(t, "a", "b", "c")
		dropTask(t, root, "b")
		edit(t, taskFile("g", "a"), "owns:\n", "owns:\n  - b_test.sh\n")(root)
		back(t, root, left, "")
	})
	t.Run("no approval", func(t *testing.T) {
		t.Parallel()
		root, left := setup(t, "a", "b", "c")
		if err := opened(root).RemoveApproval(); err != nil {
			t.Fatal(err)
		}
		dropTask(t, root, "b")
		back(t, root, left, ", though no approval is left to say that it was listed")
	})
	for name, change := range map[string]func(t *testing.T, root string){
		"deleted by the person too": func(t *testing.T, root string) {
			git(t, root, "rm", "-q", "b_test.sh")
			git(t, root, "commit", "-qm", "gone")
		},
		"of no task": func(t *testing.T, root string) {
			commitOnBranch(t, root, func(dir string) { os.Remove(filepath.Join(dir, "base.txt")) })
		},
		"by another ref": func(t *testing.T, root string) {
			dir := filepath.Join(t.TempDir(), "at")
			git(t, root, "worktree", "add", "-q", "--detach", dir, approvedRef("g"))
			shellOut(t, dir, "echo >> a_test.sh; git add -A; git -c user.name=T -c user.email=t@example.com commit -qm forged; git update-ref "+approvedRef("g")+" HEAD")
		},
	} {
		t.Run("not "+name, func(t *testing.T) {
			t.Parallel()
			root, _ := setup(t, "a", "b", "c")
			dropTask(t, root, "b")
			gone := "b_test.sh"
			if name == "of no task" {
				gone = "base.txt"
			}
			change(t, root)
			out := mustApprove(t, root)
			wantAll(t, held(t, out), "WARNING: ", "  removed: "+gone+"\n")
			lacks(t, out, "  "+gone+": the version of")
			if slices.Contains(onBranch(t, root), gone) {
				t.Errorf("%s is back", gone)
			}
		})
	}
}

// Its work is on the branch, and nothing would check it any more.
func TestApproveLarge_AcceptedRemoved(t *testing.T) {
	t.Parallel()
	refused := func(t *testing.T, root, task string) {
		t.Helper()
		before := snapshot(t, root)
		out, err := approve(root, "y\n")
		wantError(t, err, "task "+task+" is no longer in the goal, but branch draoi/g holds its accepted work", "git branch -D draoi/g")
		if !errors.Is(err, ErrNeedsApproval) || strings.Contains(out, "[y/N]") {
			t.Errorf("%v\n%s", err, out)
		}
		unchanged(t, root, before)
	}
	for name, rest := range map[string][]string{"several left": {"a", "c"}, "one left": {"a"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := largeRepo(t, map[string]string{"b": ""})
			for _, task := range rest {
				addTask(t, root, task, "")
			}
			mustApprove(t, root)
			joins(t, root, "b", 1)
			dropTask(t, root, "b")
			refused(t, root, "b")
			git(t, root, "branch", "-D", "draoi/g")
			mustApprove(t, root)
		})
	}
	t.Run("the only one", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, good)
		mustRun(t, root, Accepted, 1)
		dropTask(t, root, "t")
		addTask(t, root, "a", "")
		addTask(t, root, "b", "")
		refused(t, root, "t")
	})
	t.Run("not accepted", func(t *testing.T) {
		t.Parallel()
		root, _ := largeRepo(t, map[string]string{"a": "", "b": "", "c": ""})
		mustApprove(t, root)
		joins(t, root, "a", 1)
		dropTask(t, root, "b")
		wantAll(t, mustApprove(t, root), taskFile("g", "b"))
		joinedAs(t, root, store.Join{Task: "a", Attempt: 1})
	})
}

func TestApproveLarge_GrowsFromOne(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	mustRun(t, root, Accepted, 1)
	was := state(t, root)
	was.Unpriced, was.Uncosted = false, false // as for one task: the budget is new to them
	addTask(t, root, "u", "depends_on:\n  - t\n")
	mustApprove(t, root)
	joinedAs(t, root, store.Join{Task: "t", Attempt: 1})
	if st := state(t, root); st != was {
		t.Errorf("state = %+v, want %+v", st, was)
	}
	if st, err := opened(root).LoadTask("u"); err != nil || st.Status != store.Pending {
		t.Errorf("state of u = %+v, %v", st, err)
	}
	// Another goal looks at this one.
	var out strings.Builder
	w := &whole{repo: mustFind(t, root), s: opened(root).Goal("other"), g: contract.Goal{ID: "other"}, out: &terminal{out: &out}}
	w.atStart = w.others(context.Background(), nil)
	w.warnOthers(context.Background())
	if len(w.atStart) != 1 || out.Len() > 0 {
		t.Errorf("%+v\n%s", w.atStart, out.String())
	}
}

// What was shown is what is committed, whichever task it belongs to.
func TestApproveLarge_EditWhileAsking(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"b_test.sh", taskFile("g", "b"), "goal_test.sh"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			root, marker := largeRepo(t, map[string]string{"a": "", "b": ""})
			write(t, filepath.Join(root, goalPath), "---\ncheck: true\nreview: off\nproof:\n  - goal_test.sh\n---\nAll.\n")
			write(t, filepath.Join(root, "goal_test.sh"), "true\n")
			var before string
			out := &hook{fn: func() {
				write(t, filepath.Join(root, file), read(t, filepath.Join(root, file))+"\n")
				before = snapshot(t, root)
			}}
			err := Approve(context.Background(), root, "g", contract.Personal{}, strings.NewReader("y\n"), out)
			wantError(t, err, file, "changed")
			notRun(t, marker)
			unchanged(t, root, before)
		})
	}
	// Later, the commit still has what was shown.
	t.Run("in a baseline", func(t *testing.T) {
		t.Parallel()
		root, _ := largeRepo(t, map[string]string{"a": "", "b": ""})
		write(t, filepath.Join(root, "a_test.sh"), "echo true > '"+root+"/b_test.sh'\n"+proofOf("a"))
		mustApprove(t, root)
		if got := git(t, root, "show", "refs/draoi/g/_approved:b_test.sh"); got+"\n" != proofOf("b") {
			t.Errorf("approved %q", got)
		}
	})
}

func TestApproveLarge_Interrupt(t *testing.T) {
	t.Parallel()
	root, _ := largeRepo(t, map[string]string{"a": "", "b": "", "c": ""})
	edit(t, goalPath, "review: off\n", "")(root) // so that reviews are put back
	mustApprove(t, root)
	joins(t, root, "a", 2)
	s := opened(root)
	if err := errors.Join(s.SaveReviews("a", store.Reviews{List: []store.Review{{Attempt: 2, By: "second", Done: true}}}),
		s.SaveTask(store.Final, store.TaskState{Status: store.Blocked, Attempt: 3})); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, third := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "third")
	// What it writes about any task is put back.
	write(t, filepath.Join(root, "b_test.sh"), "cd '"+root+"/.draoi/goals/g' && echo x > joined.json && echo x > tasks/a/state.json && echo x > tasks/c/state.json && echo x > tasks/a/attempts/2/evidence.json && echo x > tasks/a/review.json && echo x > tasks/.final/state.json && echo x > tasks/.final/review.json && echo > '"+started+"' && sleep 60\n")
	write(t, filepath.Join(root, "c_test.sh"), "echo > '"+third+"'\n")
	before := snapshot(t, root)
	done := make(chan error, 1)
	go func() {
		done <- Approve(ctx, root, "g", contract.Personal{}, strings.NewReader("y\n"), &strings.Builder{})
	}()
	waitFor(t, started)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(third); err == nil {
		t.Error("went on after the interrupt")
	}
	unchanged(t, root, before)
}

func TestApproveLarge_ForgedApproval(t *testing.T) {
	t.Parallel()
	root, _ := largeRepo(t, map[string]string{"a": "", "b": ""})
	mustApprove(t, root)
	head := tip(t, root)
	write(t, filepath.Join(root, "b_test.sh"), "echo >> '"+root+"/.draoi/goals/g/approval.json'\n"+proofOf("b"))
	if _, err := approve(root, "y\n"); !errors.Is(err, ErrVoided) {
		t.Errorf("err = %v", err)
	}
	notApproved(t, root)
	if tip(t, root) != head {
		t.Error("the branch moved")
	}
}

// The ref with all approved files is of the approval in force.
func TestApproveLarge_FailsAfterTheChecks(t *testing.T) {
	t.Parallel()
	for name, sabotage := range map[string]string{
		"the branch moved": "git update-ref refs/heads/draoi/g HEAD",
		"the ref too":      "git update-ref refs/draoi/g/_approved HEAD && git update-ref refs/heads/draoi/g HEAD",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := largeRepo(t, map[string]string{"a": "", "b": ""})
			mustApprove(t, root)
			approval, ref := read(t, filepath.Join(root, ".draoi/goals/g/approval.json")), git(t, root, "rev-parse", "refs/draoi/g/_approved")
			write(t, filepath.Join(root, "b_test.sh"), "(cd '"+root+"' && "+sabotage+")\n"+proofOf("b"))
			if _, err := approve(root, "y\n"); err == nil {
				t.Fatal("approved")
			}
			if read(t, filepath.Join(root, ".draoi/goals/g/approval.json")) != approval {
				t.Error("the approval changed")
			}
			if got := git(t, root, "rev-parse", "refs/draoi/g/_approved"); got != ref {
				t.Errorf("the ref is at %s, want %s", got, ref)
			}
		})
	}
}

// withFilters has git run programs wherever its settings allow one, and returns the file which
// those make.
func withFilters(t *testing.T, root string) (ran string) {
	t.Helper()
	ran = filepath.Join(t.TempDir(), "ran")
	for key, value := range map[string]string{
		"filter.x=y.smudge": "tee -a '" + ran + "'", "filter.x=y.clean": "tee -a '" + ran + "'", "filter.x=y.required": "true",
		"filter.z.process": "echo >> '" + ran + "'", "core.fsmonitor": "echo >> '" + ran + "'",
		"diff.external": "echo >> '" + ran + "'", "diff.d.textconv": "echo >> '" + ran + "'; cat",
	} {
		git(t, root, "config", key, value)
	}
	hook := filepath.Join(root, ".git/hooks/post-index-change")
	write(t, hook, "#!/bin/sh\necho >> '"+ran+"'\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, ".git/info/attributes"), "* filter=x=y diff=d\n*_test.sh filter=z\n")
	return ran
}

// Nothing that git is set to run may run before the yes: an agent can have set it.
func TestApprove_RunsNothingBeforeTheYes(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"one task", "grown", "several before"} {
		grown := name != "several before"
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := largeRepo(t, map[string]string{"a": ""})
			write(t, filepath.Join(root, "text.txt"), "text\n")
			git(t, root, "add", "text.txt")
			git(t, root, "commit", "-qm", "text")
			if !grown {
				addTask(t, root, "b", "")
			}
			mustApprove(t, root)
			if !grown {
				joins(t, root, "a", 2)
			}
			if name != "one task" {
				addTask(t, root, "c", "")
			}
			write(t, filepath.Join(root, "text.txt"), "changed\n")
			ran := withFilters(t, root)
			out, err := approve(root, "n\n")
			if !errors.Is(err, ErrDeclined) {
				t.Fatalf("err = %v\n%s", err, out)
			}
			wantAll(t, out, "Uncommitted files that will not be included:\n  text.txt\n")
			if _, err := os.Stat(ran); err == nil {
				t.Errorf("ran before the yes: %q", read(t, ran))
			}
		})
	}
}

// planted has git, in an ordinary repo, run a program for each object that is missing, and
// returns the file which that program makes. missing is a hash of no object.
const missing = "1234567890123456789012345678901234567890"

func planted(t *testing.T, root string) (ran string) {
	t.Helper()
	ran = filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "helper.sh")
	write(t, script, "echo >> '"+ran+"'\n")
	git(t, root, "config", "remote.x.promisor", "true")
	git(t, root, "config", "remote.x.url", "ext::sh "+script)
	git(t, root, "config", "protocol.ext.allow", "always")
	return ran
}

func TestApprove_FetchesNothingBeforeTheYes(t *testing.T) {
	t.Parallel()
	for name, tasks := range map[string]map[string]string{"one task": {"a": ""}, "several": {"a": "", "b": ""}} {
		for ref, refused := range map[string]bool{"refs/draoi/g/_approved": false, goalBranch: true} {
			t.Run(name+", "+filepath.Base(ref), func(t *testing.T) {
				t.Parallel()
				root, _ := largeRepo(t, tasks)
				mustApprove(t, root)
				ran := planted(t, root)
				write(t, filepath.Join(root, ".git", ref), missing+"\n")
				before := snapshot(t, root)
				os.Remove(ran) // of the snapshot's own git
				out, err := approve(root, "n\n")
				if _, serr := os.Stat(ran); serr == nil {
					t.Error("git ran a program before the yes")
				}
				if refused {
					wantError(t, err, "git has no object "+missing, "would have to download it", `"git cat-file -t `+missing+`"`, `"git config --get-regexp ^remote"`)
					if strings.Contains(out, "[y/N]") {
						t.Error("asked all the same")
					}
				} else if !errors.Is(err, ErrDeclined) {
					t.Errorf("err = %v\n%s", err, out)
				}
				unchanged(t, root, before)
				if !refused { // and the ref is repaired as ever
					mustApprove(t, root)
				}
			})
		}
	}
}

// The other commands that ask read git before that too.
func TestOthersFetchNothingBeforeTheYes(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]func(root string) error{
		"init": func(root string) error {
			os.Remove(filepath.Join(root, ".draoi/config.json"))
			return Init(context.Background(), root, strings.NewReader(""), &strings.Builder{})
		},
		"plan": func(root string) error {
			return Plan(context.Background(), root, PlanRequest{Issue: "x"}, contract.Personal{}, nil, &console{Reader: strings.NewReader("n\n")}, &strings.Builder{})
		},
		"doctor": func(root string) error {
			return Doctor(context.Background(), root, contract.Personal{}, strings.NewReader("n\n"), &strings.Builder{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			ran := planted(t, root)
			write(t, filepath.Join(root, ".git/refs/heads/main"), missing+"\n")
			if err := c(root); err == nil {
				t.Error("no error")
			}
			if _, err := os.Stat(ran); err == nil {
				t.Error("git ran a program before the yes")
			}
		})
	}
}

// After the yes a partial clone downloads what it lacks.
func TestApprove_PartialClone(t *testing.T) {
	t.Parallel()
	from, _ := newRepo(t)
	write(t, filepath.Join(from, "old.txt"), "old\n")
	git(t, from, "add", "-A")
	git(t, from, "commit", "-qm", "goal")
	git(t, from, "config", "uploadpack.allowFilter", "true")
	git(t, from, "config", "uploadpack.allowAnySHA1InWant", "true")
	root := filepath.Join(filepath.Dir(from), "clone")
	git(t, from, "clone", "-q", "--filter=blob:none", "file://"+from, root)
	blob := git(t, root, "rev-parse", "HEAD:old.txt")
	git(t, root, "config", "user.name", "T")
	git(t, root, "config", "user.email", "t@example.com")
	// As if it had never been checked out.
	shellOut(t, root, "for p in .git/objects/pack/*.promisor; do b=${p%.promisor}; if git verify-pack -v $b.idx | grep -q '^"+blob+"'; then rm -f $b.*; fi; done")
	if err := exec.Command("git", "-C", root, "--no-lazy-fetch", "cat-file", "-e", blob).Run(); err == nil {
		t.Skip("the blob is there")
	}
	mustApprove(t, root)
	if got := git(t, root, "show", goalBranch+":old.txt"); got != "old" {
		t.Error(got)
	}
}

// A ref in the way of _approved must not cost the approval in force.
func TestApproveLarge_RefInTheWay(t *testing.T) {
	t.Parallel()
	const plant = "git for-each-ref --format='delete %(refname)' refs/draoi/g/ | git update-ref --stdin && git update-ref refs/draoi/g HEAD"
	const advice = `git update-ref --no-deref -d refs/draoi/g"`
	ready := func(t *testing.T) (root, marker, approval, at string) {
		root, marker = largeRepo(t, map[string]string{"a": "", "b": ""})
		mustApprove(t, root)
		return root, marker, read(t, filepath.Join(root, ".draoi/goals/g/approval.json")), tip(t, root)
	}
	same := func(t *testing.T, root, approval, at string) {
		t.Helper()
		if read(t, filepath.Join(root, ".draoi/goals/g/approval.json")) != approval || tip(t, root) != at {
			t.Error("the approval or the branch changed")
		}
	}
	t.Run("before", func(t *testing.T) {
		t.Parallel()
		root, _, approval, at := ready(t)
		shellOut(t, root, plant)
		out, err := approve(root, "y\n")
		wantError(t, err, "refs/draoi/g is a ref that Draoi did not make", advice, "approve again")
		if strings.Contains(out, "[y/N]") {
			t.Error("asked all the same")
		}
		same(t, root, approval, at)
		shellOut(t, root, "git update-ref --no-deref -d refs/draoi/g")
		mustApprove(t, root)
	})
	t.Run("from a check", func(t *testing.T) {
		t.Parallel()
		root, _, approval, at := ready(t)
		write(t, filepath.Join(root, "b_test.sh"), "(cd '"+root+"' && "+plant+")\n"+proofOf("b"))
		_, err := approve(root, "y\n")
		wantError(t, err, advice)
		same(t, root, approval, at)
	})
	for _, file := range []string{"packed-refs.lock", "packed-refs.new"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			root, _, approval, at := ready(t)
			shellOut(t, root, "git update-ref -d refs/draoi/g/_approved && git update-ref refs/draoi/g/_approved/x HEAD && git pack-refs --all && touch .git/"+file)
			out, err := approve(root, "y\n")
			wantError(t, err, filepath.Join(root, ".git", file), "remove it", "approve again")
			if strings.Contains(out, "[y/N]") {
				t.Error("asked all the same")
			}
			same(t, root, approval, at)
		})
	}
	t.Run("logs", func(t *testing.T) {
		t.Parallel()
		root, _, approval, at := ready(t)
		write(t, filepath.Join(root, ".git/logs/refs/draoi/g"), "")
		_, err := approve(root, "y\n")
		wantError(t, err, ".git/logs/refs/draoi/g is not a folder; remove it", "approve again")
		same(t, root, approval, at)
	})
	t.Run("repaired lock", func(t *testing.T) {
		t.Parallel()
		root, _, _, _ := ready(t)
		write(t, filepath.Join(root, ".git/refs/draoi/g/_approved.lock/x/y"), "")
		write(t, filepath.Join(root, ".git/logs/refs/draoi/g/_approved/x/y"), "")
		git(t, root, "config", "core.logAllRefUpdates", "always")
		mustApprove(t, root)
	})
	// What PutBack repairs is no reason to refuse.
	t.Run("repaired", func(t *testing.T) {
		t.Parallel()
		root, _, _, _ := ready(t)
		write(t, filepath.Join(root, ".git/refs/draoi/g/_approved"), "junk\n")
		mustApprove(t, root)
		git(t, root, "rev-parse", "--verify", "refs/draoi/g/_approved^{commit}")
	})
}

func TestOrderInWords(t *testing.T) {
	t.Parallel()
	g := contract.Goal{}
	for i := range 3 {
		g.Tasks = append(g.Tasks, contract.Task{ID: fmt.Sprintf("t%d", i)})
	}
	if got := inWords(g); got != "first: t0, t1, t2" {
		t.Error(got)
	}
	g.Tasks[0].DependsOn = []string{"t2", "t1", "t1"}
	g.Tasks = append(g.Tasks, contract.Task{ID: "u", DependsOn: []string{"t1", "t2"}}, contract.Task{ID: "v", DependsOn: []string{"t0"}})
	if got := inWords(g); got != "first: t1, t2; after t1, t2: t0, u; after t0: v" {
		t.Error(got)
	}
	if !reflect.DeepEqual(g.Tasks[0].DependsOn, []string{"t2", "t1", "t1"}) {
		t.Error("the goal changed")
	}
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	for began := time.Now(); time.Since(began) < 2*time.Minute; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatalf("%s did not come", path)
}

func mustFind(t *testing.T, root string) gitx.Repo {
	t.Helper()
	r, err := gitx.Find(root)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
