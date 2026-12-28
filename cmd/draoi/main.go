// Command draoi loops a coding agent on an approved task until its check passes.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/jjarrett21/draoi/internal/engine"
	"github.com/jjarrett21/draoi/internal/gitx"
)

func main() { os.Exit(run(os.Args[1:])) }

// run returns the exit code: 0 success, 1 failure, 2 wrong usage.
func run(args []string) int {
	if len(args) != 2 || args[0] != "approve" {
		fmt.Fprintln(os.Stderr, "usage: draoi approve <goal>")
		return 2
	}
	if err := approve(args[1]); err != nil {
		// An error can quote what an agent wrote.
		fmt.Fprintln(os.Stderr, "draoi:", engine.Visible(err.Error()))
		return 1
	}
	return 0
}

func approve(goalID string) error {
	// Only a person may approve: anything that can pipe in "y" is refused.
	if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("approve needs a terminal on standard input, so that a person answers")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	return engine.Approve(ctx, repo.Root, goalID, os.Stdin, os.Stdout)
}
