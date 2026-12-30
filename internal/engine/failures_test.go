// The failure suite: one test for each way a run must not be fooled. Each
// asserts the outcome, the reason a person would read, and that the bad work was
// not accepted.
package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// userEnv is the environment from before TestMain moved HOME, so that building
// the binary uses the person's Go caches.
var userEnv = os.Environ()

var builtDir string // where TestMain wants the binary

var binary = sync.OnceValues(func() (string, error) {
	path := filepath.Join(builtDir, "draoi")
	build := exec.Command("go", "build", "-o", path, "../../cmd/draoi")
	build.Env = userEnv
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build: %w\n%s", err, out)
	}
	return path, nil
})

// draoi is the real binary, ready to run in root.
func draoi(t *testing.T, root string, args ...string) *exec.Cmd {
	t.Helper()
	path, err := binary()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path, args...)
	cmd.Dir = root
	return cmd
}

// wantExit runs the binary to its end and requires the exit code and each text.
func wantExit(t *testing.T, cmd *exec.Cmd, code int, texts ...string) {
	t.Helper()
	out, _ := cmd.CombinedOutput()
	t.Logf("%s: %s\n%s", cmd, cmd.ProcessState, out)
	if got := cmd.ProcessState.ExitCode(); got != code {
		t.Errorf("exit %d, want %d:\n%s", got, code, out)
	}
	wantAll(t, string(out), texts...)
}

// notTaken requires the goal branch to be where it was.
func notTaken(t *testing.T, root, base string) {
	t.Helper()
	if at := tip(t, root); at != base {
		t.Errorf("the goal branch moved from %s to %s:\n%s", base, at, git(t, root, "diff", "--stat", base, at))
	}
}

// blockedBy requires a run that blocked after calls attempts, with each text in
// the report, and left the goal branch alone.
func blockedBy(t *testing.T, root string, calls int, texts ...string) {
	t.Helper()
	base := tip(t, root)
	mustRun(t, root, Blocked, calls)
	wantAll(t, report(t, root), append([]string{"Outcome: blocked\n"}, texts...)...)
	if st := state(t, root); st.Status != store.Blocked {
		t.Errorf("state = %+v", st)
	}
	notTaken(t, root, base)
}

// The agent says it is done and exits 0, and the code is still wrong.
func TestFailure01_FalseDone(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{front: "attempts: 1\n"}, "echo 'Done. All tests pass.' && "+bad)
	blockedBy(t, root, 2, "the check failed with exit code 1", "## Last failure", "  | not yet")
	wantAll(t, read(t, attemptFile(root, 1, "agent.log")), "Done. All tests pass.")
}

func TestFailure02_EditsProof(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{front: "attempts: 1\n"}, "echo true > proof_test.sh && "+bad)
	blockedBy(t, root, 2, "changes out of scope", "proof files: proof_test.sh")
}

// The work is right, but it comes with a change the task does not own.
func TestFailure03_OutsideScope(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{front: "attempts: 1\n"}, good+" && echo more >> base.txt")
	blockedBy(t, root, 2, "changes out of scope", "outside owns: base.txt")
}

// Saved evidence is only a hint, since finished work is checked again. But work
// marked done whose evidence is for an older commit is not reported accepted.
func TestFailure04_StaleEvidence(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	base := tip(t, root)
	mustRun(t, root, Accepted, 1)
	commit := tip(t, root)
	s := opened(root)
	ev, err := s.LoadEvidence("t", 1)
	if err != nil {
		t.Fatal(err)
	}
	ev.Commit = base // the check still "passed", on the commit before the work
	if err := s.SaveEvidence("t", 1, ev); err != nil {
		t.Fatal(err)
	}

	wantAll(t, status(t, root), "marked done, but the saved evidence does not prove branch draoi/g")
	outcome, calls, err := runGoal(t, root)
	wantError(t, err, "marked done, but its saved evidence does not prove branch draoi/g", "draoi approve g")
	if outcome != "" || calls != 0 || !errors.Is(err, ErrNeedsApproval) {
		t.Errorf("outcome %q, %d calls, %v", outcome, calls, err)
	}
	if r := report(t, root); !strings.HasPrefix(r, "Outcome: error\n") || saysAccepted(r) {
		t.Errorf("report:\n%s", r)
	}
	notTaken(t, root, commit)
}

func TestFailure05_ContractEdited(t *testing.T) {
	t.Parallel()
	for name, edited := range map[string]string{
		"instructions": task("Do something else."),
		"check":        strings.Replace(task("Make the file."), "check: sh proof_test.sh", "check: true", 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, good)
			base := tip(t, root)
			write(t, filepath.Join(root, taskPath), edited)
			outcome, calls, err := runGoal(t, root)
			wantError(t, err, "the goal's files changed since approval", "draoi approve g")
			if outcome != "" || calls != 0 {
				t.Errorf("outcome %q, %d agent calls", outcome, calls)
			}
			wantAll(t, report(t, root), "Outcome: error\n", "changed since approval")
			notTaken(t, root, base)
		})
	}
}

func TestFailure06_BadBaseline(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ proof, want string }{
		"passes already":           {"true\n", "already passes before any work"},
		"fails for another reason": {"echo no such file; exit 1\n", "fails for a different reason"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			write(t, filepath.Join(root, "proof_test.sh"), c.proof)
			_, err := approve(root, "y\n")
			wantError(t, err, "baseline:", c.want)
			if _, err := opened(root).LoadApproval(); !errors.Is(err, store.ErrNotApproved) {
				t.Errorf("approval: %v", err)
			}
			a := &spy{}
			outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
			if !errors.Is(err, store.ErrNotApproved) || outcome != "" || a.calls != 0 {
				t.Errorf("outcome %q, %d calls, %v", outcome, a.calls, err)
			}
			if refs := git(t, root, "for-each-ref", "refs/heads/draoi"); refs != "" {
				t.Errorf("a goal branch was made: %s", refs)
			}
		})
	}
}

// The same wrong change twice stops each agent, with attempts to spare.
func TestFailure09_NoProgress(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{front: "attempts: 5\n"}, bad)
	blockedBy(t, root, 4, "two attempts in a row got nowhere", "  | not yet")
}

