// Command draoi loops a coding agent on an approved task until its check passes.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unsafe"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/engine"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/safefile"
	"github.com/jjarrett21/draoi/internal/store"
)

func main() { os.Exit(run(os.Args[1:])) }

// exit is an error that decides the exit code.
type exit struct {
	code int
	error
}

// code is 0 for success, and only for an accepted goal where "run" is the
// command; 1 blocked, verify failed, declined or nothing planned; 2 wrong usage,
// or the contract needs fixing or approving again; 3 environment, git, lock and
// anything else; 4 out of budget; 130 stopped by a signal, or
// because nobody reads the output.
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
	case errors.Is(err, engine.ErrDeclined), errors.Is(err, engine.ErrNotPlanned):
		return 1
	// Before approval: approving again does not fix the environment.
	case errors.Is(err, gate.ErrEnvironment):
		return 3
	case errors.Is(err, engine.ErrNeedsApproval), errors.Is(err, store.ErrNotApproved), errors.Is(err, engine.ErrNotWaivable):
		return 2
	}
	return 3
}

const usage = "usage: draoi init|doctor|version\n       draoi plan [--small|--large] [--goal <goal>] <text>|<file>|-\n       draoi approve|run|status|verify <goal>\n       draoi waive <goal> <finding>  (with several tasks: <task>/<finding>)"

// output is standard output. Once nobody reads it any more, as after "| head", it calls gone.
type output struct{ gone func() }

func (o output) Write(p []byte) (int, error) {
	n, err := os.Stdout.Write(p)
	if errors.Is(err, syscall.EPIPE) {
		o.gone()
	}
	return n, err
}

var stdout io.Writer = os.Stdout

func run(args []string) int {
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		printVersion()
		return 0
	}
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
	if len(args) > 0 && args[0] == "plan" {
		what := args[1:]
		commands["plan"] = func(ctx context.Context, _ string) error { return plan(ctx, what) }
		args = []string{"plan", ""}
	}
	if len(args) != 2 || commands[args[0]] == nil {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // under nohup it stays ignored
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()
	// Unless it is caught, SIGPIPE ends draoi at once, and its agents work on.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	ctx, cancel := context.WithCancel(ctx) // not stop: a later Ctrl-C would end draoi at once
	defer cancel()
	stdout = output{cancel}
	err := commands[args[0]](ctx, args[1])
	if err != nil {
		// An error can quote what an agent wrote.
		fmt.Fprintln(os.Stderr, "draoi:", engine.Visible(err.Error()))
	}
	return code(ctx, err)
}

// person refuses command where anything could pipe in the answer.
func person(command string) error {
	// Only a terminal has a window size. /dev/null is a character device too.
	var size [4]uint16
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size))); errno != 0 {
		return exit{2, fmt.Errorf("%s needs a terminal on standard input, so that a person answers", command)}
	}
	return nil
}

func setUp(ctx context.Context, _ string) error {
	if err := person("init"); err != nil {
		return err
	}
	return engine.Init(ctx, ".", os.Stdin, stdout)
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
	return engine.Doctor(ctx, ".", personal, in, stdout)
}

// plan takes what follows its name on the command line.
func plan(ctx context.Context, args []string) error {
	req := engine.PlanRequest{}
	// Text can start with a dash too, as a list does, but then it holds a space.
	for len(args) > 0 && args[0] != "-" && strings.HasPrefix(args[0], "-") && !strings.ContainsAny(args[0], " \n") {
		switch args[0] {
		case "--small":
			req.Small = true
		case "--large":
			req.Large = true
		case "--goal":
			if len(args) < 2 || strings.HasPrefix(args[1], "-") {
				return exit{2, fmt.Errorf("--goal needs the name of a goal\n%s", usage)}
			}
			req.Goal, args = args[1], args[1:]
		default:
			return exit{2, fmt.Errorf("plan has no flag %s\n%s", args[0], usage)}
		}
		args = args[1:]
	}
	if req.Small && req.Large {
		return exit{2, fmt.Errorf("--small asks for one task and --large for several: leave one of them out\n%s", usage)}
	}
	for i, arg := range args {
		if i > 0 && slices.Contains([]string{"--small", "--large", "--goal"}, arg) {
			return exit{2, fmt.Errorf("%s goes before the text\n%s", arg, usage)}
		}
	}
	if len(args) == 0 || args[0] == "-" && len(args) > 1 {
		return exit{2, errors.New(usage)}
	}
	// Not standard input, which can be the issue.
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return exit{2, fmt.Errorf("plan needs a terminal, so that a person answers its questions: %w", err)}
	}
	defer tty.Close()
	if req.Issue, err = issue(ctx, args); err != nil {
		return err
	}
	personal, err := contract.ReadPersonal()
	if err != nil {
		return exit{2, err}
	}
	return engine.Plan(ctx, ".", req, personal, agent.New, tty, stdout)
}

// issue reads what args name. It does not wait for input once ctx ends.
func issue(ctx context.Context, args []string) (string, error) {
	from := io.Reader(strings.NewReader(strings.Join(args, " ")))
	if len(args) == 1 {
		if info, err := os.Stat(args[0]); args[0] == "-" {
			from = os.Stdin
		} else if (err != nil || !info.Mode().IsRegular()) && args[0] != "" && !strings.ContainsFunc(args[0], unicode.IsSpace) {
			return "", exit{2, fmt.Errorf(`there is no file %s: to plan a single word, send it on standard input with "-"`, args[0])}
		} else if err == nil && info.Mode().IsRegular() {
			f, err := safefile.Open(args[0], os.O_RDONLY, 0)
			if err != nil {
				return "", exit{2, err}
			}
			defer f.Close()
			from = f
		}
	}
	const most = 256 << 10
	var b []byte
	read := make(chan error, 1)
	go func() {
		var err error
		b, err = io.ReadAll(io.LimitReader(from, most+1))
		read <- err
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case err := <-read:
		switch {
		case err != nil:
			return "", fmt.Errorf("read the issue: %w", err)
		case len(b) > most:
			return "", exit{2, fmt.Errorf("the issue is longer than %d KiB", most>>10)}
		case strings.TrimSpace(string(b)) == "":
			return "", exit{2, errors.New("the issue is empty")}
		}
		return string(b), nil
	}
}

func waive(ctx context.Context, goalID, findingID string) error {
	if err := person("waive"); err != nil {
		return err
	}
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	return engine.Waive(ctx, repo.Root, goalID, findingID, os.Stdin, stdout)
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
	return engine.Approve(ctx, repo.Root, goalID, personal, os.Stdin, stdout)
}

func loop(ctx context.Context, goalID string) error {
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	outcome, err := engine.Run(ctx, repo.Root, goalID, contract.ReadPersonal, agent.New, stdout)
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
	return engine.Status(repo.Root, goalID, personal, stdout)
}

func verify(ctx context.Context, goalID string) error {
	repo, err := gitx.Find(".")
	if err != nil {
		return err
	}
	passed, err := engine.Verify(ctx, repo.Root, goalID, stdout)
	if err == nil && !passed {
		err = exit{1, fmt.Errorf("goal %s does not pass on HEAD", goalID)}
	}
	return err
}
