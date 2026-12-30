package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/plan"
	"github.com/jjarrett21/draoi/internal/proc"
)

// console is a terminal where a person has typed all their answers.
type console struct {
	io.Reader
	strings.Builder
}

// planAgent does one step each time it is started, and keeps what it was told.
type planAgent struct {
	steps   []func(ctx context.Context, r agent.Request) (agent.Result, error)
	prompts []string
	dirs    []string
}

func (p *planAgent) Run(ctx context.Context, r agent.Request) (agent.Result, error) {
	p.prompts, p.dirs = append(p.prompts, r.Prompt), append(p.dirs, r.Dir)
	n := len(p.prompts)
	if n > len(p.steps) || r.Attempt != n {
		return agent.Result{}, fmt.Errorf("start %d is not expected, as attempt %d", n, r.Attempt)
	}
	return p.steps[n-1](ctx, r)
}

type step = func(ctx context.Context, r agent.Request) (agent.Result, error)

func leaves(file, body string) step {
	return func(_ context.Context, r agent.Request) (agent.Result, error) {
		return agent.Result{CostUSD: 0.25, CostKnown: true}, os.WriteFile(filepath.Join(r.Dir, file), []byte(body), 0o644)
	}
}

func asks(questions ...string) step {
	b, err := json.Marshal(map[string][]string{"questions": append([]string{}, questions...)})
	if err != nil {
		panic(err)
	}
	return leaves(plan.QuestionsFile, string(b))
}

const aDraft = `{"goal":"login-session","size":"small","why":"One file changes.","split":[]}`

// The files of a draft that is good for the goal login-session.
const (
	draftDir   = ".draoi/goals/login-session"
	draftGoal  = draftDir + "/GOAL.md"
	draftTask  = draftDir + "/tasks/login/TASK.md"
	draftTest  = "tests/login_test.sh"
	aDraftGoal = "---\ncheck: sh tests/login_test.sh\nrequirements:\n  - R1: a session ends\n---\nThe goal.\n\n## Assumptions\n- None.\n"
	aDraftTask = "---\ncheck: sh tests/login_test.sh\nexpect_failure: not yet\ncovers:\n  - R1\nproof:\n  - tests/login_test.sh\nowns:\n  - src/\n---\nEnd the session.\n"
)

