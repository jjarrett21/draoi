package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/proc"
)

// fake runs one shell command per attempt, repeating the last one.
type fake contract.Agent

func (f fake) Run(ctx context.Context, r Request) (Result, error) {
	i := min(r.Attempt, len(f.FakeScript)) - 1
	if i < 0 {
		return Result{}, fmt.Errorf("%w: no script for attempt %d", ErrUnavailable, r.Attempt)
	}
	code, err := proc.Run(ctx, proc.Cmd{Dir: r.Dir, Argv: proc.Shell(f.FakeScript[i]), Env: r.Env, Out: r.Log, OnStart: r.OnStart, OnEnd: r.OnEnd})
	return exited(ctx, contract.Agent(f), r, code, err)
}

// exited is the outcome of a command that has no other way to say how it went.
func exited(ctx context.Context, a contract.Agent, r Request, code int, err error) (Result, error) {
	switch {
	case err != nil:
		return Result{}, stopped(ctx, err)
	case code != 0:
		return Result{}, failed(a, r, fmt.Sprintf("exit code %d", code))
	}
	return Result{}, nil
}

// stopped tells a program that was stopped with ctx from one that could not run.
func stopped(ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, ErrUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// failed is for an agent that ran and did not do its work.
func failed(a contract.Agent, r Request, why string) error {
	return fmt.Errorf("%w: agent %s: %s; its output is in %s", ErrUnavailable, a.Name, why, r.Log.Name())
}
