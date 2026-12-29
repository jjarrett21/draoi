package contract

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	configPath = ".draoi/config.json"
	goalPath   = ".draoi/goals/g/GOAL.md"
	taskPath   = ".draoi/goals/g/tasks/t/TASK.md"

	goodConfig = `{"agent":"claude"}`
	goodGoal   = "---\ncheck: go test ./...\n---\nShip login.\n"
	goodTask   = `---
check: go test ./login/...
expect_failure: undefined: Login
proof:
  - login/login_test.go
owns:
  - login/
reads:
  - docs/auth.md
---
Add a Login function that ...
`
)

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func repo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write(t, root, configPath, goodConfig)
	write(t, root, goalPath, goodGoal)
	write(t, root, taskPath, goodTask)
	write(t, root, "login/login_test.go", "package login\n")
	return root
}

func TestLoad_ReadsTaskAndDefaults(t *testing.T) {
	g, c, err := Load(repo(t), "g")
	if err != nil {
		t.Fatal(err)
	}
	want := Goal{
		ID: "g", Check: "go test ./...", Body: "Ship login.",
		Attempts: 3, AttemptTimeout: 30 * time.Minute, CheckTimeout: 10 * time.Minute, GoalTimeout: 180 * time.Minute,
		Tasks: []Task{{
			ID: "t", Check: "go test ./login/...", ExpectFailure: "undefined: Login", Baseline: "fail",
			Body:  "Add a Login function that ...",
			Proof: []string{"login/login_test.go"}, Owns: []string{"login/"}, Reads: []string{"docs/auth.md"},
		}},
	}
	if !reflect.DeepEqual(g, want) {
		t.Errorf("goal = %+v\nwant   %+v", g, want)
	}
	if c.Agent != "claude" {
		t.Errorf("agent = %q", c.Agent)
	}
}

func TestLoad_ReadsAllSettings(t *testing.T) {
	root := repo(t)
	write(t, root, configPath, `{"agent":"fake","model":"m","allowed_tools":["Read"],"setup":"make","env":["HOME"],"protected":["ci/"],"fake_script":["true"]}`)
	write(t, root, goalPath, "---\r\ncheck: sh -c 'echo a: b'\r\n\r\nproof:\r\n- login/login_test.go\r\nattempts: 5\r\nattempt_minutes: 1\r\ncheck_minutes: 2\r\ngoal_minutes: 4\r\nbudget_usd: 1.5\r\n---\r\n")
	write(t, root, taskPath, "---\ncheck: true\nbaseline: pass\nno_proof_reason: docs only\nowns:\n- docs/\ndepends_on:\n---\nWrite the docs.\n")
	g, c, err := Load(root, "g")
	if err != nil {
		t.Fatal(err)
	}
	if g.Check != "sh -c 'echo a: b'" || g.Attempts != 5 || g.AttemptTimeout != time.Minute ||
		g.CheckTimeout != 2*time.Minute || g.GoalTimeout != 4*time.Minute || g.BudgetUSD != 1.5 {
		t.Errorf("goal = %+v", g)
	}
	if tk := g.Tasks[0]; tk.Baseline != "pass" || tk.NoProofReason != "docs only" {
		t.Errorf("task = %+v", tk)
	}
	want := Config{Agent: "fake", Model: "m", Setup: "make", AllowedTools: []string{"Read"}, Env: []string{"HOME"}, Protected: []string{"ci/"}, FakeScript: []string{"true"}}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("config = %+v", c)
	}
}