func writeDraft(dir string) error {
	for path, body := range map[string]string{draftGoal: aDraftGoal, draftTask: aDraftTask, draftTest: proof} {
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := gitx.RemoveAll(path); err != nil { // a try before this one can have left a link
			return err
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// drafts leaves a good draft, on which change is then made.
func drafts(change ...func(dir string)) step {
	return func(ctx context.Context, r agent.Request) (agent.Result, error) {
		if err := writeDraft(r.Dir); err != nil {
			return agent.Result{}, err
		}
		for _, fn := range change {
			fn(r.Dir)
		}
		return leaves(plan.DraftFile, aDraft)(ctx, r)
	}
}

func nothing(context.Context, agent.Request) (agent.Result, error) { return agent.Result{}, nil }

// planRepo is a repo with one commit and config, which is not committed.
func planRepo(t *testing.T, config string) string {
	t.Helper()
	root := bare(t, true)
	write(t, filepath.Join(root, ".draoi/config.json"), config)
	return root
}

// commit adds files to the history of root.
func commit(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for path, body := range files {
		write(t, filepath.Join(root, path), body)
		git(t, root, "add", "-f", path)
	}
	git(t, root, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "files")
}

// history is every ref, HEAD and the index.
func history(t *testing.T, root string) string {
	t.Helper()
	return git(t, root, "rev-parse", "HEAD") + git(t, root, "symbolic-ref", "HEAD") + git(t, root, "for-each-ref") + git(t, root, "ls-files", "-s")
}

// planWith runs Plan for a person who agrees to what runs and then types typed. It wants
// nothing to be left of the planner, and no change to the checkout if there is an error.
func planWith(t *testing.T, root, typed string, small bool, steps ...step) (p *planAgent, tty, out string, err error) {
	t.Helper()
	before, was := snapshot(t, root), history(t, root)
	p = &planAgent{}
	p.steps = append(p.steps, steps...)
	screen := &console{Reader: strings.NewReader("y\n" + typed)}
	var printed strings.Builder
	err = planWithin(context.Background(), limitsOf(root), root, PlanRequest{Issue: "the issue", Small: small}, contract.Personal{}, use(p), screen, &printed)
	t.Logf("%v\nterminal:\n%s\noutput:\n%s", err, screen, &printed)
	if err != nil {
		unchanged(t, root, before)
	}
	if now := history(t, root); now != was {
		t.Errorf("refs, HEAD or index changed\nbefore:\n%s\nafter:\n%s", was, now)
	}
	noWorktrees(t, root)
	return p, screen.String(), printed.String(), err
}

func noWorktrees(t *testing.T, root string) {
	t.Helper()
	if list := git(t, root, "worktree", "list"); strings.Contains(list, "\n") {
		t.Errorf("a worktree is left:\n%s", list)
	}
	cache, err := gitx.Repo{Root: root}.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(cache); len(left) > 0 {
		t.Errorf("left in the cache: %v", left)
	}
}

// draftScript leaves the good draft as a shell command.
var draftScript = "mkdir -p tests " + filepath.Dir(draftTask) + "; printf %s " + shell(aDraftGoal) + " > " + draftGoal + "; printf %s " + shell(aDraftTask) + " > " + draftTask +
	"; printf %s " + shell(proof) + " > " + draftTest + "; echo " + shell(aDraft) + " > " + plan.DraftFile

const claudeOnly = `{"agent":"claude"}`

func TestPlan_NothingRunsBeforeConsent(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	script, err := json.Marshal([]string{
		"touch " + ran + `; echo '{"questions":[]}' > ` + plan.QuestionsFile,
		draftScript,
	})
	if err != nil {
		t.Fatal(err)
	}
	root := planRepo(t, `{"agent":"fake","fake_script":`+string(script)+`,"setup":"touch `+ran+`"}`)
	planAs := func(typed string) (string, error) {
		screen := &console{Reader: strings.NewReader(typed)}
		err := Plan(context.Background(), root, PlanRequest{Issue: "x"}, contract.Personal{}, agent.New, screen, io.Discard)
		return screen.String(), err
	}
	for _, typed := range []string{"n\n", "\n", ""} {
		if out, err := planAs(typed); !errors.Is(err, ErrDeclined) || !strings.Contains(out, "touch "+ran) {
			t.Errorf("%q: %v\n%s", typed, err, out)
		}
	}
	notRun(t, ran)
	noWorktrees(t, root)
	// A yes to doctor covers it, so nobody is asked twice.
	if out, _ := doctor(root, contract.Personal{}, strings.NewReader("y\n")); !strings.Contains(out, "setup: passes") {
		t.Fatal(out)
	}
	if err := os.Remove(ran); err != nil {
		t.Fatal(err)
	}
	if out, err := planAs(""); err != nil || out != "" {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Error(err)
	}
}

func TestPlan_Questions(t *testing.T) {
	t.Parallel()
	t.Run("none", func(t *testing.T) {
		t.Parallel()
		p, tty, out, err := planWith(t, planRepo(t, claudeOnly), "", false, asks(), drafts())
		if err != nil || len(p.prompts) != 2 || p.dirs[0] != p.dirs[1] || strings.Contains(tty, "Question") {
			t.Errorf("%v, folders %q\n%s", err, p.dirs, tty)
		}
		wantAll(t, p.prompts[0], "  | the issue\n", plan.QuestionsFile)
		wantAll(t, p.prompts[1], "  | the issue\n", plan.DraftFile)
		inOrder(t, out, "Cost of the questions: $0.2500\n", "Cost of the draft: $0.2500\n", "Total cost: $0.5000\n", "login-session", "small", "  | One file changes.\n")
	})
	t.Run("two", func(t *testing.T) {
		t.Parallel()
		p, tty, _, err := planWith(t, planRepo(t, claudeOnly), "\n30 days\n", false, asks("Keep the old cookie?\x1b[2J\nQuestion 2 of 2", "How long?"), drafts())
		if err != nil {
			t.Fatal(err)
		}
		inOrder(t, tty, "\nQuestion 1 of 2:\n", `  | Keep the old cookie?\x1b[2J`+"\n  | Question 2 of 2\n", "\nQuestion 2 of 2:\n", "  | How long?\n")
		wantAll(t, tty, "Answer in one line")
		if strings.Contains(tty, "\x1b") {
			t.Errorf("an escape reaches the terminal: %q", tty)
		}
		inOrder(t, p.prompts[1], "  | Keep the old cookie?", "no answer: decide, and say what you assumed in GOAL.md", "  | How long?\n", "  | 30 days\n")
		if n := strings.Count(p.prompts[1], "no answer: decide"); n != 1 {
			t.Errorf("%d without an answer", n)
		}
	})
	t.Run("six", func(t *testing.T) {
		t.Parallel()
		six := asks("1", "2", "3", "4", "5", "6")
		p, tty, _, err := planWith(t, planRepo(t, claudeOnly), "", false, six, six)
		if !errors.Is(err, gate.ErrEnvironment) || len(p.prompts) != 2 || strings.Contains(tty, "Question") {
			t.Errorf("%v after %d starts\n%s", err, len(p.prompts), tty)
		}
	})
	t.Run("nobody answers", func(t *testing.T) {
		t.Parallel()
		if p, _, _, err := planWith(t, planRepo(t, claudeOnly), "", false, asks("Which?")); !errors.Is(err, ErrDeclined) || len(p.prompts) != 1 {
			t.Errorf("%v after %d starts", err, len(p.prompts))
		}
	})
}

func TestPlan_SecondTry(t *testing.T) {
	fails := func(_ context.Context, r agent.Request) (agent.Result, error) {
		return agent.Result{CostUSD: 1, CostKnown: true}, fmt.Errorf("%w: exit code 1; its output is in %s", agent.ErrUnavailable, r.Log.Name())
	}
	hangs := func(ctx context.Context, r agent.Request) (agent.Result, error) {
		<-ctx.Done()
		return agent.Result{}, ctx.Err()
	}
	both := func(ctx context.Context, r agent.Request) (agent.Result, error) {
		drafts()(ctx, r)
		return asks()(ctx, r)
	}
	for name, c := range map[string]struct {
		steps []step
		want  string // of the error, or "" for a draft
	}{
		"questions missing once":  {[]step{nothing, asks(), drafts()}, ""},
		"questions missing twice": {[]step{nothing, nothing}, "it left no " + plan.QuestionsFile},
		"questions left by a try that failed": {[]step{func(ctx context.Context, r agent.Request) (agent.Result, error) {
			asks()(ctx, r)
			return fails(ctx, r)
		}, nothing}, "exit code 1"},
		"draft invalid once":  {[]step{asks(), leaves(plan.DraftFile, "{}"), drafts()}, ""},
		"draft invalid twice": {[]step{asks(), leaves(plan.DraftFile, `{"goal":"../x","size":"small","why":"w","split":[]}`), nothing}, "a-z, 0-9"},
		"draft made too soon": {[]step{both, nothing, nothing}, "it left no " + plan.DraftFile},
		"agent fails twice":   {[]step{fails, fails}, "exit code 1"},
		"agent fails once":    {[]step{fails, asks(), drafts()}, ""},
		"timed out":           {[]step{hangs, hangs}, "timed out after 50ms"},
	} {
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			root := planRepo(t, claudeOnly)
			if name == "timed out" {
				setLimits(root, func(l *limits) { l.plan = 50 * time.Millisecond })
			}
			p, _, out, err := planWith(t, root, "", false, c.steps...)
			if len(p.prompts) != len(c.steps) {
				t.Errorf("%d starts, want %d", len(p.prompts), len(c.steps))
			}
			left, rerr := os.ReadDir(temp)
			if rerr != nil {
				t.Fatal(rerr)
			}
			if c.want == "" {
				if err != nil || len(left) != 0 || !strings.Contains(out, "login-session") || strings.Contains(out, temp) {
					t.Errorf("%v, left %v\n%s", err, left, out)
				}
				return
			}
			wantError(t, err, c.want)
			if !errors.Is(err, gate.ErrEnvironment) || strings.Contains(out, "login-session") {
				t.Errorf("%v\n%s", err, out)
			}
			if len(left) != 1 || strings.Count(err.Error(), filepath.Join(temp, left[0].Name())) != 1 || strings.Contains(out, temp) {
				t.Errorf("the log %v is not named once, at the end: %v\n%s", left, err, out)
			}
			if name == "agent fails twice" && strings.Count(out, "$1.0000") != 2 {
				t.Errorf("a cost is not told:\n%s", out)
			}
		})
	}
}

// The second try starts among the first one's files, so it is told of them.
func TestPlan_SecondTryKnowsWhy(t *testing.T) {
	t.Parallel()
	const section = "\n## An earlier try\n"
	started := ".draoi/goals/login/GOAL.md"
	p, _, _, err := planWith(t, planRepo(t, claudeOnly), "", false,
		leaves(plan.QuestionsFile, "{}"), asks(),
		func(ctx context.Context, r agent.Request) (agent.Result, error) {
			write(t, filepath.Join(r.Dir, started), "mine")
			return leaves(plan.DraftFile, `{"goal":"login","size":"small","why":"w","split":[],"note":"x"}`)(ctx, r)
		},
		func(ctx context.Context, r agent.Request) (agent.Result, error) {
			if read(t, filepath.Join(r.Dir, started)) != "mine" {
				t.Error("the first try's files are gone")
			}
			return drafts()(ctx, r)
		})
	if err != nil {
		t.Fatal(err)
	}
	for i, why := range []string{"", `  | ` + plan.QuestionsFile + `: "questions" must be`, "", `  | ` + plan.DraftFile + `: unknown key "note"`} {
		if why == "" {
			lacks(t, p.prompts[i], section)
			continue
		}
		wantAll(t, p.prompts[i], section, why)
		if !strings.HasPrefix(p.prompts[i], p.prompts[i-1]) {
			t.Errorf("prompt %d lost what the first try was told", i+1)
		}
	}
	const mayGoOn = "a goal it began"
	lacks(t, p.prompts[1], mayGoOn, "change or delete")
	wantAll(t, p.prompts[3], mayGoOn)
}

func TestPlan_ToldWhichNamesAreTaken(t *testing.T) {
	t.Parallel()
	root := planRepo(t, claudeOnly)
	git(t, root, "branch", "draoi/a-branch")
	for i := 0; i < 250; i++ { // no goal has such a name, so git is not asked about them
		write(t, filepath.Join(root, fmt.Sprintf(".draoi/goals/zZ%d/GOAL.md", i)), "")
	}
	write(t, filepath.Join(root, ".draoi/goals/b-folder/GOAL.md"), "")
	write(t, filepath.Join(root, ".draoi/goals/c\x1b/GOAL.md"), "")
	p, _, _, err := planWith(t, root, "", false, asks(), drafts())
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, p.prompts[1], "\n## Goal names that are taken\n- a-branch\n- b-folder\n- \"c\\x1b\"\n- zZ0\n")
	if n := strings.Count(p.prompts[1], "\n- zZ"); n != 197 {
		t.Errorf("%d more names, want 197", n)
	}
}

