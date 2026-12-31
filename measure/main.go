// Command measure compares a plain Claude Code run with Draoi on finished issues.
// README.md holds the method.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// Fixed before the first paid run, so that nobody picks favourites.
const (
	sample = 30
	seed   = 20261231
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, out, errOut io.Writer) int {
	name, goVersion := "measure", ""
	checks := len(args) > 0 && args[0] == "check"
	if checks {
		name, args = "measure check", args[1:]
	}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(errOut)
	dir := flags.String("dir", "", "the private `folder` with the issues")
	if checks {
		flags.StringVar(&goVersion, "go", "", "the full Go `version` for the issues' code, such as 1.26.12")
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || flags.NArg() > 0 || checks && goVersion == "" {
		flags.Usage()
		return 2
	}
	if checks {
		err := check(ctx, *dir, goVersion, func(ctx context.Context, t Task, log io.Writer) (_ Checked, err error) {
			if t.Image, err = Build(ctx, goVersion); err != nil {
				return Checked{}, err
			}
			return checkTask(ctx, t, log)
		}, out)
		if err != nil {
			fmt.Fprintln(errOut, "measure:", err)
			return 1
		}
		return 0
	}
	tasks, err := Load(ctx, *dir)
	if err != nil {
		fmt.Fprintln(errOut, "measure:", err)
		return 1
	}
	fmt.Fprintf(out, "%d issues loaded, %d picked\n", len(tasks), len(Pick(tasks, sample, seed)))
	return 0
}
