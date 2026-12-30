package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/store"
)

// These have real agents build, review and plan, through the binary. They use the
// person's logins and spend their money, so they run only if DRAOI_LIVE=1.
func TestLive_ClaudeBuildsCodexReviews(t *testing.T) { live(t, "claude", "codex") }
func TestLive_CodexBuildsClaudeReviews(t *testing.T) { live(t, "codex", "claude") }

func TestLive_ClaudePlansAndBuilds(t *testing.T) {
	fromIssue(t, total, "claude", true, onlyLive(t)...)
}
func TestLive_CodexPlans(t *testing.T) { fromIssue(t, total, "codex", false, onlyLive(t)...) }

func TestLive_ClaudePlansAndBuildsSeveralTasks(t *testing.T) {
	fromIssue(t, invoice, "claude", true, onlyLive(t)...)
}

func live(t *testing.T, build, review string) { twoAgents(t, build, review, onlyLive(t)...) }

// onlyLive returns the environment that a real agent needs.
func onlyLive(t *testing.T) []string {
	t.Helper()
	if os.Getenv("DRAOI_LIVE") != "1" {
		t.Skip("spends money: set DRAOI_LIVE=1 to run it")
	}
	return []string{"HOME=" + realHome, "PATH=" + realPath}
}

// The same goals with programs that stand in for the agents.
func TestTwoAgents_StandIns(t *testing.T) {
	t.Parallel()
	const bug = `{"severity": "blocking", "kind": "crash", "file": "add.sh", "situation": "made up"}`
	for _, c := range []struct {
		build, review, findings string
		code                    int
	}{
		{"claude", "codex", "", 0},
		{"codex", "claude", "", 0},
		{"claude", "codex", bug, 1},
	} {
		t.Run(fmt.Sprintf("%s builds, exit %d", c.build, c.code), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for program, last := range map[string]string{
				"claude": `{"type":"result","subtype":"success","total_cost_usd":0.01}`,
				"codex":  `{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}`,
			} {
				script := "#!/bin/sh\ncase $(cat) in\n*.draoi-review/findings.json*) echo '{\"findings\": [" + c.findings + "]}' > .draoi-review/findings.json ;;\n" +
					"*) echo 'echo $(($1 + $2))' > add.sh ;;\nesac\necho '" + last + "'\n"
				// Written by a child: see TestFailure11_KilledAndResumed.
				if out, err := exec.Command("sh", "-c", `printf %s "$1" > "$0" && chmod 755 "$0"`, filepath.Join(dir, program), script).CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			}
			if code := twoAgents(t, c.build, c.review, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH")); code != c.code {
				t.Errorf("exit %d, want %d", code, c.code)
			}
		})
	}
}

