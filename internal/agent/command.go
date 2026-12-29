package agent

import (
	"context"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/proc"
)

// command runs a person's own program, without a shell, with the prompt on stdin.
type command contract.Agent

func (c command) Run(ctx context.Context, r Request) (Result, error) {
	a := contract.Agent(c)
	code, err := start(ctx, a, c.Command[0], c.Command[1:], r)
	return exited(ctx, a, r, code, err) // the cost is never known
}

// start runs program, as find returns it, for a.
func start(ctx context.Context, a contract.Agent, program string, args []string, r Request) (int, error) {
	env := r.Env
	if env == nil {
		env = proc.Env(nil)
	}
	path, err := find(a, program, env)
	if err != nil {
		return -1, err
	}
	code, err := proc.Run(ctx, proc.Cmd{Dir: r.Dir, Argv: append([]string{path}, args...), Env: env, Stdin: r.Prompt, Out: r.Log, OnStart: r.OnStart, OnEnd: r.OnEnd})
	// Not errors.As: an error about survivors can hold one too, and must stay.
	if broken, ok := err.(*fs.PathError); ok {
		err = explained(fmt.Sprintf("agent %s: %q could not be started (%v): if it is a script, check its first line, such as #!/bin/sh", a.Name, path, broken.Err))
	}
	return code, err
}

// Installed says whether the program that a runs can be found.
func Installed(a contract.Agent) error {
	var program string
	switch {
	case len(a.Command) > 0:
		program = a.Command[0]
	case a.Use == "claude", a.Use == "codex":
		program = a.Use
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
	other := ""
	if !a.Personal {
		other = ", or choose another one for yourself in " + contract.Agent{Personal: true}.File()
	}
	return "", explained(fmt.Sprintf("agent %s: %q %s: install it, or change the agent in %s%s", a.Name, program, why, a.File(), other))
}

// explained is an ErrUnavailable that says only what is wrong and what to do.
type explained string

func (e explained) Error() string { return string(e) }
func (explained) Unwrap() error   { return ErrUnavailable }
