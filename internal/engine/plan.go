package engine

import (
	"bufio"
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
	"github.com/jjarrett21/draoi/internal/plan"
	"github.com/jjarrett21/draoi/internal/proc"
)

// ErrLarge means that the planner wants several tasks, which a goal cannot hold yet.
var ErrLarge = errors.New("this needs several tasks, and a goal can hold only one so far")

// planLimit is for one start of the planner. It is a variable so that tests need not
// wait whole minutes.
var planLimit = 30 * time.Minute

// PlanRequest is what a person wants planned.
type PlanRequest struct {
	Issue string
	Small bool // one task is wanted
}

// planner is one Plan.
type planner struct {
	repo     gitx.Repo
	cfg      contract.Config
	agent    contract.Agent
	build    Builder
	out      io.Writer
	settings string   // git's settings before anything ran
	dir      string   // the worktree that every start of the agent shares
	log      *os.File // of setup and the agent
	keepLog  bool
	starts   int
	draft    plan.Draft
}

// Plan has the agent of the plan role draft a goal from an issue, in a worktree of HEAD
// that is gone afterwards. It asks on tty whether it may run what the config names, and
// then the agent's questions. Nothing in the checkout is changed.
func Plan(ctx context.Context, root string, req PlanRequest, personal contract.Personal, build Builder, tty io.ReadWriter, out io.Writer) (err error) {
	r, err := gitx.Find(root)
	if err != nil {
		return err
	}
	cfg, err := contract.LoadConfig(r.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return needsApproval{errors.New(`there is no .draoi/config.json: run "draoi init"`)}
	}
	if err != nil {
		return needsApproval{err}
	}
	roles, err := cfg.Resolve(personal)
	if err != nil {
		return needsApproval{err}
	}
	// Before the question: a yes would be of no use.
	for _, a := range []contract.Agent{roles.Plan, roles.Review} {
		if err := agent.Installed(a); err != nil {
			return err
		}
	}
	if err := usablePS(); err != nil {
		return err
	}
	head, err := r.Head()
	if err != nil {
		return fmt.Errorf("%w: make a first commit: Draoi works from commits", err)
	}
	dogma, err := readFile(r.Root, ".draoi/DOGMA.md")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return needsApproval{err}
	}

	in := bufio.NewReader(tty)
	// The agents that doctor asks about, so that one yes covers both.
	if err := consent(ctx, r, cfg, []contract.Agent{roles.Build, roles.Review, roles.Takeover, roles.Plan}, in, tty); err != nil {
		return err
	}
	dirty, err := r.Dirty(r.Root)
	if err != nil {
		return err
	}
	if len(dirty) > 0 {
		fmt.Fprintln(out, "Uncommitted files, which the planner does not see:")
		for _, p := range dirty {
			fmt.Fprintf(out, "  %s\n", name(p))
		}
	}

	p := &planner{repo: r, cfg: cfg, agent: roles.Plan, build: build, out: out}
	if p.settings, err = r.SettingsFingerprint(); err != nil {
		return err
	}
	// The agent runs as the person, so it can reach any goal and the personal config.
	s, err := open(r, "")
	if err != nil {
		return err
	}
	goals := &run{repo: r, s: s, out: out}
	if goals.atStart = goals.others(ctx, nil); goals.atStart == nil {
		return ctx.Err()
	}
	config := personal.See()
	defer func() {
		if changed := configNote(config, "the planner"); changed != "" {
			fmt.Fprintf(out, "warning: %s", changed)
		}
		goals.warnOthers(ctx)
	}()

	if p.log, err = os.CreateTemp("", "draoi-plan-*"); err != nil {
		return err
	}
	defer func() {
		p.log.Close()
		if !p.keepLog {
			os.Remove(p.log.Name())
		}
	}()
	dir, remove, err := checkout(r, head)
	if err != nil {
		return errors.Join(ctx.Err(), err)
	}
	defer func() { err = errors.Join(err, remove()) }()
	p.dir = dir
	if err := p.setup(ctx); err != nil {
		return err
	}

	fmt.Fprintf(out, "The planner looks for questions, for at most %s\n", planLimit)
	var questions []string
	err = p.write(ctx, "the questions", plan.QuestionsFile, questionPrompt(dogma.data, req.Issue), func() (err error) {
		questions, err = plan.ReadQuestions(dir)
		return err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Questions: %d\n", len(questions))
	answers := make([]string, len(questions))
	for i, q := range questions {
		shown := fmt.Sprintf("\nQuestion %d of %d:\n%sAnswer in one line, or Enter to let the planner decide: ", i+1, len(questions), block([]byte(q)))
		if answers[i], err = answer(ctx, in, tty, []byte(shown)); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "The planner writes the draft, for at most %s\n", planLimit)
	err = p.write(ctx, "the draft", plan.DraftFile, draftPrompt(dogma.data, cfg, req.Issue, questions, answers, req.Small), func() (err error) {
		p.draft, err = plan.ReadDraft(dir)
		return err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nGoal: %s\nSize: %s\nWhy:\n%s", name(p.draft.Goal), name(p.draft.Size), block([]byte(p.draft.Why)))
	if p.draft.Size == "large" {
		return fmt.Errorf("%w. Nothing was written. The planner would split it into:\n%sPlan one of these by itself, with \"draoi plan --small\"", ErrLarge, block([]byte(strings.Join(p.draft.Split, "\n"))))
	}
	return nil
}

func (p *planner) setup(ctx context.Context) error {
	timed, cancel := context.WithTimeout(ctx, checkLimit(contract.Goal{CheckTimeout: 10 * time.Minute})) // of a goal that sets none
	defer cancel()
	err := gate.Setup(timed, p.repo, p.cfg, p.dir, p.log, nil, nil)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil && ctx.Err() == nil {
		if output, _ := tail(p.log); output != "" {
			fmt.Fprintf(p.out, "The end of setup's output:\n%s", block([]byte(output)))
		}
	}
	return errors.Join(err, sameSettings(p.repo, p.settings))
}

// write has the agent write what, which is file, until read accepts it. It gets a second
// try.
func (p *planner) write(ctx context.Context, what, file, text string, read func() error) error {
	var whys []string
	for {
		// The commit, setup or an earlier start can have left a file there.
		if err := emptyFolder(p.dir, plan.Dir); err != nil {
			return fmt.Errorf("%w: prepare the planner: %w", gate.ErrEnvironment, err)
		}
		told := text
		if len(whys) > 0 {
			told += againPrompt(whys[len(whys)-1])
		}
		why, err := p.start(ctx, what, told)
		if err != nil {
			return err
		}
		if why == "" {
			err := read()
			if err == nil {
				return nil
			}
			if why = err.Error(); errors.Is(err, fs.ErrNotExist) {
				why = "it left no " + file
			}
		}
		if whys = append(whys, why); len(whys) == 2 {
			p.keepLog = true
			return fmt.Errorf("%w: agent %s did not write %s, and a second try went no better: %s; its output is in %s",
				gate.ErrEnvironment, name(p.agent.Name), what, strings.Join(slices.Compact(whys), "; then: "), name(p.log.Name()))
		}
		fmt.Fprintf(p.out, "That does not count: %s\nTrying once more\n", name(why))
	}
}

// start runs the agent until it ends or its time is up, and returns why it could not do
// its work, or "". An error means that nothing it left may be used.
func (p *planner) start(ctx context.Context, what, text string) (why string, err error) {
	worker, err := p.build(p.agent)
	if err != nil {
		return "", err
	}
	timed, cancel := context.WithTimeout(ctx, planLimit)
	defer cancel()
	p.starts++
	res, agentErr := worker.Run(timed, agent.Request{
		Dir: p.dir, Prompt: text, Attempt: p.starts, Env: proc.Env(slices.Concat(p.cfg.Env, p.agent.Env)), Log: p.log,
	})
	if res.CostKnown {
		fmt.Fprintf(p.out, "Cost of %s: $%.4f\n", what, res.CostUSD)
	}
	// Before any other git call, which the agent's settings could steer.
	err = errors.Join(ctx.Err(), sameSettings(p.repo, p.settings))
	if errors.Is(agentErr, proc.ErrSurvivors) {
		err = errors.Join(err, agentErr)
	}
	if err != nil {
		return "", err
	}
	switch {
	case errors.Is(agentErr, context.DeadlineExceeded):
		return fmt.Sprintf("it timed out after %s", planLimit), nil
	case agentErr != nil:
		// write names the log, if it stays.
		return strings.ReplaceAll(agentErr.Error(), "; its output is in "+p.log.Name(), ""), nil
	}
	return "", nil
}
