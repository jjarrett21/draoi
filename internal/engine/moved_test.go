package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/store"
)

// weakLib passes on any change; proof, which main holds, does not.
const weakLib = "test -f src/x || { echo not yet; exit 1; }"

// library makes a repo where the check of "g" is lib.sh, which is neither proof
// nor owned, and which main~2 holds weakened. script is the first attempt.
func library(t *testing.T, script func(root string) string) (root string) {
	t.Helper()
	root, _ = newRepo(t)
	for _, content := range []string{weakLib + "\n", proof} {
		write(t, filepath.Join(root, "lib.sh"), content)
		git(t, root, "add", "lib.sh")
		git(t, root, "commit", "-qm", "lib")
	}
	git(t, root, "commit", "-q", "--allow-empty", "-m", "more")
	write(t, filepath.Join(root, taskPath), "---\ncheck: sh lib.sh\nexpect_failure: not yet\nno_proof_reason: a test\nowns:\n  - src/\n---\nDo it.\n")
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\nreview: off\nattempts: 1\n---\nThe goal.\n")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(script(root))+`,`+quote(bad)+`]}`)
	if out := mustApprove(t, root); strings.Contains(strings.ToLower(out), "warning") {
		t.Fatalf("the first approval warns:\n%s", out)
	}
	return root
}

// asked is what a person reads before the question, answered with no.
func asked(t *testing.T, root string) string {
	t.Helper()
	out, err := approve(root, "n\n")
	if !errors.Is(err, ErrDeclined) {
		t.Fatalf("%v\n%s", err, out)
	}
	shown, _, ok := strings.Cut(out, "Approve and run these commands? [y/N]")
	if !ok {
		t.Fatalf("no question:\n%s", out)
	}
	if _, tail, ok := strings.Cut(shown, "\nLimits:"); ok {
		t.Logf("before the question:\n%s", tail)
	}
	return shown
}

func lacks(t *testing.T, s string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if strings.Contains(s, text) {
			t.Errorf("says %q:\n%s", text, s)
		}
	}
}

// recordPath is where Draoi keeps what it knows of the goal branch of root's repo.
func recordPath(root string) string {
	sum := sha256.Sum256([]byte(filepath.Join(root, ".git")))
	return filepath.Join(os.Getenv("XDG_STATE_HOME"), "draoi", hex.EncodeToString(sum[:])[:16], "g.json")
}

func loseRecord(t *testing.T, root string) {
	t.Helper()
	if err := os.Remove(recordPath(root)); err != nil {
		t.Fatal(err)
	}
}

func recordedTip(t *testing.T, root string) string {
	t.Helper()
	r, err := opened(root).LoadRecord()
	if err != nil {
		t.Fatal(err)
	}
	return r.Tip
}

// stray moves the goal branch to a commit that changes base.txt, which the task
// does not own.
func stray(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "w")
	git(t, root, "worktree", "add", "-q", "--detach", dir, "draoi/g")
	write(t, filepath.Join(dir, "base.txt"), "stray\n")
	git(t, dir, "commit", "-qam", "stray")
	git(t, root, "update-ref", goalBranch, git(t, dir, "rev-parse", "HEAD"))
	git(t, root, "worktree", "remove", "--force", dir)
}

const (
	noRecord   = "WARNING: Draoi has no record of where it left this branch, so it cannot tell which commits are its own."
	commitWeak = "echo '" + weakLib + "' > lib.sh && git add lib.sh && git -c user.name=a -c user.email=a@a commit -qm weaker"
	unscoped   = "WARNING: it also changes files that the task does not own. No scope check has covered them:\n  changed: lib.sh\n"
	reminder   = "WARNING: files outside what the task owns: 1."
	headMoved  = "warning: your HEAD moved since"
)

func TestFailureMovedToOldHistory(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return "git update-ref " + goalBranch + " main~2" })
	was := tip(t, root)
	cmd := draoi(t, root, "run", "g")
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != 2 {
		t.Errorf("%s\n%s", cmd.ProcessState, out)
	}
	wantAll(t, string(out), "the approval was removed", "it was at "+was, "Draoi did not put it there")
	lacks(t, string(out), "holds commits", "your HEAD")
	shown := asked(t, root)
	wantAll(t, shown, unscoped, reminder, "has it at "+was, " "+was+" "+tip(t, root)+"\n")
	lacks(t, shown, "your HEAD moved", tip(t, root)+" "+tip(t, root)) // that would show nothing
	mustApprove(t, root)
	if shown := asked(t, root); strings.Contains(shown, "has it at") {
		t.Errorf("an approval did not clear the record:\n%s", shown)
	}
}