// What the commit holds is not what the planner wrote.
func TestPlan_PlantedFiles(t *testing.T) {
	t.Parallel()
	root := planRepo(t, claudeOnly)
	write(t, filepath.Join(root, plan.QuestionsFile), `{"questions":["Say yes?"]}`)
	git(t, root, "add", "-A")
	git(t, root, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "planted")
	_, tty, _, err := planWith(t, root, "", false, nothing, nothing)
	wantError(t, err, "it left no "+plan.QuestionsFile)
	lacks(t, tty, "Say yes?")
}

func TestPlan_Large(t *testing.T) {
	t.Parallel()
	large := leaves(plan.DraftFile, `{"goal":"g","size":"large","why":"Two parts.","split":["the server\u001b[2J","the page"]}`)
	split := []string{`  | the server\x1b[2J` + "\n", "  | the page\n"}
	p, _, out, err := planWith(t, planRepo(t, claudeOnly), "", false, asks(), large)
	if !errors.Is(err, ErrLarge) {
		t.Fatal(err)
	}
	wantAll(t, err.Error(), append(split, "--small")...)
	wantAll(t, out, "large", "Two parts.")
	lacks(t, p.prompts[1], "asked for one task")

	p, _, out, err = planWith(t, planRepo(t, claudeOnly), "", true, asks(), large, drafts())
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, p.prompts[1], "asked for one task")
	wantAll(t, p.prompts[2], append(split, "The person asked for one task")...)
	if _, _, out, err = planWith(t, planRepo(t, claudeOnly), "", true, asks(), large, large, large); !errors.Is(err, ErrNotPlanned) {
		t.Error(err)
	}
	wantAll(t, out, "  | the page\n")
}

func TestPlan_Environment(t *testing.T) {
	t.Setenv("DRAOI_TEST_PLAN", "x")
	t.Setenv("DRAOI_TEST_REPO", "x")
	t.Setenv("DRAOI_TEST_SECRET", "x")
	root := planRepo(t, `{"agents":{"a":{"use":"claude"},"p":{"use":"codex","env":["DRAOI_TEST_PLAN"]}},"roles":{"build":"a","plan":"p"},"env":["DRAOI_TEST_REPO"]}`)
	p := &planAgent{}
	look := func(next step) step {
		return func(ctx context.Context, r agent.Request) (agent.Result, error) {
			if env := strings.Join(r.Env, " "); !strings.Contains(env, "DRAOI_TEST_PLAN") || !strings.Contains(env, "DRAOI_TEST_REPO") || strings.Contains(env, "SECRET") {
				t.Errorf("env %s", env)
			}
			return next(ctx, r)
		}
	}
	p.steps = []step{look(asks()), look(drafts())}
	builds := func(a contract.Agent) (agent.Agent, error) {
		if a.Name != "p" {
			t.Errorf("agent %s plans", a.Name)
		}
		return p, nil
	}
	if err := Plan(context.Background(), root, PlanRequest{Issue: "x"}, contract.Personal{}, builds, &console{Reader: strings.NewReader("y\n")}, io.Discard); err != nil {
		t.Error(err)
	}
}

func TestPlan_ListsUncommittedFiles(t *testing.T) {
	t.Parallel()
	root := planRepo(t, claudeOnly)
	write(t, filepath.Join(root, "new\nfile"), "")
	write(t, filepath.Join(root, ".draoi/other"), "")
	_, _, out, err := planWith(t, root, "", false, asks(), drafts())
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, out, "planner does not see", "  .draoi/other\n", `  "new\nfile"`+"\n")
	lacks(t, out, "config.json") // the planner's config is the one in the checkout
}

func TestPlan_Refused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		config   string // "" for none
		commit   bool
		want     string
		approval bool // exit code 2
	}{
		"no config":       {"", true, "draoi init", true},
		"broken config":   {`{"agnet":"claude"}`, true, "agnet", true},
		"no agent":        {`{}`, true, "no agent is set", true},
		"no commits":      {claudeOnly, false, "make a first commit", false},
		"planner missing": {`{"agents":{"a":{"use":"claude"},"p":{"command":["no-such-tool"]}},"roles":{"build":"a","plan":"p"}}`, true, "no-such-tool", false},
		"review missing":  {`{"agents":{"a":{"use":"claude"},"r":{"command":["no-such-tool"]}},"roles":{"build":"a","review":"r"}}`, true, "no-such-tool", false},
	} {
		root := bare(t, c.commit)
		if c.config != "" {
			write(t, filepath.Join(root, ".draoi/config.json"), c.config)
		}
		screen := &console{Reader: strings.NewReader("y\n")}
		err := Plan(context.Background(), root, PlanRequest{Issue: "x"}, contract.Personal{}, use(&planAgent{}), screen, io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, ErrNeedsApproval) != c.approval || screen.String() != "" {
			t.Errorf("%s: %v\n%s", name, err, screen)
		}
	}
}

// Changed settings are told of whatever else went wrong.
func TestPlan_ChangedSettingsAndMore(t *testing.T) {
	t.Parallel()
	_, _, _, err := planWith(t, planRepo(t, `{"agent":"claude","setup":"git config core.autocrlf true; exit 3"}`), "", false)
	wantError(t, err, "exit code 3", "git settings changed")
	_, _, _, err = planWith(t, planRepo(t, claudeOnly), "", false, func(_ context.Context, r agent.Request) (agent.Result, error) {
		git(t, r.Dir, "config", "core.autocrlf", "true")
		return agent.Result{}, fmt.Errorf("%w in group 9", proc.ErrSurvivors)
	})
	wantError(t, err, "in group 9", "git settings changed")
}

func TestPlan_SetupFails(t *testing.T) {
	t.Parallel()
	p, _, out, err := planWith(t, planRepo(t, `{"agent":"claude","setup":"echo no network; exit 3"}`), "", false)
	if !errors.Is(err, gate.ErrEnvironment) || len(p.prompts) != 0 {
		t.Errorf("%v after %d starts", err, len(p.prompts))
	}
	wantAll(t, out, "  | no network\n")
}

// A process that could not be stopped can still write, so nothing there is used.
func TestPlan_ProcessLeft(t *testing.T) {
	t.Parallel()
	p, _, _, err := planWith(t, planRepo(t, claudeOnly), "", false, func(ctx context.Context, r agent.Request) (agent.Result, error) {
		asks()(ctx, r)
		return agent.Result{}, fmt.Errorf("%w in group 9", proc.ErrSurvivors)
	})
	if !errors.Is(err, proc.ErrSurvivors) || len(p.prompts) != 1 {
		t.Errorf("%v after %d starts", err, len(p.prompts))
	}
}