func TestLoad_Rejects(t *testing.T) {
	// edit replaces old with new in the file, failing if old is not there.
	edit := func(rel, old, new string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			b, err := os.ReadFile(filepath.Join(root, rel))
			if err != nil || !strings.Contains(string(b), old) {
				t.Fatalf("cannot edit %q in %s: %v", old, rel, err)
			}
			write(t, root, rel, strings.Replace(string(b), old, new, 1))
		}
	}
	put := func(rel, body string) func(*testing.T, string) {
		return func(t *testing.T, root string) { write(t, root, rel, body) }
	}
	goalKey := func(line string) func(*testing.T, string) {
		return edit(goalPath, "---\n", "---\n"+line+"\n")
	}
	symlink := func(target, rel string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			p := filepath.Join(root, rel)
			if err := os.RemoveAll(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
		}
	}
	outside := t.TempDir()
	write(t, outside, "login_test.go", "package login\n")

	tests := []struct {
		name string
		mod  func(*testing.T, string)
		want string
	}{
		{"missing check", edit(taskPath, "check: go test ./login/...\n", ""), `"check"`},
		{"missing goal check", edit(goalPath, "check: go test ./...\n", ""), `"check"`},
		{"unknown task key", edit(taskPath, "check:", "chekc:"), "unknown key"},
		{"unknown goal key", goalKey("owns:"), "unknown key"},
		{"unknown config key", put(configPath, `{"agent":"claude","modle":"x"}`), "unknown key"},
		{"config key case", put(configPath, `{"Agent":"claude"}`), "unknown key"},
		{"bad json", put(configPath, `{"agent":"claude"} x`), "config.json"},
		{"bad agent", put(configPath, `{"agent":"other"}`), `"agent"`},
		{"fake without script", put(configPath, `{"agent":"fake"}`), "fake_script"},
		{"no proof and no reason", edit(taskPath, "proof:\n  - login/login_test.go\n", ""), `"no_proof_reason"`},
		{"no owns", edit(taskPath, "owns:\n  - login/\n", ""), `"owns"`},
		{"no expect_failure", edit(taskPath, "expect_failure: undefined: Login\n", ""), `"expect_failure"`},
		{"bad baseline", edit(taskPath, "owns:", "baseline: maybe\nowns:"), `"baseline"`},
		{"depends_on", edit(taskPath, "owns:", "depends_on:\n- x\nowns:"), "not supported yet"},
		{"owns parent", edit(taskPath, "- login/\n", "- ../x\n"), "inside the repo"},
		{"owns absolute", edit(taskPath, "- login/\n", "- /x\n"), "inside the repo"},
		{"owns dot prefix", edit(taskPath, "- login/\n", "- ./login/\n"), "inside the repo"},
		{"reads parent", edit(taskPath, "docs/auth.md", "docs/../../x"), "inside the repo"},
		{"proof parent", edit(taskPath, "- login/login_test.go", "- ../x"), "inside the repo"},
		{"protected absolute", put(configPath, `{"agent":"claude","protected":["/x"]}`), "inside the repo"},
		{"proof missing", edit(taskPath, "- login/login_test.go", "- login/nope_test.go"), "does not exist"},
		{"goal proof missing", goalKey("proof:\n- nope"), "does not exist"},
		{"proof is folder", edit(taskPath, "- login/login_test.go", "- login"), "regular file"},
		{"proof is symlink", symlink(filepath.Join(outside, "login_test.go"), "login/login_test.go"), "regular file"},
		{"proof under symlink", symlink(outside, "login"), "symlink"},
		{"proof wrong file case", edit(taskPath, "- login/login_test.go", "- login/Login_test.go"), "does not exist"},
		{"proof wrong folder case", edit(taskPath, "- login/login_test.go", "- Login/login_test.go"), "does not exist"},
		{"goal proof wrong case", goalKey("proof:\n- LOGIN/login_test.go"), "does not exist"},
		{"owns folder case", edit(taskPath, "- login/\n", "- Login/\n"), "different case"},
		{"owns new file in wrong-case folder", edit(taskPath, "- login/\n", "- Login/new.go\n"), "different case"},
		{"reads case", func(t *testing.T, root string) { write(t, root, "Docs/auth.md", "x") }, "different case"},
		{"protected case", put(configPath, `{"agent":"claude","protected":["login/LOGIN_test.go"]}`), "different case"},
		{"protected folder without slash", put(configPath, `{"agent":"claude","protected":["login"]}`), "end with /"},
		{"owns folder without slash", edit(taskPath, "- login/\n", "- login\n"), "end with /"},
		{"reads folder without slash", edit(taskPath, "docs/auth.md", "login"), "end with /"},
		{"protected file with slash", put(configPath, `{"agent":"claude","protected":[".draoi/config.json/"]}`), "is not a folder"},
		{"owns file with slash", edit(taskPath, "- login/\n", "- login/login_test.go/\n"), "is not a folder"},
		{"reads symlink with slash", func(t *testing.T, root string) {
			symlink("login", "link")(t, root)
			edit(taskPath, "docs/auth.md", "link/")(t, root)
		}, "is not a folder"},
		{"proof glob", edit(taskPath, "- login/login_test.go", "- login/*_test.go"), "globs are not supported"},
		{"owns glob", edit(taskPath, "- login/\n", "- login/**\n"), "globs are not supported"},
		{"reads glob", edit(taskPath, "docs/auth.md", "docs/?.md"), "globs are not supported"},
		{"protected glob", put(configPath, `{"agent":"claude","protected":["*.yml"]}`), "globs are not supported"},
		{"empty env name", put(configPath, `{"agent":"claude","env":["HOME",""]}`), `"env" entry 2`},
		{"env name with digit first", put(configPath, `{"agent":"claude","env":["1A"]}`), `"env"`},
		{"model is a flag", put(configPath, `{"agent":"claude","model":"--dangerously-skip-permissions"}`), `"model"`},
		{"model is blank", put(configPath, `{"agent":"claude","model":" "}`), `"model"`},
		{"empty model", put(configPath, `{"agent":"claude","model":""}`), `"model"`},
		{"tool is a flag", put(configPath, `{"agent":"claude","allowed_tools":["Read","--permission-mode"]}`), `"allowed_tools" entry 2`},
		{"tool is a flag after a space", put(configPath, `{"agent":"claude","allowed_tools":[" -p"]}`), `"allowed_tools" entry 1`},
		{"empty tool", put(configPath, `{"agent":"claude","allowed_tools":[""]}`), `"allowed_tools" entry 1`},
		{"no instructions", edit(taskPath, "Add a Login function that ...\n", " \n\n"), "no instructions"},
		{"protected leading space", put(configPath, `{"agent":"claude","protected":[" ci/"]}`), "inside the repo"},
		{"protected trailing space", put(configPath, `{"agent":"claude","protected":["ci/ "]}`), "inside the repo"},
		{"protected quoted", put(configPath, `{"agent":"claude","protected":["'ci/'"]}`), "inside the repo"},
		{"owns quoted", edit(taskPath, "- login/\n", "- \"login/\"\n"), "inside the repo"},
		{"owns its proof", edit(taskPath, "- login/\n", "- login/login_test.go\n"), "cannot own its proof"},
		{"two tasks", put(".draoi/goals/g/tasks/u/TASK.md", goodTask), "not supported yet"},
		{"no tasks", func(t *testing.T, root string) { os.RemoveAll(filepath.Join(root, ".draoi/goals/g/tasks")) }, "no tasks"},
		{"task name", put(".draoi/goals/g/tasks/Bad_Name/TASK.md", goodTask), "task name"},
		{"no frontmatter", put(taskPath, "check: x\n"), "frontmatter"},
		{"unclosed frontmatter", put(taskPath, "---\ncheck: x\n"), "frontmatter"},
		{"stray line", goalKey("nonsense"), "nonsense"},
		{"item without key", goalKey("- x"), `"- x"`},
		{"duplicate key", goalKey("check: true"), "more than once"},
		{"list for scalar", goalKey("attempts:\n- 1"), "single value"},
		{"scalar for list", edit(taskPath, "owns:\n  - login/\n", "owns: login/\n"), "list"},
		{"zero attempts", goalKey("attempts: 0"), `"attempts"`},
		{"negative minutes", goalKey("check_minutes: -1"), `"check_minutes"`},
		{"overflow minutes", goalKey("goal_minutes: 999999999999"), `"goal_minutes"`},
		{"wrapping minutes", goalKey("goal_minutes: -307445734"), `"goal_minutes"`},
		{"word attempts", goalKey("attempts: many"), `"attempts"`},
		{"empty limit", goalKey("attempt_minutes:"), `"attempt_minutes"`},
		{"negative budget", goalKey("budget_usd: -1"), `"budget_usd"`},
		{"nan budget", goalKey("budget_usd: NaN"), `"budget_usd"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := repo(t)
			tc.mod(t, root)
			_, _, err := Load(root, "g")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLoad_ReviewOff(t *testing.T) {
	for line, off := range map[string]bool{"": false, "review: on\n": false, "review: off\n": true} {
		root := repo(t)
		write(t, root, goalPath, "---\n"+line+"check: go test ./...\n---\nShip login.\n")
		if g, _, err := Load(root, "g"); err != nil || g.ReviewOff != off {
			t.Errorf("%q: ReviewOff = %v, %v", line, g.ReviewOff, err)
		}
	}
	for name, tc := range map[string]struct{ file, body, want string }{
		"other value":   {goalPath, "---\nreview: maybe\ncheck: true\n---\n", `"review"`},
		"no value":      {goalPath, "---\nreview:\ncheck: true\n---\n", `"review"`},
		"in the task":   {taskPath, strings.Replace(goodTask, "owns:", "review: off\nowns:", 1), `unknown key "review"`},
		"in the config": {configPath, `{"agent":"claude","review":"off"}`, `unknown key "review"`},
	} {
		root := repo(t)
		write(t, root, tc.file, tc.body)
		if _, _, err := Load(root, "g"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want it to contain %q", name, err, tc.want)
		}
	}
}

func TestLoad_DoesNotPrintBadEnvEntry(t *testing.T) {
	root := repo(t)
	write(t, root, configPath, `{"agent":"claude","env":["API_KEY=sk-secret"]}`)
	_, _, err := Load(root, "g")
	if err == nil || !strings.Contains(err.Error(), `"env" entry 1`) {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(err.Error(), "sk-secret") || strings.Contains(err.Error(), "API_KEY") {
		t.Errorf("error prints the entry: %v", err)
	}
}

func TestLoad_AllowsBracketsAndEnvNames(t *testing.T) {
	root := repo(t)
	write(t, root, configPath, `{"agent":"claude","env":["_a1","HOME"],"protected":["app/[id].tsx"]}`)
	write(t, root, "app/[id].tsx", "x")
	if _, _, err := Load(root, "g"); err != nil {
		t.Error(err)
	}
}

// A worktree checkout may convert line endings; approval must still match.
func TestHash_SameInWorktreeWithAutocrlf(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	root, g := hashRepo(t)
	write(t, root, ".draoi/DOGMA.md", "Be careful.\n")
	tree := filepath.Join(t.TempDir(), "tree")
	git := func(args ...string) {
		t.Helper()
		args = append([]string{"-C", root, "-c", "core.hooksPath=" + os.DevNull, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "core.autocrlf", "true")
	git("add", "-A")
	git("commit", "-q", "-m", "c")
	git("worktree", "add", "-q", "--detach", tree)

	b, err := os.ReadFile(filepath.Join(tree, "goal_test.sh"))
	if err != nil || !strings.Contains(string(b), "\r\n") {
		t.Fatalf("worktree did not convert line endings: %q %v", b, err)
	}
	if mustHash(t, tree, g) != mustHash(t, root, g) {
		t.Error("hash differs between checkout and worktree")
	}
}

func TestLoad_AllowsPathsThatDoNotExistYet(t *testing.T) {
	root := repo(t)
	write(t, root, configPath, `{"agent":"claude","protected":["ci/","login/login_test.go/x"]}`)
	write(t, root, taskPath, strings.Replace(goodTask, "- login/\n", "- login/new.go\n  - new/dir/\n", 1))
	if _, _, err := Load(root, "g"); err != nil {
		t.Error(err)
	}
}

func TestLoad_RejectsGoalName(t *testing.T) {
	root := repo(t)
	for _, id := range []string{"", "A", "a_b", "../g", "g/h", "g\n"} {
		if _, _, err := Load(root, id); err == nil || !strings.Contains(err.Error(), "goal name") {
			t.Errorf("Load(%q) error = %v", id, err)
		}
	}
}

func TestLoad_ReportsEveryProblem(t *testing.T) {
	root := repo(t)
	write(t, root, configPath, `{"agent":"x"}`)
	write(t, root, goalPath, "---\n---\n")
	write(t, root, taskPath, "---\n---\n")
	_, _, err := Load(root, "g")
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{`"agent"`, "GOAL.md", `"owns"`, `"expect_failure"`, `"no_proof_reason"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestCovers(t *testing.T) {
	tests := []struct {
		pattern, path string
		want          bool
	}{
		{"login/", "login/a.go", true},
		{"login/", "login/x/a.go", true},
		{"login/", "login2/a.go", false},
		{"login/", "login", true},
		{"login/", "log", false},
		{"login/x/", "login", false},
		{"a.go", "a.go", true},
		{"a.go", "a.gox", false},
		{"a.go", "x/a.go", false},
		{"login", "login/a.go", false},
	}
	for _, tc := range tests {
		if got := Covers([]string{"other", tc.pattern}, tc.path); got != tc.want {
			t.Errorf("Covers(%q, %q) = %v", tc.pattern, tc.path, got)
		}
	}
}

func TestProofFiles(t *testing.T) {
	g := Goal{Proof: []string{"z", "a"}, Tasks: []Task{{Proof: []string{"m", "a"}}}}
	if got := g.ProofFiles(); !reflect.DeepEqual(got, []string{"a", "m", "z"}) {
		t.Errorf("ProofFiles = %v", got)
	}
}

func hashRepo(t *testing.T) (string, Goal) {
	t.Helper()
	root := repo(t)
	write(t, root, goalPath, "---\ncheck: true\nproof:\n- goal_test.sh\n---\n")
	write(t, root, "goal_test.sh", "true\n")
	g, _, err := Load(root, "g")
	if err != nil {
		t.Fatal(err)
	}
	return root, g
}

func mustHash(t *testing.T, root string, g Goal) string {
	t.Helper()
	h, err := Hash(root, g)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 64 {
		t.Fatalf("hash %q is not sha256 hex", h)
	}
	return h
}

func TestHash_ChangesWithEveryInput(t *testing.T) {
	root, g := hashRepo(t)
	last := mustHash(t, root, g)
	if again := mustHash(t, root, g); again != last {
		t.Fatal("hash is not stable")
	}
	// DOGMA.md is last: it does not exist until written.
	for _, rel := range []string{configPath, goalPath, taskPath, "login/login_test.go", "goal_test.sh", ".draoi/DOGMA.md"} {
		write(t, root, rel, "changed "+rel)
		h := mustHash(t, root, g)
		if h == last {
			t.Errorf("editing %s did not change the hash", rel)
		}
		last = h
	}
	write(t, root, "login/other.go", "package login\n")
	if mustHash(t, root, g) != last {
		t.Error("an unrelated file changed the hash")
	}
}

func TestHash_MovingBytesBetweenFilesChangesIt(t *testing.T) {
	root, g := hashRepo(t)
	write(t, root, "goal_test.sh", "ab")
	write(t, root, "login/login_test.go", "c")
	before := mustHash(t, root, g)
	write(t, root, "goal_test.sh", "a")
	write(t, root, "login/login_test.go", "bc")
	if mustHash(t, root, g) == before {
		t.Error("hash unchanged")
	}
}

// A worktree the agent has touched is hashed without being validated.
func TestHash_RefusesMissingOrSymlinkedInput(t *testing.T) {
	root, g := hashRepo(t)
	p := filepath.Join(root, "goal_test.sh")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if _, err := Hash(root, g); err == nil {
		t.Error("missing proof file hashed")
	}
	write(t, root, "copy.sh", "true\n")
	if err := os.Symlink("copy.sh", p); err != nil {
		t.Fatal(err)
	}
	if _, err := Hash(root, g); err == nil {
		t.Error("symlinked proof file hashed")
	}
}

func TestLoad_PipeForTheTasksFolder(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".draoi", "goals", "g")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "tasks"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := Load(root, "g")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("loaded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Load is blocked")
	}
}

