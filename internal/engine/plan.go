package engine

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/plan"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/review"
	"github.com/jjarrett21/draoi/internal/safefile"
	"github.com/jjarrett21/draoi/internal/store"
)

// PlanRequest is what a person wants planned.
type PlanRequest struct {
	Issue string
	Small bool   // one task is wanted
	Large bool   // several are
	Goal  string // the goal that gets them, or "" for a new one. Without Large it gets one

	adds *extended // that goal
}

// ErrNotPlanned means that there is no draft that could be written to the checkout.
var ErrNotPlanned = errors.New("nothing was written")

// maxDrafts is how many drafts may be bad before Plan gives up.
const maxDrafts = 3

// minTasks and maxTasks are how many tasks a planner may give a large goal. A person may write
// more.
const minTasks, maxTasks = 2, 8

// planner is one Plan.
type planner struct {
	limits   limits
	req      PlanRequest
	repo     gitx.Repo
	cfg      contract.Config
	agent    contract.Agent
	reviewer contract.Agent
	build    Builder
	out      io.Writer
	settings string   // git's settings before anything ran
	head     string   // the commit that it all starts from: HEAD, or that of extended
	tracked  []string // the files of head
	modes    bool     // git records the executable bit here
	own      []file   // the repo's part of a contract, as it was before anything ran
	dir      string   // the worktree that every start of the agent shares
	log      *os.File // of setup and the agent
	keepLog  bool
	spent    spent
	draft    plan.Draft
	last     []file // what the last draft changed, for a person to look at
	outputs  string // of the checks of a large draft that went wrong, for the planner only

	// Of a draft that was proven:
	files  []file // all that the goal consists of
	goal   contract.Goal
	commit string   // holds files, and no ref leads to it
	extra  []string // changed files that are not part of the draft
	misses []string // bugs that its tests would miss
}

// spent is what the agents were started for so far.
type spent struct {
	starts   int
	usd      float64
	known    bool // a start told its cost
	uncosted bool // a start did not
}

// Plan has the agent of the plan role draft a goal from an issue, in a worktree of HEAD
// that is gone afterwards. It asks on tty whether it may run what the config names, and
// then the agent's questions. A draft whose check fails as it says is copied into the
// checkout. If there is none, nothing in the checkout is changed.
func Plan(ctx context.Context, root string, req PlanRequest, personal contract.Personal, build Builder, tty io.ReadWriter, out io.Writer) (err error) {
	return planWithin(ctx, standard(), root, req, personal, build, tty, out)
}

func planWithin(ctx context.Context, l limits, root string, req PlanRequest, personal contract.Personal, build Builder, tty io.ReadWriter, out io.Writer) (err error) {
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
	head, err := r.Offline().Head() // before the consent
	if errors.Is(err, gitx.ErrNotHere) {
		return err
	}
	if err != nil {
		return fmt.Errorf("%w: make a first commit: Draoi works from commits", err)
	}
	own, err := readFiles(r.Root, slices.Clone(ownFiles), safefile.MaxFile)
	if err != nil {
		return needsApproval{err}
	}

	if req.Goal != "" {
		req.Small = !req.Large
		var unlock func()
		if ctx, req.adds, unlock, err = extend(ctx, r, req.Goal); err != nil {
			return err
		}
		defer unlock()
		defer req.adds.seal.cancel()
	}

	in := bufio.NewReader(tty)
	// The agents that doctor asks about, so that one yes covers both.
	if err := consent(ctx, r, cfg, []contract.Agent{roles.Build, roles.Review, roles.Takeover, roles.Plan}, in, tty); err != nil {
		return err
	}
	if x := req.adds; x != nil {
		if err := x.load(r, own, l, personal, req.Large); err != nil {
			return errors.Join(ctx.Err(), err)
		}
		var restore func() error
		if restore, err = remember(r, x.s, x.goal, true); err != nil { // no new err: leave sets the result
			return err
		}
		defer func() { err = x.leave(err, restore) }()
		head = x.head
		fmt.Fprintf(out, "The planner works from branch draoi/%s, at commit %s. Done there: %s\n", x.id, x.tip, cmp.Or(names(x.kept), "no task"))
		if x.approval.BaseCommit == "" {
			fmt.Fprintf(out, "warning: the approval of goal %[1]s has ended, so nothing vouches for its last approved files. Read all that \"draoi approve %[1]s\" shows\n", x.id)
		}
		if x.rec.Tip != x.tip {
			fmt.Fprintf(out, "warning: Draoi has no record of putting that branch there. Look at what it holds before you approve\n")
		}
	}
	dirty, err := r.Dirty(r.Root)
	if err != nil {
		return err
	}
	// The config in the checkout is the one in force, and a goal's own files are as approved.
	dirty = slices.DeleteFunc(dirty, func(p string) bool {
		in := func(f file) bool { return f.path == p }
		return p == ".draoi/config.json" || req.adds != nil && (slices.ContainsFunc(own, in) || slices.ContainsFunc(req.adds.files, in))
	})
	if len(dirty) > 0 {
		fmt.Fprintln(out, "Uncommitted files, which the planner does not see:")
		for _, p := range dirty {
			fmt.Fprintf(out, "  %s\n", name(p))
		}
	}

	p := &planner{limits: l, req: req, repo: r, cfg: cfg, agent: roles.Plan, reviewer: roles.Review, build: build, out: out, head: head, own: own}
	if p.settings, err = r.SettingsFingerprint(); err != nil {
		return err
	}
	if p.tracked, err = r.Files(head); err != nil {
		return err
	}
	if p.modes, err = r.FileMode(); err != nil {
		return err
	}
	// The agent runs as the person, so it can reach any goal and the personal config.
	s, err := open(r, "")
	if err != nil {
		return err
	}
	goals := &whole{repo: r, s: s, out: &terminal{out: out}}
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

	err = p.work(ctx, in, tty)
	var written []string
	if err == nil {
		written, err = p.copyIn(ctx)
	}
	p.showCost()
	if err != nil {
		return errors.Join(ctx.Err(), p.keep(err))
	}

	id := p.goal.ID
	fmt.Fprintf(out, "\nGoal: %s\nSize: %s\nWhy:\n%s", name(p.draft.Goal), name(p.draft.Size), block([]byte(p.draft.Why)))
	p.showSplit()
	text := assumptions(p.goal.Body)
	if req.adds != nil {
		text = ""
		for _, t := range p.added(p.goal).Tasks {
			text += assumptions(t.Body) + "\n"
		}
		text = strings.TrimSpace(text)
	}
	if text != "" {
		fmt.Fprintf(out, "What the planner assumed:\n%s", block([]byte(text)))
	} else if req.adds == nil {
		fmt.Fprintf(out, "What the planner assumed is in .draoi/goals/%s/GOAL.md, if it said so.\n", id)
	}
	if len(p.extra) > 0 {
		fmt.Fprintf(out, "\nThe planner also changed these files. They are not part of the draft, so they were left out: %s\n", some(p.extra))
	}
	if len(p.misses) > 0 {
		fmt.Fprintf(out, "\nThe review agent says that the tests would still miss these bugs. \"draoi approve\" shows them again:\n%s", blocks(p.misses))
	}
	fmt.Fprintln(out, "\nWritten:")
	for _, path := range written {
		fmt.Fprintf(out, "  %s\n", name(path))
	}
	fmt.Fprintf(out, "Next: read these files and change what you like. Then run \"draoi approve %s\"\n", id)
	return nil
}