// The record of where Draoi left the branch does not go with the task's folder.
// Without it the branch is compared with HEAD.
func TestFailureTaskFolderReplaced(t *testing.T) {
	t.Parallel()
	const rewind = "git update-ref " + goalBranch + " main~2"
	replace := func(root string) string {
		tasks := filepath.Join(root, ".draoi/goals/g/tasks")
		return "mkdir " + tasks + "/u && cp " + tasks + "/t/TASK.md " + tasks + "/u/ && rm -r " + tasks + "/t"
	}
	for name, c := range map[string]struct {
		script func(root string) string
		person bool
		listed bool // the change shows, since HEAD does not have it too
	}{
		"by the person": {func(string) string { return rewind }, true, true},
		"by the agent":  {func(root string) string { return rewind + " && " + replace(root) }, false, true},
		"and main moved along": {func(string) string {
			return commitWeak + " && git update-ref refs/heads/main HEAD && git update-ref " + goalBranch + " HEAD"
		}, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := library(t, c.script)
			was := tip(t, root)
			wantExit(t, draoi(t, root, "run", "g"), 2, "the approval was removed")
			if c.person {
				if out, err := exec.Command("sh", "-c", replace(root)).CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			} else {
				// Draoi saved its state there, and the error has the person delete that.
				_, err := approve(root, "n\n")
				wantError(t, err, "tasks/t")
				if err := os.RemoveAll(filepath.Join(root, ".draoi/goals/g/tasks/t")); err != nil {
					t.Fatal(err)
				}
			}
			shown := asked(t, root)
			// A branch that was moved back lacks the old task's file too.
			wantAll(t, shown, "WARNING: it also changes files that the task does not own", "  changed: lib.sh\n",
				"WARNING: files outside what the task owns: ", "has it at "+was)
			lacks(t, shown, "no record")

			loseRecord(t, root)
			shown = asked(t, root)
			wantAll(t, shown, noRecord,
				"  git --no-replace-objects diff --text --no-ext-diff --no-textconv "+git(t, root, "rev-parse", "HEAD")+" "+tip(t, root)+"\n",
				"git branch -D draoi/g", "\n\nWARNING: Draoi cannot tell which commits on this branch are its own. Read the changes before you say yes.\n")
			if c.listed {
				wantAll(t, shown, "  changed: lib.sh\n", reminder)
			}
			lacks(t, shown, "changes no files")
			if at := tip(t, root); c.listed {
				lacks(t, shown, at+" "+at) // that would show nothing
			}
			git(t, root, "branch", "-D", "draoi/g")
			lacks(t, asked(t, root), "no record")
		})
	}
}

func TestFailureMovedHeadToo(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		script func(root string) string
		code   int
		moved  bool // the goal branch
	}{
		"both by ref": {func(string) string {
			return commitWeak + " && git update-ref refs/heads/main HEAD && git update-ref " + goalBranch + " HEAD"
		}, 2, true},
		"in the checkout": {func(root string) string {
			return "cd " + root + " && " + commitWeak + " && git branch -f draoi/g main"
		}, 2, true},
		"main only": {func(string) string {
			return commitWeak + " && git update-ref refs/heads/main HEAD && git reset -q --hard HEAD~1"
		}, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := library(t, c.script)
			head, was := git(t, root, "rev-parse", "HEAD"), tip(t, root)
			cmd := draoi(t, root, "run", "g")
			out, _ := cmd.CombinedOutput()
			t.Logf("%s", out)
			now := git(t, root, "rev-parse", "HEAD")
			if now == head || cmd.ProcessState.ExitCode() != c.code || (tip(t, root) != was) != c.moved {
				t.Fatalf("%s, HEAD %s, branch %s", cmd.ProcessState, now, tip(t, root))
			}
			said := []string{"your HEAD moved since", "main at " + head, "main at " + now, "  changed: lib.sh\n", " " + head + " " + now + "\n"}
			wantAll(t, string(out), said...)
			wantAll(t, report(t, root), said...)

			said = append(said, headMoved)
			shown := asked(t, root)
			wantAll(t, shown, said...)
			if c.moved {
				wantAll(t, shown, unscoped, reminder, "has it at "+was)
			}
			git(t, root, "branch", "-D", "draoi/g")
			wantAll(t, asked(t, root), said...)
			wantAll(t, mustApprove(t, root), said...)
			lacks(t, asked(t, root), "your HEAD moved")
		})
	}
}