func TestLoad_DemoProject(t *testing.T) {
	const demo = "../../demo/project"
	if _, err := os.Stat("../../demo"); os.IsNotExist(err) {
		t.Skip("only the Go code is here")
	}
	if g, c, err := Load(demo, "add"); err != nil || len(g.Tasks) != 1 || c.Agents["builder"].Use != "fake" || c.Agents["reviewer"].Use != "fake" {
		t.Errorf("goal %+v, config %+v, %v", g, c, err)
	}
}

func TestLoad_Requirements(t *testing.T) {
	const covers, two = "covers:\n  - R1\n  - R2\n", "requirements:\n  - R1: The session survives a refresh: always\n  - R2: Sign out works\n"
	for name, tc := range map[string]struct{ requirements, covers, want string }{
		"valid":              {two, covers, ""},
		"none at all":        {"", "", ""},
		"uncovered":          {two, "covers:\n  - R1\n", `no task covers requirement "R2"`},
		"nothing covered":    {two, "", `no task covers requirement "R1"`},
		"unknown id":         {two, covers + "  - R3\n", `"R3"`},
		"duplicate":          {two + "  - R1: Again\n", covers, "more than once"},
		"zero":               {two + "  - R0: No\n", covers, `"R0: No"`},
		"leading zero":       {two + "  - R01: No\n", covers, `"R01: No"`},
		"other letter":       {two + "  - X1: No\n", covers, `"X1: No"`},
		"no text":            {two + "  - R3:\n", covers + "  - R3\n", `"R3: "`},
		"no colon":           {two + "  - R3 no\n", covers, `"R3 no"`},
		"covers without any": {"", covers, `GOAL.md has no "requirements"`},
	} {
		root := repo(t)
		write(t, root, goalPath, strings.Replace(goodGoal, "---\n", "---\n"+tc.requirements, 1))
		write(t, root, taskPath, strings.Replace(goodTask, "---\n", "---\n"+tc.covers, 1))
		g, _, err := Load(root, "g")
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: error = %v, want it to contain %q", name, err, tc.want)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var want []Requirement
		var ids []string
		if tc.requirements != "" {
			want = []Requirement{{"R1", "The session survives a refresh: always"}, {"R2", "Sign out works"}}
			ids = []string{"R1", "R2"}
		}
		if !reflect.DeepEqual(g.Requirements, want) || !reflect.DeepEqual(g.Tasks[0].Covers, ids) {
			t.Errorf("%s: requirements %+v, covers %v", name, g.Requirements, g.Tasks[0].Covers)
		}
	}
}

