package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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

func drafts() step { return leaves(plan.DraftFile, aDraft) }

func nothing(context.Context, agent.Request) (agent.Result, error) { return agent.Result{}, nil }

// planRepo is a repo with one commit and config, which is not committed.
func planRepo(t *testing.T, config string) string {
	t.Helper()
	root := bare(t, true)
	write(t, filepath.Join(root, ".draoi/config.json"), config)
	return root
}

// planWith runs Plan for a person who agrees to what runs and then types typed. It wants
// nothing to be left of the planner, whatever happened.
func planWith(t *testing.T, root, typed string, small bool, steps ...step) (p *planAgent, tty, out string, err error) {
	t.Helper()
	before := snapshot(t, root)
	p = &planAgent{}
	p.steps = append(p.steps, steps...)
	screen := &console{Reader: strings.NewReader("y\n" + typed)}
	var printed strings.Builder
	err = Plan(context.Background(), root, PlanRequest{Issue: "the issue", Small: small}, contract.Personal{}, use(p), screen, &printed)
	t.Logf("%v\nterminal:\n%s\noutput:\n%s", err, screen, &printed)
	unchanged(t, root, before)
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

const claudeOnly = `{"agent":"claude"}`

func TestPlan_NothingRunsBeforeConsent(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	script, err := json.Marshal([]string{
		"touch " + ran + `; echo '{"questions":[]}' > ` + plan.QuestionsFile,
		"echo '" + aDraft + "' > " + plan.DraftFile,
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
		inOrder(t, out, "Cost of the questions: $0.2500\n", "Cost of the draft: $0.2500\n", "login-session", "small", "  | One file changes.\n")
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
	was := planLimit
	planLimit = 50 * time.Millisecond
	t.Cleanup(func() { planLimit = was })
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
			p, _, out, err := planWith(t, planRepo(t, claudeOnly), "", false, c.steps...)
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
	for _, small := range []bool{false, true} {
		p, _, out, err := planWith(t, planRepo(t, claudeOnly), "", small, asks(), large)
		if !errors.Is(err, ErrLarge) {
			t.Fatalf("small %v: %v", small, err)
		}
		wantAll(t, err.Error(), `  | the server\x1b[2J`+"\n", "  | the page\n", "--small")
		wantAll(t, out, "large", "Two parts.")
		if strings.Contains(p.prompts[1], "asked for one task") != small {
			t.Errorf("small %v is not in the prompt", small)
		}
	}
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
	_, _, out, err := planWith(t, root, "", false, asks(), drafts())
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, out, "planner does not see", "  .draoi/config.json\n", `  "new\nfile"`+"\n")
}

func TestPlan_Refused(t *testing.T) {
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
