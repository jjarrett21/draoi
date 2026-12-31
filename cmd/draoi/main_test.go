package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/engine"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

var (
	bin, stamped       string // stamped is built the way a release is
	realHome, realPath string // as they were, for the live tests
)

// TestMain builds the binary once and moves HOME, and so git's global config and
// the cache folder, to a temporary place for every test, so they can run at once.
func TestMain(m *testing.M) {
	// approve needs a terminal, so a test that kills one runs it in a copy of itself.
	if root := os.Getenv("DRAOI_TEST_APPROVE"); root != "" {
		if err := engine.Approve(context.Background(), root, "g", contract.Personal{}, strings.NewReader("y\n"), io.Discard); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(func() int {
		realHome, realPath = os.Getenv("HOME"), os.Getenv("PATH")
		home, err := os.MkdirTemp("", "draoi-home-*")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(home)
		bin = filepath.Join(home, "draoi")
		stamped = filepath.Join(home, "draoi-stamped")
		for _, args := range [][]string{{"-o", bin}, {"-o", stamped, "-ldflags", "-X main.version=v9.9.9"}} {
			build := exec.Command("go", append(append([]string{"build"}, args...), ".")...)
			if out, err := build.CombinedOutput(); err != nil {
				panic(fmt.Sprintf("build: %v\n%s", err, out))
			}
		}
		for name, value := range map[string]string{
			"HOME": home, "XDG_CACHE_HOME": filepath.Join(home, "cache"),
			"XDG_CONFIG_HOME": filepath.Join(home, "config"), "GIT_CONFIG_NOSYSTEM": "1",
			"XDG_STATE_HOME": filepath.Join(home, "state"),
		} {
			os.Setenv(name, value)
		}
		stub := filepath.Join(home, "bin") // no test starts a real agent
		if err := os.Mkdir(stub, 0o755); err != nil {
			panic(err)
		}
		for _, program := range []string{"claude", "codex", "cursor-agent"} {
			if err := os.WriteFile(filepath.Join(stub, program), []byte("#!/bin/sh\necho \"a test started $0\" >&2\nexit 1\n"), 0o755); err != nil {
				panic(err)
			}
		}
		os.Setenv("PATH", stub+string(os.PathListSeparator)+os.Getenv("PATH"))
		return m.Run()
	}())
}

// opened is what Draoi has saved about goal "g" of the repo at root.
func opened(root string) *store.Store {
	s, err := store.Open(root, filepath.Join(root, ".git"), "g")
	if err != nil {
		panic(err)
	}
	return s
}

func TestNoRealAgent(t *testing.T) {
	for _, program := range []string{"claude", "codex", "cursor-agent"} {
		if path, err := exec.LookPath(program); err != nil || filepath.Dir(path) != filepath.Join(os.Getenv("HOME"), "bin") {
			t.Errorf("%s is %s, %v", program, path, err)
		}
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	// An empty folder: a refusal must come before the repo is looked for.
	dir := t.TempDir()
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"approve", "g"}, 2, "terminal"},
		{[]string{"approve", "--yes", "g"}, 2, "usage"},
		{[]string{"approve"}, 2, "usage"},
		{[]string{"run"}, 2, "usage"},
		{[]string{"run", "g"}, 3, "not in a git"},
		{[]string{"status"}, 2, "usage"},
		{[]string{"status", "g"}, 3, "not in a git"},
		{[]string{"verify", "g"}, 3, "not in a git"},
		{nil, 2, "usage"},
		{[]string{"waive", "g"}, 2, "draoi waive <goal> <finding>"},
		{[]string{"waive", "g", "1-1", "x"}, 2, "usage"},
		{[]string{"run", "g", "1-1"}, 2, "usage"},
		{[]string{"init"}, 2, "terminal"},
		{[]string{"init", "g"}, 2, "draoi init"},
		{[]string{"doctor"}, 3, "not in a git"},
		{[]string{"doctor", "g"}, 2, "doctor"},
		{[]string{"plan"}, 2, "draoi plan [--small|--large]"},
		{[]string{"plan", "--small"}, 2, "draoi plan [--small|--large]"},
		{[]string{"plan", "--smal", "x"}, 2, "--smal"},
		{[]string{"plan", "--large"}, 2, "draoi plan [--small|--large]"},
		{[]string{"plan", "--large", "--small", "x"}, 2, "leave one of them out"},
		{[]string{"plan", "fix login", "--large"}, 2, "--large goes before the text"},
		{[]string{"plan", "--goal"}, 2, "--goal needs the name of a goal"},
		{[]string{"plan", "--goal", "--large", "x"}, 2, "--goal needs the name of a goal"},
		{[]string{"plan", "--goal", "g"}, 2, "[--goal <goal>] <text>|<file>|-"},
		{[]string{"plan", "x", "--goal", "g"}, 2, "--goal goes before the text"},
		{[]string{"plan", "fix login", "--small"}, 2, "--small goes before the text"},
		{[]string{"plan", "-", "--small"}, 2, "--small goes before the text"},
		{[]string{"plan", "-", "x"}, 2, "draoi plan [--small|--large]"},
	} {
		cmd := exec.Command(bin, c.args...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader("y\n")
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != c.code || !strings.Contains(string(out), c.want) {
			t.Errorf("%q: err = %v, want exit %d saying %q:\n%s", c.args, err, c.code, c.want, out)
		}
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("folder = %v, %v", left, err)
	}
}

const (
	good      = "mkdir -p src && touch src/done"
	taskCheck = "test -f src/done || { echo not yet; exit 1; }"
)

type repo struct {
	goalCheck, taskCheck string
	front                string // extra GOAL.md lines
}

func approvedRepo(t *testing.T, script ...string) string { return repo{}.approved(t, script...) }