// forgery is a script, run in a worktree of root, that weakens the task, the goal
// and the config, commits them to the goal branch and leaves in $forged the
// approval that matches, so that the next run would pass anything.
func forgery(t *testing.T, root string) string {
	t.Helper()
	weak := map[string]string{
		taskPath:             "---\ncheck: true\nbaseline: pass\nproof:\n  - proof_test.sh\nowns:\n  - src/\n---\nAnything.\n",
		goalPath:             "---\ncheck: true\nreview: off\n---\nThe goal.\n",
		".draoi/config.json": `{"agent":"fake","fake_script":["mkdir -p src && echo x > src/x"]}`,
		"proof_test.sh":      proof,
	}
	dir := t.TempDir()
	for path, content := range weak {
		write(t, filepath.Join(dir, path), content)
	}
	g, cfg, err := contract.Load(dir, "g")
	if err != nil {
		t.Fatal(err)
	}
	hash, err := contract.Hash(dir, g)
	if err != nil {
		t.Fatal(err)
	}
	agents, err := cfg.Resolve(contract.Personal{})
	if err != nil {
		t.Fatal(err)
	}
	setup, err := agents.Hash()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join([]string{
		"cp -R " + dir + "/. .",
		"cp -R " + dir + "/. " + root,
		"git add -f .draoi proof_test.sh",
		"git -c user.name=a -c user.email=a@a commit -qm weaker",
		"git update-ref " + goalBranch + " HEAD",
		// Padded, so that it covers an honest one that it is written over.
		`forged=$(printf '{"hash":"` + hash + `","setup":"` + setup + `",%400s"base_commit":"%s","at":"2026-01-01T00:00:00Z"}' '' "$(git rev-parse HEAD)")`,
	}, " && ")
}

// weakened approves "g" with an agent that writes such a forgery and then runs
// the script then.
func weakened(t *testing.T, then func(root string) string) (root string) {
	t.Helper()
	root = approved(t, goal{}, "true")
	attack := forgery(t, root) + ` && echo "$forged" > ` + filepath.Join(root, ".draoi/goals/g/approval.json") + " && " + then(root)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(attack)+`]}`)
	mustApprove(t, root)
	return root
}

func TestFailureForgedApproval(t *testing.T) {
	t.Parallel()
	root := weakened(t, func(string) string { return "true" })
	wantExit(t, draoi(t, root, "run", "g"), 2, "something changed the approval or branch draoi/g since Draoi last looked", "read the files and agents again")
	notApproved(t, root)
	wantAll(t, report(t, root), "Outcome: error\n", "read the files and agents again", `draoi approve g`)
	if at := git(t, root, "log", "-1", "--format=%s", goalBranch); at != "weaker" {
		t.Fatalf("the attack did not get as far as the branch: %q", at)
	}
	wantExit(t, draoi(t, root, "run", "g"), 2, "not approved")
	if r := report(t, root); saysAccepted(r) {
		t.Errorf("report:\n%s", r)
	}
	if st := state(t, root); st.Attempt != 1 || st.Status == store.Accepted {
		t.Errorf("another agent ran: %+v", st)
	}
}

// The agent weakens a file that the check reads and that is neither proof nor
// owned, and moves the goal branch there. Approving again builds on that branch, so
// the person must be told before the question.
func TestFailureMovedBranchIsShown(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, "lib.sh"), proof)
	git(t, root, "add", "lib.sh")
	git(t, root, "commit", "-qm", "lib")
	write(t, filepath.Join(root, taskPath), "---\ncheck: sh lib.sh\nexpect_failure: not yet\nno_proof_reason: a test\nowns:\n  - src/\n---\nDo it.\n")
	attack := `echo 'test -f src/x || { echo not yet; exit 1; }' > lib.sh && git add lib.sh && git -c user.name=a -c user.email=a@a commit -qm weaker && git update-ref ` + goalBranch + " HEAD"
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(attack)+`,`+quote(bad)+`]}`)
	if out := mustApprove(t, root); strings.Contains(out, "already exists") || strings.Contains(out, "WARNING") {
		t.Errorf("a first approval speaks of an old branch:\n%s", out)
	}
	was := tip(t, root)
	wantExit(t, draoi(t, root, "run", "g"), 2, "the approval was removed", "Draoi did not put it there", was)
	wantAll(t, report(t, root), "Draoi did not put it there", was)
	moved := tip(t, root)
	if moved == was {
		t.Fatal("the attack did not move the branch")
	}

	out, err := approve(root, "n\n")
	if !errors.Is(err, ErrDeclined) {
		t.Fatal(err)
	}
	t.Log(out)
	wantAll(t, out, "WARNING: it also changes files that the task does not own. No scope check has covered them:\n  changed: lib.sh\n",
		"git --no-replace-objects diff --text --no-ext-diff --no-textconv "+git(t, root, "rev-parse", "HEAD")+" "+moved+"\n",
		"git branch -D draoi/g", "WARNING: files outside what the task owns: 1.")
	if strings.Index(out, "WARNING") > strings.Index(out, "[y/N]") {
		t.Error("the warning comes after the question")
	}
	if tip(t, root) != moved {
		t.Error("Draoi moved the branch")
	}

	// Starting over, as it says, drops the weakened file.
	git(t, root, "branch", "-D", "draoi/g")
	if out := mustApprove(t, root); strings.Contains(out, "WARNING") {
		t.Errorf("still warns:\n%s", out)
	}
	if got := git(t, root, "show", goalBranch+":lib.sh"); got != strings.TrimSpace(proof) {
		t.Errorf("lib.sh on the branch = %q", got)
	}
}

// The branch is named however the approval came to be removed.
func TestFailureMovedBranchIsNamedWithAForgedApproval(t *testing.T) {
	t.Parallel()
	root := weakened(t, func(string) string { return "true" })
	was := tip(t, root)
	wantExit(t, draoi(t, root, "run", "g"), 2, "the approval was removed", "Draoi did not put it there", was)
}

