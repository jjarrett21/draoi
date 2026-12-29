package agent

import (
	"context"
	"fmt"

	"github.com/jjarrett21/draoi/internal/proc"
)

// fake runs one shell command per attempt, repeating the last one.
type fake []string

func (f fake) Run(ctx context.Context, r Request) (Result, error) {
	i := min(r.Attempt, len(f)) - 1
	if i < 0 {
		return Result{}, fmt.Errorf("%w: no script for attempt %d", ErrUnavailable, r.Attempt)
	}
	code, err := proc.Run(ctx, proc.Cmd{Dir: r.Dir, Argv: proc.Shell(f[i]), Env: r.Env, Out: r.Log, OnStart: r.OnStart, OnEnd: r.OnEnd})
	return exited(ctx, code, err)
}

// exited is the outcome of a command that has no other way to say how it went.
func exited(ctx context.Context, code int, err error) (Result, error) {
	switch {
	case ctx.Err() != nil && err != nil:
		return Result{}, err
	case err != nil:
		return Result{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	case code != 0:
		return Result{}, fmt.Errorf("%w: exit code %d", ErrUnavailable, code)
	}
	return Result{}, nil
}