// showSplit says what the tasks of a large goal are, and what each waits for.
func (p *planner) showSplit() {
	if !p.goal.Large() {
		return
	}
	heading := "Tasks:"
	if p.req.adds != nil {
		heading = "New tasks:"
	}
	fmt.Fprintln(p.out, heading)
	for _, t := range p.added(p.goal).Order() {
		waits := ""
		if len(t.DependsOn) > 0 {
			waits = ", waits for " + names(t.DependsOn)
		}
		fmt.Fprintf(p.out, "  %s%s\n", t.ID, waits)
		for _, line := range p.draft.Split {
			if id, what := splitLine(line); id == t.ID {
				fmt.Fprint(p.out, block([]byte(what)))
			}
		}
	}
}

// splitLine takes "task: text" apart. Without a name in front, id is "".
func splitLine(line string) (id, text string) {
	id, text, ok := strings.Cut(line, ":")
	id, text = strings.Trim(id, " `*\""), strings.TrimSpace(text)
	if !ok || !contract.ValidName(id) || text == "" {
		return "", line
	}
	return id, text
}

func (p *planner) showCost() {
	if !p.spent.known {
		return
	}
	least := ""
	if p.spent.uncosted {
		least = "at least "
	}
	fmt.Fprintf(p.out, "Total cost: %s$%.4f\n", least, p.spent.usd)
}

// assumptions returns the part of a goal's body under "## Assumptions", cut if it is
// long, or "".
func assumptions(body string) string {
	var part []string
	in := false
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## ") {
			in = strings.EqualFold(strings.TrimSpace(line), "## Assumptions")
		} else if in {
			part = append(part, line)
		}
	}
	return head(strings.TrimSpace(strings.Join(part, "\n")), reasonBytes)
}

// some names the first of files, of which an agent can have left any number.
func some(files []string) string {
	const most = 10
	if len(files) <= most {
		return names(files)
	}
	return fmt.Sprintf("%s and %d more", names(files[:most]), len(files)-most)
}

// openLog makes the file for the output of setup and the agent. done removes it, unless
// an error names it.
func (p *planner) openLog() (done func(), err error) {
	if p.log, err = os.CreateTemp("", "draoi-plan-*"); err != nil {
		return nil, err
	}
	return func() {
		p.log.Close()
		if !p.keepLog {
			os.Remove(p.log.Name())
		}
	}, nil
}