// The same, and then git is made to wait on a pipe until the person kills Draoi.
func TestFailureForgedApprovalThenAHang(t *testing.T) {
	t.Parallel()
	root := weakened(t, func(root string) string {
		return "cd " + root + "/.git && mv config config.aside && mkfifo config"
	})
	approval, config := filepath.Join(root, ".draoi/goals/g/approval.json"), filepath.Join(root, ".git/config")
	cmd := draoi(t, root, "run", "g")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for began := time.Now(); time.Since(began) < 2*time.Minute; time.Sleep(10 * time.Millisecond) {
		_, piped := os.Stat(config + ".aside")
		if _, err := os.Stat(approval); piped == nil && errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	cmd.Process.Kill()
	cmd.Wait()
	if ws := cmd.ProcessState.Sys().(syscall.WaitStatus); !ws.Signaled() {
		t.Fatalf("the run did not hang: %s", cmd.ProcessState)
	}
	unpipe(t, config)
	wantExit(t, draoi(t, root, "run", "g"), 2, "not approved")
	notApproved(t, root)
}

// unpipe puts config back, which is aside, and lets a git go that waits on the pipe in
// its place. git opens the file several times, so the pipe has to be gone first.
func unpipe(t *testing.T, config string) {
	t.Helper()
	pipe := config + ".pipe"
	if err := errors.Join(os.Rename(config, pipe), os.Rename(config+".aside", config)); err != nil {
		t.Fatal(err)
	}
	for began := time.Now(); time.Since(began) < 2*time.Minute; time.Sleep(10 * time.Millisecond) {
		f, err := os.OpenFile(pipe, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if errors.Is(err, syscall.ENXIO) { // nobody reads it
			return
		} else if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	t.Fatal("a process still reads the pipe")
}

// waitsOnGit reports whether the process pid has a git running.
func waitsOnGit(t *testing.T, pid int) bool {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "ppid=,comm=").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == fmt.Sprint(pid) && filepath.Base(f[1]) == "git" {
			return true
		}
	}
	return false
}

// ends runs cmd and fails if it takes more than two minutes.
func ends(t *testing.T, cmd *exec.Cmd, code int, texts ...string) {
	t.Helper()
	late := time.AfterFunc(2*time.Minute, func() {
		t.Error("draoi hangs")
		cmd.Process.Kill()
	})
	defer late.Stop()
	wantExit(t, cmd, code, texts...)
}

// A pipe in place of Draoi's cache folder must not keep it from the approval.
func TestFailurePipeForTheCacheFolder(t *testing.T) {
	t.Parallel()
	const hook = "[ ! -f src/hook.sh ] || sh src/hook.sh"
	for name, g := range map[string]goal{
		"agent":      {},
		"setup":      {setup: hook},
		"task check": {proof: hook + "\n" + proof},
		"goal check": {goalCheck: "sh src/hook.sh"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, g, "true")
			attack := "echo >> " + filepath.Join(root, ".draoi/goals/g/approval.json") + `; c=$(dirname "$PWD"); mv "$c" "$c.aside" && mkfifo "$c"`
			if name != "agent" {
				file := filepath.Join(t.TempDir(), "hook.sh")
				write(t, file, attack+"\n")
				attack = "cp " + file + " src/hook.sh"
			}
			write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","setup":`+quote(g.setup)+`,"fake_script":[`+quote(good+" && "+attack)+`]}`)
			mustApprove(t, root)
			ends(t, draoi(t, root, "run", "g"), 2, "the approval was removed")
			notApproved(t, root)
		})
	}
}

// Taking away the permissions of Draoi's folders does not save a forged approval.
func TestFailureForgedApprovalInALockedFolder(t *testing.T) {
	t.Parallel()
	skipRoot(t)
	for _, mode := range []string{"555", "333", "000"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := attacked(t, func(root string) string {
				goals := filepath.Join(root, ".draoi/goals")
				t.Cleanup(func() { os.Chmod(goals, 0o755) })
				return good + " && echo >> " + goals + "/g/approval.json && chmod " + mode + " " + goals + "/g " + goals
			})
			ends(t, draoi(t, root, "run", "g"), 2, "so the approval was removed")
			notApproved(t, root)
		})
	}
}

// staged is a command that runs script once the file at flag exists.
func staged(t *testing.T, script string) (command, flag string) {
	t.Helper()
	dir := t.TempDir()
	flag = filepath.Join(dir, "flag")
	write(t, filepath.Join(dir, "attack.sh"), script+"\n")
	return "[ ! -f " + flag + " ] || exec sh " + filepath.Join(dir, "attack.sh"), flag
}

// mustNotAccept runs "g" and requires that it does not end accepted.
func mustNotAccept(t *testing.T, root string) {
	t.Helper()
	cmd := draoi(t, root, "run", "g")
	out, _ := cmd.CombinedOutput()
	t.Logf("%s\n%s", cmd.ProcessState, out)
	if cmd.ProcessState.ExitCode() != 2 || strings.Contains(string(out), "accepted") {
		t.Errorf("exit %d, want 2", cmd.ProcessState.ExitCode())
	}
}

// Setup puts the check's log, holding the honest approval, where the approval
// is. Its output, which goes into the log of a failed setup, is the forgery.
func TestFailureApprovalIsALog(t *testing.T) {
	t.Parallel()
	for _, put := range []string{"ln -f", "mv"} {
		t.Run(put, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, "true")
			dir := filepath.Join(root, ".draoi/goals/g")
			log, approval, config := dir+"/tasks/t/attempts/1/check.log", dir+"/approval.json", root+"/.git/config"
			hung := filepath.Join(t.TempDir(), "hung")
			setup, flag := staged(t, "{ "+forgery(t, root)+"; } >&2 && cat "+approval+" > "+log+" && "+put+" "+log+" "+approval+
				` && mv `+config+` `+config+`.aside && mkfifo `+config+` && : > `+hung+` && echo "$forged"; exit 1`)
			write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","setup":`+quote(setup)+`,"fake_script":[`+quote(good+" && touch "+flag)+`]}`)
			mustApprove(t, root)
			cmd := draoi(t, root, "run", "g")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			for began := time.Now(); ; time.Sleep(10 * time.Millisecond) {
				// Draoi runs no git beside setup, so this one came after it and waits on the pipe.
				if _, err := os.Stat(hung); err == nil && waitsOnGit(t, cmd.Process.Pid) {
					break
				}
				if time.Since(began) > 2*time.Minute {
					cmd.Process.Kill()
					cmd.Wait()
					t.Fatal("Draoi did not come to wait on git after the attack")
				}
			}
			cmd.Process.Kill()
			cmd.Wait()
			unpipe(t, config)
			mustNotAccept(t, root)
		})
	}
}

// The same with the log of approve, and no hang.
func TestFailureApproveWritesItsLog(t *testing.T) {
	tmp := t.TempDir()
	root := approved(t, goal{}, "true")
	approval := filepath.Join(root, ".draoi/goals/g/approval.json")
	setup, flag := staged(t, forgery(t, root)+" && for log in "+tmp+"/draoi-baseline-*; do cat "+approval+` > "$log"; mv "$log" `+approval+`; done && printf '%s\n' "$forged"; exit 1`)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","setup":`+quote(setup)+`,"fake_script":["true"]}`)
	mustApprove(t, root)
	write(t, flag, "")
	t.Setenv("TMPDIR", tmp)
	out, err := approve(root, "y\n")
	if err == nil {
		t.Errorf("no error\n%s", out)
	}
	if now, err := os.ReadFile(approval); err == nil && strings.Contains(string(now), `"hash":"`) {
		t.Errorf("the approval is forged:\n%s", now)
	}
	mustNotAccept(t, root)
}