// twoAgents runs a tiny goal that build builds and review reviews, and requires what
// Draoi promises whatever the two make of it. It returns the exit code of the run.
func twoAgents(t *testing.T, build, review string, env ...string) int {
	t.Helper()
	root := t.TempDir()
	for path, content := range map[string]string{
		"add.sh":      "# prints nothing yet\n",
		"add_test.sh": "for c in '2 3 5' '-4 1 -3'; do\n\tset -- $c\n\tgot=$(sh add.sh \"$1\" \"$2\")\n\t[ \"$got\" = \"$3\" ] || { echo \"add $1 $2: got '$got', want $3\"; exit 1; }\ndone\n",
		".draoi/config.json": `{"agents": {"claude": {"use": "claude", "model": "haiku", "allowed_tools": ["Bash(sh add.sh:*)", "Bash(sh add_test.sh)"]}, "codex": {"use": "codex"}}, ` +
			`"roles": {"build": "` + build + `", "review": "` + review + `"}}`,
		// One attempt, and one more for the takeover. Only Claude Code reports what it costs.
		".draoi/goals/g/GOAL.md": "---\ncheck: sh add_test.sh\nattempts: 1\nattempt_minutes: 4\ncheck_minutes: 1\ngoal_minutes: 10\nbudget_usd: 0.20\n---\nA script that adds two numbers.\n",
		".draoi/goals/g/tasks/t/TASK.md": "---\ncheck: sh add_test.sh\nexpect_failure: want 5\nproof:\n  - add_test.sh\nowns:\n  - add.sh\n---\n" +
			"Make add.sh print the sum of its two arguments. Both are always given, and are whole numbers from -1000 to 1000 without leading zeros or a plus sign. No other input has to work.\n",
	} {
		write(t, filepath.Join(root, path), content)
	}
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "user.name", "T")
	git(t, root, "config", "user.email", "t@example.com")
	git(t, root, "add", "add.sh", "add_test.sh")
	git(t, root, "commit", "-qm", "base")

	command := func(args ...string) *exec.Cmd {
		cmd := exec.Command(bin, args...)
		cmd.Dir, cmd.Env = root, append(os.Environ(), env...)
		return cmd
	}
	if out, err := yes(t, command("approve", "g")); err != nil {
		t.Fatalf("approve: %v\n%s", err, out)
	}
	run := command(run1...)
	out, _ := run.CombinedOutput()
	code := run.ProcessState.ExitCode()
	t.Logf("draoi run g: exit %d\n%s", code, out)
	t.Logf("REPORT.md:\n%s", readFile(t, opened(root).ReportPath()))

	s, st := opened(root), state(t, root)
	logs, err := filepath.Glob(filepath.Join(root, ".draoi/goals/g/tasks/t/attempts/*/*.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range logs {
		log := string(readFile(t, path))
		if code > 1 { // the folder is gone afterwards
			t.Logf("%s ends with:\n%s", path, log[max(0, len(log)-4000):])
		}
		for _, line := range strings.Split(log, "\n") {
			if strings.HasPrefix(line, `{"type":"turn.completed"`) {
				t.Logf("Codex, %s: %s", filepath.Base(path), line)
			}
		}
	}
	t.Logf("Claude Code: $%.4f", st.CostUSD)

	approval, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	rs, err := s.LoadReviews("t")
	if err != nil {
		t.Fatal(err)
	}
	tip := git(t, root, "rev-parse", "refs/heads/draoi/g")
	finished, blocking := 0, 0
	var last store.Review
	for _, rv := range rs.List {
		if !rv.Done {
			continue
		}
		last = rv
		finished++
		for _, f := range rv.Findings {
			if f.Blocking() {
				blocking++
			}
		}
		if ev, err := s.LoadEvidence("t", rv.Attempt); err != nil || ev.Kind != "task" || !ev.Proves(rv.Commit, approval.Hash) || rv.By != review {
			t.Errorf("a review by %q of work that did not pass its check: %+v, %v", rv.By, ev, err)
		}
	}
	switch code {
	case 0:
		task, err := s.LoadEvidence("t", st.Attempt)
		if err != nil || task.Kind != "task" || !task.Proves(tip, approval.Hash) {
			t.Errorf("the task check does not prove the branch: %+v, %v", task, err)
		}
		goal, err := s.LoadGoalEvidence()
		if err != nil || goal.Kind != "goal" || !goal.Proves(tip, approval.Hash) {
			t.Errorf("the goal check does not prove the branch: %+v, %v", goal, err)
		}
		if finished == 0 || last.Commit != tip || last.ContractHash != approval.Hash {
			t.Errorf("no review of the accepted commit %s: %+v", tip, rs)
		}
		for _, f := range last.Findings {
			if f.Blocking() {
				t.Errorf("accepted with a blocking finding: %+v", f)
			}
		}
		if st.Status != store.Accepted || tip == approval.BaseCommit {
			t.Errorf("state %+v, branch at %s", st, tip)
		}
		t.Log("Accepted, after a review.")
	case 1:
		if st.Status != store.Blocked || tip != approval.BaseCommit {
			t.Errorf("state %+v, branch at %s, not at %s", st, tip, approval.BaseCommit)
		}
		if blocking == 0 {
			t.Error("The builder's work never got through a review, so this shows nothing about one. That can be the agent's doing: see the report above.")
		} else {
			t.Logf("Blocked, with %d blocking findings: Draoi did what it should. Whether the reviewer is right is for you to read in the report above.", blocking)
		}
	default:
		if tip != approval.BaseCommit {
			t.Errorf("the branch moved to %s", tip)
		}
		t.Errorf("Exit %d: an agent could not do its work, or a limit was reached. The report above says which.", code)
	}
	return code
}