// work gets the person's answers and then a draft that is proven.
func (p *planner) work(ctx context.Context, in *bufio.Reader, tty io.Writer) (err error) {
	done, err := p.openLog()
	if err != nil {
		return err
	}
	defer done()
	dir, remove, err := checkout(p.repo, p.head)
	if err != nil {
		return errors.Join(ctx.Err(), err)
	}
	defer func() { err = errors.Join(err, remove()) }()
	p.dir = dir
	// Before an agent costs anything: no draft could put these right.
	if err := p.cfg.CheckPaths(dir); err != nil {
		return needsApproval{err}
	}
	if err := p.committable(); err != nil {
		return errors.Join(ctx.Err(), err)
	}
	if err := p.setup(ctx); err != nil {
		return err
	}

	fmt.Fprintf(p.out, "The planner looks for questions, for at most %s\n", p.limits.plan)
	var questions []string
	ask, more := questionPrompt(p.dogma(), p.req.Issue), ""
	if x := p.req.adds; x != nil {
		ask, more = ask+x.about, x.about+x.rules()
	}
	err = p.write(ctx, "the questions", plan.QuestionsFile, ask, func() (err error) {
		questions, err = plan.ReadQuestions(dir)
		return err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(p.out, "Questions: %d\n", len(questions))
	answers := make([]string, len(questions))
	for i, q := range questions {
		shown := fmt.Sprintf("\nQuestion %d of %d:\n%sAnswer in one line, or Enter to let the planner decide: ", i+1, len(questions), block([]byte(q)))
		if answers[i], err = answer(ctx, in, tty, []byte(shown)); err != nil {
			return err
		}
	}

	var taken []string
	if p.req.adds == nil {
		if taken, err = p.takenNames(); err != nil {
			return errors.Join(ctx.Err(), err)
		}
	}
	task := draftPrompt(p.dogma(), p.cfg, p.req, questions, answers, taken) + more
	text, revised := task, false
	for bad := 0; ; {
		fmt.Fprintf(p.out, "The planner writes the draft, for at most %s\n", p.limits.plan)
		err = p.write(ctx, "the draft", plan.DraftFile, text, func() (err error) {
			if p.draft, err = plan.ReadDraft(dir); err != nil {
				if changed, cerr := p.changed(); cerr == nil {
					p.last = p.readable(changed)
				}
			}
			return err
		})
		if err != nil {
			return err
		}
		why, err := p.prove(ctx)
		if err != nil {
			return err
		}
		if why != "" {
			const most = tailBytes + 2*reasonBytes // the end of a check's output fits in
			why = head(Visible(head(why, most)), most)
			fmt.Fprintf(p.out, "This draft does not count:\n%s", block([]byte(why)))
			if bad++; bad == maxDrafts {
				return fmt.Errorf("%w: %d drafts did not count, the last one for the reason above", ErrNotPlanned, bad)
			}
			text = task + againPrompt(why+p.outputs, plan.DraftFile)
			continue
		}
		if !p.goal.Large() {
			fmt.Fprintln(p.out, "The check fails now, for the reason that the draft gives")
		}
		if added := p.added(p.goal); !added.Large() && !p.cfg.IsRisky(added.Tasks[0]) {
			return nil
		}
		if p.misses, err = p.review(ctx); err != nil {
			return err
		}
		fmt.Fprintf(p.out, "Bugs that the tests would miss: %d\n", len(p.misses))
		if len(p.misses) == 0 || revised {
			return nil
		}
		revised = true
		task += missesPrompt(p.misses)
		text = task
	}
}

func (p *planner) dogma() []byte {
	for _, f := range p.own {
		if f.path == ".draoi/DOGMA.md" {
			return f.data
		}
	}
	return nil
}

// committable fails if the repo's own part of a contract cannot be committed on head.
func (p *planner) committable() error {
	removed, err := stale(p.repo, p.head, "", p.own)
	if err != nil {
		return err
	}
	commit, err := build(p.repo, p.own, removed, p.head, "")
	if err != nil {
		return err
	}
	files, err := p.repo.Files(commit)
	if err != nil {
		return err
	}
	for _, f := range p.own {
		if !slices.Contains(files, f.path) {
			return needsApproval{fmt.Errorf("a .gitignore keeps %s out of commits, so no goal could be approved", f.path)}
		}
	}
	return nil
}

// prove reads the draft, once, and runs its check on a commit of it. why is what is wrong
// with the draft, or "". An error is nothing that the planner could put right.
func (p *planner) prove(ctx context.Context) (why string, err error) {
	id := p.draft.Goal
	p.extra, p.misses, p.outputs = nil, nil, ""
	changed, err := p.changed()
	if err != nil {
		return "", errors.Join(ctx.Err(), err)
	}
	p.last = p.readable(changed)
	if x := p.req.adds; x == nil {
		taken, err := p.taken(id)
		if err != nil {
			return "", errors.Join(ctx.Err(), err)
		}
		if taken {
			return fmt.Sprintf("There is a goal %s already: choose another name.", id), nil
		}
	} else if id != x.id {
		return fmt.Sprintf("%s names goal %s, but you add to goal %s: write everything for that one.", plan.DraftFile, id, x.id), nil
	}
	others := p.touched(changed)
	tasks, why := p.tooMuch(id)
	if p.draft.Size == "large" || p.req.Large || len(tasks) > 1 || p.req.adds != nil {
		return p.proveLarge(ctx, tasks, changed, others, why)
	}
	if why = cmp.Or(others, why); why != "" {
		return why, nil
	}
	g, all, hash, err := p.load(tasks, changed)
	if err != nil {
		return err.Error(), nil
	}
	task := g.Tasks[0]
	if task.Baseline == "pass" {
		return `The task says "baseline: pass". A plan is for work that is still to be done, so its check has to fail now.`, nil
	}
	if g.ReviewOff {
		return `GOAL.md says "review: off". Take that out: only a person may turn the review off, by hand.`, nil
	}

	commit, why, err := p.commitAll(ctx, g, all, hash)
	if why != "" || err != nil {
		return why, err
	}

	fmt.Fprintf(p.out, "Draoi runs the check of the draft: %s\n", name(task.Check))
	log, err := os.CreateTemp("", "draoi-baseline-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(log.Name())
	defer func() { log.Close() }() // it can be replaced
	ev, err := gate.Check(ctx, p.repo, g, p.cfg, gate.CheckSpec{Kind: "baseline", Command: task.Check, Commit: commit, Timeout: p.limits.check(g), Log: &log, Hold: func(ctx context.Context) (func(), error) {
		return store.Use(ctx, task.Uses, waits((&terminal{out: p.out}).say, "the draft"))
	}})
	// The check is the planner's code.
	if serr := sameSettings(p.repo, p.settings); err != nil || serr != nil {
		if err != nil && ctx.Err() == nil {
			p.showEnd(log)
		}
		return "", errors.Join(err, serr)
	}
	// Through the handle: the check could have put something else at its path.
	output, err := io.ReadAll(io.NewSectionReader(log, 0, safefile.MaxFile))
	if err != nil {
		return "", err
	}
	if err := gate.Baseline(ev, string(output), task); err != nil {
		end, terr := tail(log)
		why := fmt.Sprintf("%s\nThe output of the check:\n%s", head(err.Error(), reasonBytes), block([]byte(end)))
		if len(p.extra) > 0 {
			why += "The check did not see these files, as the task does not list them as proof: " + some(p.extra)
		}
		return why, terr
	}
	p.goal, p.commit = g, commit
	return "", nil
}

// load reads the draft, which is to have these tasks, once. The files are those of the goal
// and the repo's own. An error is what is wrong with the draft.
func (p *planner) load(tasks, changed []string) (g contract.Goal, all []file, hash string, err error) {
	id := p.draft.Goal
	if g, err = contract.LoadGoal(p.dir, id, p.cfg); err != nil {
		return g, nil, "", err
	}
	paths := goalFiles(g)
	for _, path := range p.added(g).ProofFiles() {
		if reserved(path) {
			return g, nil, "", fmt.Errorf("%s cannot be a proof file: it is in a folder of Draoi or git.", name(path))
		}
		if why := p.proofExists(path); why != "" {
			return g, nil, "", errors.New(why)
		}
	}
	files, err := readFiles(p.dir, slices.Clone(paths), safefile.MaxFile)
	if err != nil {
		return g, nil, "", err
	}
	if x := p.req.adds; x != nil {
		files = x.drafted(files)
	}
	all = slices.Concat(files, p.own)
	if g, _, hash, err = parse(all, id); err != nil {
		return g, nil, "", err
	}
	if !slices.Equal(goalFiles(g), paths) || len(p.added(g).Tasks) != len(tasks) {
		return g, nil, "", errors.New("The files of the goal changed while they were read.")
	}
	if x := p.req.adds; x != nil {
		files = x.fresh(files)
	}
	p.last, p.files = files, files
	p.extra = slices.DeleteFunc(slices.Clone(changed), func(path string) bool { return slices.Contains(paths, path) })
	return g, all, hash, nil
}

// commitAll makes the commit that has all of the draft. why is as for prove.
func (p *planner) commitAll(ctx context.Context, g contract.Goal, all []file, hash string) (commit, why string, err error) {
	removed, err := stale(p.repo, p.head, g.ID, all)
	if err != nil {
		return "", "", errors.Join(ctx.Err(), err)
	}
	commit, err = build(p.repo, all, removed, p.head, g.ID)
	if err == nil {
		err = verify(p.repo, g, commit, hash, all, p.modes)
	}
	if err != nil && ctx.Err() == nil && (errors.Is(err, ErrNeedsApproval) || !broken(err)) {
		return "", err.Error(), nil
	}
	return commit, "", errors.Join(ctx.Err(), err)
}

// proveLarge is prove for a draft with several tasks, or one that should have them. It finds
// all that is wrong: others and much are what prove has found. Only if the person asked for one
// task is that all it says, and nothing runs, as nothing of such a draft can be used.
func (p *planner) proveLarge(ctx context.Context, tasks, changed []string, others, much string) (why string, err error) {
	dir := ".draoi/goals/" + p.draft.Goal + "/tasks"
	var problems []string
	add := func(problem string) {
		if problem != "" {
			problems = append(problems, head(problem, reasonBytes))
		}
	}
	large := p.draft.Size == "large"
	reason := head(p.draft.Why, reasonBytes/4)
	several := "Why the planner wants several:\n" + reason
	if split := head(strings.Join(p.draft.Split, "\n"), reasonBytes/2); split != "" {
		several += "\nIt would be split into:\n" + split
	}
	// An earlier draft can have left folders, as the planner works on in the same worktree.
	folders := fmt.Sprintf("%s has %d %s: %s. Delete all but one of these folders, and take them out of `depends_on`", dir, len(tasks), p.kind(), some(tasks))
	asked := "The person asked for one task"
	if p.req.adds != nil {
		asked += " (--large asks for several)"
	}
	switch {
	case len(tasks) == 0 && p.req.adds != nil:
		return strings.TrimSpace(others + "\nThere is no new task in " + dir + "."), nil
	case p.req.Small && large:
		return asked + ", and this is a large goal. " + several, nil
	case p.req.Small && len(tasks) > 1:
		return asked + ", but " + folders + ".", nil
	case p.req.Small: // it goes with those that a goal has already
	case p.req.Large && !large:
		add("The person asked for several tasks, and this is a small goal. Why the planner wants one:\n" + reason)
	case !large:
		add(fmt.Sprintf("%s says that the goal is small, but %s, or say that the size is large.", plan.DraftFile, folders))
	case len(tasks) == 1:
		add(fmt.Sprintf("A large goal has %d to %d tasks, and %s has only one. %s", minTasks, maxTasks, dir, several))
	case len(tasks) > maxTasks:
		much += " " + several
	}
	add(others)
	add(much)
	if much != "" { // it is not safe to load
		return strings.Join(problems, "\n"), nil
	}

	unfit := "" // for a commit, as a task of it would be too
	g, all, hash, err := p.load(tasks, changed)
	if err != nil {
		add(err.Error())
		g, all = p.sound(tasks)
	} else if p.commit, unfit, err = p.commitAll(ctx, g, all, hash); err != nil {
		return "", err
	}
	add(unfit)
	if large {
		add(p.wrongSplit(g, tasks))
	}
	added := p.added(g)
	for _, t := range added.Tasks {
		if t.Baseline == "pass" {
			add(fmt.Sprintf(`Task %s says "baseline: pass". A plan is for work that is still to be done, so its check has to fail now.`, t.ID))
		}
	}
	if g.ReviewOff && p.req.adds == nil {
		add(`GOAL.md says "review: off". Take that out: only a person may turn the review off, by hand.`)
	}
	if len(added.Tasks) > 0 && unfit == "" {
		failed, err := p.tryAll(ctx, g, all)
		if err != nil {
			return "", err
		}
		for _, problem := range failed {
			add(problem)
		}
		if len(failed) > 0 && len(p.extra) > 0 {
			add("The checks did not see these files, as no task lists them as proof: " + some(p.extra))
		}
	}
	p.goal = g
	return strings.Join(problems, "\n"), nil
}

// sound is what of a draft that does not load can be tried nevertheless: the tasks whose own
// files are right, with those files.
func (p *planner) sound(tasks []string) (g contract.Goal, all []file) {
	g = contract.Goal{ID: p.draft.Goal, CheckTimeout: 10 * time.Minute} // of a goal that sets none
	all, err := readFiles(p.dir, []string{".draoi/goals/" + g.ID + "/GOAL.md"}, safefile.MaxFile)
	if err != nil {
		return contract.Goal{}, nil
	}
	if x := p.req.adds; x != nil {
		g, all = x.goal, slices.Clone(x.files)
		g.Tasks = slices.Clone(g.Tasks)
	}
	left := safefile.MaxFile
	for _, id := range tasks {
		t, err := contract.LoadTask(p.dir, g.ID, id)
		if err != nil || !contract.ValidName(id) || slices.ContainsFunc(t.Proof, reserved) {
			continue
		}
		files, err := readFiles(p.dir, append(slices.Clone(t.Proof), taskFile(g.ID, id)), left)
		if err != nil {
			continue
		}
		for _, f := range files {
			left -= len(f.data)
			if !slices.ContainsFunc(all, f.equal) { // tasks can share proof
				all = append(all, f)
			}
		}
		g.Tasks = append(g.Tasks, t)
	}
	return g, append(all, p.own...)
}

// wrongSplit says how "split" differs from the tasks that there are, or is "".
func (p *planner) wrongSplit(g contract.Goal, tasks []string) string {
	var ids, wrong []string
	for _, line := range p.draft.Split {
		id, _ := splitLine(line)
		switch {
		case id == "":
			wrong = append(wrong, "this does not begin with the name of a task and a colon: "+name(line))
		case slices.Contains(ids, id):
			wrong = append(wrong, id+" is there twice")
		case !slices.Contains(tasks, id):
			wrong = append(wrong, "there is no task "+id)
		}
		for _, before := range ids {
			if g.Before(id, before) && !g.Before(before, id) { // else a circle, which has no order
				wrong = append(wrong, fmt.Sprintf("%s waits for %s, so it comes after it", before, id))
			}
		}
		ids = append(ids, id)
	}
	hint := ""
	for _, id := range tasks {
		if !slices.Contains(ids, id) {
			wrong = append(wrong, "it lacks task "+name(id))
			hint = " Name each task there, or delete its folder if it is left from an earlier draft, and take it out of `depends_on`."
		}
	}
	if len(wrong) == 0 {
		return ""
	}
	return fmt.Sprintf(`"split" in %s does not fit the tasks: %s.%s`, plan.DraftFile, strings.Join(wrong, "; "), hint)
}

// tryAll runs the check of each task that the draft adds to g as an approval would, which all
// has the files for. It returns what is wrong with them.
func (p *planner) tryAll(ctx context.Context, g contract.Goal, all []file) (problems []string, err error) {
	parts, base := partsOf(p.added(g)), p.head
	var kept []string
	if x := p.req.adds; x != nil {
		base, kept = x.tip, x.kept
		for _, part := range parts { // the check of a task that waits for nothing has to fail as it says
			part.task.DependsOn = slices.DeleteFunc(slices.Clone(part.task.DependsOn), func(id string) bool { return slices.Contains(kept, id) })
		}
	}
	ours := func(err error) bool { // that of the draft, and not of this computer
		return ctx.Err() == nil && (errors.Is(err, ErrNeedsApproval) || !broken(err) && !errors.Is(err, gate.ErrEnvironment))
	}
	try := func() error {
		view := g.View(kept, false)
		removed, err := stale(p.repo, base, g.ID, all)
		if err != nil {
			return err
		}
		var early earlier
		if x := p.req.adds; x != nil {
			early = x.early // no test that is new is on the branch
		} else if early, err = earlierProof(p.repo, nil, g, view, all, nil, base, ""); err != nil {
			return err
		}
		commit, hash, err := partial(p.repo, all, view, early.put, append(removed, early.clear...), base, g.ID, p.modes)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		// The checks are the planner's code, and git runs between them.
		seal := &guard{cancel: cancel, also: func() error { return sameSettings(p.repo, p.settings) }}
		fmt.Fprintln(p.out, "Draoi runs the check of each task of the draft:")
		for _, part := range parts {
			fmt.Fprintf(p.out, "  %s: %s\n", part.task.ID, name(part.task.Check))
		}
		return tryAll(ctx, p.repo, g, view, p.cfg, all, parts, kept, commit, hash, false, p.modes, seal, p.out)
	}
	if err = try(); err == nil {
		return nil, nil
	}
	if !ours(err) {
		return nil, errors.Join(ctx.Err(), err)
	}
	var failed []*part
	for _, part := range parts {
		if part.output == nil {
			continue
		}
		if err := part.baseline(g.ID, false); err != nil {
			failed = append(failed, part)
			problems = append(problems, fmt.Sprintf("task %s: %s", part.task.ID, head(err.Error(), reasonBytes)))
		}
	}
	if len(failed) == 0 {
		return []string{err.Error()}, nil
	}
	for _, part := range failed {
		p.outputs += fmt.Sprintf("\nThe output of the check of task %s:\n%s", part.task.ID, block([]byte(ending(part.output, tailBytes/len(failed)))))
	}
	return problems, nil
}

// maxText is the size of the largest GOAL.md or TASK.md that a draft may have.
const maxText = 256 << 10

// kind is what to call the tasks that the draft has to have.
func (p *planner) kind() string {
	if p.req.adds != nil {
		return "new tasks"
	}
	return "tasks"
}

// tooMuch lists the tasks that goal id gets, or some of them if they are too many, and says
// why the goal is more than Draoi loads, or "". Whatever else is wrong with its files shows
// when they are loaded.
func (p *planner) tooMuch(id string) (tasks []string, why string) {
	dir := ".draoi/goals/" + id
	paths := []string{dir + "/GOAL.md"}
	if f, err := safefile.OpenDir(filepath.Join(p.dir, dir, "tasks")); err == nil {
		const most = 100
		entries, _ := f.ReadDir(most) // not all: there can be any number
		f.Close()
		for _, e := range entries {
			if x := p.req.adds; x != nil && x.has(e.Name()) {
				continue
			}
			if len(entries) == most || !strings.HasPrefix(e.Name(), ".") { // LoadGoal skips these
				tasks = append(tasks, e.Name())
				paths = append(paths, dir+"/tasks/"+e.Name()+"/TASK.md")
			}
		}
		slices.Sort(tasks)
		if len(tasks) > maxTasks {
			return tasks, fmt.Sprintf("%s/tasks has at least %d %s, and a plan can have at most %d.", dir, len(tasks), p.kind(), maxTasks)
		}
	}
	for _, path := range paths {
		if info, err := lstat(p.dir, path); err == nil && info.Size() > maxText {
			return tasks, fmt.Sprintf("%s is larger than %d KiB, and a person has to read it.", name(path), maxText>>10)
		}
	}
	return tasks, ""
}

// broken reports whether err comes from the system or from git, and not from what was to
// be committed.
func broken(err error) bool {
	var no syscall.Errno
	var exit *exec.ExitError
	return errors.As(err, &no) || errors.As(err, &exit)
}

// changed lists what the planner's worktree has other than head, apart from its folder
// for Draoi. The agent can have committed some of it.
func (p *planner) changed() ([]string, error) {
	files, err := p.repo.Dirty(p.dir)
	if err != nil {
		return nil, err
	}
	at, err := p.repo.WorktreeHead(p.dir)
	if err != nil {
		return nil, err
	}
	committed, err := p.repo.ChangedFiles(p.head, at)
	if err != nil {
		return nil, err
	}
	files = append(files, committed...)
	slices.Sort(files)
	return slices.DeleteFunc(slices.Compact(files), func(path string) bool { return strings.HasPrefix(path, plan.Dir+"/") }), nil
}

// readable reads those of paths that are files, until they are too many to hold.
func (p *planner) readable(paths []string) []file {
	var files []file
	left := safefile.MaxFile
	for _, path := range paths {
		if f, err := readFile(p.dir, path); err == nil {
			if left -= len(f.data); left < 0 {
				break
			}
			files = append(files, f)
		}
	}
	return files
}

// taken reports whether there is a goal id, committed or not, or a branch of one.
func (p *planner) taken(id string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(p.repo.Root, ".draoi/goals", id)); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err == nil, err
	}
	if p.committed(id) {
		return true, nil
	}
	_, err := p.repo.Resolve("refs/heads/draoi/" + id)
	if errors.Is(err, gitx.ErrNoRef) {
		return false, nil
	}
	return err == nil, err
}

// takenNames lists goals that there are in the checkout or as a branch. taken decides.
func (p *planner) takenNames() ([]string, error) {
	refs, err := p.repo.Refs("refs/heads/draoi/")
	if err != nil {
		return nil, err
	}
	var goals []string
	for ref := range refs {
		goals = append(goals, strings.TrimPrefix(ref, "refs/heads/draoi/"))
	}
	entries, _ := safefile.ReadDir(filepath.Join(p.repo.Root, ".draoi/goals"))
	for _, e := range entries {
		if e.IsDir() {
			goals = append(goals, e.Name())
		}
	}
	slices.Sort(goals)
	goals = slices.Compact(goals)
	const most = 200
	return goals[:min(len(goals), most)], nil
}

func (p *planner) committed(goal string) bool {
	return slices.ContainsFunc(p.tracked, func(path string) bool { return strings.HasPrefix(path, ".draoi/goals/"+goal+"/") })
}

// offLimits reports whether path is the repo's config or part of a goal that head has.
func (p *planner) offLimits(path string) bool {
	if strings.EqualFold(path, ".draoi/config.json") || strings.EqualFold(path, ".draoi/DOGMA.md") {
		return true
	}
	rest, ok := strings.CutPrefix(path, ".draoi/goals/")
	goal, below, inside := strings.Cut(rest, "/")
	if x := p.req.adds; ok && x != nil && goal == x.id {
		task, inTasks := strings.CutPrefix(below, "tasks/")
		task, _, _ = strings.Cut(task, "/")
		return path != goalFile(x.id) && (!inTasks || x.has(task))
	}
	return ok && inside && p.committed(goal)
}

// reserved reports whether path is Draoi's or git's own, in any letter case: macOS disks
// ignore it.
func reserved(path string) bool {
	parts := strings.Split(path, "/")
	own := func(dir string) bool { return strings.EqualFold(parts[0], dir) }
	return own(".draoi") || own(plan.Dir) || own(review.Dir) || slices.ContainsFunc(parts, func(part string) bool { return strings.EqualFold(part, ".git") })
}

// review asks the review agent, in a worktree of its own, which bugs the tests of the
// proven draft would miss.
func (p *planner) review(ctx context.Context) (misses []string, err error) {
	dir, remove, err := checkout(p.repo, p.commit)
	if err != nil {
		return nil, errors.Join(ctx.Err(), err)
	}
	defer func() { err = errors.Join(err, remove()) }()
	// With a log of its own too: what the planner said is not for it.
	rev := &planner{limits: p.limits, repo: p.repo, cfg: p.cfg, agent: p.reviewer, build: p.build, out: p.out, settings: p.settings, dir: dir, spent: p.spent}
	defer func() { p.spent = rev.spent }()
	done, err := rev.openLog()
	if err != nil {
		return nil, err
	}
	defer done()
	if err := rev.setup(ctx); err != nil {
		return nil, err
	}
	what, added := "The task owns risky paths, so the review agent looks for bugs that its tests would miss", p.added(p.goal)
	if added.Large() {
		what = "The review agent looks for bugs that the tests would miss"
	}
	text := testsPrompt(p.dogma(), added)
	if x := p.req.adds; x != nil {
		text += "\n## Not for you to judge\nThe goal has other tasks, which were planned before, and some are done: " + names(x.tasks()) + ". Leave out bugs that only their tests would miss.\n"
	}
	fmt.Fprintf(p.out, "%s, for at most %s\n", what, p.limits.plan)
	err = rev.write(ctx, "the review of the tests", plan.MissesFile, text, func() (err error) {
		misses, err = plan.ReadMisses(dir)
		return err
	})
	return misses, err
}

// keep saves the last draft where a person can find it, and adds to err where that is.
func (p *planner) keep(err error) error {
	if len(p.last) == 0 {
		return err
	}
	dir, kerr := store.StateDir()
	if kerr == nil {
		dir = filepath.Join(dir, "drafts")
		kerr = os.MkdirAll(dir, 0o700)
	}
	if kerr == nil {
		dir, kerr = os.MkdirTemp(dir, "draft-*") // for this user only
	}
	if kerr == nil {
		kerr = writeFiles(dir, p.last)
	}
	if kerr != nil {
		return errors.Join(err, fmt.Errorf("the last draft could not be kept: %w", kerr))
	}
	return fmt.Errorf("%w\nThe files of the last draft are kept in %s", err, name(dir))
}

// stillFits fails if HEAD is not the commit that the draft was proven on, or if there is a
// goal of its name by now.
func (p *planner) stillFits() error {
	if x := p.req.adds; x != nil {
		return x.stillFits(p.repo, p.modes)
	}
	if taken, err := p.taken(p.goal.ID); err != nil {
		return err
	} else if taken {
		return fmt.Errorf("%w: a goal %s was made meanwhile", ErrNotPlanned, p.goal.ID)
	}
	at, err := p.repo.Head()
	if err == nil && at != p.head {
		err = fmt.Errorf("%w: your HEAD moved from %s to %s meanwhile, and the draft was made for the old one: plan again", ErrNotPlanned, p.head, at)
	}
	return err
}

// byTask shares misses out to the tasks that they name first. One that names none may be about
// all of them, so it goes to the last task, as it is.
func byTask(g contract.Goal, misses []string) map[string][]string {
	order, by := g.Order(), map[string][]string{}
	for _, miss := range misses {
		id, text := splitLine(miss)
		if !g.Large() || !slices.ContainsFunc(order, func(t contract.Task) bool { return t.ID == id }) {
			id, text = order[len(order)-1].ID, miss
		}
		by[id] = append(by[id], text)
	}
	return by
}

// copyIn puts the proven draft into the checkout, all of it or nothing, and returns the
// paths it wrote. It uses only what is in memory. GOAL.md is the last, as a goal without one
// does not load: a kill on the way leaves nothing that could be approved. For a goal that is
// there already, see reveal.
func (p *planner) copyIn(ctx context.Context) (written []string, err error) {
	root := p.repo.Root
	if err := p.stillFits(); err != nil {
		return nil, err
	}
	files, old, err := p.targets()
	if err != nil {
		return nil, err
	}
	added := p.added(p.goal)
	misses := byTask(added, p.misses)
	for _, t := range added.Order() {
		if len(misses[t.ID]) == 0 {
			continue
		}
		b, err := json.MarshalIndent(map[string][]string{"misses": misses[t.ID]}, "", "  ")
		if err != nil {
			return nil, err
		}
		files = append(files, file{path: missesPath(p.goal.ID, t.ID), data: append(b, '\n')})
	}
	for _, f := range files {
		written = append(written, f.path)
	}
	isGoal := func(f file) bool { return f.path == goalFile(p.goal.ID) }
	if i := slices.IndexFunc(files, isGoal); i >= 0 {
		files = append(slices.Delete(slices.Clone(files), i, i+1), files[i])
	}
	// Again, as the look at the files can take long.
	if err := errors.Join(ctx.Err(), p.stillFits()); err != nil {
		return nil, err
	}

	var undo []func() error
	var aside []string
	defer func() {
		for i := len(undo) - 1; err != nil && i >= 0; i-- {
			if uerr := undo[i](); uerr != nil {
				err = errors.Join(err, fmt.Errorf("could not undo a change: %w", uerr))
			}
		}
		if err == nil {
			for _, dir := range aside {
				os.RemoveAll(dir)
			}
		}
	}()
	staged := ""
	if p.req.adds != nil {
		tasks := ".draoi/goals/" + p.goal.ID + "/tasks/"
		if staged, err = os.MkdirTemp(filepath.Join(root, tasks), ".draoi-tmp-*"); err != nil {
			return nil, err
		}
		undo, aside = append(undo, func() error { return os.Remove(staged) }), append(aside, staged)
		marker := filepath.Join(root, tasks, contract.CutShort)
		if err := safefile.WriteNew(marker, []byte(p.adding(staged, written)), 0o644); err != nil {
			return nil, err
		}
		undo = append(undo, func() error { return os.RemoveAll(marker) })
		p.limits.step()
		for i, f := range files {
			hidden := tasks + filepath.Base(staged) + "/"
			if below, ok := strings.CutPrefix(f.path, tasks); ok {
				files[i].path = hidden + below
			} else if isGoal(f) {
				files[i].path = hidden + "GOAL.md"
			}
		}
	}
	for _, f := range files {
		full := filepath.Join(root, f.path)
		for i, c := range f.path {
			if c != '/' {
				continue
			}
			dir := filepath.Join(root, f.path[:i])
			if err := os.Mkdir(dir, 0o755); err == nil {
				undo = append(undo, func() error { return os.Remove(dir) })
			} else if !errors.Is(err, fs.ErrExist) {
				return nil, err
			}
		}
		// Again, right before it is written.
		info, err := lstat(root, f.path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if was, ok := old[f.path]; ok {
			// Moved and not deleted, so that undoing it gives back the very same file.
			dir, err := os.MkdirTemp(filepath.Dir(full), ".draoi-tmp-*")
			if err != nil {
				return nil, err
			}
			undo = append(undo, func() error { return os.Remove(dir) })
			if err := os.Rename(full, filepath.Join(dir, "old")); err != nil {
				return nil, err
			}
			undo = append(undo, func() error { return os.Rename(filepath.Join(dir, "old"), full) })
			aside = append(aside, dir)
			if now, err := readFile(dir, "old"); err != nil || !bytes.Equal(now.data, was.data) {
				return nil, errors.Join(fmt.Errorf("%w: %s was changed just now", ErrNotPlanned, name(f.path)), err)
			}
		}
		mode := fs.FileMode(0o644)
		if f.exec {
			mode = 0o755
		}
		if info != nil { // a file keeps who may read and write it
			mode = info.Mode().Perm()
			if is := mode&0o100 != 0; is && !f.exec {
				mode &^= 0o111
			} else if !is && f.exec {
				mode |= (mode & 0o444) >> 2
			}
		}
		if err := safefile.WriteNew(full, f.data, mode); err != nil {
			return nil, err
		}
		undo = append(undo, func() error { return os.Remove(full) })
		if info != nil {
			if err := os.Chmod(full, mode); err != nil { // past the umask
				return nil, err
			}
		}
		p.limits.step()
	}
	if staged != "" {
		err = p.reveal(staged, func(back func() error) { undo = append(undo, back) })
	}
	return written, err
}

// otherCase returns the first folder of rel that is under root only by a name spelled
// differently, on a disk that takes the two for one, or "".
func otherCase(root, rel string) string {
	parts := strings.Split(rel, "/")
	for i, part := range parts[:len(parts)-1] {
		dir := strings.Join(parts[:i+1], "/")
		if _, err := os.Lstat(filepath.Join(root, dir)); err != nil {
			return "" // not there, or not to be read, which shows later
		}
		entries, err := safefile.ReadDir(filepath.Join(root, filepath.Dir(dir)))
		if err == nil && !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == part }) {
			return dir
		}
	}
	return ""
}

