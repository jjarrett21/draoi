package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
)

// mergeCommands are the commands that s gives under its "Next:" line.
func mergeCommands(t *testing.T, s string) string {
	t.Helper()
	_, next, _ := strings.Cut(s, "Next: ")
	var commands []string
	for _, line := range strings.Split(next, "\n")[1:] {
		if !strings.HasPrefix(line, "  ") {
			break
		}
		commands = append(commands, line)
	}
	if len(commands) == 0 {
		t.Fatalf("no commands:\n%s", s)
	}
	return strings.Join(commands, "\n")
}

// follow types commands at the top of root, and requires the branch to be merged
// and nothing to be left over.
func follow(t *testing.T, root, goalBranch, commands string) {
	t.Helper()
	cmd := exec.Command("sh", "-xc", commands)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatalf("the last step failed: %v", err)
	}
	git(t, root, "merge-base", "--is-ancestor", goalBranch, "main")
	if left := git(t, root, "status", "--porcelain", "--untracked-files=all"); left != "" {
		t.Errorf("left over:\n%s", left)
	}
}

func TestMerge_AsTheReportSays(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(t *testing.T, root string){
		"nothing committed": func(*testing.T, string) {},
		"contract and proof committed": func(t *testing.T, root string) {
			git(t, root, "add", "-A")
			git(t, root, "commit", "-qm", "the goal")
		},
		"an older contract committed": func(t *testing.T, root string) {
			git(t, root, "add", "-A")
			git(t, root, "commit", "-qm", "the goal")
			write(t, filepath.Join(root, taskPath), task("Make the file, please."))
		},
		"a proof file that the shell would split": func(t *testing.T, root string) {
			write(t, filepath.Join(root, "it's $HOME.txt"), "x")
			write(t, filepath.Join(root, taskPath), strings.Replace(task("Make the file."), "owns:", "  - it's $HOME.txt\nowns:", 1))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(good)+`,`+quote("echo x > src/x")+`]}`)
			prepare(t, root)
			mustApprove(t, root)
			mustRun(t, root, Accepted, 1)
			commands := mergeCommands(t, report(t, root))
			if s := mergeCommands(t, status(t, root)); s != commands {
				t.Errorf("status says\n%s\nand the report\n%s", s, commands)
			}
			follow(t, root, "draoi/g", commands)

			// The same goal again, on the branch that is merged now.
			write(t, filepath.Join(root, "proof_test.sh"), "test -f src/x || { echo not yet; exit 1; }\n")
			mustApprove(t, root)
			mustRun(t, root, Accepted, 1)
			follow(t, root, "draoi/g", mergeCommands(t, report(t, root)))
			git(t, root, "cat-file", "-e", "main:src/x")
		})
	}
}

// Neither work that is staged already nor another goal's draft goes in with the
// goal's files, and both are still there afterwards.
func TestMerge_LeavesOtherWorkAlone(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	mustRun(t, root, Accepted, 1)
	const draft = ".draoi/goals/other/GOAL.md"
	write(t, filepath.Join(root, draft), "a draft\n")
	write(t, filepath.Join(root, "staged.txt"), "mine\n")
	write(t, filepath.Join(root, "base.txt"), "edited\n")
	git(t, root, "add", "staged.txt", "base.txt")
	base := git(t, root, "rev-parse", "HEAD")

	next := report(t, root)
	wantAll(t, next, "commit or stash any other work that is staged")
	commands := mergeCommands(t, next)
	add, merge := commands[:strings.LastIndex(commands, "\n")], commands[strings.LastIndex(commands, "\n"):]
	typed := func(command string) (string, error) {
		cmd := exec.Command("sh", "-xc", command)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		return string(out), err
	}
	kept := func() {
		t.Helper()
		if read(t, filepath.Join(root, draft)) != "a draft\n" || read(t, filepath.Join(root, "staged.txt")) != "mine\n" || read(t, filepath.Join(root, "base.txt")) != "edited\n" {
			t.Error("the other work is lost")
		}
	}
	if _, err := typed(add); err != nil {
		t.Fatal(err)
	}
	if got := git(t, root, "status", "--porcelain", "--untracked-files=all"); got != "M  base.txt\nA  staged.txt\n?? "+draft {
		t.Errorf("status:\n%s", got)
	}
	if got := git(t, root, "diff", "--name-only", base, "HEAD"); strings.Contains(got, "staged.txt") || strings.Contains(got, "base.txt") || strings.Contains(got, "other") {
		t.Errorf("committed:\n%s", got)
	}
	if out, err := typed(merge); err == nil {
		t.Errorf("git merged with staged work, so the text is wrong:\n%s", out)
	}
	kept()
	git(t, root, "stash", "-q")
	if _, err := typed(merge); err != nil {
		t.Fatal(err)
	}
	git(t, root, "stash", "pop", "-q")
	git(t, root, "cat-file", "-e", "main:src/done")
	kept()
}

// DOGMA.md is optional, and git refuses to add a name that is not there.
func TestMerge_WithDogma(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, ".draoi/DOGMA.md"), "rules\n")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":[`+quote(good)+`]}`)
	mustApprove(t, root)
	mustRun(t, root, Accepted, 1)
	follow(t, root, "draoi/g", mergeCommands(t, report(t, root)))
}

// The demo project, from a new repo to a merged result, with the commands that
// the docs give for it.
func TestMerge_AsTheDocsSay(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("../../demo"); os.IsNotExist(err) {
		t.Skip("only the Go code is here")
	}
	root := t.TempDir()
	if out, err := exec.Command("cp", "-R", "../../demo/project/.", root).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "user.name", "T")
	git(t, root, "config", "user.email", "t@example.com")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "A tiny project")
	var out strings.Builder
	if err := Approve(context.Background(), root, "add", contract.Personal{}, strings.NewReader("y\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if outcome, err := Run(context.Background(), root, "add", noPersonal, agent.New, &out); err != nil || outcome != Accepted {
		t.Fatalf("%q, %v\n%s", outcome, err, out.String())
	}
	b, err := os.ReadFile(filepath.Join(root, ".draoi/goals/add/REPORT.md"))
	if err != nil {
		t.Fatal(err)
	}
	commands := strings.ReplaceAll(mergeCommands(t, string(b)), "\n  ", "\n")[2:]
	if !strings.Contains(read(t, "../../docs/how-it-works.md"), "\n```\n"+commands+"\n```\n") {
		t.Errorf("docs/how-it-works.md does not give\n%s", commands)
	}
	follow(t, root, "draoi/add", commands)
	if got, err := exec.Command("sh", filepath.Join(root, "add.sh"), "10", "7").Output(); err != nil || string(got) != "17\n" {
		t.Errorf("the merged add.sh says %q, %v", got, err)
	}
}
