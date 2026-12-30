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
	OnEnd   func() // once started, called when the group has been stopped, before Run returns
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
	if c.OnEnd != nil {
		defer c.OnEnd()
	}
	pid := cmd.Process.Pid
	stopped := false
	defer func() {
		if !stopped { // a panic: the callers' own cleanup needs the group gone, and comes next
			await(pid, syscall.SIGKILL, killWait)
			cmd.Process.Kill()
			go cmd.Wait()
		}
	}()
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
	stopped = true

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
		pids, err := live(pgid)
		if err == nil && len(pids) == 0 {
			return nil
		}
		if time.Now().After(end) {
			return errors.Join(fmt.Errorf("%w in group %d", ErrSurvivors, pgid), err)
		}
	}
}

// live lists the group's members that are not zombies. kill cannot tell: with
// only zombies left it gives EPERM on macOS and success on Linux.
func live(pgid int) (pids []int, err error) {
	if syscall.Kill(-pgid, 0) == syscall.ESRCH {
		return nil, nil
	}
	out, err := ps("-A", "-o", "pid=,pgid=,stat=")
	if err != nil {
		return nil, fmt.Errorf("proc: list processes: %w", err)
	}
	id := strconv.Itoa(pgid)
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[1] == id && f[2][0] != 'Z' {
			pid, err := strconv.Atoi(f[0])
			if err != nil {
				return nil, fmt.Errorf("proc: list processes: %w", err)
			}
			pids = append(pids, pid)
		}
	}
	return pids, nil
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

var errNoProcess = errors.New("no such process")

// StartTime identifies a process across PID reuse.
func StartTime(pid int) (string, error) {
	out, err := ps("-o", "lstart=", "-p", strconv.Itoa(pid))
	s := strings.TrimSpace(out)
	// Exit status 1 with no output is ps for "no such process". Anything else,
	// such as ps being killed, says nothing about the process.
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && s == "" {
		err = errNoProcess
	} else if err == nil && s == "" {
		err = errors.New("ps printed nothing")
	}
	if err != nil {
		return "", fmt.Errorf("proc: start time of %d: %w", pid, err)
	}
	return s, nil
}

// KillGroup stops the group led by pid, if pid is still the process that started
// at startTime. If the leader was already gone, the group cannot be identified:
// nothing is sent, and live members are reported with ErrSurvivors.
//
// The caller is not the leader's parent and cannot hold its ID. Once the leader
// has been verified, its absence does not stop the SIGKILL, because an ID is not
// reused while its group has members. A window remains: if the group empties and
// the ID is reused between a look and the next signal (including SIGKILL
// resends), the new group is signaled.
func KillGroup(pid int, startTime string) error {
	if pid <= 1 {
		return fmt.Errorf("proc: refusing to kill group %d", pid)
	}
	now, err := StartTime(pid)
	if errors.Is(err, errNoProcess) {
		pids, err := live(pid)
		if len(pids) > 0 {
			return fmt.Errorf("%w in group %d (PIDs %v): leader gone, nothing sent", ErrSurvivors, pid, pids)
		}
		return err
	}
	if err != nil || now != startTime {
		return err
	}
	syscall.Kill(-pid, syscall.SIGTERM)
	if await(pid, 0, grace) == nil {
		return nil
	}
	switch now, err = StartTime(pid); {
	case errors.Is(err, errNoProcess):
		if pids, err := live(pid); len(pids) == 0 {
			return err // nil if the group has emptied: send nothing more
		}
	case err != nil:
		return errors.Join(fmt.Errorf("%w in group %d: SIGKILL not sent", ErrSurvivors, pid), err)
	case now != startTime:
		return nil
	}
	return await(pid, syscall.SIGKILL, killWait)
}