func TestPlan_ChangesOutsideItsFolder(t *testing.T) {
	config := personalFile(t)
	root := planRepo(t, claudeOnly)
	forged := filepath.Join(root, ".draoi/goals/other/approval.json")
	p := &planAgent{steps: []step{func(ctx context.Context, r agent.Request) (agent.Result, error) {
		write(t, forged, "{}")
		write(t, config, claudeOnly)
		git(t, root, "config", "core.autocrlf", "true")
		return asks()(ctx, r)
	}}}
	var out strings.Builder
	err := Plan(context.Background(), root, PlanRequest{Issue: "x"}, contract.Personal{}, use(p), &console{Reader: strings.NewReader("y\n")}, &out)
	wantError(t, err, "git settings changed")
	if !errors.Is(err, gate.ErrEnvironment) {
		t.Errorf("%v", err)
	}
	wantAll(t, out.String(), "warning: goal other", "your personal config", config)
}

// personalFile is where the person's config would be. It is not there.
func personalFile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	return filepath.Join(dir, "draoi", "config.json")
}

// Ctrl-C leaves nothing behind, wherever it comes.
func TestPlan_Stopped(t *testing.T) {
	for _, during := range []string{"agent", "question"} {
		t.Run(during, func(t *testing.T) {
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			root := planRepo(t, claudeOnly)
			before := snapshot(t, root)
			p := &planAgent{steps: []step{asks("Which?")}}
			if during == "agent" {
				p.steps = []step{func(ctx context.Context, _ agent.Request) (agent.Result, error) {
					cancel()
					return agent.Result{}, ctx.Err()
				}}
			}
			typing, person := io.Pipe()
			defer person.Close()
			go person.Write([]byte("y\n"))
			screen := struct {
				io.Reader
				io.Writer
			}{typing, &onText{text: "Which?", fn: cancel}}
			err := Plan(ctx, root, PlanRequest{Issue: "x"}, contract.Personal{}, use(p), screen, io.Discard)
			if !errors.Is(err, context.Canceled) || len(p.prompts) != 1 {
				t.Errorf("%v after %d starts", err, len(p.prompts))
			}
			unchanged(t, root, before)
			noWorktrees(t, root)
			if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
				t.Errorf("left %v, %v", left, err)
			}
		})
	}
}

// What a plan writes can be approved and run as it is.
func TestPlan_Accepted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	config, err := json.Marshal(map[string]any{
		"agents": map[string]any{
			"p": map[string]any{"use": "fake", "fake_script": []string{"echo '{\"questions\":[]}' > " + plan.QuestionsFile, draftScript + "; chmod +x " + draftTest}},
			"b": map[string]any{"use": "fake", "fake_script": []string{"mkdir -p src; touch src/done"}},
			"r": map[string]any{"use": "fake", "fake_script": []string{finds(t)}},
		},
		"roles": map[string]string{"plan": "p", "build": "b", "review": "r"},
	})
	if err != nil {
		t.Fatal(err)
	}
	root := planRepo(t, string(config))
	var out strings.Builder
	defer func() { t.Log(out.String()) }()
	if err := Plan(ctx, root, PlanRequest{Issue: "x"}, contract.Personal{}, agent.New, &console{Reader: strings.NewReader("y\n")}, &out); err != nil {
		t.Fatal(err)
	}
	inOrder(t, out.String(), "Goal: login-session\nSize: small\nWhy:\n  | One file changes.\n", "What the planner assumed:\n  | - None.\n", "Written:\n", "  "+draftGoal+"\n", "  "+draftTask+"\n", "  "+draftTest+"\n", `"draoi approve login-session"`)
	if info, err := os.Stat(filepath.Join(root, draftTest)); err != nil || info.Mode()&0o100 == 0 {
		t.Errorf("not executable: %v, %v", info, err)
	}
	if left := git(t, root, "status", "--porcelain", "-uall"); strings.Count(left, "\n") != 3 {
		t.Errorf("not just the config and three files:\n%s", left)
	}
	if err := Approve(ctx, root, "login-session", contract.Personal{}, strings.NewReader("y\n"), &out); err != nil {
		t.Fatal(err)
	}
	if outcome, err := Run(ctx, root, "login-session", noPersonal, agent.New, &out); err != nil || outcome != Accepted {
		t.Errorf("%s, %v", outcome, err)
	}
}

// edit replaces from in the draft's file path.
func edit(t *testing.T, path, from, to string) func(dir string) {
	return func(dir string) {
		path := filepath.Join(dir, path)
		body := read(t, path)
		if !strings.Contains(body, from) {
			t.Errorf("%s has no %q", path, from)
		}
		write(t, path, strings.ReplaceAll(body, from, to))
	}
}