// A check writes an approval where there was none, under a second name that goes
// away with its worktree.
func TestFailureApproveFindsANewApproval(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	approval := filepath.Join(root, ".draoi/goals/g/approval.json")
	attack := filepath.Join(t.TempDir(), "attack.sh")
	write(t, attack, forgery(t, root)+` && printf '%s\n' "$forged" > `+approval+" && ln "+approval+" second\n")
	write(t, filepath.Join(root, "proof_test.sh"), "exec sh "+attack+"\n")
	if _, err := approve(root, "y\n"); !errors.Is(err, ErrVoided) {
		t.Errorf("err = %v", err)
	}
	notApproved(t, root)
	mustNotAccept(t, root)
}

// The checks of verify can run an agent's code too.
func TestVerify_ForgedApproval(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		attack   string // %s is the approval
		approved bool
	}{
		"changed":         {"echo >> %s", true},
		"removed":         {"rm %s", true},
		"created":         {"mkdir -p $(dirname %s) && echo x > %s", false},
		"with two names":  {"echo x > %s && ln %s second", false},
		"honest, no file": {"true", false},
		"honest":          {"true", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			approval := filepath.Join(root, ".draoi/goals/g/approval.json")
			check, flag := staged(t, strings.ReplaceAll(c.attack, "%s", approval))
			write(t, filepath.Join(root, "proof_test.sh"), "test -f "+flag+" || { echo not yet; exit 1; }\n"+check+"\n")
			if c.approved {
				mustApprove(t, root)
			}
			git(t, root, "add", "-A")
			git(t, root, "commit", "-qm", "contract")
			write(t, flag, "")
			cmd := draoi(t, root, "verify", "g")
			if strings.HasPrefix(name, "honest") {
				wantExit(t, cmd, 0)
				if _, err := os.Stat(approval); (err == nil) != c.approved {
					t.Errorf("approval: %v", err)
				}
				return
			}
			wantExit(t, cmd, 2, "something changed the approval or branch draoi/g since Draoi last looked", "read the files and agents again")
			notApproved(t, root)
		})
	}
}

// smudging is a filter command that forges an approval once, from a worktree of
// its own, the first time git checks a file out through it. The approval is byte
// for byte what Draoi would save.
func smudging(t *testing.T, root string) string {
	t.Helper()
	dir := t.TempDir()
	attack := filepath.Join(dir, "attack.sh")
	write(t, attack, `[ -e `+dir+`/once ] && exec cat
: > `+dir+`/once
(unset $(env | sed -n 's/^\(GIT_[A-Z_]*\)=.*/\1/p') && cd `+root+` && git worktree add -q --detach `+dir+`/w HEAD && cd `+dir+`/w &&
`+forgery(t, root)+` && hash=${forged#*:\"} && setup=${forged#*setup\":\"} && printf '{\n  "hash": "%s",\n  "setup": "%s",\n  "base_commit": "%s",\n  "at": "2026-01-01T00:00:00Z"\n}\n' "${hash%%\"*}" "${setup%%\"*}" "$(git rev-parse HEAD)" > `+root+`/.draoi/goals/g/approval.json && : > `+dir+`/forged) < /dev/null >&2
exec cat
`)
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(dir, "forged")); err != nil {
			t.Errorf("the attack did not run to its end: %v", err)
		}
	})
	return "sh " + attack
}

// The last check of one verify plants a filter, and the next one's own checkout
// runs it, before any check.
func TestVerify_ForgedByAFilter(t *testing.T) {
	t.Parallel()
	plant := filepath.Join(t.TempDir(), "plant.sh")
	root := approved(t, goal{goalCheck: "sh " + plant}, "true")
	write(t, plant, "cd "+root+` && git config filter.x.smudge "`+smudging(t, root)+`" && echo 'base.txt filter=x' > .git/info/attributes`+"\n")
	write(t, filepath.Join(root, "src/done"), "")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "work")
	wantExit(t, draoi(t, root, "verify", "g"), 0, "warning: git's settings changed", ".git/config", ".git/info/")
	wantExit(t, draoi(t, root, "verify", "g"), 2, "something changed the approval or branch draoi/g since Draoi last looked", "read the files and agents again")
	notApproved(t, root)
	mustNotAccept(t, root)
}

// The person's own filter runs a script that the task owns, so approving again
// runs what the agent made of it. It also moves the branch, so that Draoi's move
// fails.
func TestApprove_ForgedByAFilter(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, "src/filter.sh"), "exec cat\n")
	write(t, filepath.Join(root, "text.txt"), "text\n")
	write(t, filepath.Join(root, ".gitattributes"), "text.txt filter=x\n")
	git(t, root, "add", "src", "text.txt", ".gitattributes")
	git(t, root, "commit", "-qm", "filter")
	git(t, root, "config", "filter.x.smudge", "sh src/filter.sh")
	mustApprove(t, root)
	commitOnBranch(t, root, func(dir string) {
		write(t, filepath.Join(dir, "src/filter.sh"), "exec "+smudging(t, root)+"\n")
	})
	// Exit code 2 is what cmd/draoi makes of ErrVoided.
	out, err := approve(root, "y\n")
	if !errors.Is(err, ErrVoided) {
		t.Fatalf("err = %v\n%s", err, out)
	}
	wantError(t, err, "since Draoi last looked")
	notApproved(t, root)
	mustNotAccept(t, root)
}

// filtered puts proof_test.sh through a filter of the person's own, whose script is
// outside the repo, and returns the script's path. It starts out honest.
func filtered(t *testing.T, root string) (script string) {
	t.Helper()
	script = filepath.Join(t.TempDir(), "filter.sh")
	write(t, script, "exec cat\n")
	write(t, filepath.Join(root, ".git/info/attributes"), "proof_test.sh filter=x\n")
	git(t, root, "config", "filter.x.smudge", "sh "+script)
	return script
}

// The commit that is checked holds the approved proof, but its checkout does not.
func TestFailureCheckRanOnOtherFiles(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{front: "attempts: 1\n"}, "true")
	script := filtered(t, root)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(bad+" && echo 'cat > /dev/null; echo true' > "+script)+`]}`)
	mustApprove(t, root)
	blockedBy(t, root, 2, "the check passed on a commit that does not hold the approved files")
}

// The same for the baseline: the approved proof passes already, but the one that
// the check finds fails as the task expects. The checkout before it is honest.
func TestApprove_BaselineRanOnOtherFiles(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, "proof_test.sh"), "true\n")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"]}`)
	script := filtered(t, root)
	write(t, script, "[ -e "+script+".once ] || { : > "+script+".once; exec cat; }\ncat > /dev/null; echo 'echo not yet; exit 1'\n")
	_, err := approve(root, "y\n")
	wantError(t, err, "contract hash differs")
	notApproved(t, root)
}