// approved makes a repo whose goal "g" is approved for the fake agent's script.
func (r repo) approved(t *testing.T, script ...string) string {
	t.Helper()
	if r.goalCheck == "" {
		r.goalCheck = "true"
	}
	if r.taskCheck == "" {
		r.taskCheck = taskCheck
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(contract.Config{Agent: "fake", FakeScript: script})
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		"base.txt":                       "base\n",
		".draoi/config.json":             string(config),
		".draoi/goals/g/GOAL.md":         "---\ncheck: " + r.goalCheck + "\nreview: off\n" + r.front + "---\nThe goal.\n",
		".draoi/goals/g/tasks/t/TASK.md": "---\ncheck: " + r.taskCheck + "\nexpect_failure: not yet\nno_proof_reason: a test\nowns:\n  - src/\n---\nDo it.\n",
	} {
		write(t, filepath.Join(root, path), content)
	}
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "user.name", "T")
	git(t, root, "config", "user.email", "t@example.com")
	git(t, root, "add", "base.txt")
	git(t, root, "commit", "-qm", "base")
	approveNow(t, root)
	return root
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"--no-optional-locks"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func approveNow(t *testing.T, root string) {
	t.Helper()
	if err := engine.Approve(context.Background(), root, "g", contract.Personal{}, strings.NewReader("y\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
}

// draoi runs the binary to its end.
func draoi(t *testing.T, root string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = root
	out, _ := cmd.CombinedOutput()
	t.Logf("draoi %v: %s\n%s", args, cmd.ProcessState, out)
	return cmd.ProcessState.ExitCode(), string(out)
}

func wantExit(t *testing.T, root string, want int, args []string, texts ...string) string {
	t.Helper()
	code, out := draoi(t, root, args...)
	if code != want {
		t.Errorf("draoi %v: exit %d, want %d:\n%s", args, code, want, out)
	}
	for _, s := range texts {
		if !strings.Contains(out, s) {
			t.Errorf("draoi %v lacks %q:\n%s", args, s, out)
		}
	}
	return out
}

var run1 = []string{"run", "g"}

// start starts "draoi run g" and waits until the process that touches marker
// runs and is recorded.
func start(t *testing.T, root, marker string) *exec.Cmd {
	t.Helper()
	return startWith(t, root, marker, nil)
}

func startWith(t *testing.T, root, marker string, env []string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(bin, run1...)
	cmd.Dir, cmd.Env = root, env
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	waitFor(t, marker)
	for began := time.Now(); state(t, root).PID == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > 20*time.Second {
			t.Fatal("the process was not recorded")
		}
	}
	// Whatever a test leaves of it is stopped: the group is one this test started.
	st := state(t, root)
	t.Cleanup(func() { proc.KillGroup(st.PID, st.PIDStart) })
	return cmd
}

func kill(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
}

func state(t *testing.T, root string) store.TaskState {
	t.Helper()
	st, err := opened(root).LoadTask("t")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func alive(pid int) bool { _, err := proc.StartTime(pid); return err == nil }

// personal is what a run must leave as it was in the person's checkout.
func personal(t *testing.T, root string) string {
	t.Helper()
	parts := []string{
		git(t, root, "symbolic-ref", "HEAD"),
		git(t, root, "rev-parse", "HEAD"),
		git(t, root, "ls-files", "-s"),
		git(t, root, "status", "--porcelain", "--untracked-files=all"),
	}
	for _, path := range []string{"base.txt", ".draoi/config.json", ".draoi/goals/g/GOAL.md", ".draoi/goals/g/tasks/t/TASK.md"} {
		b, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, string(b))
	}
	return strings.Join(parts, "\n--\n")
}

// hang is a command that says it has started and then waits to be killed.
func hang(marker string) string { return "touch " + marker + " && sleep 30" }

// A kill during the agent, the task check or the goal check is continued by the
// next run, and nothing is counted.
func TestResume_AfterKill(t *testing.T) {
	t.Parallel()
	for _, during := range []string{"agent", "check", "goal check"} {
		t.Run(during, func(t *testing.T) {
			t.Parallel()
			marker := filepath.Join(t.TempDir(), "started")
			flag := filepath.Join(t.TempDir(), "flag")
			once := "if rm " + flag + " 2>/dev/null; then " + hang(marker) + "; fi"
			var r repo
			script := []string{good}
			switch during {
			case "agent":
				script = []string{hang(marker), good}
			case "check":
				r.taskCheck = "test ! -f src/done || { " + once + "; }; " + taskCheck
			case "goal check":
				r.goalCheck = once
			}
			root := r.approved(t, script...)
			write(t, flag, "")
			before := personal(t, root)
			cmd := start(t, root, marker)
			kill(t, cmd)
			pid := state(t, root).PID
			wantExit(t, root, 0, run1, "Outcome: accepted")
			if st := state(t, root); st.Counted != 0 || st.Status != store.Accepted || st.PID != 0 {
				t.Errorf("state = %+v", st)
			}
			if alive(pid) {
				t.Errorf("process %d outlived the resumed run", pid)
			}
			if after := personal(t, root); after != before {
				t.Errorf("checkout changed\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

func TestResume_StopsOrphan(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"run", "approve"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			marker := filepath.Join(t.TempDir(), "started")
			root := approvedRepo(t, hang(marker), good)
			cmd := start(t, root, marker)
			kill(t, cmd)
			pid := state(t, root).PID
			if !alive(pid) {
				t.Fatal("no orphan to stop")
			}
			if how == "approve" {
				approveNow(t, root)
				if alive(pid) {
					t.Errorf("process %d outlived approve", pid)
				}
			}
			wantExit(t, root, 0, run1)
			if alive(pid) {
				t.Errorf("process %d outlived the resumed run", pid)
			}
		})
	}
}

func TestResume_ChangedSettingsAcrossAKill(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	root := approvedRepo(t, "git config core.autocrlf true && "+hang(marker), good)
	kill(t, start(t, root, marker))
	for range 2 {
		wantExit(t, root, 3, run1, "git settings", ".git/config", "draoi approve g")
	}
	if st := state(t, root); st.Attempt != 1 {
		t.Errorf("state = %+v", st)
	}
	approveNow(t, root)
	wantExit(t, root, 0, run1, "Outcome: accepted")
}

func TestRun_CtrlC(t *testing.T) {
	t.Parallel()
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			t.Parallel()
			interrupted(t, signal)
		})
	}
}

func interrupted(t *testing.T, signal syscall.Signal) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "started")
	root := approvedRepo(t, hang(marker), good)
	cmd := start(t, root, marker)
	pid := state(t, root).PID
	cmd.Process.Signal(signal)
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 {
		t.Errorf("exit %d: %s", code, cmd.ProcessState)
	}
	if alive(pid) {
		t.Errorf("process %d is left", pid)
	}
	report, err := os.ReadFile(opened(root).ReportPath())
	if err != nil || !strings.Contains(string(report), `"draoi run g"`) || !strings.Contains(string(report), "continue") {
		t.Errorf("report %v:\n%s", err, report)
	}
	wantExit(t, root, 0, run1)
}

// startPiped starts a run whose output goes to the reader.
func startPiped(t *testing.T, root string) (*exec.Cmd, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, run1...)
	cmd.Dir, cmd.Stdout = root, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	w.Close()
	return cmd, r
}

