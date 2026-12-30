package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/plan"
)

const webDir = ".draoi/goals/web"

func webTask(task string) string { return webDir + "/tasks/" + task + "/TASK.md" }
func webTest(task string) string { return "tests/" + task + "_test.sh" }

// sayLarge is a draft.json for the goal web.
func sayLarge(size, split string) step {
	return leaves(plan.DraftFile, `{"goal":"web","size":"`+size+`","why":"Two parts.","split":[`+split+`]}`)
}

const webSplit = `"store: Keep sessions.\u001b[2J","page: Show them.","log: Note them."`

// addWebTask gives the draft a task that is done once a file done is in the folder of its name.
func addWebTask(t *testing.T, dir, task, lines string) {
	t.Helper()
	write(t, filepath.Join(dir, webTask(task)), "---\ncheck: sh "+webTest(task)+"\nexpect_failure: "+task+" is missing\nproof:\n  - "+webTest(task)+"\nowns:\n  - "+task+"/\n"+lines+"---\nMake "+task+".\n")
	write(t, filepath.Join(dir, webTest(task)), proofOf(task))
}

// draftsWeb leaves a good draft of three tasks, in which page waits for store, and makes change.
func draftsWeb(t *testing.T, change ...func(dir string)) step {
	return func(ctx context.Context, r agent.Request) (agent.Result, error) {
		os.RemoveAll(filepath.Join(r.Dir, webDir)) // of an earlier try
		write(t, filepath.Join(r.Dir, webDir, "GOAL.md"), "---\ncheck: \"true\"\n---\nThe web.\n\n## Assumptions\n- None.\n")
		addWebTask(t, r.Dir, "store", "")
		addWebTask(t, r.Dir, "page", "depends_on:\n  - store\n")
		addWebTask(t, r.Dir, "log", "")
		for _, fn := range change {
			fn(r.Dir)
		}
		return sayLarge("large", webSplit)(ctx, r)
	}
}

func approveWeb(t *testing.T, root string) string {
	t.Helper()
	var shown strings.Builder
	if err := Approve(context.Background(), root, "web", contract.Personal{}, strings.NewReader("y\n"), &shown); err != nil {
		t.Errorf("%v\n%s", err, &shown)
	}
	return shown.String()
}

func TestPlan_Large(t *testing.T) {
	t.Parallel()
	t.Run("written", func(t *testing.T) {
		t.Parallel()
		root := planRepo(t, claudeOnly)
		p, _, out, err := planWith(t, root, "", false, asks(), draftsWeb(t), says())
		if err != nil {
			t.Fatal(err)
		}
		inOrder(t, out, "\nBaseline of task store: fails, as expected\n", "\nGoal: web\nSize: large\nWhy:\n  | Two parts.\nTasks:\n",
			"  log\n  | Note them.\n  store\n  | Keep sessions.\\x1b[2J\n  page, waits for store\n  | Show them.\n", "What the planner assumed:\n  | - None.\n",
			"\nWritten:\n", "  "+webDir+"/GOAL.md\n", "  "+webTask("log")+"\n", "  "+webTask("page")+"\n", "  "+webTask("store")+"\n", "  "+webTest("log")+"\n", `"draoi approve web"`)
		lacks(t, p.prompts[1], "The person asked for")
		wantAll(t, p.prompts[1], "2 to 8 tasks", "`depends_on`", "`uses`", "`parallel`", "`proof` in GOAL.md")
		if left := git(t, root, "status", "--porcelain", "-uall"); strings.Count(left, "\n") != 7 {
			t.Errorf("not just the config and seven files:\n%s", left)
		}
		wantAll(t, approveWeb(t, root), "Order of the work: first: log, store; after store: page\n", "Approved.")
	})
	t.Run("waits for a name", func(t *testing.T) {
		t.Parallel()
		root, free := planRepo(t, claudeOnly), holdsName(t, "plan-large")
		out := &on{text: "Waiting for plan-large for task store: ", fn: free}
		p := &planAgent{steps: []step{asks(), draftsWeb(t, func(dir string) { addWebTask(t, dir, "store", usesLine("plan-large")) }), says()}}
		if err := planWithin(context.Background(), standard(), root, PlanRequest{Issue: "x"}, contract.Personal{}, use(p), &console{Reader: strings.NewReader("y\n")}, out); err != nil || out.fn != nil {
			t.Errorf("%v\n%s", err, out)
		}
	})
	// git runs between the checks, and settings can have it run anything.
	t.Run("a check changes git's settings", func(t *testing.T) {
		t.Parallel()
		ran := filepath.Join(t.TempDir(), "ran")
		_, _, _, err := planWith(t, planRepo(t, claudeOnly), "", false, asks(), draftsWeb(t, func(dir string) {
			for _, task := range []string{"store", "page", "log"} {
				write(t, filepath.Join(dir, webTest(task)), "echo x >> "+shell(ran)+"\ngit config core.autocrlf true\n"+proofOf(task))
			}
		}))
		wantError(t, err, "git settings changed")
		if got := read(t, ran); got != "x\n" || !errors.Is(err, gate.ErrEnvironment) {
			t.Errorf("ran %q", got)
		}
	})
	t.Run("setup fails", func(t *testing.T) {
		t.Parallel()
		root := planRepo(t, `{"agent":"claude","setup":"test ! -e tests/log_test.sh || { echo broke; exit 3; }"}`)
		_, _, out, err := planWith(t, root, "", false, asks(), draftsWeb(t))
		if !errors.Is(err, gate.ErrEnvironment) {
			t.Error(err)
		}
		wantAll(t, out, "  | broke\n")
		kept(t, err)
	})
}