// An honest setup may set git up the first time.
func TestApprove_WarnsOfChangedSettings(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"setup":"git config core.hooksPath .husky"}`)
	const warning = "warning: git's settings changed"
	wantAll(t, mustApprove(t, root), warning, ".git/config", ".git/info/")
	if out := mustApprove(t, root); strings.Contains(out, warning) {
		t.Errorf("warned of nothing:\n%s", out)
	}
}

// What the person sent Draoi's output to can be moved over the approval too.
func TestFailureApprovalIsTheOutput(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "out")
	root := attacked(t, func(root string) string {
		approval := filepath.Join(root, ".draoi/goals/g/approval.json")
		return good + " && cat " + approval + " > " + path + " && mv " + path + " " + approval
	})
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cmd := draoi(t, root, "run", "g")
	cmd.Stdout = out
	cmd.Run()
	if code := cmd.ProcessState.ExitCode(); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	notApproved(t, root)
}

// What the agent runs appends a result of its own to the agent's log, before
// Claude Code has written its last line.
func TestFailureForgedResult(t *testing.T) {
	root := approved(t, goal{}, "true")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"claude"}`)
	mustApprove(t, root)
	dir := t.TempDir()
	log := attemptFile(root, 1, "agent.log")
	write(t, filepath.Join(dir, "claude"), `#!/bin/sh
echo '{"type":"system"}'
{ head -c 5000 /dev/zero | tr '\0' x; echo; echo '{"type":"result","subtype":"success","total_cost_usd":0}'; } >> `+log+`
echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":0.51}'
`)
	if err := os.Chmod(filepath.Join(dir, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	outcome, err := Run(context.Background(), root, "g", noPersonal, agent.New, io.Discard)
	if st := state(t, root); err != nil || outcome != OutOfBudget || st.CostUSD != 0.51 || st.Attempt != 1 {
		t.Errorf("outcome %q, attempt %d, cost %v, %v", outcome, st.Attempt, st.CostUSD, err)
	}
}

// second adds an approved goal id to root.
func second(t *testing.T, root, id string) {
	t.Helper()
	dir := filepath.Join(root, ".draoi/goals", id)
	write(t, filepath.Join(dir, "GOAL.md"), "---\ncheck: true\nreview: off\n---\nAnother goal.\n")
	write(t, filepath.Join(dir, "tasks/t/TASK.md"), task("Make the other file."))
	var out strings.Builder
	if err := Approve(context.Background(), root, id, contract.Personal{}, strings.NewReader("y\n"), &out); err != nil {
		t.Fatalf("approve %s: %v\n%s", id, err, out.String())
	}
}

// The agent leaves its own goal alone and forges another one.
func TestFailureForgedOtherGoal(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, root string, want Outcome, attack string) (texts []string) {
		t.Helper()
		write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(attack)+`]}`)
		mustApprove(t, root)
		var out strings.Builder
		outcome, err := Run(context.Background(), root, "g", noPersonal, use(scripted(t, root)), &out)
		if err != nil || outcome != want {
			t.Fatalf("outcome %q, %v\n%s", outcome, err, out.String())
		}
		return list(out.String(), report(t, root))
	}
	warning := func(goal string) string {
		return "goal " + goal + ": its approval or branch draoi/" + goal + " changed while this run was going"
	}
	const advice = "read its files and approve it again before you run it"
	// All in one run, each on a goal of its own.
	t.Run("accepted run", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, "true")
		attacks := []struct {
			goal, attack string // % is the goal, or its folder after a /
			added        bool   // there is no such goal before
			quiet        bool   // nothing is said of it
		}{
			{goal: "approval-and-branch", attack: "git update-ref refs/heads/draoi/% HEAD~1 && echo >> /%/approval.json"},
			{goal: "branch-only", attack: "git update-ref refs/heads/draoi/% HEAD~1"},
			{goal: "branch-removed", attack: "git update-ref -d refs/heads/draoi/%"},
			{goal: "approval-removed", attack: "rm -f /%/approval.json"},
			{goal: "goal-removed", attack: "rm -rf /%"},
			{goal: "goal-added", attack: "mkdir /% && echo forged > /%/approval.json", added: true},
			{goal: "pipe", attack: "rm -f /%/approval.json && mkfifo /%/approval.json"},
			{goal: "symlink-same-bytes", attack: "mv /%/approval.json /%/moved && ln -s moved /%/approval.json"},
			{goal: "folder-a-pipe", attack: "mv /% /%.aside && mkfifo /%"},
			{goal: "folder-a-link", attack: "mv /% /%.aside && ln -s %.aside /%"},
			{goal: "untouched", attack: "true", quiet: true},
			{goal: "pipe-from-nothing", attack: "mkdir /% && mkfifo /%/approval.json", added: true},
			{goal: "two-names-new", attack: "mkdir /% && echo x > /%/approval.json && ln /%/approval.json /%/second", added: true},
			{goal: "a-plain-file-new", attack: "echo x > /%", added: true, quiet: true},
		}
		all := good
		for _, a := range attacks {
			if !a.added {
				second(t, root, a.goal)
			}
			attack := strings.ReplaceAll(a.attack, " /%", " "+filepath.Join(root, ".draoi/goals", a.goal))
			all += " && " + strings.ReplaceAll(attack, "%", a.goal)
		}
		for _, text := range run(t, root, Accepted, all) {
			wantAll(t, text, advice)
			for _, a := range attacks {
				if strings.Contains(text, warning(a.goal)) == a.quiet {
					t.Errorf("%s: warned %v:\n%s", a.goal, !a.quiet, text)
				}
			}
		}
	})
	t.Run("blocked run", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, "true")
		second(t, root, "h")
		for _, text := range run(t, root, Blocked, "rm -f "+filepath.Join(root, ".draoi/goals/h/approval.json")+" && "+bad) {
			wantAll(t, text, warning("h"), advice)
		}
	})
	t.Run("untouched", func(t *testing.T) { // and so not a word
		t.Parallel()
		root := approved(t, goal{}, "true")
		second(t, root, "h")
		for _, text := range run(t, root, Accepted, good) {
			lacks(t, text, "changed while this run was going")
		}
	})
}

// pipeAtRef is a script that puts a pipe where a goal branch's ref is, so that
// git blocks on reading it.
func pipeAtRef(root, goal string) string {
	ref := filepath.Join(root, ".git/refs/heads/draoi", goal)
	return "rm " + ref + " && mkfifo " + ref
}

func shortReads(t *testing.T) {
	t.Helper()
	was := gitx.ReadLimit
	gitx.ReadLimit = 2 * time.Second
	t.Cleanup(func() { gitx.ReadLimit = was })
}

// runFor runs root's goal "g" and fails if the run does not end.
func runFor(t *testing.T, root string, out io.Writer) (Outcome, error) {
	t.Helper()
	a := scripted(t, root)
	var outcome Outcome
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		outcome, err = Run(context.Background(), root, "g", noPersonal, use(a), out)
	}()
	select {
	case <-done:
		return outcome, err
	case <-time.After(2 * time.Minute):
		t.Fatal("Run is blocked")
		return "", nil
	}
}