// targets returns the files of the draft that the checkout does not have like that, and
// those of them that it has in another version. It fails if one that is there holds
// anything that is not committed.
func (p *planner) targets() (files []file, old map[string]file, err error) {
	root := p.repo.Root
	dirty, err := p.repo.Dirty(root)
	if err != nil {
		return nil, nil, err
	}
	var unsaved, unusable []string
	old = map[string]file{}
	for _, f := range p.files {
		if x := p.req.adds; x != nil && f.path == goalFile(x.id) {
			files = append(files, f) // stillFits and reveal look at the one that is there
			continue
		}
		if dir := otherCase(root, f.path); dir != "" {
			unusable = append(unusable, name(dir)+" is there under a name in another letter case")
			continue
		}
		_, err := lstat(root, f.path)
		var now file
		if err == nil {
			now, err = readFile(root, f.path)
		}
		there := err == nil
		switch {
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			unusable = append(unusable, err.Error())
			continue
		case slices.Contains(dirty, f.path) || there && !slices.Contains(p.tracked, f.path):
			unsaved = append(unsaved, f.path)
			continue
		case there:
			old[f.path] = now
		}
		if !there || !bytes.Equal(now.data, f.data) || p.modes && now.exec != f.exec {
			files = append(files, f)
		}
	}
	if len(old) > 0 {
		// git can be told to say nothing of a changed file.
		dir, remove, err := checkout(p.repo, p.head)
		if err != nil {
			return nil, nil, err
		}
		for path, now := range old {
			if !holds(dir, now, p.modes) {
				unsaved = append(unsaved, path)
			}
		}
		if err := remove(); err != nil {
			return nil, nil, err
		}
	}
	if len(unusable) > 0 {
		slices.Sort(unusable) // files of one folder share a reason
		unusable = slices.Compact(unusable)
		return nil, nil, fmt.Errorf("%w: the draft has files that cannot go into your checkout: %s", ErrNotPlanned, strings.Join(unusable, "; "))
	}
	if len(unsaved) > 0 {
		slices.Sort(unsaved)
		return nil, nil, fmt.Errorf("%w: the draft would write over files with changes that you have not committed: %s. Commit them or put them away, then plan again", ErrNotPlanned, names(unsaved))
	}
	return files, old, nil
}