// All that is wrong is told at once.
func TestPlan_LargeBadDraft(t *testing.T) {
	t.Parallel()
	add := func(tasks map[string]string) func(dir string) {
		return func(dir string) {
			for task, lines := range tasks {
				addWebTask(t, dir, task, lines)
			}
		}
	}
	shows := func(task, body string) func(dir string) {
		return func(dir string) { write(t, filepath.Join(dir, webTest(task)), body) }
	}
	for name, c := range map[string]struct {
		bad  []func(dir string)
		say  step // draft.json, or nil
		why  []string
		runs int // checks that are run
	}{
		"overlap, circle, one passes": {[]func(string){
			add(map[string]string{"one": "depends_on:\n  - two\n", "two": "depends_on:\n  - one\n", "log": ""}),
			edit(t, webTask("log"), "  - log/\n", "  - log/\n  - store/a\n"),
			shows("log", "echo fine\n"), shows("store", "echo boom\x1b; exit 7\n"),
			func(dir string) { write(t, filepath.Join(dir, ".draoi/config.json"), "{}") },
		}, nil, []string{
			`tasks "log" and "store" could run at the same time, and both own ["store/a"]`, "one waits for two, two waits for one",
			`task log: baseline: expected "sh tests/log_test.sh" to fail with "log is missing" in its output, but it already passes before any work`,
			`task store: baseline: `, "different reason (exit code 7)", "not yours to change, so put them back: .draoi/config.json",
			"it lacks task one; it lacks task two", "The output of the check of task log:\n  |   | fine\n", "The output of the check of task store:\n  |   | boom\\x1b\n",
		}, 5},
		"a task file is broken": {[]func(string){edit(t, webTask("page"), "owns:", "owns"), shows("log", "echo fine\n"),
			func(dir string) { os.Remove(filepath.Join(dir, webTest("store"))) }}, nil,
			[]string{webTask("page") + `: cannot read line "owns"`, `proof file "tests/store_test.sh" does not exist`, "task log: baseline: "}, 1},
		"baseline and review": {[]func(string){edit(t, webTask("log"), "expect_failure: log is missing", "baseline: pass"), edit(t, webDir+"/GOAL.md", "check:", "review: off\ncheck:")}, nil,
			[]string{`Task log says "baseline: pass"`, `"review: off"`, "task log: baseline: "}, 3},
		"a file that is not listed": {[]func(string){shows("log", "sh tests/help.sh\n"), func(dir string) { write(t, filepath.Join(dir, "tests/help.sh"), proofOf("log")) }}, nil,
			[]string{"task log: baseline: ", "did not see these files", "tests/help.sh"}, 3},
		"proof is ignored": {[]func(string){func(dir string) { write(t, filepath.Join(dir, "tests/a.tmp"), "x") }, edit(t, webTask("log"), "proof:\n", "proof:\n  - tests/a.tmp\n")}, nil,
			[]string{"tests/a.tmp", ".gitignore"}, 0},
		"split": {nil, sayLarge("large", `"page: x","log: x","log: y","web: x","Store, and more"`),
			[]string{"it lacks task store", "log is there twice", "there is no task web", `does not begin with the name of a task and a colon: Store, and more`}, 3},
		"split in the wrong order": {nil, sayLarge("large", `"page: x","log: x","store: x"`), []string{"page waits for store, so it comes after it."}, 3},
		"says small":               {nil, sayLarge("small", ""), []string{"draft.json says that the goal is small, but " + webDir + "/tasks has 3 tasks: log, page, store.", "Delete all but one of these folders, and take them out of `depends_on`, or say that the size is large."}, 3},
		"one task": {[]func(string){func(dir string) {
			os.RemoveAll(filepath.Join(dir, webDir, "tasks/page"))
			os.RemoveAll(filepath.Join(dir, webDir, "tasks/log"))
		}}, sayLarge("large", `"store: x"`), []string{"A large goal has 2 to 8 tasks, and " + webDir + "/tasks has only one. Why the planner wants several:\n  | Two parts.\n  | It would be split into:\n  | store: x\n"}, 1},
		"nine tasks": {[]func(string){add(map[string]string{"t4": "", "t5": "", "t6": "", "t7": "", "t8": "", "t9": ""})}, nil,
			[]string{"at least 9 tasks, and a plan can have at most 8. Why the planner wants several:\n  | Two parts.\n  | It would be split into:\n  | store: Keep sessions."}, 0},
		"a renamed task left its folder": {[]func(string){add(map[string]string{"old": ""})}, nil,
			[]string{"it lacks task old. Name each task there, or delete its folder if it is left from an earlier draft, and take it out of `depends_on`."}, 4},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := planRepo(t, claudeOnly)
			commit(t, root, map[string]string{".gitignore": "*.tmp\n"})
			bad := func(ctx context.Context, r agent.Request) (agent.Result, error) {
				res, err := draftsWeb(t, c.bad...)(ctx, r)
				if c.say != nil {
					return c.say(ctx, r)
				}
				return res, err
			}
			p, _, out, err := planWith(t, root, "", false, asks(), bad, draftsWeb(t, func(dir string) { os.Remove(filepath.Join(dir, ".draoi/config.json")) }), says())
			if err != nil || len(p.prompts) != 4 {
				t.Fatalf("%v after %d starts", err, len(p.prompts))
			}
			_, told, _ := strings.Cut(p.prompts[2], "\n## An earlier try\n")
			wantAll(t, told, c.why...)
			wantAll(t, out, "This draft does not count")
			if n := strings.Count(out, "\nBaseline of task ") - 3; n != c.runs {
				t.Errorf("%d checks of the bad draft ran, want %d", n, c.runs)
			}
			if strings.Contains(out+told, "\x1b") {
				t.Error("an escape is passed on")
			}
			if n := strings.Count(out, "  | fine\n"); n > 1 {
				t.Errorf("the person sees an output %d times", n)
			}
		})
	}
}