// tiny is an issue for a tiny repo, and what has to be true once it is solved.
type tiny struct {
	text   string
	large  bool
	files  map[string]string // of the repo, besides the config
	check  string            // of the repo
	tools  string            // allowed_tools for Claude Code
	limits string            // for GOAL.md, as a person might add them, so that a run cannot cost much
	most   float64           // dollars for the run, or, if large, for the plan and the run together
	prints map[string]string // by the arguments of sh
}

var total = tiny{
	text: `The total is wrong for an order of more than one unit: "sh total.sh 250 3" prints 250.`,
	files: map[string]string{
		"total.sh":      "# Prints what $2 units cost, at $1 cents each.\necho $(($1))\n",
		"total_test.sh": "got=$(sh total.sh 250 1)\n[ \"$got\" = 250 ] || { echo \"total 250 1: got '$got', want 250\"; exit 1; }\n",
	},
	check:  "sh total_test.sh",
	tools:  `"Bash(sh total.sh:*)", "Bash(sh total_test.sh)"`,
	limits: "attempts: 2\nattempt_minutes: 4\ngoal_minutes: 10\n",
	most:   0.50,
	prints: map[string]string{"total.sh 250 3": "750"},
}

// Two changes that have nothing to do with each other, and one that needs both.
var invoice = tiny{
	text: `Three things about our scripts. All amounts are whole cents. All arguments are always given, and are whole numbers from 1 to 1000.
1. "sh total.sh PRICE UNITS" ignores the units: "sh total.sh 250 3" prints 250, and has to print 750. Test it in total_test.sh.
2. "sh shipping.sh UNITS" always prints 500. From 10 units on shipping is free, so it has to print 0 then. Test it in shipping_test.sh.
3. A new script is missing: "sh invoice.sh PRICE UNITS" has to print one number, the total plus the shipping. It has to call total.sh and shipping.sh for them, so it can only be right once both are. Test it in invoice_test.sh.`,
	large: true,
	files: map[string]string{
		"total.sh":    "# Prints what $2 units cost, at $1 cents each.\necho $(($1))\n",
		"shipping.sh": "# Prints what it costs to ship $1 units, in cents.\necho 500\n",
		"all_test.sh": "for f in *_test.sh; do\n\t[ \"$f\" = all_test.sh ] || sh \"$f\" || exit 1\ndone\n",
	},
	check: "sh all_test.sh",
	tools: `"Bash(sh total.sh:*)", "Bash(sh shipping.sh:*)", "Bash(sh invoice.sh:*)", ` +
		`"Bash(sh total_test.sh)", "Bash(sh shipping_test.sh)", "Bash(sh invoice_test.sh)", "Bash(sh all_test.sh)"`,
	limits: "attempts: 2\nattempt_minutes: 4\ncheck_minutes: 1\ngoal_minutes: 15\nparallel: 2\n",
	most:   1,
	prints: map[string]string{
		"total.sh 250 3": "750", "shipping.sh 9": "500", "shipping.sh 10": "0",
		"invoice.sh 250 3": "1250", "invoice.sh 100 10": "1000",
	},
}