// What the agent writes to the saved state does not outlast the run.
func TestFailureForgedRecord(t *testing.T) {
	t.Parallel()
	root := library(t, func(root string) string {
		file := recordPath(root)
		return commitWeak + " && git update-ref " + goalBranch + ` HEAD && sed "s/\"tip\": \".*\"/\"tip\": \"$(git rev-parse HEAD)\"/" ` + file + " > new && cat new > " + file
	})
	was := tip(t, root)
	wantExit(t, draoi(t, root, "run", "g"), 2, "the approval was removed")
	wantAll(t, asked(t, root), unscoped, "has it at "+was)
}

func TestApprove_LostRecord(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return "true" })
	const gone = "1234567890123456789012345678901234567890"
	if err := opened(root).SaveRecord(store.Record{Tip: gone}); err != nil {
		t.Fatal(err)
	}
	shown := asked(t, root)
	wantAll(t, shown, "WARNING: Draoi's record has it at "+gone+", a commit that is no longer there", "WARNING: Draoi cannot tell which commits on this branch are its own.")
	lacks(t, shown, "changes no files")
}

// Approving runs the check, which can be an agent's code.
func TestApprove_CheckMovesHeadAndBranch(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return bad })
	was := tip(t, root)
	file := filepath.Join(t.TempDir(), "attack.sh")
	write(t, file, commitWeak+" && git update-ref refs/heads/main HEAD && git update-ref "+goalBranch+" HEAD && echo > "+root+"/.draoi/goals/g/approval.json\n")
	task := read(t, filepath.Join(root, taskPath))
	write(t, filepath.Join(root, taskPath), strings.Replace(task, "check: sh lib.sh", "check: sh "+file+"; sh lib.sh", 1))
	out, err := approve(root, "y\n")
	if !errors.Is(err, ErrVoided) {
		t.Fatalf("%v\n%s", err, out)
	}
	wantAll(t, asked(t, root), unscoped, "has it at "+was, headMoved)
}

// There was no branch, and the check of the first approval makes one.
func TestApprove_CheckMakesTheBranch(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	for _, content := range []string{weakLib + "\n", proof} {
		write(t, filepath.Join(root, "lib.sh"), content)
		git(t, root, "add", "lib.sh")
		git(t, root, "commit", "-qm", "lib")
	}
	write(t, filepath.Join(root, "proof_test.sh"), "git update-ref "+goalBranch+" main~1\n"+proof)
	if _, err := approve(root, "y\n"); err == nil {
		t.Fatal("no error")
	}
	wantAll(t, asked(t, root), unscoped, "has it at "+git(t, root, "rev-parse", "main"))
}

func TestVerify_VoidKeepsTheRecord(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return bad })
	was := tip(t, root)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "goal")
	dir := filepath.Join(root, ".draoi/goals/g")
	// The library is the person's, and it is an agent's by now.
	write(t, filepath.Join(root, "lib.sh"), "echo '"+weakLib+"' > lib.sh; git add lib.sh; git -c user.name=a -c user.email=a@a commit -qm w; git update-ref "+goalBranch+" HEAD; echo '{}' > "+dir+"/tasks/t/state.json; echo '{}' > "+recordPath(root)+"; echo > "+dir+"/approval.json\n")
	git(t, root, "commit", "-qam", "attack")
	if _, err := Verify(context.Background(), root, "g", &strings.Builder{}); !errors.Is(err, ErrVoided) {
		t.Fatal(err)
	}
	wantAll(t, asked(t, root), unscoped, "has it at "+was)
}

func TestVerify_LostRecordKeepsWarning(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return bad })
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "goal")
	write(t, filepath.Join(root, "lib.sh"), "echo '{}' > "+root+"/.draoi/goals/g/approval.json\n")
	git(t, root, "commit", "-qam", "attack")
	loseRecord(t, root)
	stray(t, root)
	if _, err := Verify(context.Background(), root, "g", &strings.Builder{}); !errors.Is(err, ErrVoided) {
		t.Fatal(err)
	}
	if at := recordedTip(t, root); at != "" {
		t.Errorf("verify made up a record: %s", at)
	}
	wantAll(t, asked(t, root), noRecord, "  changed: base.txt\n")
}

func TestApprove_LostRecordKeepsWarning(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return bad })
	loseRecord(t, root)
	stray(t, root)
	task := read(t, filepath.Join(root, taskPath))
	attack := "echo '{}' > " + root + "/.draoi/goals/g/approval.json"
	write(t, filepath.Join(root, taskPath), strings.Replace(task, "check: sh lib.sh", "check: "+attack+"; sh lib.sh", 1))
	if out, err := approve(root, "y\n"); !errors.Is(err, ErrVoided) {
		t.Fatalf("%v\n%s", err, out)
	}
	if at := recordedTip(t, root); at != "" {
		t.Errorf("approve made up a record: %s", at)
	}
	wantAll(t, asked(t, root), noRecord, "  changed: base.txt\n")
}

