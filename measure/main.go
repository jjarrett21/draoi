// Command measure compares a plain Claude Code run with Draoi on finished issues.
// README.md holds the method.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
)

// Fixed before the first paid run, so that nobody picks favourites.
const (
	sample = 30
	seed   = 20261231
)

func main() {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // under nohup it stays ignored
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, out, errOut io.Writer) int {
	name, command := "measure", ""
	if len(args) > 0 && slices.Contains([]string{"check", "plain", "plan", "approve", "run", "report"}, args[0]) {
		command, args = args[0], args[1:]
		name += " " + command
	}
	paid := slices.Contains([]string{"plain", "plan", "run"}, command)
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(errOut)
	dir := flags.String("dir", "", "the private `folder` with the issues")
	var goVersion, keyFile string
	limit, pilot := 0.0, false
	switch command {
	case "":
	case "check":
		flags.StringVar(&goVersion, "go", "", "the full Go `version` for the issues' code, such as 1.26.12")
	default:
		flags.BoolVar(&pilot, "pilot", false, "work on the issues of pilot.json, and not on the sample")
	}
	if paid {
		home, _ := os.UserHomeDir()
		flags.Float64Var(&limit, "limit", 0, "start nothing once all starts in the folder, earlier ones included, have cost this many `dollars`")
		flags.StringVar(&keyFile, "key", filepath.Join(home, ".config/draoi-measure/api-key"), "the `file` with the API key")
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || flags.NArg() > 0 || command == "check" && goVersion == "" || paid && !(limit > 0 && limit <= math.MaxFloat64) {
		flags.Usage()
		return 2
	}
	var err error
	switch command {
	case "":
		var tasks []Task
		if tasks, err = Load(ctx, *dir); err == nil {
			fmt.Fprintf(out, "%d issues loaded, %d picked\n", len(tasks), len(Pick(tasks, sample, seed)))
		}
	case "check":
		err = check(ctx, *dir, goVersion, func(ctx context.Context, t Task, log io.Writer) (_ Checked, err error) {
			if t.Image, err = Build(ctx, goVersion); err != nil {
				return Checked{}, err
			}
			return checkTask(ctx, t, log)
		}, out)
	default:
		err = measure(ctx, command, *dir, pilot, limit, keyFile, out)
	}
	if err != nil {
		fmt.Fprintln(errOut, "measure:", err)
		return 1
	}
	return 0
}

func measure(ctx context.Context, command, dir string, pilot bool, limit float64, keyFile string, out io.Writer) error {
	tasks, err := ready(ctx, dir, pilot)
	if err != nil {
		return err
	}
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	m := &measurer{dir: dir, limit: limit, tasks: tasks, out: out, leftovers: leftovers}
	switch command {
	case "report":
		return m.report()
	case "approve":
		if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return errors.New("approve needs a terminal, so that a person answers")
		}
	default:
		if m.key, err = readKey(keyFile); err != nil {
			return err
		}
	}
	images := map[string]string{}
	for i, t := range tasks {
		if images[t.Go] == "" {
			if images[t.Go], err = Build(ctx, t.Go); err != nil {
				return err
			}
		}
		tasks[i].Image = images[t.Go]
	}
	m.sides = inBoxes{key: m.key, terminal: onTerminal}
	err = map[string]func(context.Context) error{"plain": m.plainAll, "plan": m.planAll, "approve": m.approveAll, "run": m.runAll}[command](ctx)
	if total, terr := m.total(); terr == nil {
		fmt.Fprintf(out, "On record in this folder: $%.2f\n", total)
	}
	return err
}

func leftovers() error {
	ids, err := docker("ps", "-aq", "--filter", "label="+label)
	if err == nil && ids != "" {
		err = errors.New("there are containers of another run, whose agents may still work. If that run is over, remove them with the commands in README.md, under \"The containers\"")
	}
	return err
}