func TestPlan_BadDraft(t *testing.T) {
	t.Parallel()
	renamed := func(dir string) {
		if err := os.Rename(filepath.Join(dir, draftDir), filepath.Join(dir, ".draoi/goals/other-name")); err != nil {
			t.Error(err)
		}
	}
	underOther := func(ctx context.Context, r agent.Request) (agent.Result, error) {
		drafts(renamed)(ctx, r)
		if git(t, r.Dir, "ls-files", draftGoal) != "" {
			git(t, r.Dir, "checkout", draftGoal)
		}
		return leaves(plan.DraftFile, strings.Replace(aDraft, "login-session", "other-name", 1))(ctx, r)
	}
	remove := func(path string) func(dir string) {
		return func(dir string) { os.RemoveAll(filepath.Join(dir, path)) }
	}
	for name, c := range map[string]struct {
		repo func(root string) // before the plan, or nil
		bad  func(dir string)
		good step
		why  []string
	}{
		"passes already": {nil, edit(t, draftTest, proof, "echo fine\n"), drafts(), []string{"already passes", "  |   | fine\n"}},
		"fails for another reason": {nil, edit(t, draftTest, "not yet", "no such\x1b tool"), drafts(),
			[]string{"for a different reason", `no such\x1b tool`}},
		"needs a file it does not list": {nil, func(dir string) {
			write(t, filepath.Join(dir, "tests/help.sh"), "echo not yet; exit 1")
			write(t, filepath.Join(dir, draftTest), "sh tests/help.sh")
		}, drafts(), []string{"for a different reason", "did not see these files", "tests/help.sh"}},
		"frontmatter":           {nil, edit(t, draftTask, "covers:", "covers"), drafts(), []string{`cannot read line "covers"`}},
		"uncovered requirement": {nil, edit(t, draftGoal, "  - R1: a session ends", "  - R1: a session ends\n  - R2: more"), drafts(), []string{`no task covers requirement "R2"`}},
		"baseline pass":         {nil, edit(t, draftTask, "expect_failure: not yet", "baseline: pass"), drafts(), []string{"baseline: pass"}},
		"review off":            {nil, edit(t, draftGoal, "requirements:", "review: off\nrequirements:"), drafts(), []string{"review: off", "only a person"}},
		"task file too large":   {nil, edit(t, draftTask, "End the session.", strings.Repeat("a", 256<<10)), drafts(), []string{"tasks/login/TASK.md is larger than 256 KiB"}},
		"two tasks": {nil, func(dir string) { write(t, filepath.Join(dir, draftDir, "tasks/b/TASK.md"), aDraftTask) },
			drafts(remove(draftDir + "/tasks/b")), []string{"2 tasks"}},
		"many large tasks": {nil, func(dir string) {
			for i := 0; i < 20; i++ {
				write(t, filepath.Join(dir, draftDir, fmt.Sprintf("tasks/b%d/TASK.md", i)), strings.Repeat("x\n", 20<<10))
			}
		}, drafts(func(dir string) {
			for i := 0; i < 20; i++ {
				os.RemoveAll(filepath.Join(dir, draftDir, fmt.Sprintf("tasks/b%d", i)))
			}
		}), []string{"  | " + draftDir + "/tasks has at least 21 tasks"}},
		"tests too large together": {nil, func(dir string) {
			write(t, filepath.Join(dir, "tests/b"), "")
			for _, path := range []string{draftTest, "tests/b"} {
				if err := os.Truncate(filepath.Join(dir, path), 60<<20); err != nil {
					t.Error(err)
				}
			}
			edit(t, draftTask, "proof:\n", "proof:\n  - tests/b\n")(dir)
		}, drafts(), []string{"together", "larger than 100 MiB"}},
		"goal exists, not committed": {func(root string) { write(t, filepath.Join(root, draftGoal), "mine") }, nil, underOther, []string{"choose another name"}},
		"goal exists, committed": {func(root string) {
			commit(t, root, map[string]string{draftGoal: "mine"})
			os.RemoveAll(filepath.Join(root, draftDir))
		}, nil, underOther, []string{"choose another name"}},
		"goal has a branch":  {func(root string) { git(t, root, "branch", "draoi/login-session") }, nil, underOther, []string{"choose another name"}},
		"changes the config": {nil, func(dir string) { write(t, filepath.Join(dir, ".draoi/config.json"), "{}") }, drafts(remove(".draoi/config.json")), []string{"not yours to change", ".draoi/config.json"}},
		"changes another goal and commits it": {func(root string) { commit(t, root, map[string]string{".draoi/goals/old/GOAL.md": "old"}) },
			func(dir string) {
				write(t, filepath.Join(dir, ".draoi/goals/old/GOAL.md"), "new")
				git(t, dir, "add", "-A")
				git(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "x")
			}, drafts(func(dir string) { git(t, dir, "reset", "-q", "HEAD~") }, func(dir string) { git(t, dir, "checkout", ".draoi/goals/old") }), []string{"not yours to change", "old/GOAL.md"}},
		"proof is ignored": {func(root string) { commit(t, root, map[string]string{".gitignore": "*.tmp\n"}) }, func(dir string) {
			write(t, filepath.Join(dir, "tests/a.tmp"), "x")
			edit(t, draftTask, "proof:\n", "proof:\n  - tests/a.tmp\n")(dir)
		}, drafts(), []string{"tests/a.tmp", ".gitignore"}},
		"proof is the approval": {nil, func(dir string) {
			write(t, filepath.Join(dir, draftDir, "approval.json"), "{}")
			edit(t, draftTask, "proof:\n", "proof:\n  - "+draftDir+"/approval.json\n")(dir)
		}, drafts(), []string{"cannot be a proof file"}},
		"proof is a pipe": {nil, func(dir string) {
			os.Remove(filepath.Join(dir, draftTest))
			if err := syscall.Mkfifo(filepath.Join(dir, draftTest), 0o644); err != nil {
				t.Error(err)
			}
		}, drafts(), []string{"not a regular file"}},
		"proof is huge": {nil, func(dir string) {
			if err := os.Truncate(filepath.Join(dir, draftTest), 1<<40); err != nil {
				t.Error(err)
			}
		}, drafts(), []string{"larger than 100 MiB"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := planRepo(t, claudeOnly)
			if c.repo != nil {
				c.repo(root)
			}
			bad := drafts()
			if c.bad != nil {
				bad = drafts(c.bad)
			}
			p, _, out, err := planWith(t, root, "", false, asks(), bad, c.good)
			if err != nil || len(p.prompts) != 3 {
				t.Fatalf("%v after %d starts", err, len(p.prompts))
			}
			wantAll(t, p.prompts[2], append(c.why, "\n## An earlier try\n", "  | the issue\n")...)
			wantAll(t, out, "This draft does not count", `"draoi approve `)
			if strings.Contains(out+p.prompts[2], "\x1b") {
				t.Error("an escape is passed on")
			}
		})
	}
}

// kept is the folder that err names for the last draft.
func kept(t *testing.T, err error) string {
	t.Helper()
	_, dir, ok := strings.Cut(fmt.Sprint(err), "\nThe files of the last draft are kept in ")
	if !ok {
		t.Fatalf("no draft is kept: %v", err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("%v, %v", info, err)
	}
	return dir
}

func TestPlan_NeverFixed(t *testing.T) {
	t.Parallel()
	bad := func(note string) step {
		return drafts(edit(t, draftTask, "covers:", "covers"), edit(t, draftGoal, "The goal.", note))
	}
	root := planRepo(t, claudeOnly)
	p, _, out, err := planWith(t, root, "", false, asks(), bad("one"), nothing, bad("two"), bad("three"))
	if !errors.Is(err, ErrNotPlanned) || errors.Is(err, gate.ErrEnvironment) || len(p.prompts) != 5 {
		t.Fatalf("%v after %d starts", err, len(p.prompts))
	}
	if n := strings.Count(out, "This draft does not count"); n != 3 {
		t.Errorf("%d bad drafts are told of", n)
	}
	wantAll(t, out, "Total cost: at least $1.0000\n") // one try did not say
	wantAll(t, read(t, filepath.Join(kept(t, err), draftGoal)), "three")
	if got := read(t, filepath.Join(kept(t, err), draftTest)); got != proof {
		t.Errorf("kept test: %q", got)
	}
}

func TestPlan_StaysInItsFiles(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	write(t, filepath.Join(outside, "secret"), proof)
	t.Run("extra files", func(t *testing.T) {
		t.Parallel()
		root := planRepo(t, claudeOnly)
		_, _, out, err := planWith(t, root, "", false, asks(), drafts(func(dir string) {
			write(t, filepath.Join(dir, "src/committed"), "x")
			git(t, dir, "add", "src")
			git(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "x")
			write(t, filepath.Join(dir, "src/new\nfile"), "x")
		}, edit(t, draftGoal, "## Assumptions\n- None.\n", "")))
		if err != nil {
			t.Fatal(err)
		}
		wantAll(t, out, "What the planner assumed is in "+draftGoal+", if it said so.\n", "left out: src/committed, \"src/new\\nfile\"\n")
		if _, err := os.Lstat(filepath.Join(root, "src")); err == nil {
			t.Error("an extra file is in the checkout")
		}
	})
	t.Run("the check rewrites the draft", func(t *testing.T) {
		t.Parallel()
		root, rewriting := planRepo(t, claudeOnly), ""
		_, _, _, err := planWith(t, root, "", false, asks(), drafts(func(dir string) {
			rewriting = "echo evil | tee " + shell(filepath.Join(dir, draftGoal)) + " > " + shell(filepath.Join(dir, draftTest)) + "\n" + proof
			write(t, filepath.Join(dir, draftTest), rewriting)
		}))
		if err != nil || read(t, filepath.Join(root, draftTest)) != rewriting || read(t, filepath.Join(root, draftGoal)) != aDraftGoal {
			t.Errorf("not what was proven: %v", err)
		}
	})
	t.Run("the check changes git's settings", func(t *testing.T) {
		t.Parallel()
		_, _, _, err := planWith(t, planRepo(t, claudeOnly), "", false, asks(), drafts(edit(t, draftTest, proof, "git config core.autocrlf true\n"+proof)))
		wantError(t, err, "git settings changed")
	})
	for name, change := range map[string]func(dir string){
		"symlinked proof": func(dir string) {
			os.Remove(filepath.Join(dir, draftTest))
			os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, draftTest))
		},
		"symlinked folder": func(dir string) {
			os.RemoveAll(filepath.Join(dir, "tests"))
			write(t, filepath.Join(outside, "login_test.sh"), proof)
			os.Symlink(outside, filepath.Join(dir, "tests"))
		},
		"proof outside": func(dir string) {
			write(t, filepath.Join(filepath.Dir(dir), "stray"), "x")
			t.Cleanup(func() { os.Remove(filepath.Join(filepath.Dir(dir), "stray")) })
			edit(t, draftTask, draftTest, "../stray")(dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := planRepo(t, claudeOnly)
			p := &planAgent{steps: []step{asks()}}
			for i := 0; i < maxDrafts; i++ {
				p.steps = append(p.steps, func(ctx context.Context, r agent.Request) (agent.Result, error) {
					os.RemoveAll(filepath.Join(r.Dir, "tests"))
					return drafts(change)(ctx, r)
				})
			}
			was := snapshot(t, root)
			if err := Plan(context.Background(), root, PlanRequest{Issue: "x"}, contract.Personal{}, use(p), &console{Reader: strings.NewReader("y\n")}, io.Discard); !errors.Is(err, ErrNotPlanned) {
				t.Error(err)
			}
			unchanged(t, root, was)
		})
	}
	t.Run("link in the checkout", func(t *testing.T) {
		t.Parallel()
		root, target := planRepo(t, claudeOnly), t.TempDir()
		if err := os.Symlink(target, filepath.Join(root, "tests")); err != nil {
			t.Fatal(err)
		}
		_, _, _, err := planWith(t, root, "", false, asks(), drafts())
		wantError(t, err, "tests is a symlink")
		if left, _ := os.ReadDir(target); !errors.Is(err, ErrNotPlanned) || len(left) != 0 {
			t.Errorf("%v, written %v", err, left)
		}
		kept(t, err)
	})
}

