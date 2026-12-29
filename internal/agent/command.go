package agent

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/proc"
)

// command runs a person's own program, without a shell, with the prompt on stdin.
type command contract.Agent

func (c command) Run(ctx context.Context, r Request) (Result, error) {
	env := r.Env
	if env == nil {
		env = proc.Env(nil)
	}
	path, err := find(contract.Agent(c), c.Command[0], env)
	if err != nil {
		return Result{}, err
	}
	code, err := proc.Run(ctx, proc.Cmd{Dir: r.Dir, Argv: append([]string{path}, c.Command[1:]...), Env: env, Stdin: r.Prompt, Out: r.Log, OnStart: r.OnStart, OnEnd: r.OnEnd})
	return exited(ctx, code, err) // the cost is never known
}

// Installed says whether the program that a runs can be found.
func Installed(a contract.Agent) error {
	var program string
	switch {
	case len(a.Command) > 0:
		program = a.Command[0]
	case a.Use == "claude":
		program = "claude"
	default:
		return nil
	}
	_, err := find(a, program, proc.Env(nil))
	return err
}

// find returns the path of program, looked up in the PATH of env. Only absolute
// entries count: a relative one would be read from the worktree.
func find(a contract.Agent, program string, env []string) (string, error) {
	why := "is not a program that can be run"
	if filepath.IsAbs(program) {
		if path, err := exec.LookPath(program); err == nil {
			return path, nil
		}
	} else {
		why = "was not found on your PATH"
		var list string
		for _, v := range env {
			if value, ok := strings.CutPrefix(v, "PATH="); ok {
				list = value // the last value counts
			}
		}
		for _, dir := range filepath.SplitList(list) {
			if !filepath.IsAbs(dir) {
				continue
			}
			// With a slash in it, LookPath only says whether this file can be run.
			if path, err := exec.LookPath(filepath.Join(dir, program)); err == nil {
				return path, nil
			}
		}
	}
	return "", missing(fmt.Sprintf("agent %s: %q %s: install it, or change the agent in %s", a.Name, program, why, a.File()))
}

// missing is an ErrUnavailable that says only what to do.
type missing string

func (m missing) Error() string { return string(m) }
func (missing) Unwrap() error   { return ErrUnavailable }