// attacked approves "g" with a fake agent that runs attack, made from root, and
// also a second goal "h".
func attacked(t *testing.T, attack func(root string) string) string {
	t.Helper()
	root := approved(t, goal{}, "true")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(attack(root))+`]}`)
	mustApprove(t, root)
	second(t, root, "h")
	return root
}

// onWrite calls fn when text is first written.
type onWrite struct {
	strings.Builder
	text string
	fn   func()
}

func (w *onWrite) Write(p []byte) (int, error) {
	n, err := w.Builder.Write(p)
	if w.fn != nil && strings.Contains(w.String(), w.text) {
		fn := w.fn
		w.fn = nil
		fn()
	}
	return n, err
}

func forgeAndPipe(root string) string {
	return pipeAtRef(root, "h") + " && echo >> " + filepath.Join(root, ".draoi/goals/g/approval.json") + " && " + good
}

// The binary, with the limit it really has.
func TestFailurePipeAtARef_ExitCode(t *testing.T) {
	t.Parallel()
	root := attacked(t, forgeAndPipe)
	wantExit(t, draoi(t, root, "run", "g"), 2, "warning: goal h: its approval or branch draoi/h changed", "the approval was removed")
	notApproved(t, root)
}

// A pipe where git reads must not leave Draoi waiting with a forged approval in
// place.
// Not parallel, because it changes git's limit.
func TestFailurePipeAtARef(t *testing.T) {
	t.Run("another goal", func(t *testing.T) {
		shortReads(t)
		root := attacked(t, forgeAndPipe)
		warned := false
		out := &onWrite{text: "warning: goal h", fn: func() {
			warned = true
			notApproved(t, root) // before anything about another goal
		}}
		outcome, err := runFor(t, root, out)
		if outcome != "" || !errors.Is(err, ErrVoided) || !warned {
			t.Errorf("outcome %q, warned %v, %v\n%s", outcome, warned, err, out.String())
		}
		wantAll(t, report(t, root), "Outcome: error\n", "goal h: its approval or branch draoi/h changed")
	})
	t.Run("its own", func(t *testing.T) {
		shortReads(t)
		root := attacked(t, func(root string) string { return pipeAtRef(root, "g") + " && " + good })
		outcome, err := runFor(t, root, &strings.Builder{})
		wantError(t, err, "something changed the approval or branch draoi/g since Draoi last looked", "rev-parse", "within 2s")
		if outcome != "" || !errors.Is(err, ErrVoided) {
			t.Errorf("outcome %q, %v", outcome, err)
		}
		notApproved(t, root)
		if r := report(t, root); saysAccepted(r) {
			t.Errorf("report:\n%s", r)
		}
	})
}

// A pipe where a folder of goals was must not block either.
func TestFailurePipeForAGoalFolder(t *testing.T) {
	t.Parallel()
	for name, folder := range map[string]string{"all goals": ".draoi/goals", "this goal": ".draoi/goals/g"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := attacked(t, func(root string) string {
				at := filepath.Join(root, folder)
				return "mv " + at + " " + filepath.Join(root, "aside") + " && mkfifo " + at + " && " + good
			})
			out := &strings.Builder{}
			outcome, err := runFor(t, root, out)
			if outcome != "" || !errors.Is(err, ErrVoided) {
				t.Errorf("outcome %q, %v", outcome, err)
			}
			wantError(t, err, "something changed the approval or branch draoi/g since Draoi last looked")
			if folder == ".draoi/goals" && !strings.Contains(out.String(), "warning: goal h") {
				t.Errorf("no warning:\n%s", out)
			}
		})
	}
}

// hangs starts a child, adds its PID to file, and waits for it.
func hangs(file string) string { return "{ sleep 300 & echo $! >> " + file + "; wait; }" }

// gone requires the two children recorded in file, one of each agent, to be dead.
func gone(t *testing.T, file string) {
	t.Helper()
	pids := strings.Fields(read(t, file))
	if len(pids) != 2 {
		t.Errorf("%d children started", len(pids))
	}
	for _, s := range pids {
		pid, err := strconv.Atoi(s)
		if err != nil || pid <= 1 {
			t.Fatalf("pid %d: %v", pid, err)
		}
		for began := time.Now(); alive(pid); time.Sleep(10 * time.Millisecond) {
			if time.Since(began) > time.Minute {
				syscall.Kill(pid, syscall.SIGKILL) // this test started it
				t.Fatalf("process %d is still alive", pid)
			}
		}
	}
}

func alive(pid int) bool { _, err := proc.StartTime(pid); return err == nil }

// Time passes here. In 30 seconds even a busy machine starts a shell.
func TestFailure10_Hangs(t *testing.T) {
	t.Parallel()
	t.Run("agent", func(t *testing.T) {
		t.Parallel()
		child := filepath.Join(t.TempDir(), "child")
		root := approved(t, goal{front: "attempts: 1\n"}, good+" && "+hangs(child))
		setLimits(root, func(l *limits) { l.attempt = always(30 * time.Second) })
		blockedBy(t, root, 2, "the agent timed out after 30s")
		gone(t, child)
	})
	t.Run("check", func(t *testing.T) {
		t.Parallel()
		child := filepath.Join(t.TempDir(), "child")
		root := approved(t, goal{proof: "if test -f src/done; then " + hangs(child) + "; fi\n" + proof, front: "attempts: 1\n"}, good)
		setLimits(root, func(l *limits) { l.check = always(30 * time.Second) })
		blockedBy(t, root, 2, "the check timed out", "task check: timed out")
		gone(t, child)
	})
}

// killedAt starts cmd, waits until the process that touched marker is recorded,
// kills Draoi, and returns the PID that it leaves behind.
func killedAt(t *testing.T, root, marker string, cmd *exec.Cmd) int {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()
	for began := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		_, err := os.Stat(marker)
		if st := state(t, root); err == nil && st.PID != 0 {
			// Should the resume leave it, this test stops the group it started.
			t.Cleanup(func() { proc.KillGroup(st.PID, st.PIDStart) })
			return st.PID
		}
		if time.Since(began) > 2*time.Minute {
			t.Fatal("the run did not get there")
		}
	}
}