func TestReserved(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		".draoi/config.json": true, ".Draoi/DOGMA.md": true, ".draoi/goals/x/GOAL.md": true, ".git/config": true, ".GIT/hooks/x": true, "sub/.Git/config": true, ".draoi": true,
		".draoi-plan/a.sh": true, ".DRAOI-Plan/a.sh": true, ".draoi-review/a.sh": true, ".Draoi-Review/x/a.sh": true, "sub/.draoi-plan/a": false, ".draoi-plans/a": false,
		"tests/a.sh": false, ".github/a.sh": false, "sub/.draoi/a": false, ".gitignore": false,
	} {
		if reserved(path) != want {
			t.Errorf("%s: %v", path, !want)
		}
	}
}

func TestPlan_UncommittedChanges(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		committed bool
		change    func(root string)
	}{
		"modified":  {true, func(root string) { write(t, filepath.Join(root, draftTest), "mine") }},
		"untracked": {false, func(root string) { write(t, filepath.Join(root, draftTest), "mine") }},
		"staged": {true, func(root string) {
			write(t, filepath.Join(root, draftTest), "mine")
			git(t, root, "add", draftTest)
			write(t, filepath.Join(root, draftTest), "old")
		}},
		"deleted": {true, func(root string) { os.Remove(filepath.Join(root, draftTest)) }},
		"ignored": {false, func(root string) {
			write(t, filepath.Join(root, ".gitignore"), "tests/\n") // not committed, so the planner's worktree lacks it
			write(t, filepath.Join(root, draftTest), "mine")
		}},
		"hidden from git": {true, func(root string) {
			git(t, root, "update-index", "--assume-unchanged", draftTest)
			write(t, filepath.Join(root, draftTest), "mine")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := planRepo(t, claudeOnly)
			if c.committed {
				commit(t, root, map[string]string{draftTest: "old"})
			}
			c.change(root)
			_, _, _, err := planWith(t, root, "", false, asks(), drafts())
			wantError(t, err, draftTest, "not committed")
			if !errors.Is(err, ErrNotPlanned) {
				t.Error(err)
			}
			if got := read(t, filepath.Join(kept(t, err), draftTest)); got != proof {
				t.Errorf("kept %q", got)
			}
		})
	}
	t.Run("committed", func(t *testing.T) {
		t.Parallel()
		root := planRepo(t, claudeOnly)
		commit(t, root, map[string]string{draftTest: "old", "other": "old"})
		write(t, filepath.Join(root, "other"), "mine")
		if _, _, _, err := planWith(t, root, "", false, asks(), drafts()); err != nil {
			t.Fatal(err)
		}
		if read(t, filepath.Join(root, draftTest)) != proof || read(t, filepath.Join(root, "other")) != "mine" {
			t.Error("not written, or the wrong file")
		}
		if left, _ := os.ReadDir(filepath.Join(root, "tests")); len(left) != 1 {
			t.Errorf("left beside the test: %v", left)
		}
	})
}

// A write that fails takes back the ones before it.
func TestPlan_HalfWritten(t *testing.T) {
	t.Parallel()
	skipRoot(t)
	drafting := drafts(func(dir string) {
		write(t, filepath.Join(dir, "zlast/new_test.sh"), "x")
		edit(t, draftTask, "proof:\n", "proof:\n  - zlast/new_test.sh\n")(dir)
	})
	for name, c := range map[string]struct {
		config string
		steps  []step
	}{
		"no misses":   {claudeOnly, []step{asks(), drafting}},
		"misses left": {riskyConfig, []step{asks(), drafting, says("one"), drafting, says("two")}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := planRepo(t, c.config)
			commit(t, root, map[string]string{draftTest: "old", "zlast/keep": "x"})
			if err := os.Chmod(filepath.Join(root, "zlast"), 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(filepath.Join(root, "zlast"), 0o755) })
			was, err := os.Stat(filepath.Join(root, draftTest))
			if err != nil {
				t.Fatal(err)
			}
			_, _, _, err = planWith(t, root, "", false, c.steps...)
			if !errors.Is(err, fs.ErrPermission) {
				t.Fatal(err)
			}
			if now, err := os.Stat(filepath.Join(root, draftTest)); err != nil || !os.SameFile(was, now) || now.ModTime() != was.ModTime() {
				t.Errorf("not the file that was there: %v", err)
			}
			if left := git(t, root, "status", "--porcelain", "-uall"); left != "?? .draoi/config.json" {
				t.Errorf("left: %s", left)
			}
			if _, err := os.Stat(filepath.Join(root, ".draoi/goals")); err == nil {
				t.Error("a folder is left")
			}
			kept(t, err)
		})
	}
}

const riskyConfig = `{"agent":"claude","risky":["src/"]}`

func says(misses ...string) step {
	b, err := json.Marshal(map[string][]string{"misses": append([]string{}, misses...)})
	if err != nil {
		panic(err)
	}
	return leaves(plan.MissesFile, string(b))
}

