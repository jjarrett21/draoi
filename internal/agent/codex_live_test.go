package agent_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/engine"
	"github.com/jjarrett21/draoi/internal/store"
)

// TestLive_Codex has the real Codex do a small task. It uses the person's login
// and counts as their usage, so it runs only if DRAOI_LIVE=1. The check is a shell
// script, because Codex's sandbox keeps Go from its build cache.
func TestLive_Codex(t *testing.T) {
	if os.Getenv("DRAOI_LIVE") != "1" {
		t.Skip("uses your Codex login: set DRAOI_LIVE=1 to run it")
	}
	t.Setenv("PATH", realPath)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	for path, content := range map[string]string{
		"add.sh":                    "# prints nothing yet\n",
		"add_test.sh":               "for c in '2 3 5' '-4 1 -3'; do\n\tset -- $c\n\tgot=$(sh add.sh \"$1\" \"$2\")\n\t[ \"$got\" = \"$3\" ] || { echo \"add $1 $2: got '$got', want $3\"; exit 1; }\ndone\n",
		".draoi/config.json":        `{"agent":"codex"}`,
		".draoi/goals/calc/GOAL.md": "---\ncheck: sh add_test.sh\nattempts: 2\nattempt_minutes: 5\nreview: off\n---\nA calculator.\n",
		".draoi/goals/calc/tasks/add/TASK.md": "---\ncheck: sh add_test.sh\nexpect_failure: want 5\nproof:\n  - add_test.sh\nowns:\n  - add.sh\n---\n" +
			"Make add.sh print the sum of its two arguments.\n",
	} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgSign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("add", "add.sh", "add_test.sh")
	git("commit", "-qm", "base")

	var out strings.Builder
	if err := engine.Approve(context.Background(), root, "calc", contract.Personal{}, strings.NewReader("y\n"), &out); err != nil {
		t.Fatalf("approve: %v\n%s", err, out.String())
	}
	out.Reset()
	outcome, err := engine.Run(context.Background(), root, "calc", contract.ReadPersonal, agent.New, &out)
	t.Logf("run: %q, %v\n%s", outcome, err, out.String())
	log, readErr := os.ReadFile(filepath.Join(root, ".draoi/goals/calc/tasks/add/attempts/1/agent.log"))
	t.Logf("agent.log: %v\n%s", readErr, log)
	if err != nil || outcome != engine.Accepted {
		t.Fatal("not accepted")
	}

	s, err := store.Open(root, filepath.Join(root, ".git"), "calc")
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.LoadTask("add")
	if err != nil {
		t.Fatal(err)
	}
	approval, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.LoadEvidence("add", st.Attempt)
	if err != nil {
		t.Fatal(err)
	}
	goal, err := s.LoadGoalEvidence()
	if err != nil {
		t.Fatal(err)
	}
	if st.CostKnown || st.CostUSD != 0 {
		t.Errorf("cost = %v, known %v", st.CostUSD, st.CostKnown)
	}
	tip := git("rev-parse", "refs/heads/draoi/calc")
	if tip == approval.BaseCommit || !task.Proves(tip, approval.Hash) || !goal.Proves(tip, approval.Hash) {
		t.Error("the checks do not prove the branch tip")
	}
}