func TestPlan_LargeMisses(t *testing.T) {
	t.Parallel()
	root := planRepo(t, claudeOnly)
	p, _, out, err := planWith(t, root, "", false, asks(), draftsWeb(t), says("store: It never ends."), draftsWeb(t),
		says("store: Two at once.\x1b[2J", "`log`: Lost.", "store: Too old.", "It looks wrong.", "shop: No such task."))
	if err != nil {
		t.Fatal(err)
	}
	inOrder(t, p.prompts[2], "one for each task", "\n## Task log\n", "\n## Task store\n  | Make store.\n", "\n## Task page\n", "\n## Tasks that are done before task page\n- store\n", "Begin each bug with the name of the task")
	lacks(t, p.prompts[2], "may change risky files")
	wantAll(t, p.prompts[3], "\n## What your tests miss\n", "  | store: It never ends.\n")
	wantAll(t, out, "would still miss", `  | store: Two at once.\x1b[2J`, "  | shop: No such task.\n")
	shown := approveWeb(t, root)
	// Whatever names no task may be about all of them, so it is with the last one.
	const said = ":\nWhen this goal was planned, the review agent said that its tests would miss these bugs:\n-\n"
	inOrder(t, shown, "\nTask log"+said+"  | Lost.\n", "\nTask page"+said+"  | It looks wrong.\n-\n  | shop: No such task.\n", "\nTask store"+said+`  | Two at once.\x1b[2J`+"\n-\n  | Too old.\n", "[y/N]")
}