func TestLoad_DefaultCheck(t *testing.T) {
	const without = "---\n---\nShip login.\n"
	for name, tc := range map[string]struct{ config, goal, want, err string }{
		"goal wins":       {`{"agent":"claude","check":"make all"}`, goodGoal, "go test ./...", ""},
		"config fills in": {`{"agent":"claude","check":"make all"}`, without, "make all", ""},
		"neither":         {goodConfig, without, "", `missing "check"`},
		"empty in goal":   {`{"agent":"claude","check":"make all"}`, "---\ncheck:\n---\n", "", `missing "check"`},
		"blank in config": {`{"agent":"claude","check":" "}`, goodGoal, "", `"check" must not be empty`},
		"wrong type":      {`{"agent":"claude","check":1}`, goodGoal, "", `"check" must be a command`},
	} {
		root := repo(t)
		write(t, root, configPath, tc.config)
		write(t, root, goalPath, tc.goal)
		g, _, err := Load(root, "g")
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error = %v, want it to contain %q", name, err, tc.err)
			}
		} else if err != nil || g.Check != tc.want {
			t.Errorf("%s: check %q, %v; want %q", name, g.Check, err, tc.want)
		}
	}
}

func TestIsRisky(t *testing.T) {
	for _, tc := range []struct {
		risky, owned string
		want         bool
	}{
		{"src/auth/", "src/", true},
		{"src/", "src/auth/", true},
		{"src/", "src/auth/login.go", true},
		{"src/auth/login.go", "src/", true},
		{"src/pay.go", "src/pay.go", true},
		{"src/pay.go", "src/pay.gox", false},
		{"src/auth/", "src/auth2/", false},
		{"src/auth/", "src/auth.go", false},
	} {
		c, task := Config{Risky: []string{"other/", tc.risky}}, Task{Owns: []string{"docs/", tc.owned}}
		if got := c.IsRisky(task); got != tc.want {
			t.Errorf("risky %q, owned %q: %v", tc.risky, tc.owned, got)
		}
	}
	if (Config{}).IsRisky(Task{Owns: []string{"src/"}}) {
		t.Error("risky without any risky path")
	}
}

