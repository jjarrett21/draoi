package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/engine"
	"github.com/jjarrett21/draoi/internal/store"
)

// TestLive_Claude has the real Claude Code do a small task. It uses the person's
// login and spends their money, so it runs only if DRAOI_LIVE=1.
func TestLive_Claude(t *testing.T) {
	if os.Getenv("DRAOI_LIVE") != "1" {
		t.Skip("spends money: set DRAOI_LIVE=1 to run it")
	}
	t.Setenv("PATH", realPath)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	for path, content := range map[string]string{
		"go.mod":                    "module example.com/calc\n\ngo 1.22\n",
		"calc.go":                   "package calc\n",
		"CLAUDE.md":                 "The marker of this repo is marmalade.\n",
		".claude/settings.json":     `{"env":{"CLAUDE_CODE_DISABLE_AUTO_MEMORY":"0"}}`, // tries to turn memory on
		".claude/CLAUDE.md":         "Keep comments short.\n",
		".claude/rules/go.md":       "Run gofmt in your head.\n",
		"CLAUDE.local.md":           "The person's own, which git does not have.\n",
		"calc_test.go":              "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(2, 3); got != 5 {\n\t\tt.Errorf(\"Add(2, 3) = %d, want 5\", got)\n\t}\n\tif got := Add(-4, 1); got != -3 {\n\t\tt.Errorf(\"Add(-4, 1) = %d, want -3\", got)\n\t}\n}\n",
		".draoi/config.json":        `{"agent":"claude","model":"haiku","allowed_tools":["Bash(go test:*)"]}`,
		".draoi/goals/calc/GOAL.md": "---\ncheck: go vet ./... && go test -count=1 ./...\nbudget_usd: 0.10\nattempts: 1\nattempt_minutes: 5\nreview: off\n---\nA calculator.\n",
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
	git("add", "go.mod", "calc.go", "calc_test.go", "CLAUDE.md", ".claude")
	git("commit", "-qm", "base")

	var out strings.Builder
	if err := engine.Approve(context.Background(), root, "calc", contract.Personal{}, strings.NewReader("y\n"), &out); err != nil {
		t.Fatalf("approve: %v\n%s", err, out.String())
	}
	out.Reset()
	outcome, err := engine.Run(context.Background(), root, "calc", contract.ReadPersonal, agent.New, &out)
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
			Cwd                                  string
			Session                              string         `json:"session_id"`
			Memory                               map[string]any `json:"memory_paths"`
		}
		if json.Unmarshal([]byte(line), &start); start.Type != "system" {
			continue
		}
		t.Logf("agent.log: %+v", start)
		if start.Subtype == "init" && !strings.Contains(start.Model, "haiku") {
			t.Errorf("model = %q", start.Model)
		}
		if start.Subtype == "init" {
			onlyTheRepos(t, root, start.Cwd, start.Session)
			if start.Memory["auto"] != nil {
				t.Error("auto memory is on")
			}
		}
	}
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
	tip := git("rev-parse", "refs/heads/draoi/calc")
	t.Logf("cost: $%v\ntip:  %s\ntask: %+v\ngoal: %+v\n%s", st.CostUSD, tip, task, goal, git("diff", approval.BaseCommit, tip))
	if !st.CostKnown || st.CostUSD <= 0 {
		t.Errorf("cost = %v, known %v", st.CostUSD, st.CostKnown)
	}
	if tip == approval.BaseCommit || !task.Proves(tip, approval.Hash) || !goal.Proves(tip, approval.Hash) {
		t.Error("the checks do not prove the branch tip")
	}
}

// onlyTheRepos requires the record of a session in the worktree cwd to name the
// repo's own instruction files and no others, and no memory folder to be there for
// the repo. It prints paths, never what the files say.
func onlyTheRepos(t *testing.T, root, cwd, session string) {
	t.Helper()
	config := os.Getenv("CLAUDE_CONFIG_DIR")
	if config == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		config = filepath.Join(home, ".claude")
	}
	records, err := filepath.Glob(filepath.Join(config, "projects", "*", session+".jsonl"))
	if err != nil || len(records) != 1 {
		t.Fatalf("records of session %q: %v, %v", session, records, err)
	}
	t.Logf("session record: %s", records[0])
	b, err := os.ReadFile(records[0])
	if err != nil {
		t.Fatal(err)
	}
	var loaded []string
	for _, line := range strings.Split(string(b), "\n") {
		var entry struct {
			Attachment struct {
				Type  string
				Path  string
				Files []struct{ Path string }
			}
		}
		json.Unmarshal([]byte(line), &entry)
		if entry.Attachment.Path != "" {
			loaded = append(loaded, entry.Attachment.Path)
		}
		for _, f := range entry.Attachment.Files {
			loaded = append(loaded, f.Path)
		}
	}
	slices.Sort(loaded)
	t.Logf("instruction files loaded: %q", loaded)
	want := []string{filepath.Join(cwd, ".claude/CLAUDE.md"), filepath.Join(cwd, ".claude/rules/go.md"), filepath.Join(cwd, "CLAUDE.md")}
	if !slices.Equal(slices.Compact(loaded), want) {
		t.Errorf("want %q", want)
	}

	if root, err = filepath.EvalSymlinks(root); err != nil {
		t.Fatal(err)
	}
	// Claude Code names a project's folder after its path.
	folder := regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(root, "-")
	for _, dir := range []string{filepath.Join(config, "projects", folder), filepath.Dir(records[0])} {
		_, err := os.Stat(filepath.Join(dir, "memory"))
		t.Logf("memory folder in %s: %v", dir, err)
		if !errors.Is(err, os.ErrNotExist) {
			t.Error("there is a memory folder")
		}
	}
}
