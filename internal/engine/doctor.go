package engine

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
)

// diagnosis prints what Doctor finds, one check at a time.
type diagnosis struct {
	limits   limits
	out      io.Writer
	problems int
}

// say prints a line. Only its first one is not indented, whatever the text holds.
func (d *diagnosis) say(status, text string) {
	fmt.Fprintf(d.out, "%-8s %s\n", status, strings.ReplaceAll(Visible(text), "\n", "\n         "))
}

func (d *diagnosis) problem(text, do string) {
	d.problems++
	d.say("problem", text+"\n"+do)
}

// skip is for checks that cannot be made without need.
func (d *diagnosis) skip(need string, checks ...string) {
	for _, check := range checks {
		d.say("unknown", check+": needs "+need)
	}
}

func (d *diagnosis) err() error {
	if d.problems == 0 {
		return nil
	}
	return fmt.Errorf("problems found: %d", d.problems)
}

// Doctor says on out whether the repo that holds root is ready for a goal, and what to
// do if not. It changes nothing in the repo. in is nil if no person can answer on it.
func Doctor(ctx context.Context, root string, personal contract.Personal, in io.Reader, out io.Writer) error {
	return doctorWithin(ctx, standard(), root, personal, in, out)
}

func doctorWithin(ctx context.Context, l limits, root string, personal contract.Personal, in io.Reader, out io.Writer) error {
	d := &diagnosis{limits: l, out: out}
	const getGit = "install git 2.36 or newer"
	version, err := gitx.Repo{Root: root}.Version()
	if err != nil {
		d.problem("git: "+err.Error(), getGit)
		return d.err()
	}
	var major, minor int
	fmt.Sscanf(version, "%d.%d", &major, &minor) // what is no version stays 0.0
	old := major < 2 || major == 2 && minor < 36
	if old {
		d.problem("git: this is version "+version, getGit)
	} else {
		d.say("ok", "git: version "+version)
	}

	r, err := gitx.Find(root)
	if err != nil {
		return err
	}
	head, err := r.Offline().Head() // before the consent
	if errors.Is(err, gitx.ErrNotHere) {
		d.problem("first commit: "+err.Error(), "look at the remotes in .git/config first")
	} else if err != nil {
		d.problem("first commit: "+err.Error(), "make a first commit: Draoi works from commits")
	} else {
		d.say("ok", "first commit: there is one")
	}

	cfg, err := contract.LoadConfig(r.Root)
	var roles contract.Setup
	if err == nil {
		roles, err = cfg.Resolve(personal)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			d.problem("config: there is no .draoi/config.json", `run "draoi init"`)
		} else {
			d.problem("config: "+err.Error(), "correct that in the file")
		}
		d.skip("a config that loads", "agents", "login", "setup", "check")
		return d.err()
	}
	d.say("ok", "config: it loads")

	var agents []contract.Agent
	missing := map[string]bool{}
	for _, a := range []contract.Agent{roles.Build, roles.Review, roles.Takeover, roles.Plan} {
		if slices.ContainsFunc(agents, func(b contract.Agent) bool { return b.Name == a.Name }) {
			continue
		}
		agents = append(agents, a)
		if err := agent.Installed(a); err != nil {
			missing[a.Name] = true
			d.problem("agent "+a.Name+": not installed", err.Error()) // it says what to do
		} else {
			d.say("ok", "agent "+a.Name+": installed")
		}
	}

	if old { // it may not know the calls that consent and worktrees need
		d.skip("a newer git", "login", "setup", "check")
		return d.err()
	}
	var lines *bufio.Reader
	if in != nil {
		lines = bufio.NewReader(in)
	}
	if err := consent(ctx, r, cfg, agents, lines, out); err != nil {
		fmt.Fprintln(out, "Login, setup and check were not looked at.")
		return err
	}
	for _, a := range agents {
		who := "login of agent " + a.Name
		if missing[a.Name] {
			d.skip("the agent", who)
			continue
		}
		a.Env = slices.Concat(cfg.Env, a.Env) // as in a run
		known, ok, err := agent.LoggedIn(ctx, a)
		switch {
		case ctx.Err() != nil:
			return cmp.Or(err, ctx.Err())
		case errors.Is(err, agent.ErrUnavailable):
			d.problem(who+": "+err.Error(), "then run \"draoi doctor\" again")
		case errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, proc.ErrSurvivors):
			d.say("unknown", who+": its program did not answer in time")
		case err != nil:
			d.say("unknown", who+": "+err.Error())
		case !known:
			d.say("unknown", who+": Draoi cannot tell")
		case !ok:
			d.problem(who+": logged out", fmt.Sprintf("log in with %q", map[string]string{"claude": "claude auth login", "codex": "codex login"}[a.Use]))
		default:
			d.say("ok", who+": logged in")
		}
	}
	if head == "" {
		d.skip("a first commit", "setup", "check")
		return d.err()
	}
	if err := d.commands(ctx, r, cfg, head); err != nil {
		return err
	}
	return d.err()
}