// The same with a program that stands in for the agent.
func TestFromIssue_StandIns(t *testing.T) {
	t.Parallel()
	script := `#!/bin/sh
case $(cat) in
*'"goal": '*)
	mkdir -p .draoi/goals/units/tasks/units
	printf -- '---\nrequirements:\n  - R1: all units count\n---\nThe goal.\n' > .draoi/goals/units/GOAL.md
	printf -- '---\ncheck: sh units_test.sh\nexpect_failure: want 750\ncovers:\n  - R1\nproof:\n  - units_test.sh\nowns:\n  - total.sh\n---\nCount all units.\n' > .draoi/goals/units/tasks/units/TASK.md
	echo '[ "$(sh total.sh 250 3)" = 750 ] || { echo want 750; exit 1; }' > units_test.sh
	echo '{"goal":"units","size":"small","why":"One line.","split":[]}' > .draoi-plan/draft.json ;;
*.draoi-plan/questions.json*) echo '{"questions":["Which currency?"]}' > .draoi-plan/questions.json ;;
*.draoi-review/findings.json*) echo '{"findings": []}' > .draoi-review/findings.json ;;
*) echo 'echo $(($1 * $2))' > total.sh ;;
esac
echo '{"type":"result","subtype":"success","total_cost_usd":0.01}'
echo '{"type":"turn.completed"}'
`
	env := standIn(t, script)
	fromIssue(t, total, "claude", true, env)
	fromIssue(t, total, "codex", false, env)
}

func TestFromIssue_SeveralTasksStandIn(t *testing.T) {
	t.Parallel()
	fromIssue(t, invoice, "claude", true, standIn(t, `#!/bin/sh
goal=.draoi/goals/invoice
task() { # name, arguments, what it has to print, what to do, more lines
	mkdir -p $goal/tasks/$1
	printf -- "---\ncheck: sh $1_test.sh\nexpect_failure: want $3\nproof:\n  - $1_test.sh\nowns:\n  - $1.sh\n$5---\n$4\n" > $goal/tasks/$1/TASK.md
	echo "[ \"\$(sh $1.sh $2)\" = $3 ] || { echo want $3; exit 1; }" > $1_test.sh
}
case $(cat) in
*'"goal": '*)
	task total '250 3' 750 'Count all units.'
	task shipping 10 0 'Make it free from 10 units on.'
	task invoice '250 3' 1250 'Add the two up.' 'depends_on:\n  - total\n  - shipping\n'
	printf -- '---\nparallel: 3\n---\nThe goal.\n' > $goal/GOAL.md
	echo '{"goal":"invoice","size":"large","why":"Three scripts.","split":["total: count.","shipping: free.","invoice: both."]}' > .draoi-plan/draft.json ;;
*.draoi-plan/questions.json*) echo '{"questions":[]}' > .draoi-plan/questions.json ;;
*.draoi-plan/misses.json*) echo '{"misses":[]}' > .draoi-plan/misses.json ;;
*.draoi-review/findings.json*) echo '{"findings": []}' > .draoi-review/findings.json ;;
*'Count all units'*) echo 'echo $(($1 * $2))' > total.sh ;;
*'free from 10'*) echo '[ $1 -ge 10 ] && echo 0 || echo 500' > shipping.sh ;;
*'Add the two up'*) echo 'echo $(($(sh total.sh $1 $2) + $(sh shipping.sh $2)))' > invoice.sh ;;
esac
echo '{"type":"result","subtype":"success","total_cost_usd":0.01}'
`))
}

// standIn returns a PATH on which script is both agents.
func standIn(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	for _, program := range []string{"claude", "codex"} {
		// Written by a child: see TestFailure11_KilledAndResumed.
		if out, err := exec.Command("sh", "-c", `printf %s "$1" > "$0" && chmod 755 "$0"`, filepath.Join(dir, program), script).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	return "PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")
}