func TestPlan_Size(t *testing.T) {
	t.Parallel()
	large, small := PlanRequest{Issue: "the issue", Large: true}, PlanRequest{Issue: "the issue", Small: true}
	const several, one = "The person asked for several tasks", "The person asked for one task"
	t.Run("large, then as asked", func(t *testing.T) {
		t.Parallel()
		p, _, out, err := planFor(t, planRepo(t, claudeOnly), "", large, asks(), drafts(), draftsWeb(t), says())
		if err != nil {
			t.Fatal(err)
		}
		wantAll(t, p.prompts[1], several+", so the size has to be `large`")
		lacks(t, p.prompts[1], one)
		wantAll(t, p.prompts[2], "  | "+several+", and this is a small goal. Why the planner wants one:\n  | One file changes.\n")
		wantAll(t, out, "Size: large\n")
	})
	t.Run("small, then as asked", func(t *testing.T) {
		t.Parallel()
		p, _, out, err := planFor(t, planRepo(t, claudeOnly), "", small, asks(), draftsWeb(t), drafts())
		if err != nil {
			t.Fatal(err)
		}
		wantAll(t, p.prompts[1], one+", so the size has to be `small`")
		lacks(t, p.prompts[1], several, "\n## A large goal\n")
		wantAll(t, p.prompts[2], "  | "+one+", and this is a large goal. Why the planner wants several:\n  | Two parts.\n  | It would be split into:\n  | store: Keep sessions.\\x1b[2J\n  | page: Show them.\n")
		wantAll(t, out, "Size: small\n")
		// Nothing of the refused draft is of use, so nothing of it runs.
		lacks(t, out, "\nTasks:\n", "\nBaseline of task ")
	})
	// The planner works on in the folder that has its earlier draft.
	t.Run("small, with folders of a large draft", func(t *testing.T) {
		t.Parallel()
		oneLeft := func(ctx context.Context, r agent.Request) (agent.Result, error) {
			os.RemoveAll(filepath.Join(r.Dir, webDir, "tasks/page"))
			os.RemoveAll(filepath.Join(r.Dir, webDir, "tasks/log"))
			return sayLarge("small", "")(ctx, r)
		}
		p, _, out, err := planFor(t, planRepo(t, claudeOnly), "", small, asks(), draftsWeb(t), sayLarge("small", ""), oneLeft)
		if err != nil {
			t.Fatal(err)
		}
		_, told, _ := strings.Cut(p.prompts[3], "\n## An earlier try\n")
		wantAll(t, told, "  | "+one+", but "+webDir+"/tasks has 3 tasks: log, page, store. Delete all but one of these folders, and take them out of `depends_on`.\n")
		lacks(t, told, "this is a large goal", "Two parts.")
		lacks(t, out, "\nBaseline of task ")
	})
	t.Run("small, under another goal name", func(t *testing.T) {
		t.Parallel()
		root := planRepo(t, claudeOnly)
		_, _, out, err := planFor(t, root, "", small, asks(), draftsWeb(t), drafts())
		if err != nil {
			t.Fatal(err)
		}
		wantAll(t, out, "they were left out: "+webDir+"/GOAL.md, ")
		if _, err := os.Stat(filepath.Join(root, webDir)); err == nil {
			t.Error("the earlier goal is written")
		}
	})
	t.Run("large, under another goal name", func(t *testing.T) {
		t.Parallel()
		root := planRepo(t, claudeOnly)
		_, _, out, err := planFor(t, root, "", large, asks(), drafts(), draftsWeb(t), says())
		if err != nil {
			t.Fatal(err)
		}
		wantAll(t, out, "they were left out: "+draftDir+"/GOAL.md, ")
		if _, err := os.Stat(filepath.Join(root, draftDir)); err == nil {
			t.Error("the earlier goal is written")
		}
	})
	for name, c := range map[string]struct {
		req   PlanRequest
		draft step
		want  []string
	}{
		"never large": {large, drafts(), []string{several, "  | One file changes.\n"}},
		"never small": {small, draftsWeb(t), []string{one, "  | Two parts.\n", "  | log: Note them.\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, _, out, err := planFor(t, planRepo(t, claudeOnly), "", c.req, asks(), c.draft, c.draft, c.draft)
			if !errors.Is(err, ErrNotPlanned) || errors.Is(err, gate.ErrEnvironment) {
				t.Error(err)
			}
			wantAll(t, out, c.want...)
			kept(t, err)
		})
	}
}

