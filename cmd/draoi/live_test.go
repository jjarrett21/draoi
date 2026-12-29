package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/store"
)

// These two have a real agent build and another one review, through the binary. They
// use the person's logins and spend their money, so they run only if DRAOI_LIVE=1.
func TestLive_ClaudeBuildsCodexReviews(t *testing.T) { live(t, "claude", "codex") }
func TestLive_CodexBuildsClaudeReviews(t *testing.T) { live(t, "codex", "claude") }

func live(t *testing.T, build, review string) {
	if os.Getenv("DRAOI_LIVE") != "1" {
		t.Skip("spends money: set DRAOI_LIVE=1 to run it")
	}
	twoAgents(t, build, review, "HOME="+realHome, "PATH="+realPath)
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
