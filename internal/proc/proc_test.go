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

// sh is a shell command. If the test fails, the PIDs it recorded in dir/child*
// are killed.
func sh(t *testing.T, dir, script string) Cmd {
	t.Cleanup(func() {
		files, _ := filepath.Glob(filepath.Join(dir, "child*"))
		for _, f := range files {
			if t.Failed() {
				syscall.Kill(readPID(t, f), syscall.SIGKILL)
			}
		}
	})
	return Cmd{Dir: dir, Argv: Shell(script)}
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

// The unreaped leader is not a survivor and must not cost a wait.
func TestRun_NoWaitForZombieLeader(t *testing.T) {
	start := time.Now()
	if code, err := Run(context.Background(), sh(t, t.TempDir(), "exit 0")); code != 0 || err != nil {
		t.Fatalf("got %d, %v", code, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v", d)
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
	if d := time.Since(start); d > 2*time.Second { // no grace wait for dead processes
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
	t.Parallel()
	dir := t.TempDir()
	start := time.Now()
	c := sh(t, dir, `(trap '' TERM; exec sleep 300) & echo $! > child; wait`)
	// Midway through the grace period the dead leader must still be unreaped, so
	// that its group ID cannot be reused before the SIGKILL.
	stat := make(chan string, 1)
	c.OnStart = func(pid int) {
		go func() {
			time.Sleep(2 * time.Second)
			out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
			stat <- strings.TrimSpace(string(out))
		}()
	}
	_, err := Run(within(t, 200*time.Millisecond), c)
	if got := <-stat; !strings.HasPrefix(got, "Z") {
		t.Errorf("leader state during grace = %q, want zombie", got)
	}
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
		for done := false; !done; done, _ = exited(pid) {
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

// members lists the live (non-zombie) processes in a group.
func members(t *testing.T, pgid int) (pids []int) {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pid=,pgid=,stat=").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[1] == strconv.Itoa(pgid) && f[2][0] != 'Z' {
			pid, _ := strconv.Atoi(f[0])
			pids = append(pids, pid)
		}
	}
	return pids
}

// The leader exits while loops in its group are still forking.
func TestRun_NoSurvivorsWhileForking(t *testing.T) {
	t.Parallel()
	const script = `for i in 1 2 3 4 5 6 7 8; do
	(j=0; while [ $j -lt 40 ]; do sleep 30 & j=$((j+1)); done) &
done
sleep 0.0$((RANDOM % 5 + 1))`
	for i := 0; i < 40; i++ {
		var pgid int
		c := Cmd{Argv: Shell(script), OnStart: func(pid int) { pgid = pid }}
		code, err := Run(context.Background(), c)
		if left := members(t, pgid); len(left) > 0 {
			for _, pid := range left {
				syscall.Kill(pid, syscall.SIGKILL)
			}
			t.Fatalf("run %d returned (%d, %v) with %d live processes", i, code, err, len(left))
		}
		if code != 0 || err != nil {
			t.Fatalf("run %d: got %d, %v", i, code, err)
		}
	}
}

// fakePS puts a ps script first on PATH.
func fakePS(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A ps that always shows a live member stands in for an unkillable process.
func TestSurvivorsAreReported(t *testing.T) {
	pgid := filepath.Join(t.TempDir(), "pgid")
	fakePS(t, `case "$*" in *lstart*) echo then;; *) echo "7 $(cat `+pgid+`) S";; esac`)
	record := func(pid int) { os.WriteFile(pgid, []byte(strconv.Itoa(pid)), 0o600) }
	run := func(ctx context.Context, then string) (int, error) {
		// The command must not outrun record.
		c := sh(t, t.TempDir(), "while [ ! -s "+pgid+" ]; do :; done; "+then)
		c.OnStart = record
		defer os.Remove(pgid)
		return Run(ctx, c)
	}

	if code, err := run(context.Background(), "exit 3"); code != 3 || !errors.Is(err, ErrSurvivors) {
		t.Errorf("exit: got %d, %v", code, err)
	}
	code, err := run(within(t, 200*time.Millisecond), "exec sleep 300")
	if code != -1 || !errors.Is(err, ErrSurvivors) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancel: got %d, %v", code, err)
	}

	c := exec.Command("sleep", "300") // left unreaped, so the group stays visible
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	record(c.Process.Pid)
	if err := KillGroup(c.Process.Pid, "then"); !errors.Is(err, ErrSurvivors) {
		t.Errorf("KillGroup: %v", err)
	}
}

func TestRun_WaitErrorIsNotAnExit(t *testing.T) {
	old := waitOptions
	waitOptions = 0 // invalid: waitid returns EINVAL
	t.Cleanup(func() { waitOptions = old })
	var pid int
	c := sh(t, t.TempDir(), "exec sleep 300")
	c.OnStart = func(p int) { pid = p }
	code, err := Run(within(t, 10*time.Second), c)
	if code != -1 || !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("got %d, %v", code, err)
	}
	assertGone(t, pid)
}

func TestHungPS(t *testing.T) {
	pid, _ := sleeper(t)
	fakePS(t, "exec sleep 8")
	start := time.Now()
	if _, err := StartTime(pid); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("StartTime: %v", err)
	}
	if err := KillGroup(pid, "then"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("KillGroup: %v", err)
	}
	if d := time.Since(start); d > 14*time.Second {
		t.Fatalf("took %v", d)
	}
}

// group starts script as a group leader that is reaped as soon as it exits, and
// returns once the script has written a child PID to $CHILD.
func group(t *testing.T, script string) (leader, child int, done <-chan struct{}) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "child")
	c := exec.Command("/bin/sh", "-c", script)
	c.Env = append(os.Environ(), "CHILD="+file)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { c.Wait(); close(exited) }()
	t.Cleanup(func() {
		c.Process.Kill()
		if b, _ := os.ReadFile(file); len(b) > 0 {
			syscall.Kill(readPID(t, file), syscall.SIGKILL)
		}
		<-exited
	})
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if b, _ := os.ReadFile(file); strings.HasSuffix(string(b), "\n") {
			return c.Process.Pid, readPID(t, file), exited
		}
	}
	t.Fatal("no child")
	return
}