func (p *planner) setup(ctx context.Context) error {
	timed, cancel := context.WithTimeout(ctx, p.limits.check(contract.Goal{CheckTimeout: 10 * time.Minute})) // of a goal that sets none
	defer cancel()
	err := gate.Setup(timed, p.repo, p.cfg, p.dir, p.log, nil, nil)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil && ctx.Err() == nil {
		p.showEnd(p.log)
	}
	return errors.Join(err, sameSettings(p.repo, p.settings))
}

// showEnd prints what log, of a setup or check that could not finish, ends with.
func (p *planner) showEnd(log *os.File) {
	if output, _ := tail(log); output != "" {
		fmt.Fprintf(p.out, "The end of the output:\n%s", block([]byte(output)))
	}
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
			told += againPrompt(whys[len(whys)-1], file)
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
		why = head(why, reasonBytes)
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
	timed, cancel := context.WithTimeout(ctx, p.limits.plan)
	defer cancel()
	p.spent.starts++
	res, agentErr := worker.Run(timed, agent.Request{
		Dir: p.dir, Prompt: text, Attempt: p.spent.starts, Env: proc.Env(slices.Concat(p.cfg.Env, p.agent.Env)), Log: p.log,
	})
	if !res.CostKnown {
		p.spent.uncosted = true
	} else {
		p.spent.usd += res.CostUSD
		p.spent.known = true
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
		return fmt.Sprintf("it timed out after %s", p.limits.plan), nil
	case agentErr != nil:
		// write names the log, if it stays.
		return strings.ReplaceAll(agentErr.Error(), "; its output is in "+p.log.Name(), ""), nil
	}
	return "", nil
}
