package proc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// With DRAOI_ESCAPE set, the test binary leaves a child in its own session that
// keeps stdin open, then exits.
func TestMain(m *testing.M) {
	if file := os.Getenv("DRAOI_ESCAPE"); file != "" {
		c := exec.Command("sleep", "300")
		c.Stdin = os.Stdin
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if c.Start() != nil || os.WriteFile(file, []byte(strconv.Itoa(c.Process.Pid)), 0o600) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// sh is a shell command whose process group is killed if the test fails.
func sh(t *testing.T, dir, script string) Cmd {
	return Cmd{Dir: dir, Argv: Shell(script), OnStart: func(pid int) {
		t.Cleanup(func() {
			if t.Failed() {
				syscall.Kill(-pid, syscall.SIGKILL)
			}
		})
	}}
}

func readPID(t *testing.T, file string) int {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("bad pid %q", b)
	}
	return pid
}

// assertGone allows a moment for init to reap an orphan.
func assertGone(t *testing.T, pid int) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return
		}
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("process %d is still alive", pid)
}

func within(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestRun_ReturnsExitCode(t *testing.T) {
	code, err := Run(context.Background(), sh(t, t.TempDir(), "exit 7"))
	if code != 7 || err != nil {
		t.Fatalf("got %d, %v", code, err)
	}
}

func TestRun_ForeignSignal(t *testing.T) {
	code, err := Run(context.Background(), sh(t, t.TempDir(), "kill -INT $$"))
	if code != 128+int(syscall.SIGINT) || err != nil {
		t.Fatalf("got %d, %v", code, err)
	}
}

func TestRun_CannotStart(t *testing.T) {
	for _, argv := range [][]string{nil, {"/does/not/exist"}} {
		code, err := Run(context.Background(), Cmd{Argv: argv, OnStart: func(int) { t.Error("OnStart called") }})
		if code != -1 || err == nil {
			t.Fatalf("%q: got %d, %v", argv, code, err)
		}
	}
}

func TestRun_StdinAndOutput(t *testing.T) {
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	c := sh(t, t.TempDir(), "cat; echo err >&2")
	c.Stdin, c.Out = "in\n", out
	if code, err := Run(context.Background(), c); code != 0 || err != nil {
		t.Fatalf("got %d, %v", code, err)
	}
	if b, _ := os.ReadFile(out.Name()); string(b) != "in\nerr\n" {
		t.Fatalf("output %q", b)
	}
}

func TestRun_NilEnvIsAllowlist(t *testing.T) {
	t.Setenv("SECRET_X", "1")
	code, err := Run(context.Background(), sh(t, t.TempDir(), `test -z "$SECRET_X"`))
	if code != 0 || err != nil {
		t.Fatalf("got %d, %v", code, err)
	}
}

func TestRun_TimeoutKillsChildren(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	code, err := Run(within(t, 200*time.Millisecond), sh(t, dir, "sleep 300 & echo $! > child; wait"))
	if code != -1 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %d, %v", code, err)
	}
	if d := time.Since(start); d > 7*time.Second {
		t.Fatalf("took %v", d)
	}
	assertGone(t, readPID(t, filepath.Join(dir, "child")))
}

// A command that handles SIGTERM by succeeding was still stopped by us.
func TestRun_TimeoutIsNotSuccess(t *testing.T) {
	code, err := Run(within(t, 200*time.Millisecond), sh(t, t.TempDir(), "trap 'exit 0' TERM; sleep 300 & wait"))
	if code != -1 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %d, %v", code, err)
	}
}