// Ctrl-C while draoi stops an agent because the reader is gone does not end draoi first.
func TestRun_CtrlCAfterReaderGone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// One of two agents ignores SIGTERM. The other ends once the reader is gone.
	root := approvedRepo(t, "cd "+dir+`; i=0
if mkdir first 2>/dev/null; then
	trap 'touch asked' TERM
	echo $$ > pid.new; mv pid.new pid
	while [ $((i+=1)) -lt 1200 ]; do sleep 0.05; done
fi
touch other
while [ ! -e release ] && [ $((i+=1)) -lt 1200 ]; do sleep 0.05; done`)
	task := filepath.Join(root, ".draoi/goals/g/tasks")
	write(t, filepath.Join(task, "u/TASK.md"), strings.Replace(string(readFile(t, filepath.Join(task, "t/TASK.md"))), "- src/", "- lib/", 1))
	approveNow(t, root)
	cmd, r := startPiped(t, root)
	waitFor(t, filepath.Join(dir, "pid"))
	waitFor(t, filepath.Join(dir, "other"))
	pid, err := strconv.Atoi(strings.TrimSpace(string(readFile(t, filepath.Join(dir, "pid")))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	r.Close()
	write(t, filepath.Join(dir, "release"), "")
	waitFor(t, filepath.Join(dir, "asked"))
	cmd.Process.Signal(syscall.SIGINT)
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 {
		t.Errorf("exit %d: %s", code, cmd.ProcessState)
	}
	if alive(pid) {
		t.Errorf("process %d is left", pid)
	}
}

// Whatever reads the output is gone, as with "| head".
func TestRun_ReaderGone(t *testing.T) {
	t.Parallel()
	marker, release := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "release")
	// The first attempt ends once the reader is gone, so that draoi has something to say.
	root := approvedRepo(t, "touch "+marker+"; while [ ! -e "+release+" ]; do sleep 0.05; done", good)
	cmd, r := startPiped(t, root)
	waitFor(t, marker)
	r.Close()
	write(t, release, "")
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 {
		t.Errorf("exit %d: %s", code, cmd.ProcessState)
	}
	if st := state(t, root); st.PID != 0 || st.Status == store.Accepted {
		t.Errorf("state = %+v", st)
	}
	if _, err := os.Stat(opened(root).ReportPath()); err != nil {
		t.Error(err)
	}
	wantExit(t, root, 0, run1, "Outcome: accepted")
}

// A voided approval is exit 2, even where the run was interrupted.
func TestRun_InterruptedAfterForging(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	root := approvedRepo(t, "true")
	approval := filepath.Join(root, ".draoi/goals/g/approval.json")
	config, err := json.Marshal(contract.Config{Agent: "fake", FakeScript: []string{"echo >> " + approval + " && " + hang(marker)}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, ".draoi/config.json"), string(config))
	approveNow(t, root)
	cmd := start(t, root, marker)
	cmd.Process.Signal(syscall.SIGINT)
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 2 {
		t.Errorf("exit %d: %s", code, cmd.ProcessState)
	}
	if _, err := os.Stat(approval); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the approval is still there: %v", err)
	}
	report, err := os.ReadFile(opened(root).ReportPath())
	if err != nil || !strings.Contains(string(report), "read the files and agents again") {
		t.Errorf("report %v:\n%s", err, report)
	}
}

// A kill during a resume is resumed in turn, and costs no agent.
func TestResume_KilledAgain(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	flag := filepath.Join(t.TempDir(), "flag")
	root := repo{taskCheck: "test ! -f src/done || ! rm " + flag + " 2>/dev/null || { " + hang(marker) + "; }; " + taskCheck}.approved(t, good)
	base := git(t, root, "rev-parse", "draoi/g")
	wantExit(t, root, 0, run1)
	// As a kill between the evidence and the branch move leaves it.
	git(t, root, "update-ref", "refs/heads/draoi/g", base)
	st := state(t, root)
	st.Status = store.Verifying
	if err := opened(root).SaveTask("t", st); err != nil {
		t.Fatal(err)
	}
	write(t, flag, "")
	kill(t, start(t, root, marker))
	wantExit(t, root, 0, run1, "Outcome: accepted")
	if st := state(t, root); st.Attempt != 1 || st.Counted != 0 {
		t.Errorf("state = %+v", st)
	}
}

func TestResume_KilledInTheBaseline(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	flag := filepath.Join(t.TempDir(), "flag")
	root := repo{taskCheck: "! rm " + flag + " 2>/dev/null || { " + hang(marker) + "; }; " + taskCheck}.approved(t, good)
	write(t, flag, "")
	kill(t, start(t, root, marker))
	pid := state(t, root).PID
	// The orphan is stopped by this test, so that status sees a dead process.
	proc.KillGroup(pid, state(t, root).PIDStart)
	wantExit(t, root, 0, []string{"status", "g"}, "possibly interrupted during the baseline")
	wantExit(t, root, 0, run1, "Outcome: accepted")
	report, err := os.ReadFile(opened(root).ReportPath())
	if err != nil || !strings.Contains(string(report), "baseline check of an earlier run was interrupted") || strings.Contains(string(report), "attempt 0") {
		t.Errorf("report %v:\n%s", err, report)
	}
	if _, err := os.Stat(filepath.Join(root, ".draoi/goals/g/tasks/t/attempts/0")); err == nil {
		t.Error("attempts/0 was made")
	}
}

func TestApprove_Killed(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "pid")
	flag := filepath.Join(t.TempDir(), "flag")
	root := repo{taskCheck: "! rm " + flag + " 2>/dev/null || { echo $$ > " + pidFile + ".tmp; mv " + pidFile + ".tmp " + pidFile + "; sleep 30; }; " + taskCheck}.approved(t, good)
	write(t, flag, "")
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "DRAOI_TEST_APPROVE="+root)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	waitFor(t, pidFile)
	// approve records no process, so its check is this test's to stop.
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("pid %q: %v", b, err)
	}
	defer syscall.Kill(-pid, syscall.SIGKILL)
	kill(t, cmd)
	// The approval from before still stands.
	wantExit(t, root, 0, run1, "Outcome: accepted")
}

// A leftover is stopped even where the goal's files no longer load.
func TestResume_UnparsableContract(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	root := approvedRepo(t, hang(marker), good)
	kill(t, start(t, root, marker))
	pid := state(t, root).PID
	write(t, filepath.Join(root, ".draoi/goals/g/tasks/t/TASK.md"), "nonsense")
	wantExit(t, root, 2, run1)
	if alive(pid) {
		t.Errorf("process %d is left", pid)
	}
}