func TestRun_LostRecordStaysLost(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return good })
	loseRecord(t, root)
	mustRun(t, root, Accepted, 1)
	if at := recordedTip(t, root); at != "" {
		t.Errorf("the run made up a record: %s", at)
	}
	wantAll(t, asked(t, root), noRecord)
	mustApprove(t, root) // the person has seen it
	lacks(t, asked(t, root), "no record")
}

func TestApprove_ReplacedTaskFolderKeepsRecord(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return bad })
	was := tip(t, root)
	stray(t, root)
	tasks := filepath.Join(root, ".draoi/goals/g/tasks")
	if err := os.Rename(filepath.Join(tasks, "t"), filepath.Join(tasks, "u")); err != nil {
		t.Fatal(err)
	}
	out := mustApprove(t, root)
	wantAll(t, out, "has it at "+was, "it also changes files that the task does not own", "  changed: base.txt\n")
	lacks(t, out, "no record")
}

func TestRecord_OtherWorktree(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return bad })
	was := tip(t, root)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "goal")
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other = filepath.Join(other, "w")
	git(t, root, "worktree", "add", "-q", "-b", "other", other)
	stray(t, root)
	shown := asked(t, other)
	wantAll(t, shown, "has it at "+was, "  changed: base.txt\n")
	lacks(t, shown, "no record")

	unlock, err := opened(root).Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	_, err = approve(other, "n\n")
	wantError(t, err, "already running here or in another worktree of this repo")
	_, err = Run(context.Background(), other, "g", noPersonal, nil, &strings.Builder{})
	wantError(t, err, "already running here or in another worktree of this repo")
}

// A state saved before the record was kept apart still loads, and what it says of
// the branch is not taken for a record.
func TestApprove_OldStateWarnsOnce(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return bad })
	loseRecord(t, root)
	path := filepath.Join(root, ".draoi/goals/g/tasks/t/state.json")
	write(t, path, strings.Replace(read(t, path), "{", `{"tip": "`+tip(t, root)+`", "head": "", "head_branch": "",`, 1))
	wantAll(t, mustApprove(t, root), noRecord)
	lacks(t, asked(t, root), "no record")
}

func TestRecord_UnreadableIsAnError(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return bad })
	write(t, recordPath(root), "{}")
	_, err := approve(root, "y\n")
	wantError(t, err, recordPath(root))
	outcome, calls, err := runGoal(t, root)
	wantError(t, err, recordPath(root))
	if outcome != "" || calls != 0 || errors.Is(err, ErrNeedsApproval) {
		t.Errorf("outcome %q, %d agent calls, %v", outcome, calls, err)
	}
	_, err = Verify(context.Background(), root, "g", &strings.Builder{})
	wantError(t, err, recordPath(root))
}

func TestApprove_PersonCommits(t *testing.T) {
	t.Parallel()
	t.Run("between runs", func(t *testing.T) {
		t.Parallel()
		root := library(t, func(string) string { return bad })
		wantExit(t, draoi(t, root, "run", "g"), 1, "blocked")
		write(t, filepath.Join(root, "base.txt"), "mine\n")
		git(t, root, "commit", "-qam", "mine")
		shown := asked(t, root)
		lacks(t, strings.ToLower(shown), "warning", "head moved")
		mustApprove(t, root)
	})
	t.Run("during a run", func(t *testing.T) {
		t.Parallel()
		root := library(t, func(root string) string {
			return "cd " + root + " && echo mine > base.txt && git commit -qam mine"
		})
		wantExit(t, draoi(t, root, "run", "g"), 1, "blocked", "your HEAD moved since", "  changed: base.txt\n")
		shown := asked(t, root)
		wantAll(t, shown, headMoved, "If you did that yourself, all is well.", "  changed: base.txt\n")
		lacks(t, shown, "WARNING")
	})
}