// The leader dies at once; a child that ignores SIGTERM gets 5 seconds, then SIGKILL.
func TestRun_KillsAfterGracePeriod(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	_, err := Run(within(t, 200*time.Millisecond),
		sh(t, dir, `(trap '' TERM; exec sleep 300) & echo $! > child; wait`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 5*time.Second || d > 8*time.Second {
		t.Fatalf("took %v", d)
	}
	assertGone(t, readPID(t, filepath.Join(dir, "child")))
}

func TestRun_KillsLeftoverChildAfterExit(t *testing.T) {
	dir := t.TempDir()
	code, err := Run(within(t, 10*time.Second), sh(t, dir, "sleep 300 & echo $! > child; exit 0"))
	if code != 0 || err != nil {
		t.Fatalf("got %d, %v", code, err)
	}
	assertGone(t, readPID(t, filepath.Join(dir, "child")))
}

func TestRun_ExitBeforeCancelKeepsCode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := sh(t, t.TempDir(), "exit 7")
	c.OnStart = func(pid int) {
		for !exited(pid) {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}
	if code, err := Run(ctx, c); code != 7 || err != nil {
		t.Fatalf("got %d, %v", code, err)
	}
}

func TestRun_AlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := sh(t, t.TempDir(), "exit 0")
	c.OnStart = func(int) { t.Error("started") }
	if code, err := Run(ctx, c); code != -1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %d, %v", code, err)
	}
}

// A child outside the group survives, but must not hang Run by holding stdin.
func TestRun_EscapedChildCannotHang(t *testing.T) {
	file := filepath.Join(t.TempDir(), "child")
	t.Cleanup(func() {
		if _, err := os.Stat(file); err == nil {
			syscall.Kill(readPID(t, file), syscall.SIGKILL)
		}
	})
	t.Setenv("DRAOI_ESCAPE", file)
	done := make(chan struct{})
	var code int
	var err error
	go func() {
		defer close(done)
		code, err = Run(context.Background(), Cmd{
			Argv:  []string{os.Args[0]},
			Env:   Env([]string{"DRAOI_ESCAPE"}),
			Stdin: strings.Repeat("x", 1<<20), // more than a pipe holds
		})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run hung")
	}
	if code != 0 || err != nil {
		t.Fatalf("got %d, %v", code, err)
	}
}

func TestEnv_DropsUnlisted(t *testing.T) {
	t.Setenv("SECRET_X", "1")
	has := func(env []string, kv string) bool {
		for _, e := range env {
			if e == kv {
				return true
			}
		}
		return false
	}
	if has(Env(nil), "SECRET_X=1") {
		t.Fatal("unlisted variable passed")
	}
	if !has(Env([]string{"SECRET_X"}), "SECRET_X=1") {
		t.Fatal("listed variable dropped")
	}
	if !has(Env(nil), "PATH="+os.Getenv("PATH")) {
		t.Fatal("PATH dropped")
	}
}

// sleeper starts a process group leader that is reaped as soon as it dies.
func sleeper(t *testing.T) (int, <-chan struct{}) {
	t.Helper()
	c := exec.Command("sleep", "300")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { c.Wait(); close(done) }()
	t.Cleanup(func() { c.Process.Kill(); <-done })
	return c.Process.Pid, done
}

func TestStartTime(t *testing.T) {
	pid, _ := sleeper(t)
	t.Setenv("TZ", "Asia/Tokyo")
	t.Setenv("LC_ALL", "fr_FR.UTF-8")
	a, err := StartTime(pid)
	if err != nil || a == "" {
		t.Fatalf("got %q, %v", a, err)
	}
	t.Setenv("TZ", "America/New_York")
	t.Setenv("LC_ALL", "C")
	if b, err := StartTime(pid); b != a || err != nil {
		t.Fatalf("got %q then %q, %v", a, b, err)
	}
	if s, err := StartTime(999999999); err == nil {
		t.Fatalf("unknown pid gave %q", s)
	}
}

func TestKillGroup(t *testing.T) {
	pid, done := sleeper(t)
	start, err := StartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := KillGroup(pid, start); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("still alive")
	}
	if err := KillGroup(pid, start); err != nil { // already gone
		t.Fatal(err)
	}
}

func TestKillGroup_WrongStartTime(t *testing.T) {
	pid, done := sleeper(t)
	for _, start := range []string{"Thu Jan  1 00:00:00 1970", ""} {
		if err := KillGroup(pid, start); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
		t.Fatal("killed")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestKillGroup_RefusesLowPID(t *testing.T) {
	for _, pid := range []int{-5, 0, 1} {
		if KillGroup(pid, "x") == nil {
			t.Fatalf("pid %d accepted", pid)
		}
	}
}