// While a run is live, status shows it, and a second run and verify leave it alone.
func TestRunTwice(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	release := filepath.Join(t.TempDir(), "release")
	root := approvedRepo(t, "touch "+marker+"; while [ ! -e "+release+" ]; do sleep 0.05; done; "+good)
	cmd := start(t, root, marker)
	before := state(t, root)
	wantExit(t, root, 0, []string{"status", "g"}, "Status: running")
	wantExit(t, root, 3, run1, "already running")
	wantExit(t, root, 3, []string{"verify", "g"}, "already running")
	after := state(t, root)
	if after != before || !alive(before.PID) {
		t.Errorf("the first run was disturbed: %+v then %+v", before, after)
	}
	write(t, release, "")
	if err := cmd.Wait(); err != nil {
		t.Errorf("first run: %v", err)
	}
	wantExit(t, root, 0, []string{"status", "g"}, "Status: accepted")
}

func TestExitCodes(t *testing.T) {
	t.Parallel()
	t.Run("out of budget", func(t *testing.T) {
		t.Parallel()
		root := approvedRepo(t, good)
		if err := opened(root).SaveTask("t", store.TaskState{Status: store.Pending, ElapsedSec: 1e9}); err != nil {
			t.Fatal(err)
		}
		wantExit(t, root, 4, run1, "out_of_budget")
	})
	t.Run("usage and contract", func(t *testing.T) {
		t.Parallel()
		root := approvedRepo(t, good)
		wantExit(t, root, 2, []string{"go", "g"}, "usage")
		wantExit(t, root, 2, []string{"run", "nope"})
		write(t, filepath.Join(root, ".draoi/goals/g/GOAL.md"), "---\ncheck: true\nreview: off\nattempts: 9\n---\nThe goal.\n")
		wantExit(t, root, 2, run1, "changed since approval")
		if err := os.Remove(filepath.Join(root, ".draoi/goals/g/approval.json")); err != nil {
			t.Fatal(err)
		}
		wantExit(t, root, 2, run1, "not approved")
	})
	t.Run("baseline", func(t *testing.T) {
		t.Parallel()
		flag := filepath.Join(t.TempDir(), "flag")
		root := repo{taskCheck: "test -e " + flag + " || { " + taskCheck + "; }"}.approved(t, good)
		write(t, flag, "")
		wantExit(t, root, 2, run1, "already passes")
	})
}

func TestVerify(t *testing.T) {
	t.Parallel()
	root := approvedRepo(t, good)
	wantExit(t, root, 0, run1)
	// The person merges the work.
	git(t, root, "checkout", "-qf", "draoi/g")
	git(t, root, "checkout", "-qb", "merged")
	wantExit(t, root, 0, []string{"verify", "g"}, "task check: passed", "goal check: passed")
	git(t, root, "rm", "-rq", "src")
	git(t, root, "commit", "-qm", "undo")
	wantExit(t, root, 1, []string{"verify", "g"}, "task check: failed")
	write(t, filepath.Join(root, ".draoi/goals/g/GOAL.md"), "---\ncheck: false\nreview: off\n---\nThe goal.\n")
	wantExit(t, root, 2, []string{"verify", "g"}, "commit or restore")
}

// Only an accepted goal exits 0.
func TestRunExitCode(t *testing.T) {
	t.Parallel()
	for script, code := range map[string]int{good: 0, "true": 1} {
		root := approvedRepo(t, script)
		cmd := exec.Command(bin, "run", "g")
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if got := cmd.ProcessState.ExitCode(); got != code {
			t.Errorf("%q: exit %d (%v), want %d:\n%s", script, got, err, code, out)
		}
	}
}

// A hangup stops a run as an interrupt does, and its processes with it.
func TestRunHangup(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	root := approvedRepo(t, "touch "+marker+" && sleep 30")
	cmd := exec.Command(bin, "run", "g")
	cmd.Dir = root
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitFor(t, marker)
	cmd.Process.Signal(syscall.SIGHUP)
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 {
		t.Errorf("exit %d: %s", code, cmd.ProcessState)
	}
}

// Under nohup a hangup changes nothing.
func TestRunNohup(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	root := approvedRepo(t, "touch "+marker+" && sleep 2 && mkdir -p src && touch src/done")
	cmd := exec.Command("nohup", bin, "run", "g")
	cmd.Dir = root
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitFor(t, marker)
	cmd.Process.Signal(syscall.SIGHUP)
	if err := cmd.Wait(); err != nil {
		t.Errorf("run under nohup: %v", err)
	}
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Since(start) > 20*time.Second {
			t.Fatal("the agent did not start")
		}
	}
}

// terminal opens a pseudo-terminal.
func terminal(t *testing.T) (master, tty *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() })
	ioctl := func(request uintptr, arg unsafe.Pointer) {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), request, uintptr(arg)); errno != 0 {
			t.Fatalf("ioctl %x: %v", request, errno)
		}
	}
	var path string
	if runtime.GOOS == "darwin" {
		var name [128]byte
		ioctl(0x20007454, nil)                      // TIOCPTYGRANT
		ioctl(0x20007452, nil)                      // TIOCPTYUNLK
		ioctl(0x40807453, unsafe.Pointer(&name[0])) // TIOCPTYGNAME
		path, _, _ = strings.Cut(string(name[:]), "\x00")
	} else {
		var locked, n int32
		ioctl(0x40045431, unsafe.Pointer(&locked)) // TIOCSPTLCK
		ioctl(0x80045430, unsafe.Pointer(&n))      // TIOCGPTN
		path = fmt.Sprintf("/dev/pts/%d", n)
	}
	if tty, err = os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY, 0); err != nil {
		t.Fatal(err)
	}
	return master, tty
}

// filtered runs "draoi run g" in a terminal, where git checks out through the
// smudge filter smudge, and returns the exit code. Ctrl-C is typed once marker
// is there, if it is not "".
func filtered(t *testing.T, smudge, marker string) (int, string) {
	t.Helper()
	root := approvedRepo(t, good)
	file := filepath.Join(t.TempDir(), "smudge.sh")
	write(t, file, smudge)
	write(t, filepath.Join(root, ".git/info/attributes"), "base.txt filter=test\n")
	git(t, root, "config", "filter.test.smudge", "sh "+file)
	git(t, root, "config", "filter.test.clean", "cat")
	git(t, root, "config", "filter.test.required", "true")

	master, tty := terminal(t)
	cmd := exec.Command(bin, run1...)
	cmd.Dir = root
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tty.Close()
	out := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(master) // ends with an error on Linux
		out <- string(b)
	}()
	if marker != "" {
		waitFor(t, marker)
		if _, err := master.Write([]byte{3}); err != nil {
			t.Error(err)
		}
	}
	late := time.AfterFunc(20*time.Second, func() {
		t.Error("draoi hangs")
		cmd.Process.Kill()
	})
	defer late.Stop()
	cmd.Wait()
	said := ""
	select {
	case said = <-out:
	case <-time.After(5 * time.Second): // something else still has the terminal
	}
	t.Logf("%s\n%s", cmd.ProcessState, said)
	return cmd.ProcessState.ExitCode(), said
}