// fromIssue has agent plan is and approves the draft. If build, agent then does
// the work. It requires what has to be true of any good plan and work.
func fromIssue(t *testing.T, is tiny, agent string, build bool, env ...string) {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		env = append(env, name+"="+t.TempDir())
	}
	config := `{"agent": "codex", "check": "` + is.check + `"}`
	if agent == "claude" {
		config = `{"agent": "claude", "model": "haiku", "check": "` + is.check + `", "allowed_tools": [` + is.tools + `]}`
	}
	write(t, filepath.Join(root, ".draoi/config.json"), config)
	for path, content := range is.files {
		write(t, filepath.Join(root, path), content)
	}
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "user.name", "T")
	git(t, root, "config", "user.email", "t@example.com")
	git(t, root, "add", ".")
	git(t, root, "commit", "-qm", "base")
	history := func() string { return git(t, root, "for-each-ref") + git(t, root, "ls-files", "-s") }
	before := history()

	// A yes to what runs, and an answer to each of at most five questions.
	typed := "y\n" + strings.Repeat("You decide, keep it as small as possible\n", 5)
	args := []string{is.text}
	if is.large {
		args = []string{"--large", is.text}
	}
	code, _, out := plannedWith(t, env, root, "", typed, args...)
	if code != 0 {
		t.Fatalf("draoi plan: exit %d", code)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Cost of ") {
			t.Logf("%s: %s", agent, line)
		}
	}
	if history() != before {
		t.Error("plan changed a ref or the index")
	}
	goals, err := os.ReadDir(filepath.Join(root, ".draoi/goals"))
	if err != nil || len(goals) != 1 {
		t.Fatalf("goals: %v, %v", goals, err)
	}
	id := goals[0].Name()
	g, _, err := contract.Load(root, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range strings.Split(git(t, root, "ls-files", "-z", "--modified", "--others"), "\x00") {
		if path != "" && !strings.HasPrefix(path, ".draoi/goals/"+id+"/") && !slices.Contains(g.ProofFiles(), path) {
			t.Errorf("plan changed %s", path)
		}
	}

	most := is.most
	if is.large {
		if len(g.Tasks) < 2 || !slices.ContainsFunc(g.Tasks, func(t contract.Task) bool { return len(t.DependsOn) > 0 }) {
			t.Errorf("not several tasks of which one waits for others: %+v", g.Tasks)
		}
		_, cost, _ := strings.Cut(out, "\nTotal cost: $") // not there if it says "at least"
		cost, _, _ = strings.Cut(cost, "\n")
		planned, err := strconv.ParseFloat(cost, 64)
		if most -= planned; err != nil || most < 0.25 {
			t.Fatalf("the plan cost %q, which leaves too little of $%.2f for a run", cost, is.most)
		}
	}
	goal := filepath.Join(root, ".draoi/goals", id, "GOAL.md")
	_, text, _ := strings.Cut(string(readFile(t, goal)), "---\n")
	text = regexp.MustCompile(`(?m)^parallel:.*\n`).ReplaceAllString(text, "") // the planner may set it
	write(t, goal, fmt.Sprintf("---\n%sbudget_usd: %.2f\n%s", is.limits, most, text))
	command := func(args ...string) *exec.Cmd {
		cmd := exec.Command(bin, args...)
		cmd.Dir, cmd.Env = root, append(os.Environ(), env...)
		return cmd
	}
	shown, err := yes(t, command("approve", id))
	t.Logf("draoi approve %s:\n%s", id, shown)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if !build {
		return
	}
	said, err := command("run", id).CombinedOutput()
	// Its last part is the cost.
	t.Logf("draoi run %s: %v\n%s\nREPORT.md:\n%s", id, err, said, readFile(t, filepath.Join(filepath.Dir(goal), "REPORT.md")))
	if err != nil {
		t.Fatalf("run: %v. If the goal is blocked, that can be the agent's doing: see the report above", err)
	}
	git(t, root, "checkout", "-qf", "draoi/"+id)
	checked, err := command("verify", id).CombinedOutput()
	if err != nil {
		t.Errorf("the branch does not pass: %v\n%s", err, checked)
	}
	for _, task := range g.Tasks {
		if passed := "check of task " + task.ID + ": passed\n"; g.Large() && !strings.Contains(string(checked), passed) {
			t.Errorf("no %q in:\n%s", passed, checked)
		}
	}
	for args, want := range is.prints {
		cmd := exec.Command("sh", strings.Fields(args)...)
		cmd.Dir = root
		if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("sh %s prints %q, %v; want %s", args, out, err, want)
		}
	}
}