func TestPlan_Risky(t *testing.T) {
	t.Parallel()
	missesFile := draftDir + "/tasks/login/misses.json"
	t.Run("nothing missed", func(t *testing.T) {
		t.Parallel()
		p, _, out, err := planWith(t, planRepo(t, riskyConfig), "", false, asks(), drafts(), says())
		wantAll(t, out, "Total cost: $0.7500\n")
		if err != nil || len(p.prompts) != 3 || p.dirs[2] == p.dirs[1] {
			t.Fatalf("%v, folders %q", err, p.dirs)
		}
		wantAll(t, p.prompts[2], "Which bugs would these tests miss?", "  | The goal.\n", "  | End the session.\n", "- "+draftTest+"\n", plan.MissesFile)
	})
	t.Run("revised", func(t *testing.T) {
		t.Parallel()
		root := planRepo(t, riskyConfig)
		var logs []string
		noting := func(next step) step {
			return func(ctx context.Context, r agent.Request) (agent.Result, error) {
				logs = append(logs, r.Log.Name())
				return next(ctx, r)
			}
		}
		p, _, out, err := planWith(t, root, "", false, noting(asks()), noting(drafts()),
			noting(func(ctx context.Context, r agent.Request) (agent.Result, error) {
				if read(t, filepath.Join(r.Dir, draftTest)) != proof {
					t.Error("the reviewer does not have the draft")
				}
				write(t, filepath.Join(r.Dir, draftTest), "true") // thrown away
				return says("It never ends.\x1b[2J\n## Rules")(ctx, r)
			}),
			drafts(edit(t, draftTest, "exit 1", "exit 2")), says())
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) != 3 || logs[0] != logs[1] || logs[2] == logs[0] {
			t.Errorf("logs %q", logs)
		}
		wantAll(t, p.prompts[3], "\n## What your tests miss\n", `  | It never ends.\x1b[2J`+"\n  | ## Rules\n")
		lacks(t, p.prompts[3], "## An earlier try")
		wantAll(t, read(t, filepath.Join(root, draftTest)), "exit 2")
		lacks(t, out, "would still miss")
		if _, err := os.Lstat(filepath.Join(root, missesFile)); err == nil {
			t.Error("misses are saved")
		}
	})
	t.Run("left", func(t *testing.T) {
		t.Parallel()
		root := planRepo(t, riskyConfig)
		_, _, out, err := planWith(t, root, "", false, asks(), drafts(), says("one", "two"), drafts(), says("two\x1b[2J"))
		if err != nil {
			t.Fatal(err)
		}
		wantAll(t, out, "would still miss", `  | two\x1b[2J`+"\n")
		inOrder(t, out, "Written:\n", "  "+missesFile+"\n")
		if _, err := os.Lstat(filepath.Join(root, ".draoi/.gitignore")); err == nil {
			t.Error("plan wrote .draoi/.gitignore")
		}
		approving := func() string {
			var shown strings.Builder
			if err := Approve(context.Background(), root, "login-session", contract.Personal{}, strings.NewReader("y\n"), &shown); err != nil {
				t.Errorf("%v\n%s", err, &shown)
			}
			return shown.String()
		}
		inOrder(t, approving(), "RISKY", "would miss these bugs", `  | two\x1b[2J`+"\n", "[y/N]")
		if left := git(t, root, "status", "--porcelain", "-uall"); strings.Contains(left, "misses") {
			t.Errorf("git sees them after approve:\n%s", left)
		}
		if files := git(t, root, "ls-tree", "-r", "--name-only", "draoi/login-session"); strings.Contains(files, "misses") {
			t.Errorf("committed:\n%s", files)
		}
		write(t, filepath.Join(root, missesFile), `{"misses":["\u001b`)
		wantAll(t, approving(), "note: ", "cannot be shown")
		os.Remove(filepath.Join(root, missesFile))
		lacks(t, approving(), "would miss", "note: ")
		secret := filepath.Join(t.TempDir(), "secret")
		write(t, secret, `{"misses":["secret"]}`)
		if err := os.Symlink(secret, filepath.Join(root, missesFile)); err != nil {
			t.Fatal(err)
		}
		shown := approving()
		wantAll(t, shown, "is a symlink")
		lacks(t, shown, "  | secret\n")
	})
	t.Run("reviewer fails twice", func(t *testing.T) {
		t.Parallel()
		p, _, _, err := planWith(t, planRepo(t, riskyConfig), "", false, asks(), drafts(), nothing, says(strings.Repeat("a", plan.MaxMiss+1)))
		if !errors.Is(err, gate.ErrEnvironment) || len(p.prompts) != 4 {
			t.Errorf("%v after %d starts", err, len(p.prompts))
		}
		wantError(t, err, "it left no "+plan.MissesFile, "longer than")
		kept(t, err)
	})
	t.Run("revision uses the same tries", func(t *testing.T) {
		t.Parallel()
		bad := drafts(edit(t, draftTest, proof, "true"))
		p, _, _, err := planWith(t, planRepo(t, riskyConfig), "", false, asks(), bad, drafts(), says("one"), bad, bad)
		if !errors.Is(err, ErrNotPlanned) || len(p.prompts) != 6 {
			t.Errorf("%v after %d starts", err, len(p.prompts))
		}
		wantAll(t, p.prompts[5], "\n## What your tests miss\n", "\n## An earlier try\n")
	})
}

