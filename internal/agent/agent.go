// Package agent runs a coding agent on one attempt. Nothing an agent returns or
// writes is proof that the work is done.
package agent

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/jjarrett21/draoi/internal/contract"
)

type Request struct {
	Dir, Prompt string
	Attempt     int
	Env         []string
	BudgetUSD   float64 // remaining; 0 = no limit
	Log         *os.File
	OnStart     func(pid int)
	OnEnd       func() // see proc.Cmd
}

// Result is what a run cost. It is read even when Run returns an error.
type Result struct {
	CostUSD   float64
	CostKnown bool
}

type Agent interface {
	Run(ctx context.Context, r Request) (Result, error)
}

var (
	// ErrUnavailable means the agent could not do its work at all.
	ErrUnavailable = errors.New("the agent could not run")
	ErrBudget      = errors.New("the agent reached the budget")
)

func New(a contract.Agent) (Agent, error) {
	if len(a.Command) > 0 {
		return nil, fmt.Errorf("agent %q: running a command as an agent is not supported yet", a.Name)
	}
	switch a.Use {
	case "fake":
		return fake(a.FakeScript), nil
	case "claude":
		return claude{a.Model, a.AllowedTools}, nil
	}
	return nil, fmt.Errorf("agent %q: unknown kind %q", a.Name, a.Use)
}