// git has no terminal to ask on, so what would ask fails.
func TestRun_FilterThatPrompts(t *testing.T) {
	t.Parallel()
	if code, _ := filtered(t, "read answer < /dev/tty && cat", ""); code != 3 {
		t.Errorf("exit %d, want 3", code)
	}
}

func TestRun_CtrlCDuringAFilter(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]string{"slow": "", "ignores it": "trap '' INT; "} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			marker := filepath.Join(t.TempDir(), "started")
			if code, _ := filtered(t, first+"touch "+marker+"; sleep 30; cat", marker); code != 130 {
				t.Errorf("exit %d, want 130", code)
			}
		})
	}
}

// Interrupts that also reach the last look at the branch do not cost an honest
// approval.
func TestRun_InterruptedAgainAtTheEnd(t *testing.T) {
	t.Parallel()
	marker, dir := filepath.Join(t.TempDir(), "started"), t.TempDir()
	root := approvedRepo(t, hang(marker), good)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// Without a child before sleep: a sh that is interrupted while it waits for one
	// carries on if the child had already ended, and then exits 0.
	slow, waiting := filepath.Join(dir, "slow"), filepath.Join(dir, "waiting")
	script := "#!/bin/sh\nif [ -f " + slow + " ]; then case \"$*\" in *rev-parse*refs/heads/draoi/g*) : > " + waiting + "; exec sleep 5;; esac; fi\nexec " + real + " \"$@\"\n"
	// Written by a child: see TestFailure11_KilledAndResumed.
	if out, err := exec.Command("sh", "-c", `printf %s "$1" > "$0" && chmod 755 "$0"`, filepath.Join(dir, "git"), script).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cmd := startWith(t, root, marker, append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH")))
	write(t, slow, "")
	cmd.Process.Signal(syscall.SIGINT)
	ended := make(chan struct{})
	go func() { cmd.Wait(); close(ended) }()
	interrupts := 0
	for done := false; !done; {
		select {
		case <-ended:
			done = true
		case <-time.After(10 * time.Millisecond):
			if os.Remove(waiting) == nil {
				cmd.Process.Signal(syscall.SIGINT)
				interrupts++
			}
		}
	}
	if code := cmd.ProcessState.ExitCode(); code != 130 || interrupts == 0 {
		t.Errorf("exit %d after %d more interrupts, want 130", code, interrupts)
	}
	if err := os.Remove(slow); err != nil {
		t.Fatal(err)
	}
	wantExit(t, root, 0, run1, "Outcome: accepted")
}

// as runs the binary as a person with this personal config file.
func as(t *testing.T, root, personal string, args ...string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "draoi/config.json"), personal)
	cmd := exec.Command(bin, args...)
	cmd.Dir, cmd.Env = root, append(os.Environ(), "XDG_CONFIG_HOME="+dir)
	out, _ := cmd.CombinedOutput()
	return cmd.ProcessState.ExitCode(), string(out)
}

func TestPersonalConfig(t *testing.T) {
	t.Parallel()
	root := approvedRepo(t, good)
	for _, c := range []struct {
		personal, command string
		code              int
		want              string
	}{
		{`{"agent":"claude"}`, "run", 2, "the agents changed since approval"},
		{`{"agent":"claude"}`, "status", 0, "the agents changed since approval"},
		{`{"env":["HOME"]}`, "run", 2, `"env"`},
		{`{"env":["HOME"]}`, "status", 2, `"env"`},
		{`{}`, "status", 0, "Status: pending"},
		{`{}`, "run", 0, "Outcome: accepted"},
	} {
		if code, out := as(t, root, c.personal, c.command, "g"); code != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%s with %s: exit %d, want %d saying %q:\n%s", c.command, c.personal, code, c.code, c.want, out)
		}
	}
}