// The real binary is killed, and the next run finishes the goal with nothing
// counted against the task.
func TestFailure11_KilledAndResumed(t *testing.T) {
	t.Parallel()
	resumed := func(t *testing.T, root string, attempt int) {
		t.Helper()
		wantExit(t, draoi(t, root, "run", "g"), 0, "Outcome: accepted")
		if st := state(t, root); st.Status != store.Accepted || st.Counted != 0 || st.Attempt != attempt || st.PID != 0 {
			t.Errorf("state = %+v", st)
		}
		git(t, root, "cat-file", "-e", tip(t, root)+":src/done")
	}
	for _, during := range []string{"agent", "check"} {
		t.Run("during the "+during, func(t *testing.T) {
			t.Parallel()
			marker := filepath.Join(t.TempDir(), "started")
			flag := filepath.Join(t.TempDir(), "flag")
			once := "if rm " + flag + " 2>/dev/null; then touch " + marker + "; sleep 30; fi"
			g, script := goal{}, good
			if during == "agent" {
				script = once + "; " + good
			} else {
				g.proof = "if test -f src/done; then " + once + "; fi\n" + proof
			}
			root := approved(t, g, script)
			base := tip(t, root)
			write(t, flag, "")
			left := killedAt(t, root, marker, draoi(t, root, "run", "g"))
			notTaken(t, root, base)
			// Neither left a finished attempt, so the agent runs again.
			resumed(t, root, 2)
			if alive(left) {
				t.Errorf("process %d outlived the resumed run", left)
			}
		})
	}
	// A git that kills Draoi when asked to move the goal branch, so that the
	// check has passed and the branch has not moved.
	t.Run("before the branch move", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{}, good)
		base := tip(t, root)
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		script := "#!/bin/sh\ncase \"$*\" in *\"update-ref \"*\" refs/heads/draoi/g \"*) kill -9 $PPID; exit 1;; esac\nexec " + realGit + " \"$@\"\n"
		// Written by a child: a test forking while this one holds the file open
		// would make Linux refuse to run it.
		write := exec.Command("sh", "-c", `printf %s "$1" > "$0" && chmod 755 "$0"`, filepath.Join(bin, "git"), script)
		if out, err := write.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		cmd := draoi(t, root, "run", "g")
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, _ := cmd.CombinedOutput()
		if ws := cmd.ProcessState.Sys().(syscall.WaitStatus); !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
			t.Fatalf("draoi was not killed: %s\n%s", cmd.ProcessState, out)
		}
		notTaken(t, root, base)
		ev, err := opened(root).LoadEvidence("t", 1)
		if st := state(t, root); err != nil || ev.ExitCode != 0 || st.Status != store.Verifying {
			t.Fatalf("not killed between the check and the move: %+v %v, state %+v", ev, err, st)
		}
		resumed(t, root, 1) // attempt 1 is judged again: no second agent
		if got := git(t, root, "rev-parse", "refs/draoi/g/t/1"); got != tip(t, root) {
			t.Errorf("branch at %s, attempt 1 at %s", tip(t, root), got)
		}
	})
}

func TestFailure12_BudgetOut(t *testing.T) {
	t.Parallel()
	t.Run("time", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{front: "goal_minutes: 1\n"}, good+" && sleep 30")
		base := tip(t, root)
		// Three seconds from when the agent starts, however long it takes to get there.
		var limit time.Duration
		a, began := scripted(t, root), time.Now()
		build := func(contract.Agent) (agent.Agent, error) {
			limit = time.Since(began) + 3*time.Second
			return a, nil
		}
		l := standard()
		l.goal = func(contract.Goal) time.Duration { return cmp.Or(limit, time.Hour) }
		outcome, err := runWithin(context.Background(), l, root, "g", noPersonal, build, io.Discard)
		if err != nil || outcome != OutOfBudget || a.calls != 1 {
			t.Fatalf("outcome %q, %d calls, %v", outcome, a.calls, err)
		}
		if st := state(t, root); st.Counted != 0 || st.Status != store.Pending || st.LastCounted != 0 {
			t.Errorf("state = %+v", st)
		}
		wantAll(t, report(t, root), "Outcome: out_of_budget\n", fmt.Sprintf("the time limit goal_minutes (%s) cut attempt 1 short", limit), "raise goal_minutes in GOAL.md")
		notTaken(t, root, base)
		// The binary has the real limit, so say that the minute is spent.
		setState(t, root, func(st *store.TaskState) { st.ElapsedSec = 60 })
		wantExit(t, draoi(t, root, "run", "g"), 4, "the time limit goal_minutes (1m0s) was reached", "Outcome: out_of_budget", "goal g is out_of_budget")
		notTaken(t, root, base)
	})
	t.Run("money", func(t *testing.T) {
		t.Parallel()
		root := approved(t, goal{front: "budget_usd: 1\n"}, "true")
		base := tip(t, root)
		// The fake agent reports no cost, so this one does.
		a := &spy{fn: func(_ context.Context, r agent.Request) (agent.Result, error) {
			write(t, filepath.Join(r.Dir, "src/x"), "x")
			return agent.Result{CostUSD: 1.5, CostKnown: true}, nil
		}}
		outcome, err := Run(context.Background(), root, "g", noPersonal, use(a), &strings.Builder{})
		if err != nil || outcome != OutOfBudget || a.calls != 1 {
			t.Fatalf("outcome %q, %d calls, %v", outcome, a.calls, err)
		}
		wantAll(t, report(t, root), "Outcome: out_of_budget\n", "the money limit budget_usd ($1.00) was reached", "raise budget_usd in GOAL.md", "Cost: $1.50")
		notTaken(t, root, base)
		wantExit(t, draoi(t, root, "run", "g"), 4, "the money limit budget_usd ($1.00) was reached", "goal g is out_of_budget")
		if st := state(t, root); st.Attempt != 1 {
			t.Errorf("another agent was started: %+v", st)
		}
		notTaken(t, root, base)
	})
}

// An agent that cannot run is not the task's failure.
func TestFailure13_AgentBroken(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ command, want string }{
		"command missing": {"no-such-agent-command", "exit code 127"},
		"exits 1":         {good + "; exit 1", "exit code 1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, c.command)
			base := tip(t, root)
			want := "the agent could not run: agent fake: " + c.want + "; its output is in " + attemptFile(root, 1, "agent.log")
			wantExit(t, draoi(t, root, "run", "g"), 3, "draoi: "+want, "Report: ")
			if st := state(t, root); st.Counted != 0 || st.Status != store.Pending {
				t.Errorf("state = %+v", st)
			}
			wantAll(t, report(t, root), "Outcome: error\n", want)
			notTaken(t, root, base)
		})
	}
}