// commands runs the setup and the default check of cfg in a clean worktree of head.
func (d *diagnosis) commands(ctx context.Context, r gitx.Repo, cfg contract.Config, head string) (err error) {
	defer warnSettings(r, d.out)()
	dir, remove, err := checkout(r, head)
	if err != nil {
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
		d.problem("setup: no clean worktree to run it in: "+err.Error(), "make \"git worktree add\" work for this commit")
		d.skip("a clean worktree", "check")
		return nil
	}
	defer func() { err = errors.Join(err, remove()) }()
	log, err := os.CreateTemp("", "draoi-doctor-*")
	if err != nil {
		return err
	}
	defer os.Remove(log.Name())
	defer log.Close()
	limit := d.limits.check(contract.Goal{CheckTimeout: 10 * time.Minute}) // of a goal that sets none
	showOutput := func() error {
		output, err := tail(log)
		if output != "" {
			fmt.Fprintf(d.out, "         The end of its output:\n%s", block([]byte(output)))
		}
		return err
	}

	timed, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err = gate.Setup(timed, r, cfg, dir, log, nil, nil)
	switch {
	case ctx.Err() != nil:
		return cmp.Or(err, ctx.Err())
	case err != nil:
		d.problem("setup: "+strings.TrimPrefix(err.Error(), gate.ErrEnvironment.Error()+": "),
			`make it work in a fresh checkout, or change "setup" in .draoi/config.json`)
		err = showOutput()
		d.skip("a setup that passes", "check")
		return err
	case cfg.Setup == "":
		d.say("ok", "setup: none is set")
	default:
		d.say("ok", "setup: passes in a clean worktree: "+name(cfg.Setup))
	}

	if cfg.Check == "" {
		d.say("unknown", "check: no default is set, so each goal needs its own")
		return nil
	}
	_, seekErr := log.Seek(0, io.SeekStart)
	if err := errors.Join(log.Truncate(0), seekErr); err != nil { // setup's output
		return err
	}
	timed, cancel = context.WithTimeout(ctx, limit)
	defer cancel()
	code, err := proc.Run(timed, proc.Cmd{Dir: dir, Argv: proc.Shell(cfg.Check), Env: proc.Env(cfg.Env), Out: log})
	const change = `make it run in a fresh checkout, or change "check" in .draoi/config.json`
	switch {
	case ctx.Err() != nil:
		return cmp.Or(err, ctx.Err())
	case errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, proc.ErrSurvivors):
		d.problem(fmt.Sprintf("check: did not finish within %s: %s", limit, name(cfg.Check)), "make it faster, or set a higher check_minutes in each goal")
	case err != nil:
		d.problem("check: "+name(cfg.Check)+": "+err.Error(), change)
	case code == 126 || code == 127: // the shell's codes for what it cannot run or find
		d.problem(fmt.Sprintf("check: cannot run, exit code %d: %s", code, name(cfg.Check)), change)
	case code != 0:
		d.say("ok", fmt.Sprintf("check: runs in a clean worktree, and fails there with exit code %d: %s", code, name(cfg.Check)))
	default:
		d.say("ok", "check: runs and passes in a clean worktree: "+name(cfg.Check))
		return nil
	}
	return showOutput()
}
