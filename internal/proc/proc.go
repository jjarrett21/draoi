// Package proc runs commands in their own process group and stops the whole group.
//
// Known limit: a child that starts its own session (or otherwise leaves the
// group) escapes and keeps running.
package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	poll  = 10 * time.Millisecond
	grace = 5 * time.Second // between SIGTERM and SIGKILL
	reap  = time.Second     // for a killed process to disappear
)

type Cmd struct {
	Dir     string
	Argv    []string
	Env     []string // nil means Env(nil)
	Stdin   string
	Out     *os.File // stdout and stderr; nil discards
	OnStart func(pid int)
}

// Run returns the exit code, or -1 and ctx.Err() if ctx ended before the command did.
func Run(ctx context.Context, c Cmd) (int, error) {
	if len(c.Argv) == 0 {
		return -1, errors.New("proc: empty command")
	}
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	cmd := exec.Command(c.Argv[0], c.Argv[1:]...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	if cmd.Env == nil {
		cmd.Env = Env(nil)
	}
	if c.Stdin != "" {
		cmd.Stdin = strings.NewReader(c.Stdin)
	}
	if c.Out != nil { // a nil *os.File in an io.Writer is not a nil Writer
		cmd.Stdout, cmd.Stderr = c.Out, c.Out
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = reap // an escaped child may hold the stdin pipe open
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	pid := cmd.Process.Pid
	if c.OnStart != nil {
		c.OnStart(pid)
	}

	// Group IDs can be reused, but not while the group has a member, and the
	// leader counts until it is reaped. So on a normal exit we signal before
	// reaping (exited does not reap). On cancel the leader must be reaped for
	// the group to drain, so stopGroup signals only a group it has just seen
	// to be non-empty and never touches it again once empty.
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for !exited(pid) {
		select {
		case <-tick.C:
		case <-ctx.Done():
			if exited(pid) {
				continue // it finished by itself first; keep its result
			}
			done := make(chan struct{})
			go func() { cmd.Wait(); close(done) }()
			stopGroup(pid)
			cmd.Process.Kill() // in case the leader left its group; no-op once reaped
			<-done
			return -1, ctx.Err()
		}
	}
	syscall.Kill(-pid, syscall.SIGKILL)
	err := cmd.Wait()
	waitEmpty(pid, reap)
	if cmd.ProcessState == nil {
		return -1, err
	}
	if ws := cmd.ProcessState.Sys().(syscall.WaitStatus); ws.Signaled() {
		return 128 + int(ws.Signal()), nil
	}
	return cmd.ProcessState.ExitCode(), nil
}

// exited reports whether the child pid has terminated, leaving it unreaped.
func exited(pid int) bool {
	const pPID, wNOHANG, wEXITED = 1, 0x1, 0x4
	wNOWAIT := 0x01000000
	if runtime.GOOS == "darwin" {
		wNOWAIT = 0x20
	}
	var info [16]uint64 // siginfo_t
	_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
		uintptr(unsafe.Pointer(&info)), uintptr(wNOHANG|wEXITED|wNOWAIT), 0, 0)
	if errno != 0 {
		return errno != syscall.EINTR // no such child: nothing left to wait for
	}
	// si_code: exited, killed or dumped. macOS can also report stops.
	code := int32(info[1])
	return code >= 1 && code <= 3
}

func stopGroup(pgid int) {
	if syscall.Kill(-pgid, syscall.SIGTERM) == syscall.ESRCH || waitEmpty(pgid, grace) {
		return
	}
	syscall.Kill(-pgid, syscall.SIGKILL)
	waitEmpty(pgid, reap)
}

func waitEmpty(pgid int, limit time.Duration) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(poll) {
		if syscall.Kill(-pgid, 0) == syscall.ESRCH {
			return true
		}
	}
	return false
}

func Shell(command string) []string { return []string{"/bin/sh", "-c", command} }

// Env returns the allowlisted variables plus those named in extra. It is never nil.
func Env(extra []string) []string {
	env := []string{}
	names := append([]string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "TERM"}, extra...)
	for _, name := range names {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// StartTime identifies a process across PID reuse.
func StartTime(pid int) (string, error) {
	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("proc: start time of %d: %w", pid, err)
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return "", fmt.Errorf("proc: no process %d", pid)
	}
	return s, nil
}

// KillGroup stops the group led by pid, if pid is still the process that started
// at startTime.
func KillGroup(pid int, startTime string) error {
	if pid <= 1 {
		return fmt.Errorf("proc: refusing to kill group %d", pid)
	}
	now, err := StartTime(pid)
	var notFound *exec.ExitError
	if errors.As(err, &notFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if now == startTime {
		stopGroup(pid)
	}
	return nil
}