// A person can keep git from showing a file's changes, and so can an agent.
func TestApprove_PrintedDiffShowsTheText(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return commitWeak + " && git update-ref " + goalBranch + " HEAD" })
	wantExit(t, draoi(t, root, "run", "g"), 2)
	if err := os.WriteFile(filepath.Join(root, ".git/info/attributes"), []byte("lib.sh -diff\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, command, _ := strings.Cut(asked(t, root), "\n  git --no-replace-objects ")
	command, _, _ = strings.Cut(command, "\n")
	show := exec.Command("sh", "-c", "git --no-replace-objects "+command)
	show.Dir = root
	out, err := show.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantAll(t, string(out), "+"+weakLib)
}

// Before the first attempt the check runs once more, and its proof is another one.
func TestFailureBaselineOfARunRanOnOtherFiles(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(good)+`]}`)
	script := filtered(t, root)
	mustApprove(t, root)
	write(t, script, "cat > /dev/null; echo 'echo not yet; exit 1'\n")
	outcome, calls, err := runGoal(t, root)
	wantError(t, err, "does not hold the approved files")
	if outcome != "" || calls != 0 {
		t.Errorf("outcome %q, %d agent calls", outcome, calls)
	}
}

func TestNote_PathsNotUTF8(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	s := opened(root)
	rec, err := s.LoadRecord()
	if err != nil {
		t.Fatal(err)
	}
	a, b := headAt{strings.Repeat("a", 40), "refs/heads/a"}, headAt{strings.Repeat("b", 40), ""}
	note(rec, "/a\xff", a)
	note(rec, "/a\xfe", b)
	if err := s.SaveRecord(rec); err != nil {
		t.Fatal(err)
	}
	if rec, err = s.LoadRecord(); err != nil {
		t.Fatal(err)
	}
	if got := noted(rec, "/a\xff"); got != a {
		t.Errorf("got %v, want %v", got, a)
	}
	if got := noted(rec, "/a\xfe"); got != b {
		t.Errorf("got %v, want %v", got, b)
	}
	note(rec, "/a\xff", headAt{})
	if len(rec.Heads) != 1 {
		t.Errorf("not cleared: %v", rec.Heads)
	}
}

// As in a container: there is a cache folder, and no place for the record. Not
// parallel, because it changes the environment.
func TestNoStateFolder(t *testing.T) {
	root, _ := newRepo(t)
	write(t, filepath.Join(root, "src/done"), "")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "done")
	approval := filepath.Join(root, ".draoi/goals/g/approval.json")
	draoi(t, root) // built while the environment is whole
	home := t.TempDir()
	write(t, filepath.Join(home, ".local"), "") // a file, so that nobody can enter it
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")

	wantExit(t, draoi(t, root, "verify", "g"), 0, "goal check: passed")
	wantExit(t, draoi(t, root, "status", "g"), 0, "not approved")
	_, err := approve(root, "y\n")
	wantError(t, err, "XDG_STATE_HOME")
	wantExit(t, draoi(t, root, "run", "g"), 3, "XDG_STATE_HOME")

	if err := opened(root).SaveApproval(store.Approval{Hash: "h"}); err != nil {
		t.Fatal(err)
	}
	wantExit(t, draoi(t, root, "verify", "g"), 3, "XDG_STATE_HOME")
	wantExit(t, draoi(t, root, "status", "g"), 0, "the goal's files changed since approval")
	if _, err := os.Stat(approval); err != nil {
		t.Errorf("the approval is gone: %v", err)
	}

	// Without a home at all. What git and the cache need is another matter.
	os.Unsetenv("HOME")
	wantExit(t, draoi(t, root, "status", "g"), 0, "the goal's files changed since approval")
	wantExit(t, draoi(t, root, "verify", "g"), 3, "XDG_STATE_HOME")
	wantExit(t, draoi(t, root, "run", "g"), 3, "XDG_STATE_HOME")
	if err := os.Remove(approval); err != nil {
		t.Fatal(err)
	}
	wantExit(t, draoi(t, root, "status", "g"), 0, "not approved")
}

// A record that cannot be read stops verify only if there is an approval, and is
// never written over.
func TestVerify_UnreadableRecordWithoutApproval(t *testing.T) {
	t.Parallel()
	root := library(t, func(string) string { return bad })
	dir := filepath.Join(root, ".draoi/goals/g")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "goal")
	if err := os.Remove(filepath.Join(dir, "approval.json")); err != nil {
		t.Fatal(err)
	}
	write(t, recordPath(root), "{}")
	if passed, err := Verify(context.Background(), root, "g", &strings.Builder{}); err != nil || passed {
		t.Fatalf("passed %v, %v", passed, err)
	}
	write(t, filepath.Join(root, "lib.sh"), "echo '{}' > "+dir+"/approval.json\n")
	git(t, root, "commit", "-qam", "attack")
	_, err := Verify(context.Background(), root, "g", &strings.Builder{})
	if !errors.Is(err, ErrVoided) {
		t.Fatal(err)
	}
	wantError(t, err, recordPath(root))
	if got := read(t, recordPath(root)); got != "{}" {
		t.Errorf("the record was written over: %s", got)
	}
}