// stubborn is a leader that dies on SIGTERM and a child that ignores it.
const stubborn = `(trap '' TERM; exec sh -c 'echo $$ > "$CHILD"; exec sleep 60') & wait`

func TestKillGroup_LeaderDiesFirst(t *testing.T) {
	t.Parallel()
	leader, child, _ := group(t, stubborn)
	start, err := StartTime(leader)
	if err != nil {
		t.Fatal(err)
	}
	if err := KillGroup(leader, start); err != nil {
		t.Errorf("KillGroup: %v", err)
	}
	assertGone(t, child)
}

func TestKillGroup_LeaderAlreadyGone(t *testing.T) {
	leader, child, done := group(t, `sleep 60 & echo $! > "$CHILD"`)
	<-done
	for i := 0; i < 2; i++ {
		err := KillGroup(leader, "then")
		if !errors.Is(err, ErrSurvivors) || !strings.Contains(err.Error(), strconv.Itoa(child)) {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if err := syscall.Kill(child, 0); err != nil {
		t.Fatalf("child was signaled: %v", err)
	}
}

func TestKillGroup_PSKilled(t *testing.T) {
	pid, done := sleeper(t)
	fakePS(t, "kill -INT $$")
	if err := KillGroup(pid, "then"); err == nil {
		t.Error("nil error")
	}
	select {
	case <-done:
		t.Error("killed")
	case <-time.After(200 * time.Millisecond):
	}
}

// What the second look at the leader says decides whether SIGKILL is sent.
func TestKillGroup_SecondLook(t *testing.T) {
	for name, tc := range map[string]struct {
		second  string
		wantErr bool
	}{
		"different leader": {"echo later", false},
		"ps fails":         {"kill -INT $$", true},
	} {
		t.Run(name, func(t *testing.T) {
			leader, child, _ := group(t, stubborn)
			seen := filepath.Join(t.TempDir(), "seen")
			fakePS(t, `case "$*" in
*lstart*) if [ -e `+seen+` ]; then `+tc.second+`; else : > `+seen+`; echo then; fi;;
*) echo "`+strconv.Itoa(child)+" "+strconv.Itoa(leader)+` S";;
esac`)
			if err := KillGroup(leader, "then"); (err != nil) != tc.wantErr {
				t.Errorf("KillGroup: %v", err)
			}
			if err := syscall.Kill(child, 0); err != nil {
				t.Errorf("child was killed: %v", err)
			}
		})
	}
}

// OnEnd is called once, after the group is gone, however the command ended.
func TestRun_OnEnd(t *testing.T) {
	for name, script := range map[string]string{"exits": "sleep 30 & exit 3", "timeout": "sleep 30 & wait"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var pgid, ended int
			Run(ctx, Cmd{Argv: Shell(script), OnStart: func(pid int) { pgid = pid }, OnEnd: func() {
				ended++
				if pids, err := live(pgid); err != nil || len(pids) > 0 {
					t.Errorf("still alive: %v, %v", pids, err)
				}
			}})
			if ended != 1 {
				t.Errorf("called %d times", ended)
			}
		})
	}
	Run(context.Background(), Cmd{Argv: []string{"/nonexistent"}, OnEnd: func() { t.Error("called for a command that did not start") }})
}

// Whoever recovers from a panic in OnStart finds no process, already while it unwinds.
func TestRun_PanicStopsTheGroup(t *testing.T) {
	dir := t.TempDir()
	c := sh(t, dir, "sleep 300 & echo $! > child.tmp; mv child.tmp child; wait")
	child, ended := 0, false
	c.OnStart = func(int) {
		for range 3000 {
			if _, err := os.Stat(filepath.Join(dir, "child")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		child = readPID(t, filepath.Join(dir, "child"))
		panic("boom")
	}
	c.OnEnd = func() { ended = true; assertGone(t, child) }
	defer func() {
		if p := recover(); p != "boom" || !ended {
			t.Errorf("recovered %v, ended: %v", p, ended)
		}
	}()
	Run(context.Background(), c)
}
