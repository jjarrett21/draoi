// Command draoi loops a coding agent on an approved task until its check passes.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/engine"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

func main() { os.Exit(run(os.Args[1:])) }

// exit is an error that decides the exit code.
type exit struct {
	code int
	error
}

// code is 0 for success, and only for an accepted goal where "run" is the
// command; 1 blocked, verify failed or declined; 2 wrong usage, or the contract
// needs fixing or approving again; 3 environment, git, lock and anything else;
// 4 out of budget; 130 stopped by a signal.
func code(ctx context.Context, err error) int {
	var coded exit
	switch {
	case err == nil:
		return 0
	// Before the signal: that the approval is gone matters more.
	case errors.Is(err, engine.ErrVoided):
		return 2
	case ctx.Err() != nil:
		return 130
	case errors.As(err, &coded):
		return coded.code
	case errors.Is(err, engine.ErrDeclined):
		return 1
	// Before approval: approving again does not fix the environment.
	case errors.Is(err, gate.ErrEnvironment):
		return 3
	case errors.Is(err, engine.ErrNeedsApproval), errors.Is(err, store.ErrNotApproved), errors.Is(err, engine.ErrNotWaivable):
		return 2
	}
	return 3
}

func run(args []string) int {
	commands := map[string]func(context.Context, string) error{"approve": approve, "run": loop, "status": status, "verify": verify}
	if len(args) == 3 && args[0] == "waive" {
		finding := args[2]
		commands["waive"] = func(ctx context.Context, goalID string) error { return waive(ctx, goalID, finding) }
		args = args[:2]
	}
	if len(args) == 1 && (args[0] == "init" || args[0] == "doctor") {
		commands["init"], commands["doctor"] = setUp, doctor
		args = append(args, "") // they have no goal
	}
	if len(args) != 2 || commands[args[0]] == nil {
		fmt.Fprintln(os.Stderr, "usage: draoi init|doctor\n       draoi approve|run|status|verify <goal>\n       draoi waive <goal> <finding>")
		return 2
	}
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // under nohup it stays ignored
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()
	err := commands[args[0]](ctx, args[1])
	if err != nil {
		// An error can quote what an agent wrote.
		fmt.Fprintln(os.Stderr, "draoi:", engine.Visible(err.Error()))
	}
	return code(ctx, err)
}

// person refuses command where anything could pipe in the answer.
func person(command string) error {
	if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return exit{2, fmt.Errorf("%s needs a terminal on standard input, so that a person answers", command)}
	}
	return nil
}

func setUp(ctx context.Context, _ string) error {
	if err := person("init"); err != nil {
		return err
	}
	return engine.Init(ctx, ".", os.Stdin, os.Stdout)
}

func doctor(ctx context.Context, _ string) error {
	personal, err := contract.ReadPersonal()
	if err != nil {
		return exit{2, err}
	}
	var in io.Reader // nil unless a person can answer
	if person("doctor") == nil {
		in = os.Stdin
	}
	return engine.Doctor(ctx, ".", personal, in, os.Stdout)
}

func waive(ctx context.Context, goalID, findingID string) error {
	if err := person("waive"); err != nil {
		return err
	}
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	return engine.Waive(ctx, repo.Root, goalID, findingID, os.Stdin, os.Stdout)
}

func approve(ctx context.Context, goalID string) error {
	if err := person("approve"); err != nil {
		return err
	}
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	personal, err := contract.ReadPersonal()
	if err != nil {
		return exit{2, err}
	}
	return engine.Approve(ctx, repo.Root, goalID, personal, os.Stdin, os.Stdout)
}

func loop(ctx context.Context, goalID string) error {
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	outcome, err := engine.Run(ctx, repo.Root, goalID, contract.ReadPersonal, agent.New, os.Stdout)
	if err == nil && outcome != engine.Accepted {
		code := 1
		if outcome == engine.OutOfBudget {
			code = 4
		}
		err = exit{code, fmt.Errorf("goal %s is %s", goalID, outcome)}
	}
	return err
}

func status(_ context.Context, goalID string) error {
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	personal, err := contract.ReadPersonal()
	if err != nil {
		return exit{2, err}
	}
	return engine.Status(repo.Root, goalID, personal, os.Stdout)
}

func verify(ctx context.Context, goalID string) error {
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	passed, err := engine.Verify(ctx, repo.Root, goalID, os.Stdout)
	if err == nil && !passed {
		err = exit{1, fmt.Errorf("goal %s does not pass on HEAD", goalID)}
	}
	return err
}