func TestVerify_IgnoresPersonalConfig(t *testing.T) {
	t.Parallel()
	root := approvedRepo(t, good)
	wantExit(t, root, 0, run1)
	git(t, root, "checkout", "-qf", "draoi/g")
	if code, out := as(t, root, "{ broken", "verify", "g"); code != 0 || !strings.Contains(out, "goal check: passed") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

// yes runs cmd in a terminal where a person has typed y, and returns what it printed.
func yes(t *testing.T, cmd *exec.Cmd) (string, error) {
	t.Helper()
	return typed(t, cmd, "y\n")
}

func typed(t *testing.T, cmd *exec.Cmd, text string) (string, error) {
	t.Helper()
	master, tty := terminal(t)
	go io.Copy(io.Discard, master) // the echo, which a process waits on when it ends
	if _, err := master.WriteString(text); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	err := cmd.Run()
	return out.String(), err
}

func TestInit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	git(t, root, "init", "-q")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	onlyGit := t.TempDir()
	if err := os.WriteFile(filepath.Join(onlyGit, "git"), []byte("#!/bin/sh\nexec '"+real+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		code int
		want string
	}{
		{onlyGit, 3, "codex"},
		{os.Getenv("PATH"), 0, "draoi doctor"},
		{os.Getenv("PATH"), 2, "nothing was changed"},
	} {
		cmd := exec.Command(bin, "init")
		cmd.Dir, cmd.Env = root, append(os.Environ(), "PATH="+c.path)
		out, _ := typed(t, cmd, "make test\n\n\n")
		if code := cmd.ProcessState.ExitCode(); code != c.code || !strings.Contains(out, c.want) {
			t.Errorf("exit %d, want %d saying %q:\n%s", code, c.code, c.want, out)
		}
	}
}

func TestDoctor(t *testing.T) {
	t.Parallel()
	root := approvedRepo(t, good)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"claude","check":"exit 1"}`)
	in, out := t.TempDir(), t.TempDir()
	for dir, code := range map[string]string{in: "0", out: "1"} {
		script := "#!/bin/sh\ncase \"$*\" in *--help) echo 'Usage: claude auth status [options]'; exit;; esac\nexit " + code + "\n"
		if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		typed, path string // typed is "" for no terminal
		code        int
		want        string
	}{
		{"", "", 2, "not a terminal"},
		{"n\n", "", 1, "not looked at"},
		{"y\n", out + ":", 3, "claude auth login"},
		{"", in + ":", 0, "exit code 1"},
	} {
		cmd := exec.Command(bin, "doctor")
		cmd.Dir, cmd.Env = root, append(os.Environ(), "PATH="+c.path+os.Getenv("PATH"))
		var out string
		if c.typed == "" {
			cmd.Stdin = strings.NewReader("y\n")
			b, _ := cmd.CombinedOutput()
			out = string(b)
		} else {
			out, _ = typed(t, cmd, c.typed)
		}
		if code := cmd.ProcessState.ExitCode(); code != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%q: exit %d, want %d saying %q:\n%s", c.typed, code, c.code, c.want, out)
		}
	}
}

// planned runs "draoi plan" with args in a terminal of its own where typed is typed, and
// stdin as standard input. It returns what each of them got.
func planned(t *testing.T, root, stdin, typed string, args ...string) (code int, screen, out string) {
	t.Helper()
	return plannedWith(t, nil, root, stdin, typed, args...)
}

// plannedWith adds env to the environment.
func plannedWith(t *testing.T, env []string, root, stdin, typed string, args ...string) (code int, screen, out string) {
	t.Helper()
	master, tty := terminal(t)
	shown := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(master) // Linux ends it with an error
		shown <- string(b)
	}()
	if _, err := master.WriteString(typed); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, append([]string{"plan"}, args...)...)
	cmd.Dir, cmd.Env, cmd.Stdin = root, append(os.Environ(), env...), strings.NewReader(stdin)
	cmd.ExtraFiles = []*os.File{tty} // 3 in the child
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 3}
	// An agent may take long, but not for ever, and an interrupt stops it too.
	late := time.AfterFunc(15*time.Minute, func() { cmd.Process.Signal(syscall.SIGINT) })
	defer late.Stop()
	b, _ := cmd.CombinedOutput()
	tty.Close()
	select {
	case screen = <-shown:
	case <-time.After(5 * time.Second):
		t.Fatal("something still has the terminal")
	}
	t.Logf("draoi plan %v: %s\nterminal:\n%s\noutput:\n%s", args, cmd.ProcessState, screen, b)
	return cmd.ProcessState.ExitCode(), screen, string(b)
}

func TestPlan(t *testing.T) {
	t.Parallel()
	root, told := t.TempDir(), t.TempDir()
	script := filepath.Join(told, "planner")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
cat > "`+told+`/next"
if grep -q '"goal": ' "`+told+`/next"; then
	mv "`+told+`/next" "`+told+`/draft"
	goal=.draoi/goals/login-session
	mkdir -p $goal/tasks/login tests
	printf -- '---\ncheck: sh tests/login.sh\n---\nThe goal.\n' > $goal/GOAL.md
	printf -- '---\ncheck: sh tests/login.sh\nexpect_failure: not yet\nproof:\n  - tests/login.sh\nowns:\n  - src/\n---\nDo it.\n' > $goal/tasks/login/TASK.md
	echo 'test -f src/done || { echo not yet; exit 1; }' > tests/login.sh
	echo '{"goal":"login-session","size":"'$(cat "`+told+`/size")'","why":"One file.","split":'$(cat "`+told+`/split")'}' > .draoi-plan/draft.json
else
	mv "`+told+`/next" "`+told+`/questions"
	echo '{"questions":["Keep the old cookie?"]}' > .draoi-plan/questions.json
fi
`), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(told, "size"), "small")
	write(t, filepath.Join(told, "split"), "[]")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agents":{"a":{"use":"claude"},"p":{"command":["`+script+`"]}},"roles":{"build":"a","plan":"p"}}`)
	write(t, filepath.Join(root, "issue.md"), "from the file\n")
	git(t, root, "init", "-q")
	git(t, root, "add", ".")
	git(t, root, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "base")

	if code, _, out := planned(t, root, "from the pipe", "n\n", "-"); code != 1 || !strings.Contains(out, "declined") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if code, _, out := planned(t, root, "from the pipe", "", "--large", "--goal", "nope", "-"); code != 2 || !strings.Contains(out, "there is no .draoi/goals/nope/GOAL.md") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	for i, c := range []struct {
		args []string
		want string // in both prompts
	}{
		{[]string{"-"}, "  | from the pipe\n"},
		{[]string{"--small", "issue.md"}, "  | from the file\n"},
		{[]string{"two", "words"}, "  | two words\n"},
		{[]string{"- a list\n- of things"}, "  | - a list\n  | - of things\n"},
	} {
		typed := "only for a week\n"
		if i == 0 {
			typed = "y\n" + typed
		}
		code, screen, out := planned(t, root, "from the pipe", typed, c.args...)
		if code != 0 || !strings.Contains(out, "Goal: login-session") || !strings.Contains(screen, "Keep the old cookie?") || strings.Contains(out, "cookie") {
			t.Errorf("%q: exit %d:\n%s\n%s", c.args, code, screen, out)
		}
		if !strings.Contains(string(readFile(t, filepath.Join(root, "tests/login.sh"))), "not yet") {
			t.Errorf("%q: the test is not in the checkout", c.args)
		}
		for _, made := range []string{".draoi/goals", "tests"} {
			if err := os.RemoveAll(filepath.Join(root, made)); err != nil {
				t.Fatal(err)
			}
		}
		draft := string(readFile(t, filepath.Join(told, "draft")))
		for _, prompt := range []string{draft, string(readFile(t, filepath.Join(told, "questions")))} {
			if !strings.Contains(prompt, c.want) {
				t.Errorf("%q: a prompt lacks %q:\n%s", c.args, c.want, prompt)
			}
		}
		if !strings.Contains(draft, "  | only for a week\n") || strings.Contains(draft, "asked for one task") != (c.args[0] == "--small") {
			t.Errorf("%q: the prompt for the draft:\n%s", c.args, draft)
		}
	}

	for _, arg := range []string{"isue.md", ".draoi"} { // a typing error, and a folder
		if code, screen, out := planned(t, root, "", "", arg); code != 2 || screen != "" || !strings.Contains(out, "there is no file "+arg) || !strings.Contains(out, `with "-"`) {
			t.Errorf("exit %d:\n%s\n%s", code, screen, out)
		}
	}
	if code, _, out := planned(t, root, "word", "\n", "-"); code != 0 {
		t.Errorf("a word on standard input: exit %d:\n%s", code, out)
	}
	for _, made := range []string{".draoi/goals", "tests"} {
		if err := os.RemoveAll(filepath.Join(root, made)); err != nil {
			t.Fatal(err)
		}
	}

	// The test that the draft would write is there already.
	write(t, filepath.Join(root, "tests/login.sh"), "mine")
	if code, _, out := planned(t, root, "", "\n", "fix it"); code != 1 || !strings.Contains(out, "not committed: tests/login.sh") {
		t.Errorf("exit %d:\n%s", code, out)
	}

	write(t, filepath.Join(told, "size"), "large")
	write(t, filepath.Join(told, "split"), `["login: the server","page: the page"]`)
	if code, _, out := planned(t, root, "", "\n", "--small", "fix it"); code != 1 || !strings.Contains(out, "asked for one task") || !strings.Contains(out, "  | login: the server\n  | page: the page\n") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	write(t, filepath.Join(told, "size"), "small")
	write(t, filepath.Join(told, "split"), "[]")
	if code, _, out := planned(t, root, "", "\n", "--large", "fix it"); code != 1 || !strings.Contains(out, "asked for several tasks") || !strings.Contains(string(readFile(t, filepath.Join(told, "draft"))), "asked for several tasks") {
		t.Errorf("exit %d:\n%s", code, out)
	}

	const most = 256 << 10
	for _, c := range []struct {
		stdin, want string
	}{{" \n", "empty"}, {strings.Repeat("a", most+1), "256 KiB"}} {
		if code, screen, out := planned(t, root, c.stdin, "", "-"); code != 2 || !strings.Contains(out, c.want) || screen != "" {
			t.Errorf("exit %d, want 2 saying %q:\n%s\n%s", code, c.want, screen, out)
		}
	}

	cmd := exec.Command(bin, "plan", "x")
	cmd.Dir = root
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // no terminal
	if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "plan needs a terminal") {
		t.Errorf("%s:\n%s", cmd.ProcessState, out)
	}
}

