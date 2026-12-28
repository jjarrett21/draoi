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
	poll      = 10 * time.Millisecond
	grace     = 5 * time.Second // between SIGTERM and SIGKILL
	killWait  = 2 * time.Second // for SIGKILL to take effect
	pipeWait  = time.Second     // for stdin to close after exit
	psTimeout = 5 * time.Second
)

// ErrSurvivors means processes in the group were still alive after SIGKILL, or
// could not be shown to be dead.
var ErrSurvivors = errors.New("proc: processes still alive")

type Cmd struct {
	Dir     string
	Argv    []string
	Env     []string // nil means Env(nil)
	Stdin   string
	Out     *os.File // stdout and stderr; nil discards
	OnStart func(pid int)
}

// Run returns the exit code, or -1 and ctx.Err() if ctx ended before the command
// did. An error wrapping ErrSurvivors can accompany either.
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
	cmd.WaitDelay = pipeWait // an escaped child may hold the stdin pipe open
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	pid := cmd.Process.Pid
	if c.OnStart != nil {
		c.OnStart(pid)
	}

	var stop error // why a command that has not exited must be stopped
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for stop == nil {
		done, err := exited(pid)
		if done {
			break
		}
		if stop = err; stop != nil {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			// If it finished by itself first, keep its result.
			if done, _ := exited(pid); !done {
				stop = ctx.Err()
			}
		}
	}

	// A group ID cannot be reused while the leader is unreaped, so every signal
	// to the group is sent before cmd.Wait.
	if stop != nil {
		syscall.Kill(-pid, syscall.SIGTERM)
		await(pid, 0, grace)
	}
	survivors := await(pid, syscall.SIGKILL, killWait)

	if stop != nil {
		cmd.Process.Kill() // in case the leader left its group
		waited := make(chan struct{})
		go func() { cmd.Wait(); close(waited) }()
		select {
		case <-waited:
		case <-time.After(pipeWait + killWait): // a leader that cannot die
		}
		if survivors != nil {
			stop = errors.Join(stop, survivors)
		}
		return -1, stop
	}
	err := cmd.Wait()
	if cmd.ProcessState == nil {
		return -1, errors.Join(err, survivors)
	}
	if ws := cmd.ProcessState.Sys().(syscall.WaitStatus); ws.Signaled() {
		return 128 + int(ws.Signal()), survivors
	}
	return cmd.ProcessState.ExitCode(), survivors
}

// waitid options: WNOHANG, WEXITED and WNOWAIT (leave the child unreaped).
var waitOptions = func() uintptr {
	if runtime.GOOS == "darwin" {
		return 0x1 | 0x4 | 0x20
	}
	return 0x1 | 0x4 | 0x01000000
}()

// exited reports whether the child pid has terminated, without reaping it.
func exited(pid int) (bool, error) {
	const pPID = 1
	for {
		var info [16]uint64 // siginfo_t
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info)), waitOptions, 0, 0)
		switch errno {
		case 0:
			// si_code: exited, killed or dumped. macOS can also report stops.
			code := int32(info[1])
			return code >= 1 && code <= 3, nil
		case syscall.EINTR:
		case syscall.ECHILD:
			return true, nil
		default:
			return false, fmt.Errorf("proc: waitid %d: %w", pid, errno)
		}
	}
}

// await waits for the group to have no live member, sending sig (unless 0)
// before each look so that a child forked during the last one is caught.
func await(pgid int, sig syscall.Signal, limit time.Duration) error {
	for end := time.Now().Add(limit); ; time.Sleep(poll) {
		if sig != 0 {
			syscall.Kill(-pgid, sig)
		}
		alive, err := live(pgid)
		if !alive {
			return nil
		}
		if time.Now().After(end) {
			return errors.Join(fmt.Errorf("%w in group %d", ErrSurvivors, pgid), err)
		}
	}
}

// live reports whether the group has a member that is not a zombie. kill cannot
// tell: with only zombies left it gives EPERM on macOS and success on Linux.
func live(pgid int) (bool, error) {
	if syscall.Kill(-pgid, 0) == syscall.ESRCH {
		return false, nil
	}
	out, err := ps("-A", "-o", "pgid=,stat=")
	if err != nil {
		return true, fmt.Errorf("proc: list processes: %w", err)
	}
	id := strconv.Itoa(pgid)
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == id && f[1][0] != 'Z' {
			return true, nil
		}
	}
	return false, nil
}

func ps(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	cmd.WaitDelay = pipeWait
	out, err := cmd.Output()
	if ctx.Err() != nil {
		err = fmt.Errorf("ps: %w", ctx.Err())
	}
	return string(out), err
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
	out, err := ps("-o", "lstart=", "-p", strconv.Itoa(pid))
	if err != nil {
		return "", fmt.Errorf("proc: start time of %d: %w", pid, err)
	}
	s := strings.TrimSpace(out)
	if s == "" {
		return "", fmt.Errorf("proc: no process %d", pid)
	}
	return s, nil
}

// KillGroup stops the group led by pid, if pid is still the process that started
// at startTime.
//
// The caller is not the leader's parent and cannot hold its ID, so the start time
// is checked again before SIGKILL. A window remains: if the group empties and the
// ID is reused after that check (or between two SIGKILL resends), the new group
// is signaled. If the leader is gone by then, SIGKILL is not sent.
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
	if now != startTime {
		return nil
	}
	syscall.Kill(-pid, syscall.SIGTERM)
	if await(pid, 0, grace) == nil {
		return nil
	}
	if now, err := StartTime(pid); err != nil || now != startTime {
		return errors.Join(fmt.Errorf("%w in group %d: leader can no longer be verified, SIGKILL not sent", ErrSurvivors, pid), err)
	}
	return await(pid, syscall.SIGKILL, killWait)
}
