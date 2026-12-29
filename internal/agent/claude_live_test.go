package agent_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/engine"
	"github.com/jjarrett21/draoi/internal/store"
)

// TestLive_Claude has the real Claude Code do a small task. It uses the person's
// login and spends their money, so it runs only if DRAOI_LIVE=1.
func TestLive_Claude(t *testing.T) {
	if os.Getenv("DRAOI_LIVE") != "1" {
		t.Skip("spends money: set DRAOI_LIVE=1 to run it")
	}
	root := t.TempDir()
	for path, content := range map[string]string{
		"go.mod":                    "module example.com/calc\n\ngo 1.22\n",
		"calc.go":                   "package calc\n",
		"calc_test.go":              "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(2, 3); got != 5 {\n\t\tt.Errorf(\"Add(2, 3) = %d, want 5\", got)\n\t}\n\tif got := Add(-4, 1); got != -3 {\n\t\tt.Errorf(\"Add(-4, 1) = %d, want -3\", got)\n\t}\n}\n",
		".draoi/config.json":        `{"agent":"claude","model":"haiku","allowed_tools":["Bash(go test:*)"]}`,
		".draoi/goals/calc/GOAL.md": "---\ncheck: go vet ./... && go test -count=1 ./...\nbudget_usd: 0.50\nattempts: 2\nattempt_minutes: 5\n---\nA calculator.\n",
		".draoi/goals/calc/tasks/add/TASK.md": "---\ncheck: go test -count=1 ./...\nexpect_failure: undefined: Add\nproof:\n  - calc_test.go\nowns:\n  - calc.go\n---\n" +
			"Add a function Add(a, b int) int to calc.go that returns the sum of its arguments.\n",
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
	git("add", "go.mod", "calc.go", "calc_test.go")
	git("commit", "-qm", "base")

	var out strings.Builder
	if err := engine.Approve(context.Background(), root, "calc", strings.NewReader("y\n"), &out); err != nil {
		t.Fatalf("approve: %v\n%s", err, out.String())
	}
	out.Reset()
	outcome, err := engine.Run(context.Background(), root, "calc", agent.New, &out)
	t.Logf("run: %q, %v\n%s", outcome, err, out.String())

	dir := filepath.Join(root, ".draoi/goals/calc")
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Error(err)
		}
		return string(b)
	}
	t.Logf("REPORT.md:\n%s", read(filepath.Join(dir, "REPORT.md")))
	for _, line := range strings.Split(read(filepath.Join(dir, "tasks/add/attempts/1/agent.log")), "\n") {
		var start struct {
			Type, Subtype, Model, PermissionMode string
			Version                              string `json:"claude_code_version"`
			Servers                              []any  `json:"mcp_servers"`
			Plugins                              []any
		}
		if json.Unmarshal([]byte(line), &start); start.Type != "system" {
			continue
		}
		t.Logf("agent.log: %+v", start)
		if start.Subtype == "init" && !strings.Contains(start.Model, "haiku") {
			t.Errorf("model = %q", start.Model)
		}
	}
	if err != nil || outcome != engine.Accepted {
		t.Fatal("not accepted")
	}

	s := store.Open(root, "calc")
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
	tip := git("rev-parse", "refs/heads/draoi/calc")
	t.Logf("cost: $%v\ntip:  %s\ntask: %+v\ngoal: %+v\n%s", st.CostUSD, tip, task, goal, git("diff", approval.BaseCommit, tip))
	if !st.CostKnown || st.CostUSD <= 0 {
		t.Errorf("cost = %v, known %v", st.CostUSD, st.CostKnown)
	}
	if tip == approval.BaseCommit || !task.Proves(tip, approval.Hash) || !goal.Proves(tip, approval.Hash) {
		t.Error("the checks do not prove the branch tip")
	}
}