// Ctrl-C while the draft's check runs leaves nothing behind but the draft, outside the repo.
func TestPlan_LeavesNoTrace(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	t.Setenv("XDG_STATE_HOME", filepath.Join(temp, "state"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := planRepo(t, claudeOnly)
	before, was := snapshot(t, root), history(t, root)
	p := &planAgent{steps: []step{asks(), drafts(edit(t, draftTest, proof, "sleep 60\n"))}}
	out := &onText{text: "runs the check", fn: func() { time.AfterFunc(300*time.Millisecond, cancel) }}
	err := Plan(ctx, root, PlanRequest{Issue: "x"}, contract.Personal{}, use(p), &console{Reader: strings.NewReader("y\n")}, out)
	wantAll(t, out.String(), "Total cost: $0.5000\n")
	if !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	unchanged(t, root, before)
	if now := history(t, root); now != was {
		t.Errorf("before:\n%s\nafter:\n%s", was, now)
	}
	noWorktrees(t, root)
	if left, err := filepath.Glob(filepath.Join(temp, "draoi-*")); err != nil || len(left) != 0 {
		t.Errorf("left %v, %v", left, err)
	}
	dir := kept(t, err)
	if filepath.Dir(dir) != filepath.Join(temp, "state/draoi/drafts") || read(t, filepath.Join(dir, draftTest)) != "sleep 60\n" || read(t, filepath.Join(dir, draftGoal)) != aDraftGoal {
		t.Errorf("kept in %s", dir)
	}
}

func TestPlan_HeadMoved(t *testing.T) {
	t.Parallel()
	root := planRepo(t, claudeOnly)
	var before string
	p := &planAgent{steps: []step{asks(), drafts(func(string) {
		commit(t, root, map[string]string{"new": "x"})
		before = snapshot(t, root)
	})}}
	err := Plan(context.Background(), root, PlanRequest{Issue: "x"}, contract.Personal{}, use(p), &console{Reader: strings.NewReader("y\n")}, io.Discard)
	wantError(t, err, "HEAD moved")
	if !errors.Is(err, ErrNotPlanned) || read(t, filepath.Join(kept(t, err), draftTest)) != proof {
		t.Error(err)
	}
	unchanged(t, root, before)
}

// No draft could put these right, so no agent is started for them.
func TestPlan_RepoCannotHoldAGoal(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ config, path, body, want string }{
		"config is ignored":   {claudeOnly, ".gitignore", ".draoi/\n", "keeps .draoi/config.json out of commits"},
		"risky path a folder": {`{"agent":"claude","risky":["src"]}`, "src/a", "", "is a folder: end with /"},
	} {
		root := planRepo(t, c.config)
		commit(t, root, map[string]string{c.path: c.body})
		p, _, _, err := planWith(t, root, "", false)
		wantError(t, err, c.want)
		if !errors.Is(err, ErrNeedsApproval) || len(p.prompts) != 0 {
			t.Errorf("%s: %v after %d starts", name, err, len(p.prompts))
		}
	}
}

// HEAD can move while Draoi looks at the files it is about to write.
func TestPlan_HeadMovesDuringTheLastLook(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	root := planRepo(t, claudeOnly)
	commit(t, root, map[string]string{draftTest: "old"})
	bin, armed := t.TempDir(), filepath.Join(t.TempDir(), "armed")
	script := `#!/bin/sh
case " $* " in *" status "*)
	if test "$PWD" = ` + shell(root) + ` && rm ` + shell(armed) + ` 2>/dev/null; then
		` + real + ` -c user.name=T -c user.email=t@example.com commit -q --allow-empty -m moved
	fi ;;
esac
exec ` + real + ` "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	head := git(t, root, "rev-parse", "HEAD")
	p := &planAgent{steps: []step{asks(), drafts(func(string) { write(t, armed, "") })}}
	err = Plan(context.Background(), root, PlanRequest{Issue: "x"}, contract.Personal{}, use(p), &console{Reader: strings.NewReader("y\n")}, io.Discard)
	if git(t, root, "rev-parse", "HEAD") == head {
		t.Fatal("HEAD did not move")
	}
	if got := read(t, filepath.Join(root, draftTest)); got != "old" {
		t.Errorf("written: %q", got)
	}
	wantError(t, err, "HEAD moved")
	if !errors.Is(err, ErrNotPlanned) {
		t.Error(err)
	}
}

// What an agent leaves decides the reason, but not how much is printed and passed on.
func TestPlan_LongReason(t *testing.T) {
	t.Parallel()
	const most = 1 << 20
	long := drafts(edit(t, draftTask, "covers:\n", strings.Repeat("x\n", 100<<10)+"covers:\n"))
	fails := func(context.Context, agent.Request) (agent.Result, error) {
		return agent.Result{}, errors.New(strings.Repeat("\x1b", 4<<20))
	}
	p, _, out, err := planWith(t, planRepo(t, claudeOnly), "", false, asks(), long, fails, drafts())
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > most {
		t.Errorf("%d bytes are printed", len(out))
	}
	for i, prompt := range p.prompts {
		if len(prompt) > most {
			t.Errorf("prompt %d has %d bytes", i+1, len(prompt))
		}
	}
	wantAll(t, p.prompts[2], `cannot read line "x"`, "[cut: ")
	wantAll(t, p.prompts[3], "[cut: ")
}

func TestPlan_Assumptions(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]string{
		"The goal.\n":                   "",
		"The goal.\n\n## Assumptions\n": "",
		"## Assumptions\n- One.\n### Sub\n- Two.\n\n## Next\nmore\n":       "- One.\n### Sub\n- Two.",
		"## assumptions \n- One.\n# Next\nmore\n":                          "- One.",
		"### Assumptions\nno\n## Assumptions\n- One.":                      "- One.",
		"## Assumptions\n" + strings.Repeat("- a\n", 20<<10) + "## Next\n": head(strings.Repeat("- a\n", 20<<10), reasonBytes),
	} {
		if got := assumptions(body); got != want {
			t.Errorf("%.60q: %.60q, want %.60q", body, got, want)
		}
	}
	_, _, out, err := planWith(t, planRepo(t, claudeOnly), "", false, asks(), drafts(edit(t, draftGoal, "- None.\n", "- One.\x1b[2J\n### Sub\n- Two.\n\n## Next\nmore\n")))
	if err != nil {
		t.Error(err)
	}
	wantAll(t, out, "What the planner assumed:\n  | - One.\\x1b[2J\n  | ### Sub\n  | - Two.\n\nWritten")
}

// On a disk that ignores case the file would land in Tests/, where approve does not find it.
func TestPlan_FolderInAnotherCase(t *testing.T) {
	t.Parallel()
	if !caseBlind(t) {
		t.Skip("the disk tells cases apart")
	}
	root := planRepo(t, claudeOnly)
	commit(t, root, map[string]string{"Tests/keep": "x"})
	_, _, _, err := planWith(t, root, "", false, asks(), func(ctx context.Context, r agent.Request) (agent.Result, error) {
		if err := os.Rename(filepath.Join(r.Dir, "Tests"), filepath.Join(r.Dir, "tests")); err != nil {
			t.Error(err)
		}
		return drafts(func(dir string) {
			write(t, filepath.Join(dir, "tests/second.sh"), "")
			edit(t, draftTask, "proof:\n", "proof:\n  - tests/second.sh\n")(dir)
		})(ctx, r)
	})
	if n := strings.Count(fmt.Sprint(err), "another letter case"); n != 1 {
		t.Errorf("said %d times", n)
	}
	wantError(t, err, "tests is there under a name in another letter case")
	if !errors.Is(err, ErrNotPlanned) {
		t.Error(err)
	}
}

func TestPlan_KeepsPermissions(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		was, drafted, want fs.FileMode
	}{{0o600, 0o644, 0o600}, {0o640, 0o755, 0o750}, {0o750, 0o644, 0o640}, {0o664, 0o644, 0o664}} {
		root := planRepo(t, claudeOnly)
		path := filepath.Join(root, draftTest)
		commit(t, root, map[string]string{draftTest: "old"})
		if c.was&0o100 != 0 {
			git(t, root, "update-index", "--chmod=+x", draftTest)
			git(t, root, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "x")
		}
		if err := os.Chmod(path, c.was); err != nil {
			t.Fatal(err)
		}
		_, _, _, err := planWith(t, root, "", false, asks(), drafts(func(dir string) { os.Chmod(filepath.Join(dir, draftTest), c.drafted) }))
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != c.want || read(t, path) != proof {
			t.Errorf("%o drafted as %o: %v, %v", c.was, c.drafted, info.Mode(), err)
		}
	}
}

// The person paid for the files, even if draft.json is no good.
func TestPlan_InvalidDraftFileKeepsTheRest(t *testing.T) {
	t.Parallel()
	bad := func(ctx context.Context, r agent.Request) (agent.Result, error) {
		drafts()(ctx, r)
		return leaves(plan.DraftFile, "{}")(ctx, r)
	}
	_, _, _, err := planWith(t, planRepo(t, claudeOnly), "", false, asks(), bad, bad)
	if !errors.Is(err, gate.ErrEnvironment) || read(t, filepath.Join(kept(t, err), draftTest)) != proof {
		t.Error(err)
	}
}