func TestLoad_RiskyNeedsProof(t *testing.T) {
	const listed = "proof:\n  - login/login_test.go\n"
	for name, tc := range map[string]struct{ risky, proof, want string }{
		"proof":             {"login/", listed, ""},
		"reason":            {"login/", "no_proof_reason: docs only\n", `"no_proof_reason" is not enough`},
		"proof and reason":  {"login/", listed + "no_proof_reason: docs only\n", `"no_proof_reason" is not enough`},
		"reason, not risky": {"pay/", "no_proof_reason: docs only\n", ""},
		"glob":              {"*.go", listed, "globs are not supported"},
		"folder without /":  {"login", listed, "end with /"},
	} {
		root := repo(t)
		write(t, root, configPath, `{"agent":"claude","risky":["`+tc.risky+`"]}`)
		write(t, root, taskPath, strings.Replace(goodTask, listed, tc.proof, 1))
		if _, _, err := Load(root, "g"); tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: error = %v, want %q", name, err, tc.want)
		}
	}
}

func TestLoad_Artifacts(t *testing.T) {
	for name, tc := range map[string]struct{ artifacts, want string }{
		"files":     {"  - shots/a.png\n  - b.png\n", ""},
		"20 files":  {strings.Repeat("  - b.png\n", 20), ""},
		"21 files":  {strings.Repeat("  - b.png\n", 21), "at most 20"},
		"folder":    {"  - shots/\n", "must be a file"},
		"outside":   {"  - ../a.png\n", "inside the repo"},
		"with glob": {"  - shots/*.png\n", "globs are not supported"},
	} {
		root := repo(t)
		write(t, root, taskPath, strings.Replace(goodTask, "---\n", "---\nartifacts:\n"+tc.artifacts, 1))
		g, _, err := Load(root, "g")
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: error = %v, want %q", name, err, tc.want)
			}
		} else if err != nil || len(g.Tasks[0].Artifacts) != strings.Count(tc.artifacts, "\n") {
			t.Errorf("%s: %+v, %v", name, g.Tasks, err)
		}
	}
}

func TestPersonal_RefusesRiskyAndCheck(t *testing.T) {
	for key, value := range map[string]string{"risky": `["src/"]`, "check": `"make"`} {
		if _, err := personalOf(t, `{"agent":"claude","`+key+`":`+value+`}`); err == nil || !strings.Contains(err.Error(), `"`+key+`" cannot be set here`) {
			t.Errorf("%s: %v", key, err)
		}
	}
}