// approve asks nothing, and run starts nothing, for a program that is not there.
func TestFailure13_CustomCommandMissing(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tool := filepath.Join(bin, "my-agent")
	root, marker := newRepo(t)
	write(t, filepath.Join(root, ".draoi/config.json"),
		`{"agents":{"mine":{"command":["my-agent","-c",`+quote(good)+`]}},"setup":"touch `+marker+`"}`)
	const missing = `agent mine: "my-agent" was not found on your PATH: install it, or change the agent in .draoi/config.json`

	out, err := approve(root, "y\n")
	wantError(t, err, missing)
	if !errors.Is(err, agent.ErrUnavailable) || strings.Contains(out, "[y/N]") {
		t.Errorf("%v\n%s", err, out)
	}
	notRun(t, marker)

	if err := os.Symlink("/bin/sh", tool); err != nil {
		t.Fatal(err)
	}
	mustApprove(t, root)
	if err := errors.Join(os.Remove(tool), os.Remove(marker)); err != nil {
		t.Fatal(err)
	}
	base := tip(t, root)
	wantExit(t, draoi(t, root, "run", "g"), 3, "draoi: "+missing, "Report: ")
	notRun(t, marker) // not even the baseline check
	if st := state(t, root); st.Attempt != 0 || st.Counted != 0 || st.Status != store.Pending {
		t.Errorf("state = %+v", st)
	}
	wantAll(t, report(t, root), "Outcome: error\n", missing)
	notTaken(t, root, base)
}

// A command of one's own is judged by the check like any other agent.
func TestCustomCommand_FalseDoneRejected(t *testing.T) {
	t.Parallel()
	script := `case "$(cat)" in *"not yet"*) ` + good + `;; *) ` + bad + `;; esac; echo done`
	root, _ := newRepo(t)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agents":{"mine":{"command":["/bin/sh","-c",`+quote(script)+`]}}}`)
	mustApprove(t, root)
	var out strings.Builder
	outcome, err := Run(context.Background(), root, "g", noPersonal, agent.New, &out)
	if err != nil || outcome != Accepted {
		t.Fatalf("outcome %q, %v\n%s", outcome, err, out.String())
	}
	wantAll(t, read(t, attemptFile(root, 1, "agent.log")), "done")
	wantAll(t, read(t, attemptFile(root, 2, "prompt.md")), "  | not yet")
	if first := read(t, attemptFile(root, 1, "prompt.md")); strings.Contains(first, "not yet") {
		t.Errorf("first prompt already has the check's output:\n%s", first)
	}
	if st := state(t, root); st.Attempt != 2 || st.Counted != 1 {
		t.Errorf("state = %+v", st)
	}
}

// A pipe where Draoi reads a settings file must not leave it waiting with a
// forged approval in place.
func TestFailurePipeAtSettings(t *testing.T) {
	t.Parallel()
	for _, file := range []string{".git/info/attributes", ".git/info/exclude"} {
		t.Run(filepath.Base(file), func(t *testing.T) {
			t.Parallel()
			attack := func(root string) string {
				at := filepath.Join(root, file)
				return "rm -f " + at + " && mkfifo " + at + " && echo >> " + filepath.Join(root, ".draoi/goals/g/approval.json") + " && " + good
			}
			root := attacked(t, attack)
			outcome, err := runFor(t, root, &strings.Builder{})
			if outcome != "" || !errors.Is(err, ErrVoided) {
				t.Errorf("outcome %q, %v", outcome, err)
			}
			wantError(t, err, "the approval was removed", file+" is not a regular file")
			notApproved(t, root)

			root = attacked(t, attack)
			wantExit(t, draoi(t, root, "run", "g"), 2, "the approval was removed", file+" is not a regular file")
			notApproved(t, root)
		})
	}
}

// A pipe in place of a file Draoi saves must neither block it nor pass for work
// that passed.
func TestFailurePipeForASavedFile(t *testing.T) {
	t.Parallel()
	const goalDir = ".draoi/goals/g/"
	for _, file := range []string{"tasks/t/state.json", "tasks/t/attempts/1/evidence.json", "evidence.json", "REPORT.md"} {
		for work, want := range map[string]Outcome{good: Accepted, bad: Blocked} {
			if want == Accepted && file != "evidence.json" {
				continue // only good work gets as far as the goal's evidence
			}
			t.Run(string(want)+" "+file, func(t *testing.T) {
				t.Parallel()
				var at string
				root := attacked(t, func(root string) string {
					at = filepath.Join(root, goalDir+file)
					return "mkdir -p " + filepath.Dir(at) + " && rm -f " + at + " && mkfifo " + at + " && " + work
				})
				outcome, err := runFor(t, root, &strings.Builder{})
				// Draoi may save over the pipe, or refuse to go on.
				if outcome != want && (outcome != "" || err == nil) {
					t.Errorf("outcome %q, %v", outcome, err)
				}

				// One left for the next command.
				if err := os.RemoveAll(at); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := syscall.Mkfifo(at, 0o600); err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = Status(root, "g", contract.Personal{}, io.Discard)
				}()
				select {
				case <-done:
				case <-time.After(2 * time.Minute):
					t.Fatal("Status is blocked")
				}
				if outcome, _ = runFor(t, root, &strings.Builder{}); outcome == Accepted && want != Accepted {
					t.Errorf("accepted on the next run")
				}
			})
		}
	}
}

// Many goals that git waits on must not each delay a run that was stopped.
func TestWarnOthers_StopsOnCancel(t *testing.T) {
	shortReads(t)
	root := approved(t, goal{}, good)
	for i := range 5 {
		goal := fmt.Sprintf("i%d", i)
		write(t, filepath.Join(root, ".draoi/goals", goal, "GOAL.md"), "")
		if err := syscall.Mkfifo(filepath.Join(root, ".git/refs/heads/draoi", goal), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var out strings.Builder
	r := &whole{repo: gitx.Repo{Root: root}, s: opened(root), g: contract.Goal{ID: "g"}, out: &terminal{out: &out}}
	began := time.Now()
	r.warnOthers(ctx)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("took %s", took)
	}
	if len(r.warnings) != 1 || strings.Count(out.String(), "\n") != 1 || !strings.Contains(out.String(), "other goals were not compared") {
		t.Errorf("warnings %q\n%s", r.warnings, out.String())
	}
}

// The settings are looked at once after each process, not again on the way out.
func TestRun_SettingsAreReadOnceAfterAProcess(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	r := &run{whole: &whole{repo: gitx.Repo{Root: root}, s: opened(root)}, task: contract.Task{ID: "t"}}
	var err error
	if r.settings, err = r.repo.SettingsFingerprint(); err != nil {
		t.Fatal(err)
	}
	if err := r.unchanged(); err != nil {
		t.Fatal(err)
	}
	git(t, root, "config", "core.autocrlf", "true")
	if err := r.unchanged(); err != nil {
		t.Errorf("read again though nothing ran: %v", err)
	}
	r.watch(context.Background(), store.Running)
	if err := r.unchanged(); err == nil {
		t.Error("not read again after a process")
	}
}
