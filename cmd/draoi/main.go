// Command draoi loops a coding agent on an approved task until its check passes.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/engine"
	"github.com/jjarrett21/draoi/internal/gitx"
)

func main() { os.Exit(run(os.Args[1:])) }

// run returns the exit code: 0 success, 1 failure, 2 wrong usage. "run" succeeds
// only for an accepted goal.
func run(args []string) int {
	commands := map[string]func(context.Context, string) error{"approve": approve, "run": loop}
	if len(args) != 2 || commands[args[0]] == nil {
		fmt.Fprintln(os.Stderr, "usage: draoi approve|run <goal>")
		return 2
	}
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // under nohup it stays ignored
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()
	if err := commands[args[0]](ctx, args[1]); err != nil {
		// An error can quote what an agent wrote.
		fmt.Fprintln(os.Stderr, "draoi:", engine.Visible(err.Error()))
		return 1
	}
	return 0
}

func approve(ctx context.Context, goalID string) error {
	// Only a person may approve: anything that can pipe in "y" is refused.
	if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("approve needs a terminal on standard input, so that a person answers")
	}
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	return engine.Approve(ctx, repo.Root, goalID, os.Stdin, os.Stdout)
}

func loop(ctx context.Context, goalID string) error {
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	outcome, err := engine.Run(ctx, repo.Root, goalID, agent.New, os.Stdout)
	if err == nil && outcome != engine.Accepted {
		err = fmt.Errorf("goal %s is %s", goalID, outcome)
	}
	return err
}