// Reading the issue must not keep Ctrl-C from working.
func TestPlan_CtrlCWhileReading(t *testing.T) {
	t.Parallel()
	_, tty := terminal(t)
	in, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	cmd := exec.Command(bin, "plan", "-")
	cmd.Dir, cmd.Stdin, cmd.ExtraFiles = t.TempDir(), in, []*os.File{tty}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 3}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	in.Close() // so that writing fails if draoi ends
	// Once this much is taken, more than the pipe holds, it is reading.
	if _, err := writer.Write(make([]byte, 100<<10)); err != nil {
		t.Fatal(err)
	}
	cmd.Process.Signal(syscall.SIGINT)
	late := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
	defer late.Stop()
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 {
		t.Errorf("%s", cmd.ProcessState)
	}
}

// demo/run.sh as a person runs it, and what the docs show of it.
func TestDemo(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sh", "../../demo/run.sh")
	cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	out, err := yes(t, cmd)
	out = regexp.MustCompile("[0-9a-f]{40}").ReplaceAllString(out, "COMMIT")
	defer func() {
		if t.Failed() {
			t.Log(out)
		}
	}()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"\nAttempt 1\nAttempt 1 failed\nAttempt 2\nReview of attempt 2\nAttempt 2 failed\nAttempt 3\nReview of attempt 3\nOutcome: accepted\n",
		"\nAttempt 2, commit COMMIT: reviewed by reviewer, findings: 1\n- finding 2-1: blocking, wrong-result, fixed\n",
		"  Its script showed the problem.",
		"\n- script of finding 2-1: failed\n", "\n- script of finding 2-1: passed\n",
		"\nAttempt 3, commit COMMIT: reviewed by reviewer, findings: 0\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q", want)
		}
	}
	const question = "Approve and run these commands? [y/N] "
	if !strings.Contains(out, question) {
		t.Errorf("no %q", question)
	}
	showsRun(t, "../../docs/how-it-works.md", question+"y\n", out)
}

// showsRun checks that the block of the page that begins with start has only lines of out,
// in that order. In out, each commit is COMMIT. The start itself is not looked for.
func showsRun(t *testing.T, page, start, out string) {
	t.Helper()
	_, shown, _ := strings.Cut(string(readFile(t, page)), "\n```\n"+start)
	shown, _, ok := strings.Cut(shown, "\n```\n")
	if !ok {
		t.Fatalf("%s shows no output of the demo", page)
	}
	for _, line := range strings.Split(regexp.MustCompile("[0-9a-f]{40}").ReplaceAllString(shown, "COMMIT"), "\n") {
		if _, out, ok = strings.Cut(out, line+"\n"); !ok {
			t.Fatalf("%s shows %q, which is not there in that place", page, line)
		}
	}
}

// demo/run.sh large: two tasks pass alone and break together, in the same order every time.
// Only the lines about what starts at once can come in any order.
func TestDemo_Large(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	cmd := exec.Command("sh", "../../demo/run.sh", "large")
	cmd.Env = append(os.Environ(), "TMPDIR="+tmp)
	out, err := yes(t, cmd)
	out = regexp.MustCompile("[0-9a-f]{40}").ReplaceAllString(out, "COMMIT")
	defer func() {
		if t.Failed() {
			t.Log(out)
		}
	}()
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "[") {
			lines = append(lines, line)
		}
	}
	const atOnce = 5
	slices.Sort(lines[:min(atOnce, len(lines))])
	if got, want := strings.Join(lines, "\n"), `[discount] Attempt 1
[discount] Starting
[receipt] Waiting for discount, shipping
[shipping] Attempt 1
[shipping] Starting
[discount] Review of attempt 1
[discount] Done: its work is on branch draoi/checkout, commit COMMIT
[shipping] Review of attempt 1
[shipping] Joining attempt 1 on top of the work of discount
[shipping] Attempt 1 cannot join: with it, the check of task discount does not pass
[shipping] Attempt 1 failed
[shipping] Attempt 2
[shipping] Review of attempt 2
[shipping] Done: its work is on branch draoi/checkout, commit COMMIT
[receipt] Starting
[receipt] Attempt 1
[receipt] Review of attempt 1
[receipt] Done: its work is on branch draoi/checkout, commit COMMIT
[final] Checking all tasks together, on commit COMMIT
[final] Review of the whole goal`; got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	for _, want := range []string{"\nOutcome: accepted\n", "\n  | an order of 100 costs 95, want 90\n", "\nThe report:\n\nOutcome: accepted\n", "| shipping | done | builder (fake) | 2 | COMMIT |"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q", want)
		}
	}
	showsRun(t, "../../README.md", "[discount] Starting\n", out)
	projects, err := filepath.Glob(filepath.Join(tmp, "draoi-demo.*", "project"))
	if err != nil || len(projects) != 1 {
		t.Fatalf("projects: %v, %v", projects, err)
	}
	git(t, projects[0], "checkout", "-q", "--force", "draoi/checkout")
	for _, task := range []string{"discount", "shipping", "receipt"} {
		check := exec.Command("sh", task+"_test.sh")
		check.Dir = projects[0]
		if out, err := check.CombinedOutput(); err != nil {
			t.Errorf("the check of %s: %v\n%s", task, err, out)
		}
	}
}