// Whatever ends the copying, no goal is there that looks complete and is not.
func TestPlan_LargeHalfWritten(t *testing.T) {
	t.Parallel()
	t.Run("a write fails", func(t *testing.T) {
		t.Parallel()
		skipRoot(t)
		root := planRepo(t, claudeOnly)
		commit(t, root, map[string]string{webTest("log"): "old", "zlast/keep": "x"})
		if err := os.Chmod(filepath.Join(root, "zlast"), 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(filepath.Join(root, "zlast"), 0o755) })
		draft := draftsWeb(t, func(dir string) { write(t, filepath.Join(dir, "zlast/new_test.sh"), "x") }, edit(t, webTask("page"), "proof:\n", "proof:\n  - zlast/new_test.sh\n"))
		_, _, _, err := planWith(t, root, "", false, asks(), draft, says("log: one"), draft, says("log: two", "store: three"))
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatal(err)
		}
		if left := git(t, root, "status", "--porcelain", "-uall"); left != "?? .draoi/config.json" {
			t.Errorf("left: %s", left)
		}
		if _, err := os.Stat(filepath.Join(root, ".draoi/goals")); err == nil {
			t.Error("a folder is left")
		}
		kept(t, err)
	})
	t.Run("a file is in the way", func(t *testing.T) {
		t.Parallel()
		root := planRepo(t, claudeOnly)
		write(t, filepath.Join(root, webTest("store")), "mine")
		write(t, filepath.Join(root, webTest("log")), "mine")
		_, _, _, err := planWith(t, root, "", false, asks(), draftsWeb(t), says())
		wantError(t, err, "not committed: "+webTest("log")+", "+webTest("store"))
	})
	// The old tests are committed, so that only the order of the files keeps a goal from loading.
	for name, c := range map[string]struct {
		goal  string
		steps []step
		tests map[string]string
	}{
		"large": {"web", []step{asks(), draftsWeb(t), says("log: one"), draftsWeb(t), says("log: two")}, map[string]string{webTest("store"): "old", webTest("page"): "old", webTest("log"): "old"}},
		"small": {"login-session", []step{asks(), drafts()}, map[string]string{draftTest: "old"}},
	} {
		t.Run("killed, "+name, func(t *testing.T) {
			t.Parallel()
			root := planRepo(t, claudeOnly)
			commit(t, root, c.tests)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var loads []bool // after each file
			l := standard()
			l.step = func() {
				cancel() // Ctrl-C from the first file on: it is all or nothing
				_, _, err := contract.Load(root, c.goal)
				loads = append(loads, err == nil)
			}
			err := planWithin(ctx, l, root, PlanRequest{Issue: "x"}, contract.Personal{}, use(&planAgent{steps: c.steps}), &console{Reader: strings.NewReader("y\n")}, &strings.Builder{})
			if err != nil {
				t.Fatal(err)
			}
			if len(loads) < 3 || slices.Index(loads, true) != len(loads)-1 {
				t.Errorf("the goal loads after: %v", loads)
			}
			for path := range c.tests {
				if got := read(t, filepath.Join(root, path)); got == "old" {
					t.Errorf("%s is not written", path)
				}
			}
		})
	}
}

func TestSplitLine(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]string{
		"a-1: do it": "a-1|do it", "`a`: do: it": "a|do: it", "**a**: x": "a|x", "a:x": "a|x",
		"a": "|a", "a:": "|a:", "do it: now": "|do it: now", "A: x": "|A: x", ": x": "|: x", "": "|",
	} {
		id, text := splitLine(line)
		if got := fmt.Sprintf("%s|%s", id, text); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}