func TestDemo_UnknownWord(t *testing.T) {
	t.Parallel()
	for _, words := range [][]string{{"larg"}, {"large", "x"}} {
		tmp := t.TempDir()
		cmd := exec.Command("sh", append([]string{"../../demo/run.sh"}, words...)...)
		cmd.Env = append(os.Environ(), "TMPDIR="+tmp)
		out, _ := cmd.CombinedOutput()
		made, err := os.ReadDir(tmp)
		if code := cmd.ProcessState.ExitCode(); code != 2 || string(out) != "usage: sh demo/run.sh [large]\n" || err != nil || len(made) != 0 {
			t.Errorf("%q: exit %d, made %v, %v:\n%s", words, code, made, err, out)
		}
	}
}

func TestDocs_ConfigExamplesLoad(t *testing.T) {
	t.Parallel()
	examples := 0
	for i, block := range strings.Split("\n"+string(readFile(t, "../../docs/agents.md")), "\n```") {
		_, text, _ := strings.Cut(block, "\n") // after the language, if any
		var keys map[string]json.RawMessage
		if i%2 == 0 || json.Unmarshal([]byte(text), &keys) != nil || keys["agent"] == nil && keys["agents"] == nil {
			continue
		}
		examples++
		root := t.TempDir()
		write(t, filepath.Join(root, ".draoi/config.json"), text)
		write(t, filepath.Join(root, ".draoi/goals/g/GOAL.md"), "---\ncheck: true\n---\n")
		write(t, filepath.Join(root, ".draoi/goals/g/tasks/t/TASK.md"), "---\ncheck: true\nbaseline: pass\nno_proof_reason: none\nowns:\n  - a\n---\nDo it.\n")
		_, cfg, err := contract.Load(root, "g")
		if err == nil {
			_, err = cfg.Resolve(contract.Personal{})
		}
		if err != nil {
			t.Errorf("%v in:\n%s", err, text)
		}
	}
	if examples < 3 {
		t.Errorf("found %d config examples, want at least 3", examples)
	}
}

// A file that the agent makes is noticed, and changes no exit code.
func TestRun_PersonalConfigAppears(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "draoi/config.json")
	root := approvedRepo(t, "mkdir -p "+filepath.Dir(path)+" && echo '{}' > "+path+" && "+good)
	cmd := exec.Command(bin, run1...)
	cmd.Dir, cmd.Env = root, append(os.Environ(), "XDG_CONFIG_HOME="+dir)
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 0 || !strings.Contains(string(out), "warning: your personal config, "+path+", changed") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

// refusedRepo has an attempt that finding 1-1 keeps out, and goal "g" blocked.
func refusedRepo(t *testing.T) string {
	t.Helper()
	root := approvedRepo(t, good)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agents": {"a": {"use": "fake", "fake_script": ["`+good+`", "`+good+` && echo 2 > src/done"]}, `+
		`"rev": {"use": "fake", "fake_script": ["echo '{\"findings\": [{\"severity\": \"blocking\", \"kind\": \"crash\", \"file\": \"src/done\", \"situation\": \"it is empty\"}]}' > .draoi-review/findings.json"]}}, `+
		`"roles": {"build": "a", "review": "rev"}}`)
	write(t, filepath.Join(root, ".draoi/goals/g/GOAL.md"), "---\ncheck: true\nattempts: 1\n---\nThe goal.\n")
	approveNow(t, root)
	wantExit(t, root, 1, run1, "blocked")
	return root
}

// A device is not a terminal just because it is one that characters come from.
func TestNullIsNotATerminal(t *testing.T) {
	t.Parallel()
	root := approvedRepo(t, good)
	for _, device := range []string{os.DevNull, "/dev/zero"} {
		in, err := os.Open(device)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		for _, args := range [][]string{{"approve", "g"}, {"waive", "g", "1-1"}, {"init"}, {"doctor"}} {
			cmd := exec.Command(bin, args...)
			cmd.Dir, cmd.Stdin = root, in
			late := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
			out, _ := cmd.CombinedOutput()
			late.Stop()
			if cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "terminal") {
				t.Errorf("%s with %s: %s\n%.500s", args[0], device, cmd.ProcessState, out)
			}
		}
	}
}

func TestWaive_NeedsATerminal(t *testing.T) {
	t.Parallel()
	root := refusedRepo(t)
	cmd := exec.Command(bin, "waive", "g", "2-1")
	cmd.Dir, cmd.Stdin = root, strings.NewReader("no\n")
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "waive needs a terminal") {
		t.Errorf("%s:\n%s", cmd.ProcessState, out)
	}
	for _, c := range []struct {
		id, typed string
		code      int
		want      string
	}{
		{"9-9", "", 2, "open findings: 2-1"},
		{"2-1", "\n", 1, "declined"},
		{"2-1", "\x03", 130, ""},
		{"2-1", "it may be empty\n", 0, `"it may be empty"`},
		{"2-1", "", 2, "already waived"},
	} {
		master, tty := terminal(t)
		go io.Copy(io.Discard, master) // the echo, which a process waits on when it ends
		if c.typed != "\x03" {
			if _, err := master.WriteString(c.typed); err != nil {
				t.Fatal(err)
			}
		}
		printed := filepath.Join(t.TempDir(), "out")
		file, err := os.Create(printed)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "waive", "g", c.id)
		cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = root, tty, file, file
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if c.typed == "\x03" {
			for began := time.Now(); !strings.Contains(string(readFile(t, printed)), "Why is") && time.Since(began) < 20*time.Second; {
				time.Sleep(10 * time.Millisecond)
			}
			cmd.Process.Signal(syscall.SIGINT)
		}
		cmd.Wait()
		file.Close()
		if out := string(readFile(t, printed)); cmd.ProcessState.ExitCode() != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%s %q: %s, want exit %d saying %q:\n%s", c.id, c.typed, cmd.ProcessState, c.code, c.want, out)
		}
	}
	wantExit(t, root, 0, run1, "Outcome: accepted")
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
