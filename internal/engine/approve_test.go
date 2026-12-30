package engine

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

const (
	goalBranch = "refs/heads/draoi/g"
	taskPath   = ".draoi/goals/g/tasks/t/TASK.md"
	goalPath   = ".draoi/goals/g/GOAL.md"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"--no-optional-locks"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func task(body string) string {
	return "---\ncheck: sh proof_test.sh\nexpect_failure: not yet\nproof:\n  - proof_test.sh\nowns:\n  - src/\n---\n" + body + "\n"
}

const proof = "test -f src/done || { echo not yet; exit 1; }\n"

// TestMain moves HOME, and so git's global config and the cache folder, to a
// temporary place once for every test, so that tests can run at once.
func TestMain(m *testing.M) {
	os.Exit(func() int {
		home, err := os.MkdirTemp("", "draoi-home-*")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(home)
		builtDir = home
		for name, value := range map[string]string{
			"HOME": home, "XDG_CACHE_HOME": filepath.Join(home, "cache"),
			"XDG_CONFIG_HOME": filepath.Join(home, "config"), "GIT_CONFIG_NOSYSTEM": "1",
			"XDG_STATE_HOME": filepath.Join(home, "state"),
		} {
			os.Setenv(name, value)
		}
		// approve and run look for the agent's program. No test starts a real one,
		// and none needs one installed.
		stub := filepath.Join(home, "bin")
		if err := os.Mkdir(stub, 0o755); err != nil {
			panic(err)
		}
		for _, program := range []string{"claude", "codex", "cursor-agent", "tool"} {
			if err := os.WriteFile(filepath.Join(stub, program), []byte("#!/bin/sh\necho \"a test started $0\" >&2\nexit 1\n"), 0o755); err != nil {
				panic(err)
			}
		}
		os.Setenv("PATH", stub+string(os.PathListSeparator)+os.Getenv("PATH"))
		// A run saves its state to the disk dozens of times, and the disk does that for one
		// test at a time: past 8 at once, each only waits longer.
		flag.Parse()
		asked := false
		flag.Visit(func(f *flag.Flag) { asked = asked || f.Name == "test.parallel" })
		if !asked && runtime.GOMAXPROCS(0) > 8 {
			flag.Set("test.parallel", "8")
		}
		return m.Run()
	}())
}

// opened is what Draoi has saved about goal "g" of the repo at root.
func opened(root string) *store.Store {
	s, err := store.Open(root, filepath.Join(root, ".git"), "g")
	if err != nil {
		panic(err)
	}
	return s
}

// newRepo makes a repo with an uncommitted goal "g". marker is a file outside
// the repo that setup creates.
func newRepo(t *testing.T) (root, marker string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	marker = filepath.Join(t.TempDir(), "setup-ran")
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "user.name", "T")
	git(t, root, "config", "user.email", "t@example.com")
	write(t, filepath.Join(root, "base.txt"), "base\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "base")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"setup":"touch `+marker+`"}`+"\n")
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\nreview: off\n---\nThe goal.\n")
	write(t, filepath.Join(root, taskPath), task("Make the file."))
	write(t, filepath.Join(root, "proof_test.sh"), proof)
	return root, marker
}

// hook runs fn when the question is printed, standing in for what happens
// while the person reads.
type hook struct {
	strings.Builder
	fn func()
}

func (h *hook) Write(p []byte) (int, error) {
	n, err := h.Builder.Write(p)
	if h.fn != nil && strings.Contains(h.String(), "[y/N]") {
		fn := h.fn
		h.fn = nil
		fn()
	}
	return n, err
}

func approve(root, answer string) (string, error) {
	out := &hook{}
	err := Approve(context.Background(), root, "g", contract.Personal{}, strings.NewReader(answer), out)
	return out.String(), err
}

func mustApprove(t *testing.T, root string) string {
	t.Helper()
	out, err := approve(root, "y\n")
	if err != nil {
		t.Fatalf("approve: %v\n%s", err, out)
	}
	return out
}

// snapshot describes everything of the user's that approval must not change:
// HEAD, index and files. The store's own lock and .gitignore are left out.
func snapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(git(t, root, "symbolic-ref", "HEAD") + "\n")
	if refs := git(t, root, "for-each-ref", "--format=%(refname) %(objectname)"); refs != "" {
		b.WriteString(refs + "\n")
	}
	b.WriteString(git(t, root, "ls-files", "-s") + "\n")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		switch {
		case d.Name() == ".git":
			return fs.SkipDir
		case rel == ".draoi/.gitignore" || d.Name() == "lock" || d.IsDir():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var content []byte
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			content = []byte(target)
		} else if content, err = os.ReadFile(path); err != nil {
			return err
		}
		b.WriteString(rel + " " + info.Mode().String() + " " + string(content) + "\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// unchanged fails if anything moved, was saved or was edited since before.
// Saved files are untracked, so checkout sees them.
func unchanged(t *testing.T, root, before string) {
	t.Helper()
	if after := snapshot(t, root); after != before {
		t.Errorf("checkout or refs changed\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func notRun(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); err == nil {
		t.Error("setup ran")
	}
}

func wantError(t *testing.T, err error, texts ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	for _, s := range texts {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q does not contain %q", err, s)
		}
	}
}

func TestApprove_NoRunsNothing(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	before := snapshot(t, root)
	for _, answer := range []string{"n\n", "\n", "", "y", "yes please\n", "ye\n"} {
		if _, err := approve(root, answer); !errors.Is(err, ErrDeclined) {
			t.Errorf("answer %q: err = %v, want ErrDeclined", answer, err)
		}
	}
	notRun(t, marker)
	unchanged(t, root, before)
}

func TestApprove_CommitsProofBeforeWork(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	write(t, filepath.Join(root, "base.txt"), "edited\n")
	write(t, filepath.Join(root, "staged.txt"), "staged\n")
	git(t, root, "add", "staged.txt")
	write(t, filepath.Join(root, "notes.txt"), "notes\n")
	if err := os.Chmod(filepath.Join(root, "proof_test.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	head, index := git(t, root, "rev-parse", "HEAD"), git(t, root, "ls-files", "-s")
	status := git(t, root, "status", "--porcelain", "--untracked-files=all")

	out, err := approve(root, "  YeS \n")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{
		"sh proof_test.sh", "touch " + marker, "goal check", "attempts 3", "Make the file.", "The goal.",
		"echo not yet; exit 1", `"agent":"fake"`, "base.txt", "staged.txt", "notes.txt", "Baseline output", "  | not yet",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	_, notIncluded, ok := strings.Cut(out, "will not be included")
	notIncluded, _, _ = strings.Cut(notIncluded, "[y/N]")
	if !ok || strings.Contains(notIncluded, "proof_test.sh") || !strings.Contains(notIncluded, "notes.txt") {
		t.Errorf("not-included list is wrong:\n%s", out)
	}
	if got := git(t, root, "show", goalBranch+":proof_test.sh"); got != strings.TrimSpace(proof) {
		t.Errorf("proof on the branch = %q", got)
	}
	if got := git(t, root, "ls-tree", goalBranch, "proof_test.sh"); !strings.HasPrefix(got, "100755 ") {
		t.Errorf("executable bit lost: %s", got)
	}
	if got := git(t, root, "ls-tree", "-r", "--name-only", goalBranch); got != ".draoi/.gitignore\n.draoi/config.json\n"+goalPath+"\n"+taskPath+"\nbase.txt\nproof_test.sh" {
		t.Errorf("branch holds:\n%s", got)
	}
	if got := git(t, root, "show", goalBranch+":base.txt"); got != "base" {
		t.Errorf("an uncommitted edit was included: %q", got)
	}
	if git(t, root, "rev-parse", "HEAD") != head || git(t, root, "symbolic-ref", "HEAD") != "refs/heads/main" || git(t, root, "ls-files", "-s") != index {
		t.Error("HEAD or index changed")
	}
	// The generated files are ignored, so status is as before plus the store's .gitignore.
	after := strings.ReplaceAll(git(t, root, "status", "--porcelain", "--untracked-files=all"), "?? .draoi/.gitignore\n", "")
	if after != status {
		t.Errorf("status changed:\n%s\nwas:\n%s", after, status)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "base.txt")); string(b) != "edited\n" {
		t.Errorf("base.txt = %q", b)
	}

	s := opened(root)
	a, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := contract.Load(root, "g")
	if err != nil {
		t.Fatal(err)
	}
	hash, err := contract.Hash(root, g)
	if err != nil {
		t.Fatal(err)
	}
	if a.Hash != hash || a.BaseCommit != git(t, root, "rev-parse", goalBranch) || a.At.IsZero() {
		t.Errorf("approval = %+v, hash %s", a, hash)
	}
	if st, err := s.LoadTask("t"); err != nil || st.Status != store.Pending {
		t.Errorf("state = %+v, %v", st, err)
	}
	if b, err := os.ReadFile(s.BaselineLog("t")); err != nil || string(b) != "not yet\n" {
		t.Errorf("baseline log = %q, %v", b, err)
	}
}

func TestApprove_BadBaselineSavesNothing(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		script, want string
		is           error
	}{
		"already passes": {"printf 'fine\\033[2K\\n'\n", "already passes", nil},
		"wrong failure":  {"printf 'boom\\033[2K\\n'; exit 1\n", "different reason", nil},
		"setup":          {proof, "setup", gate.ErrEnvironment},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			write(t, filepath.Join(root, "proof_test.sh"), c.script)
			if c.is != nil {
				write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"setup":"printf 'broke\\033[2K\\n'; exit 3"}`)
			}
			before := snapshot(t, root)
			out, err := approve(root, "y\n")
			wantError(t, err, c.want)
			if c.is != nil && !errors.Is(err, c.is) {
				t.Errorf("err = %v, want %v", err, c.is)
			}
			if !strings.Contains(out, `\x1b[2K`) || strings.Contains(out, "\x1b") {
				t.Errorf("output not shown safely:\n%q", out)
			}
			unchanged(t, root, before)
		})
	}
}

func TestApprove_AgainAfterEdit(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	mustApprove(t, root)
	s := opened(root)
	first, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTask("t", store.TaskState{Status: store.Blocked, Reason: "r", Attempt: 4, Counted: 3, ElapsedSec: 9, CostUSD: 1, CostKnown: true, LastTree: "x", LastFailure: "y", RestartClean: true}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, taskPath), task("Make the file, carefully."))
	mustApprove(t, root)
	second, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	if second.Hash == first.Hash || second.BaseCommit == first.BaseCommit {
		t.Errorf("approval not updated: %+v then %+v", first, second)
	}
	if git(t, root, "rev-parse", goalBranch+"~1") != first.BaseCommit {
		t.Error("the second approval does not build on the goal branch")
	}
	st, err := s.LoadTask("t")
	if err != nil {
		t.Fatal(err)
	}
	if want := (store.TaskState{Status: store.Pending, Attempt: 4}); st != want {
		t.Errorf("state = %+v, want %+v", st, want)
	}
	if got := recordedTip(t, root); got != tip(t, root) {
		t.Errorf("recorded the branch at %q", got)
	}
}

func TestApprove_ShowsControlCharacters(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, "proof_test.sh"), "true\x1b[2K\rhidden \u202e \u009b \x07 \xff\r\nnext\n")
	write(t, filepath.Join(root, "bad\x1b\nname"), "x\n")
	out, err := approve(root, "n\n")
	if !errors.Is(err, ErrDeclined) {
		t.Fatal(err)
	}
	if strings.ContainsAny(out, "\x1b\r\x07\u202e\u009b\xff") {
		t.Errorf("raw control characters in %q", out)
	}
	for _, s := range []string{`true\x1b[2K\rhidden \u202e \u009b \a \xff`, "  | next\n", `"bad\x1b\nname"`} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
}

func TestApprove_EditWhileAsking(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"proof_test.sh", taskPath, ".draoi/config.json"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			root, marker := newRepo(t)
			var before string
			out := &hook{fn: func() {
				b, err := os.ReadFile(filepath.Join(root, file))
				if err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(root, file), string(b)+"\n")
				before = snapshot(t, root)
			}}
			err := Approve(context.Background(), root, "g", contract.Personal{}, strings.NewReader("y\n"), out)
			wantError(t, err, file, "changed")
			notRun(t, marker)
			unchanged(t, root, before)
		})
	}
}

func TestApprove_SymlinkInBaseCommit(t *testing.T) {
	t.Parallel()
	for name, target := range map[string]string{"folder": "sub", "file": "sub/p.sh"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, marker := newRepo(t)
			outside := t.TempDir()
			write(t, filepath.Join(outside, "p.sh"), "outside\n")
			link := filepath.Join(root, target)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			to := outside
			if name == "file" {
				to = filepath.Join(outside, "p.sh")
			}
			if err := os.Symlink(to, link); err != nil {
				t.Fatal(err)
			}
			git(t, root, "add", target)
			git(t, root, "commit", "-qm", "link")
			// The user has since replaced the link with real files.
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(root, "sub/p.sh"), proof)
			write(t, filepath.Join(root, taskPath), strings.ReplaceAll(task("Make it."), "proof_test.sh", "sub/p.sh"))
			before := snapshot(t, root)
			_, err := approve(root, "y\n")
			wantError(t, err, target, "symlink")
			if b, _ := os.ReadFile(filepath.Join(outside, "p.sh")); string(b) != "outside\n" {
				t.Errorf("wrote through the symlink: %q", b)
			}
			notRun(t, marker)
			unchanged(t, root, before)
		})
	}
}

func TestApprove_NotNormalized(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	write(t, filepath.Join(root, "crlf.txt"), "a\r\n")
	git(t, root, "add", "crlf.txt")
	git(t, root, "commit", "-qm", "crlf")
	write(t, filepath.Join(root, ".gitattributes"), "*.txt text\n")
	git(t, root, "add", ".gitattributes")
	git(t, root, "commit", "-qm", "attributes")
	before := snapshot(t, root)
	_, err := approve(root, "y\n")
	wantError(t, err, "crlf.txt", "git add --renormalize .")
	notRun(t, marker)
	unchanged(t, root, before)
}

func TestApprove_BranchCheckedOut(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	other := filepath.Join(t.TempDir(), "other")
	git(t, root, "worktree", "add", "-q", "-b", "draoi/g", other)
	before := snapshot(t, root)
	out, err := approve(root, "y\n")
	wantError(t, err, filepath.Base(other), "checked out")
	if strings.Contains(out, "[y/N]") {
		t.Error("asked before refusing")
	}
	unchanged(t, root, before)
}

func TestApprove_NoCommits(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "-q")
	_, err := approve(root, "y\n")
	wantError(t, err, "has no commits")
}

func TestApprove_CancelWhileWaiting(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	before := snapshot(t, root)
	in, w := io.Pipe() // never answers
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Approve(ctx, root, "g", contract.Personal{}, in, &hook{fn: cancel}) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("still waiting for input")
	}
	notRun(t, marker)
	unchanged(t, root, before)
}

func TestApprove_IgnoredProof(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	write(t, filepath.Join(root, ".gitignore"), "proof_test.sh\n")
	git(t, root, "add", ".gitignore")
	git(t, root, "commit", "-qm", "ignore")
	before := snapshot(t, root)
	_, err := approve(root, "y\n")
	wantError(t, err, ".gitignore", "proof_test.sh")
	notRun(t, marker)
	unchanged(t, root, before)
}

// commitOnBranch changes the goal branch as accepted work would.
func commitOnBranch(t *testing.T, root string, change func(dir string)) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "w")
	git(t, root, "worktree", "add", "-q", dir, "draoi/g")
	change(dir)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "work")
	git(t, root, "worktree", "remove", dir)
}

// accepted approves the goal and then marks its task accepted with the work done.
func accepted(t *testing.T) (root string, s *store.Store, st store.TaskState) {
	t.Helper()
	root, _ = newRepo(t)
	mustApprove(t, root)
	commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "src/done"), "") })
	s = opened(root)
	st = store.TaskState{Status: store.Accepted, Attempt: 2, Counted: 1, ElapsedSec: 9, CostUSD: 1, CostKnown: true}
	if err := s.SaveTask("t", st); err != nil {
		t.Fatal(err)
	}
	passing := store.Evidence{Command: "sh proof_test.sh", Commit: git(t, root, "rev-parse", goalBranch), ContractHash: "h", Kind: "task"}
	if err := s.SaveEvidence("t", st.Attempt, passing); err != nil {
		t.Fatal(err)
	}
	return root, s, st
}

func TestApprove_AcceptedStillPasses(t *testing.T) {
	t.Parallel()
	root, s, want := accepted(t)
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\nreview: off\nattempts: 5\n---\nThe goal.\n")
	mustApprove(t, root)
	if st, err := s.LoadTask("t"); err != nil || st != want {
		t.Errorf("state = %+v, %v; want %+v", st, err, want)
	}
	a, err := s.LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	ev, err := s.LoadEvidence("t", 2)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != "task" || !ev.Proves(git(t, root, "rev-parse", goalBranch), a.Hash) || a.BaseCommit != ev.Commit {
		t.Errorf("evidence = %+v, approval %+v", ev, a)
	}
}

// A budget set now says nothing of an agent that ran before it.
func TestApprove_AcceptedWithoutACost(t *testing.T) {
	t.Parallel()
	root, s, st := accepted(t)
	st.CostUSD, st.CostKnown, st.Uncosted, st.Unpriced = 0, false, true, true
	if err := s.SaveTask("t", st); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\nreview: off\nbudget_usd: 1\n---\nThe goal.\n")
	mustApprove(t, root)
	if s := status(t, root); strings.Contains(s, "could not be enforced") {
		t.Errorf("status:\n%s", s)
	}
}

// held is the part of the output about a goal branch that is there already.
func held(t *testing.T, out string) string {
	t.Helper()
	_, text, ok := strings.Cut(out, "\nBranch draoi/g already exists")
	text, _, asked := strings.Cut(text, "[y/N]")
	if !ok || !asked {
		t.Fatalf("nothing about the branch before the question:\n%s", out)
	}
	return text
}

func TestApprove_AgainAfterHonestWork(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	if text := held(t, mustApprove(t, root)); !strings.Contains(text, ", it changes no files besides the ones shown above.") || strings.Contains(text, "WARNING") {
		t.Errorf("before any work:\n%s", text)
	}
	mustRun(t, root, Accepted, 1)
	out := mustApprove(t, root)
	t.Log(out)
	text := held(t, out)
	wantAll(t, text, "Files it changes that the task owns:\n  added: src/done\n", "git branch -D draoi/g")
	for _, s := range []string{"WARNING", "proof_test.sh", ".draoi/", "moved on"} {
		if strings.Contains(text, s) {
			t.Errorf("says %q:\n%s", s, text)
		}
	}
}

func TestApprove_ShowsWhatTheBranchHolds(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, "old.txt"), "old\n")
	git(t, root, "add", "old.txt")
	git(t, root, "commit", "-qm", "old")
	left := git(t, root, "rev-parse", "HEAD")
	mustApprove(t, root)
	commitOnBranch(t, root, func(dir string) {
		for i := 0; i < 300; i++ {
			write(t, filepath.Join(dir, "src", fmt.Sprintf("f%d", i)), "")
		}
		write(t, filepath.Join(dir, "a\x1b[2Kb\nWARNING"), "x")
		if err := os.Remove(filepath.Join(dir, "old.txt")); err != nil {
			t.Fatal(err)
		}
	})
	// The person's own later work is not something that the branch changes.
	write(t, filepath.Join(root, "base.txt"), "later\n")
	git(t, root, "commit", "-qam", "later")

	out, err := approve(root, "n\n")
	if !errors.Is(err, ErrDeclined) {
		t.Fatal(err)
	}
	text := held(t, out)
	wantAll(t, text, "HEAD has moved on since", "  removed: old.txt\n", `  added: "a\x1b[2Kb\nWARNING"`+"\n", "  added: src/f299\n", " "+left+" "+tip(t, root)+"\n")
	if strings.Contains(text, "base.txt") || strings.Contains(out, "\x1b") {
		t.Errorf("output:\n%q", text)
	}
	outside, owned := strings.Index(text, "removed: old.txt"), strings.Index(text, "added: src/f0\n")
	if last := strings.LastIndex(text, "WARNING: files outside what the task owns: 2."); outside > owned || last < owned {
		t.Errorf("the long list hides the files outside owns:\n%s", text)
	}
}

func TestApprove_BranchWithoutSharedHistory(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	alone := git(t, root, "commit-tree", "HEAD^{tree}", "-m", "alone")
	git(t, root, "update-ref", goalBranch, alone)
	commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "base.txt"), "changed\n") })
	out, err := approve(root, "n\n")
	if !errors.Is(err, ErrDeclined) {
		t.Fatal(err)
	}
	wantAll(t, held(t, out), "shares no history with your HEAD", "  changed: base.txt\n", " "+git(t, root, "rev-parse", "HEAD")+" "+tip(t, root)+"\n")
}

// A graft can make a commit look as if HEAD already had it.
func TestApprove_GraftHidesNothing(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	mustApprove(t, root)
	commitOnBranch(t, root, func(dir string) { write(t, filepath.Join(dir, "base.txt"), "changed\n") })
	write(t, filepath.Join(root, ".git/info/grafts"), git(t, root, "rev-parse", "HEAD")+" "+tip(t, root)+"\n")
	out, err := approve(root, "n\n")
	if !errors.Is(err, ErrDeclined) {
		t.Fatal(err)
	}
	wantAll(t, held(t, out), "  changed: base.txt\n")
}

func TestApprove_AcceptedNoLongerPasses(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(t *testing.T, root string){
		"check fails": func(t *testing.T, root string) {
			commitOnBranch(t, root, func(dir string) {
				if err := os.Remove(filepath.Join(dir, "src/done")); err != nil {
					t.Fatal(err)
				}
			})
		},
		"task changed": func(t *testing.T, root string) {
			commitOnBranch(t, root, func(dir string) {
				if err := os.Remove(filepath.Join(dir, "src/done")); err != nil {
					t.Fatal(err)
				}
			})
			write(t, filepath.Join(root, taskPath), task("Something else."))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, s, _ := accepted(t)
			evidence, err := s.LoadEvidence("t", 2)
			if err != nil {
				t.Fatal(err)
			}
			change(t, root)
			mustApprove(t, root)
			st, err := s.LoadTask("t")
			if want := (store.TaskState{Status: store.Pending, Attempt: 2}); err != nil || st != want {
				t.Errorf("state = %+v, %v; want %+v", st, err, want)
			}
			if now, err := s.LoadEvidence("t", 2); err != nil || now != evidence {
				t.Error("evidence saved for a task that is not accepted")
			}
		})
	}
}

// A changed task must pass the baseline again even if its new check would pass.
func TestApprove_AcceptedButTaskChanged(t *testing.T) {
	t.Parallel()
	root, _, _ := accepted(t)
	write(t, filepath.Join(root, taskPath), task("Something else."))
	before := snapshot(t, root)
	_, err := approve(root, "y\n")
	wantError(t, err, "already passes")
	unchanged(t, root, before)
}

func TestApprove_PartWayFailureLeavesUnapproved(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	mustApprove(t, root)
	// The check puts a folder where the state file goes, so saving it fails.
	state := filepath.Join(root, ".draoi/goals/g/tasks/t/state.json")
	write(t, filepath.Join(root, "proof_test.sh"), "rm '"+state+"' && mkdir '"+state+"'\n"+proof)
	_, err := approve(root, "y\n")
	wantError(t, err, "state.json")
	if _, err := opened(root).LoadApproval(); !errors.Is(err, store.ErrNotApproved) {
		t.Errorf("approval err = %v, want ErrNotApproved", err)
	}
}

func TestApprove_Headings(t *testing.T) {
	t.Parallel()
	t.Run("setup failed", func(t *testing.T) {
		t.Parallel()
		root, _ := newRepo(t)
		write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"setup":"echo broke; exit 3"}`)
		out, err := approve(root, "y\n")
		if !errors.Is(err, gate.ErrEnvironment) || strings.Contains(out, "Baseline output") || !strings.Contains(out, "could not be completed") {
			t.Errorf("err = %v\n%s", err, out)
		}
	})
	t.Run("re-check", func(t *testing.T) {
		t.Parallel()
		root, _, _ := accepted(t)
		out := mustApprove(t, root)
		if strings.Contains(out, "Baseline output") || !strings.Contains(out, "re-check of the accepted work") {
			t.Error(out)
		}
	})
}

// A stop between the branch move and the state save leaves a changed task
// marked accepted, with the change already on the branch.
func TestApprove_AcceptedAfterAStop(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	passTask := strings.ReplaceAll(task("Keep it passing."), "expect_failure: not yet", "baseline: pass")
	write(t, filepath.Join(root, taskPath), passTask)
	write(t, filepath.Join(root, "proof_test.sh"), "true\n")
	mustApprove(t, root)
	s := opened(root)
	st := store.TaskState{Status: store.Accepted, Attempt: 2}
	if err := s.SaveTask("t", st); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveEvidence("t", 2, store.Evidence{Commit: git(t, root, "rev-parse", goalBranch), Kind: "task"}); err != nil {
		t.Fatal(err)
	}

	// Once, the check puts a folder where the state file goes.
	state := filepath.Join(root, ".draoi/goals/g/tasks/t/state.json")
	saved, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	flag := filepath.Join(t.TempDir(), "stop")
	write(t, flag, "")
	write(t, filepath.Join(root, "proof_test.sh"), "if rm '"+flag+"' 2>/dev/null; then rm '"+state+"' && mkdir '"+state+"'; fi\n")
	_, err = approve(root, "y\n")
	wantError(t, err, "state.json")
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	write(t, state, string(saved))

	mustApprove(t, root)
	if got, err := s.LoadTask("t"); err != nil || got != (store.TaskState{Status: store.Pending, Attempt: 2}) {
		t.Errorf("state = %+v, %v; want pending", got, err)
	}
}

func TestApprove_AcceptedWithoutPassingEvidence(t *testing.T) {
	t.Parallel()
	root, s, _ := accepted(t) // one for all, as each is refused
	path := filepath.Join(s.AttemptDir("t", 2), "evidence.json")
	saved := read(t, path)
	for name, change := range map[string]func(ev *store.Evidence){
		"missing":        nil,
		"failed":         func(ev *store.Evidence) { ev.ExitCode = 1 },
		"timed out":      func(ev *store.Evidence) { ev.TimedOut = true },
		"baseline":       func(ev *store.Evidence) { ev.Kind = "baseline" },
		"unknown commit": func(ev *store.Evidence) { ev.Commit = strings.Repeat("1", 40) },
		"unreadable":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			defer write(t, path, saved)
			switch {
			case name == "unreadable":
				write(t, path, "{")
			case change == nil:
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			default:
				ev, err := s.LoadEvidence("t", 2)
				if err != nil {
					t.Fatal(err)
				}
				change(&ev)
				if err := s.SaveEvidence("t", 2, ev); err != nil {
					t.Fatal(err)
				}
			}
			// The task and the work are unchanged, so only the evidence decides.
			// A pending task gets a baseline run, which the finished work fails.
			before := snapshot(t, root)
			_, err := approve(root, "y\n")
			wantError(t, err, "already passes")
			unchanged(t, root, before)
		})
	}
}

// reapproval approves once, then edits the proof so that its check first runs
// sabotage, in the repo root.
func reapproval(t *testing.T, sabotage string) (root string, s *store.Store, approval, head string) {
	t.Helper()
	root, _ = newRepo(t)
	mustApprove(t, root)
	b, err := os.ReadFile(filepath.Join(root, ".draoi/goals/g/approval.json"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "proof_test.sh"), "(cd '"+root+"' && "+sabotage+")\n"+proof)
	return root, opened(root), string(b), git(t, root, "rev-parse", goalBranch)
}

func intact(t *testing.T, root, approval, head string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, ".draoi/goals/g/approval.json"))
	if err != nil || string(b) != approval {
		t.Errorf("approval = %q, %v; want %q", b, err, approval)
	}
	if got := git(t, root, "rev-parse", goalBranch); got != head {
		t.Errorf("branch = %s, want %s", got, head)
	}
}

func skipRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
}

func TestApprove_RemovingTheOldApprovalFails(t *testing.T) {
	t.Parallel()
	skipRoot(t)
	root, _, approval, head := reapproval(t, "chmod 555 .draoi/goals/g")
	dir := filepath.Join(root, ".draoi/goals/g")
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	_, err := approve(root, "y\n")
	wantError(t, err, "approval.json")
	intact(t, root, approval, head)
}

// A repo from the version before reviews gets the newer lines in the commit.
func TestApprove_CompletesAnOldGitignore(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	old := ".draoi-tmp-*\n"
	for _, name := range []string{"approval.json", "evidence.json", "lock", "REPORT.md", "goal.log",
		"tasks/*/state.json", "tasks/*/baseline.log", "tasks/*/attempts/*/prompt.md",
		"tasks/*/attempts/*/agent.log", "tasks/*/attempts/*/evidence.json", "tasks/*/attempts/*/check.log"} {
		old += "/goals/*/" + name + "\n"
	}
	write(t, filepath.Join(root, ".draoi/.gitignore"), old)
	git(t, root, "add", ".draoi/.gitignore")
	git(t, root, "commit", "-qm", "old list")

	mustApprove(t, root)
	want := old + "/goals/*/joined.json\n"
	for _, name := range []string{"review.json", "misses.json", "attempts/*/review.md", "attempts/*/review.log",
		"attempts/*/goal.log", "attempts/*/finding-*.log", "attempts/*/artifacts"} {
		want += "/goals/*/tasks/*/" + name + "\n"
	}
	if got := git(t, root, "show", goalBranch+":.draoi/.gitignore"); got != strings.TrimSpace(want) {
		t.Errorf("gitignore on the branch = %q", got)
	}
}

// The check of an approval can run an agent's code too.
func TestApprove_ForgedApprovalIsRemoved(t *testing.T) {
	t.Parallel()
	for name, sabotage := range map[string]string{
		"check fails to run": "echo >> .draoi/goals/g/approval.json; chmod 000 .git/worktrees",
		"check runs":         "echo >> .draoi/goals/g/approval.json",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _, _, head := reapproval(t, sabotage)
			t.Cleanup(func() { os.Chmod(filepath.Join(root, ".git/worktrees"), 0o755) })
			_, err := approve(root, "y\n")
			if !errors.Is(err, ErrVoided) {
				t.Errorf("err = %v", err)
			}
			notApproved(t, root)
			os.Chmod(filepath.Join(root, ".git/worktrees"), 0o755)
			if got := git(t, root, "rev-parse", goalBranch); got != head {
				t.Errorf("the branch moved to %s", got)
			}
		})
	}
}

func TestApprove_MovingTheBranchFails(t *testing.T) {
	t.Parallel()
	root, _, approval, head := reapproval(t, "touch .git/refs/heads/draoi/g.lock")
	_, err := approve(root, "y\n")
	wantError(t, err, "g.lock")
	intact(t, root, approval, head)
}

func TestMoveUnapproved_PuttingBackFails(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	mustApprove(t, root)
	moveErr := errors.New("move failed")
	s := opened(root)
	err := moveUnapproved(s, s.SeeApproval(), func() error {
		write(t, filepath.Join(root, ".draoi/goals/g/approval.json/x"), "")
		return moveErr
	})
	wantError(t, err, "move failed", "approval.json")
	if !errors.Is(err, moveErr) {
		t.Errorf("err = %v", err)
	}
}

// Only the approval that was first seen is put back, whatever is there by then.
func TestMoveUnapproved_PutsBackTheFirstSeen(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	mustApprove(t, root)
	approval, head := read(t, filepath.Join(root, ".draoi/goals/g/approval.json")), tip(t, root)
	s := opened(root)
	for _, first := range []store.Seen{s.SeeApproval(), {}} {
		if err := s.SaveApproval(store.Approval{Hash: "forged"}); err != nil {
			t.Fatal(err)
		}
		err := moveUnapproved(s, first, func() error { return errors.New("move failed") })
		wantError(t, err, "move failed")
		if first.Same(store.Seen{}) {
			notApproved(t, root)
		} else {
			intact(t, root, approval, head)
		}
	}
}

func TestApprove_SavingTheApprovalFails(t *testing.T) {
	t.Parallel()
	skipRoot(t)
	root, _ := newRepo(t)
	dir := filepath.Join(root, ".draoi/goals/g")
	write(t, filepath.Join(root, "proof_test.sh"), "chmod 555 '"+dir+"'\n"+proof)
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	_, err := approve(root, "y\n")
	wantError(t, err, "permission denied")
	if _, err := opened(root).LoadApproval(); !errors.Is(err, store.ErrNotApproved) {
		t.Errorf("approval err = %v, want ErrNotApproved", err)
	}
}

// removedList is the part of the output naming what leaves the goal branch.
func removedList(out string) string {
	_, list, _ := strings.Cut(out, "will be removed from the goal branch:")
	list, _, _ = strings.Cut(list, "\n\n")
	return list
}

func TestApprove_RemovedDogma(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, ".draoi/DOGMA.md"), "rules\n")
	mustApprove(t, root)
	if err := os.Remove(filepath.Join(root, ".draoi/DOGMA.md")); err != nil {
		t.Fatal(err)
	}
	out := mustApprove(t, root)
	if list := removedList(out); !strings.Contains(list, ".draoi/DOGMA.md") || strings.Index(out, list) > strings.Index(out, "[y/N]") {
		t.Errorf("removal not shown before the question:\n%s", out)
	}
	if got := git(t, root, "ls-tree", "-r", "--name-only", goalBranch); strings.Contains(got, "DOGMA") {
		t.Errorf("branch holds:\n%s", got)
	}
}

func TestApprove_RenamedTask(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	mustApprove(t, root)
	tasks := filepath.Join(root, ".draoi/goals/g/tasks")
	if err := os.Rename(filepath.Join(tasks, "t"), filepath.Join(tasks, "u")); err != nil {
		t.Fatal(err)
	}
	out := mustApprove(t, root)
	if !strings.Contains(removedList(out), taskPath) {
		t.Errorf("removal not shown:\n%s", out)
	}
	got := git(t, root, "ls-tree", "-r", "--name-only", goalBranch)
	if strings.Contains(got, taskPath) || !strings.Contains(got, "tasks/u/TASK.md") {
		t.Errorf("branch holds:\n%s", got)
	}
}

// The base commit's DOGMA.md is a symlink, and the person has deleted it.
func TestApprove_RemovalThroughSymlink(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	outside := filepath.Join(t.TempDir(), "dogma")
	write(t, outside, "outside\n")
	link := filepath.Join(root, ".draoi/DOGMA.md")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", ".draoi/DOGMA.md")
	git(t, root, "commit", "-qm", "link")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, root)
	_, err := approve(root, "y\n")
	wantError(t, err, "DOGMA.md", "symlink")
	notRun(t, marker)
	unchanged(t, root, before)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

type unread struct{ t *testing.T }

func (r unread) Read([]byte) (int, error) {
	r.t.Error("the answer was read")
	return 0, io.EOF
}

func TestApprove_OutputFails(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	before := snapshot(t, root)
	err := Approve(context.Background(), root, "g", contract.Personal{}, unread{t}, failingWriter{})
	wantError(t, err, "disk full")
	notRun(t, marker)
	unchanged(t, root, before)
}

func TestApprove_IgnoredDraoiGitignore(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	write(t, filepath.Join(root, ".gitignore"), ".draoi/.gitignore\n")
	git(t, root, "add", ".gitignore")
	git(t, root, "commit", "-qm", "ignore")
	before := snapshot(t, root)
	_, err := approve(root, "y\n")
	wantError(t, err, ".draoi/.gitignore")
	notRun(t, marker)
	unchanged(t, root, before)
}

func TestApprove_NoFileMode(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	git(t, root, "config", "core.filemode", "false")
	if err := os.Chmod(filepath.Join(root, "proof_test.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out := mustApprove(t, root); strings.Contains(out, "(executable)") {
		t.Errorf("claims a mode git will not record:\n%s", out)
	}
}

func TestVerify_DroppedExecutableBit(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	mustApprove(t, root)
	r, err := gitx.Find(root)
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := contract.Load(root, "g")
	if err != nil {
		t.Fatal(err)
	}
	files, err := readContract(root, g)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := contract.Hash(root, g)
	if err != nil {
		t.Fatal(err)
	}
	commit := git(t, root, "rev-parse", goalBranch)
	if err := verify(r, g, commit, hash, files, true); err != nil {
		t.Fatal(err)
	}
	for i := range files {
		files[i].exec = files[i].path == "proof_test.sh"
	}
	wantError(t, verify(r, g, commit, hash, files, true), "proof_test.sh")
	if err := verify(r, g, commit, hash, files, false); err != nil {
		t.Error(err)
	}
}

// person writes a personal config file and returns its path.
func person(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "draoi/config.json")
	write(t, path, body)
	return path
}

func personalAt(t *testing.T, path string) contract.Personal {
	t.Helper()
	p, err := contract.LoadPersonal(path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// approveAs approves "g" as the person whose config file is at path.
func approveAs(t *testing.T, root, path string) string {
	t.Helper()
	var out strings.Builder
	if err := Approve(context.Background(), root, "g", personalAt(t, path), strings.NewReader("y\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	return out.String()
}

func TestApprove_ShowsSetup(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		config, personal string
		want, not        []string
	}{
		"old form": {config: `{"agent":"claude","model":"m","allowed_tools":["Read","Bash(go test:*)"],"env":["E"]}`, personal: `{}`,
			want: []string{"  agent: claude (claude, from the repo's config), model m, allowed tools Read, Bash(go test:*)\n", "  extra environment variables passed in: E\n"},
			not:  []string{"for this agent only"}},
		"personal": {config: `{"agent":"claude"}`,
			personal: `{"agents":{"mine":{"use":"claude","model":"m\u001b[2K","env":["MY_KEY"]},"other":{"use":"claude"}},"roles":{"build":"mine","review":"other","plan":"mine","takeover":"mine"}}`,
			want: []string{"  agent: mine (claude, from your personal config), model \"m\\x1b[2K\"\n", "  extra environment variables, for this agent only: MY_KEY\n",
				"  review: other (claude, from your personal config)\n"},
			not: []string{"plan: ", "takeover: "}},
		"other roles in full": {config: `{"agents":{"a":{"use":"claude"},"b":{"command":["tool","x\u001b y"],"env":["B_KEY"]},"c":{"use":"claude","model":"m","allowed_tools":["Read"]}},"roles":{"build":"a","plan":"b","review":"c","takeover":"b"}}`,
			personal: `{"agents":{"c":{"use":"claude","model":"n","allowed_tools":["Bash(ls)"]}}}`,
			want: []string{"  agent: a (claude, from the repo's config)\n" +
				"  takeover: b (command, from the repo's config)\n" +
				`  agent command: ["tool" "x\x1b y"]` + "\n  extra environment variables, for this agent only: B_KEY\n" +
				"  review: c (claude, from your personal config), model n, allowed tools Bash(ls)\n"}},
		"plan is not used": {config: `{"agents":{"a":{"use":"claude"},"p":{"use":"claude","model":"n"}},"roles":{"build":"a","plan":"p"}}`, personal: `{}`,
			not: []string{"plan: ", "model n"}},
		"command": {config: `{"agents":{"x":{"command":["tool","a b\u001b[2K\n  setup: fake"]}}}`, personal: `{}`,
			want: []string{"  agent: x (command, from the repo's config)\n", `  agent command: ["tool" "a b\x1b[2K\n  setup: fake"]` + "\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			write(t, filepath.Join(root, ".draoi/config.json"), c.config)
			write(t, filepath.Join(root, goalPath), "---\ncheck: true\n---\nThe goal.\n") // review is on
			out := &strings.Builder{}
			err := Approve(context.Background(), root, "g", personalAt(t, person(t, c.personal)), strings.NewReader("n\n"), out)
			if !errors.Is(err, ErrDeclined) {
				t.Fatal(err)
			}
			_, commands, _ := strings.Cut(out.String(), "Commands that will run:")
			wantAll(t, commands, c.want...)
			for _, s := range append(c.not, "\x1b") {
				if strings.Contains(commands, s) {
					t.Errorf("shows %q:\n%s", s, commands)
				}
			}
		})
	}
}

// What is approved is what was shown, as for the goal's own files.
func TestApprove_PersonalConfigChangesWhileAsking(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"another agent": `{"agent":"fake"}`, "broken": `{`, "gone": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, marker := newRepo(t)
			path := person(t, `{"agent":"claude"}`)
			before := snapshot(t, root)
			out := &hook{fn: func() {
				if body == "" {
					os.Remove(path)
				} else {
					write(t, path, body)
				}
			}}
			err := Approve(context.Background(), root, "g", personalAt(t, path), strings.NewReader("y\n"), out)
			wantError(t, err, "the agents changed while the question was open")
			if !errors.Is(err, ErrNeedsApproval) {
				t.Errorf("err = %v", err)
			}
			notRun(t, marker)
			unchanged(t, root, before)
		})
	}
}

func TestApprove_NoAgent(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	write(t, filepath.Join(root, ".draoi/config.json"), `{}`)
	_, err := approve(root, "y\n")
	wantError(t, err, "no agent is set", ".draoi/config.json", filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "draoi/config.json"))
	if !errors.Is(err, ErrNeedsApproval) {
		t.Errorf("err = %v", err)
	}
	notRun(t, marker)
}

func TestApprove_PersonalNotCommitted(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	approveAs(t, root, person(t, `{"agents":{"zebra":{"use":"claude","model":"quagga","env":["OKAPI"]}},"roles":{"build":"zebra"}}`))
	for _, file := range strings.Split(git(t, root, "ls-tree", "-r", "--name-only", goalBranch), "\n") {
		content := git(t, root, "show", goalBranch+":"+file)
		for _, s := range []string{"zebra", "quagga", "OKAPI"} {
			if strings.Contains(file+content, s) {
				t.Errorf("%s holds %q", file, s)
			}
		}
	}
	first, err := opened(root).LoadApproval()
	if err != nil {
		t.Fatal(err)
	}
	approveAs(t, root, person(t, `{"agent":"claude"}`))
	second, err := opened(root).LoadApproval()
	if err != nil || first.Hash != second.Hash || first.Setup == second.Setup {
		t.Errorf("approvals %+v and %+v, %v", first, second, err)
	}
}

func TestApprove_ShowsRisky(t *testing.T) {
	t.Parallel()
	const marked, warned = "\nRISKY: task t owns risky paths: src/auth/, src/pay.go\n", "WARNING: review is off"
	for name, c := range map[string]struct {
		risky, goal   string
		marked, warns bool
	}{
		"review off": {`"src/auth/","src/pay.go","docs/"`, "review: off\n", true, true},
		"review on":  {`"src/auth/","src/pay.go","docs/"`, "", true, false},
		"not risky":  {`"docs/"`, "review: off\n", false, false},
	} {
		root, _ := newRepo(t)
		write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"risky":[`+c.risky+`]}`)
		write(t, filepath.Join(root, goalPath), "---\ncheck: true\n"+c.goal+"---\nThe goal.\n")
		out, err := approve(root, "n\n")
		if !errors.Is(err, ErrDeclined) {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(out, marked) != c.marked || strings.Contains(out, warned) != c.warns {
			t.Errorf("%s:\n%s", name, out)
		}
	}
}

func TestApprove_AfterLimit(t *testing.T) {
	t.Parallel()
	const (
		keeps  = "Attempt 1 passed its check before a limit ended the run. A yes keeps its work"
		starts = "Attempt 1 passed its check before a limit ended the run. A yes does not use its work"
		more   = "---\ncheck: true\ngoal_minutes: 90\nattempts: 4\n"
	)
	// limitedAt leaves attempt n waiting for its review.
	limitedAt := func(t *testing.T, n int, g goal, first, second, rev []string) (root, base, work string) {
		t.Helper()
		root = reviewed(t, g, first, second, rev)
		write(t, filepath.Join(root, ".draoi/DOGMA.md"), "Be brief.\n")
		mustApprove(t, root)
		// Its builder and the check are over by then, so only the review can meet the limit.
		l, left := standard(), time.Hour
		l.goal = func(contract.Goal) time.Duration { return left }
		build := func(a contract.Agent) (agent.Agent, error) {
			worker, err := agent.New(a)
			return &spy{fn: func(ctx context.Context, r agent.Request) (agent.Result, error) {
				res, err := worker.Run(ctx, r)
				if r.Attempt == n {
					left = 0
				}
				return res, err
			}}, err
		}
		base = tip(t, root)
		outcome, err := runWithin(context.Background(), l, root, "g", noPersonal, build, io.Discard)
		if err != nil || outcome != OutOfBudget {
			t.Fatalf("outcome %q, %v", outcome, err)
		}
		wantAll(t, report(t, root), fmt.Sprintf("Attempt %d passed its check and waits for its review", n), "keeps its work")
		return root, base, git(t, root, "rev-parse", fmt.Sprintf("refs/draoi/g/t/%d", n))
	}
	limited := func(t *testing.T, rev ...string) (root, base, work string) {
		t.Helper()
		return limitedAt(t, 1, goal{}, list(good, "mkdir -p src && echo x > src/done"), nil, rev)
	}
	raise := func(t *testing.T, root string) { edit(t, goalPath, "---\ncheck: true\n", more)(root) }

	t.Run("only the limits changed", func(t *testing.T) {
		t.Parallel()
		root, base, work := limited(t, finds(t))
		raise(t, root)
		before := snapshot(t, root)
		if out, err := approve(root, "n\n"); !errors.Is(err, ErrDeclined) || !strings.Contains(out, keeps) {
			t.Fatalf("%v\n%s", err, out)
		}
		unchanged(t, root, before)
		out := mustApprove(t, root)
		t.Log(out)
		wantAll(t, out, keeps, work, "The work of attempt 1 is kept as attempt 2")
		on := tip(t, root)
		if git(t, root, "rev-parse", on+"^") != base || git(t, root, "rev-parse", theRef) != work {
			t.Error("the approval is not on the old one, or the old ref moved")
		}
		kept := git(t, root, "rev-parse", "refs/draoi/g/t/2")
		if parents := git(t, root, "log", "-1", "--format=%P", kept); parents != on {
			t.Errorf("parents of the kept work: %s, want %s", parents, on)
		}
		if st := state(t, root); st.Status != store.Verifying || st.Attempt != 2 || st.Counted != 0 || st.ElapsedSec != 0 {
			t.Errorf("state = %+v", st)
		}
		wantAll(t, status(t, root), "attempt 2 holds work kept from before the approval", `Next: run "draoi run g"`)
		wantRun(t, root, Accepted, 0, 0, 1)
		if tip(t, root) != kept || git(t, root, "diff", "--name-only", on, kept) != "src/done" {
			t.Error("the branch does not hold the approved files and the work")
		}
		wantAll(t, git(t, root, "show", goalBranch+":"+goalPath), "goal_minutes: 90")
	})
	t.Run("approved twice, with other agents and no review", func(t *testing.T) {
		t.Parallel()
		root, _, _ := limited(t, finds(t))
		raise(t, root)
		mustApprove(t, root)
		edit(t, goalPath, "attempts: 4\n", "attempts: 5\nreview: off\n")(root)
		edit(t, ".draoi/config.json", `"takeover":"second"`, `"takeover":"first"`)(root)
		edit(t, ".draoi/config.json", `"agents":{`, `"protected":[],"agents":{`)(root)
		wantAll(t, mustApprove(t, root), "The work of attempt 2 is kept as attempt 3")
		kept := git(t, root, "rev-parse", "refs/draoi/g/t/3")
		git(t, root, "update-ref", "-d", "refs/draoi/g/t/3")
		_, _, _, err := runCrew(t, context.Background(), root)
		wantError(t, err, "attempt 3 is to be judged again", "update-ref refs/draoi/g/t/3 "+kept)
		git(t, root, "update-ref", "refs/draoi/g/t/3", kept)
		wantRun(t, root, Accepted, 0, 0, 0)
	})
	t.Run("parallel and uses changed", func(t *testing.T) {
		t.Parallel()
		root, _, _ := limited(t, finds(t))
		edit(t, goalPath, "check: true\n", "check: true\nparallel: 1\n")(root)
		edit(t, taskPath, "owns:\n", "uses:\n  - emulator\nowns:\n")(root)
		wantAll(t, mustApprove(t, root), keeps, "The work of attempt 1 is kept as attempt 2")
	})
	t.Run("a standing finding", func(t *testing.T) {
		t.Parallel()
		root, _, _ := limited(t, finds(t, aBug("it is empty", "")), finds(t, aBug("it is empty", "")), finds(t))
		raise(t, root)
		mustApprove(t, root)
		wantRun(t, root, Accepted, 1, 0, 2)
		wantAll(t, read(t, attemptFile(root, 3, "prompt.md")), "- 2-1, wrong-result:\n  | file: src/done\n  | it is empty\n")
		if st := state(t, root); st.Kept != "" { // else a kill during attempt 3 would point at it
			t.Errorf("state = %+v", st)
		}
	})
	// Neither says anything against the work.
	for name, c := range map[string]struct {
		second string // the reviewer of attempt 2
		stop   func(t *testing.T, root string)
	}{
		"interrupted": {"sleep 30", func(t *testing.T, root string) { stopAt(t, root, "Review of attempt 2") }},
		"killed": {"kill -9 $PPID", func(t *testing.T, root string) {
			cmd := draoi(t, root, "run", "g")
			cmd.Run()
			if ws := cmd.ProcessState.Sys().(syscall.WaitStatus); !ws.Signaled() {
				t.Fatalf("not killed: %v", cmd.ProcessState)
			}
		}},
	} {
		t.Run(name+" on the kept work", func(t *testing.T) {
			t.Parallel()
			root, _, _ := limited(t, "true", c.second, finds(t))
			raise(t, root)
			mustApprove(t, root)
			c.stop(t, root)
			edit(t, goalPath, "goal_minutes: 90", "goal_minutes: 95")(root)
			wantAll(t, mustApprove(t, root), "Attempt 2 holds work kept from an earlier approval. A yes keeps its work", "The work of attempt 2 is kept as attempt 3")
			wantRun(t, root, Accepted, 0, 0, 1)
		})
	}
	t.Run("evidence on the kept work", func(t *testing.T) {
		t.Parallel()
		root, _, _ := limited(t, finds(t))
		raise(t, root)
		mustApprove(t, root)
		kept := git(t, root, "rev-parse", "refs/draoi/g/t/2")
		s := opened(root)
		approval, err := s.LoadApproval()
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			ev   store.Evidence
			says string
		}{
			{store.Evidence{Kind: "task", Commit: kept, ContractHash: "older", ExitCode: 1}, "A yes keeps its work"},
			{store.Evidence{Kind: "task", Commit: approval.BaseCommit, ContractHash: approval.Hash, ExitCode: 1}, "A yes keeps its work"},
			{store.Evidence{Kind: "task", Commit: kept, ContractHash: approval.Hash}, "A yes keeps its work"},
			{store.Evidence{Kind: "task", Commit: kept, ContractHash: approval.Hash, TimedOut: true}, "starts again"},
			{store.Evidence{Kind: "task", Commit: kept, ContractHash: approval.Hash, ExitCode: 1}, "starts again"},
		} {
			if err := s.SaveEvidence("t", 2, c.ev); err != nil {
				t.Fatal(err)
			}
			if out, err := approve(root, "n\n"); !errors.Is(err, ErrDeclined) || !strings.Contains(out, c.says) {
				t.Errorf("%+v: want %q: %v\n%s", c.ev, c.says, err, out)
			}
		}
		wantAll(t, mustApprove(t, root), "the saved evidence does not show that refs/draoi/g/t/2 passed")
		if st := state(t, root); st.Status != store.Pending || st.Kept != "" {
			t.Errorf("state = %+v", st)
		}
	})
	// What fails for another reason than the work is not kept for ever.
	t.Run("dropped after a run that failed on it", func(t *testing.T) {
		t.Parallel()
		root, _, _ := limited(t, "true")
		raise(t, root)
		mustApprove(t, root)
		if _, _, _, err := runCrew(t, context.Background(), root); !errors.Is(err, gate.ErrEnvironment) {
			t.Fatal(err)
		}
		wantNext(t, root, "draoi run g", "drops that attempt")
		wantAll(t, mustApprove(t, root), "Attempt 2 holds work kept from an earlier approval. A yes does not use its work, and starts again from the approved work, because the last run could not finish judging it")
		wantState(t, root, store.Pending, 0, 2)
	})
	t.Run("the ref of the kept work moved", func(t *testing.T) {
		t.Parallel()
		root, base, _ := limited(t, finds(t))
		raise(t, root)
		mustApprove(t, root)
		git(t, root, "update-ref", "refs/draoi/g/t/2", base)
		wantAll(t, status(t, root), "attempt 2 does not hold the work that the approval kept")
		out, err := approve(root, "n\n")
		if !errors.Is(err, ErrDeclined) {
			t.Fatal(err)
		}
		wantAll(t, out, "Attempt 2 holds work kept from an earlier approval. A yes does not use its work")
		out = wantRun(t, root, Accepted, 1, 0, 1)
		wantAll(t, out, "Attempt 2 does not hold the work that the approval kept")
		if strings.Contains(out, "interrupted") {
			t.Errorf("said of an attempt that never ran: %s", out)
		}
	})
	// The takeover agent made it, and has no role any more once it is kept.
	t.Run("who made it", func(t *testing.T) {
		t.Parallel()
		root, _, _ := limitedAt(t, 2, goal{front: "attempts: 1\n"}, list(bad), list(good), list("true", "true", "sleep 30", finds(t)))
		edit(t, goalPath, "attempts: 1", "attempts: 2")(root)
		edit(t, ".draoi/config.json", `"takeover":"second"`, `"takeover":"first"`)(root)
		mustApprove(t, root)
		stopAt(t, root, "Review of attempt 3")
		mustApprove(t, root)
		wantRun(t, root, Accepted, 0, 0, 1)
		wantAll(t, report(t, root), "- attempt 4: passed\n  agent: second (fake), before the approval\n")
	})
	root, base, work := limited(t, finds(t))
	raise(t, root)
	reviewsFile := filepath.Join(root, ".draoi/goals/g/tasks/t/review.json")
	files := []string{"proof_test.sh", taskPath, goalPath, ".draoi/config.json", ".draoi/DOGMA.md", ".draoi/goals/g/tasks/t/attempts/1/evidence.json"}
	saved := map[string]string{}
	for _, path := range files {
		saved[path] = read(t, filepath.Join(root, path))
	}
	for name, c := range map[string]struct {
		change func(t *testing.T, root, base, work string)
		why    string
	}{
		"proof": {func(t *testing.T, root, _, _ string) {
			write(t, filepath.Join(root, "proof_test.sh"), "# more\n"+proof)
		}, "proof_test.sh"},
		"executable proof": {func(t *testing.T, root, _, _ string) {
			if err := os.Chmod(filepath.Join(root, "proof_test.sh"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, "proof_test.sh"},
		"task body": {func(t *testing.T, root, _, _ string) {
			edit(t, taskPath, "Make the file.", "Make the file well.")(root)
		}, "changed: " + taskPath + "."},
		"dogma removed": {func(t *testing.T, root, _, _ string) {
			if err := os.Remove(filepath.Join(root, ".draoi/DOGMA.md")); err != nil {
				t.Fatal(err)
			}
		}, "DOGMA.md"},
		"goal body": {func(t *testing.T, root, _, _ string) { edit(t, goalPath, "The goal.", "Another goal.")(root) }, "GOAL.md"},
		"goal check": {func(t *testing.T, root, _, _ string) {
			edit(t, goalPath, "check: true", "check: test -d src || true")(root)
		}, "GOAL.md"},
		"setup": {func(t *testing.T, root, _, _ string) {
			edit(t, ".draoi/config.json", `"agents":{`, `"setup":"true","agents":{`)(root)
		}, "config.json"},
		"ref deleted": {func(t *testing.T, root, _, _ string) { git(t, root, "update-ref", "-d", theRef) }, theRef},
		"ref moved":   {func(t *testing.T, root, base, _ string) { git(t, root, "update-ref", theRef, base) }, "does not show"},
		"branch moved": {func(t *testing.T, root, _, _ string) {
			git(t, root, "update-ref", goalBranch, git(t, root, "commit-tree", goalBranch+"^{tree}", "-p", goalBranch, "-m", "x"))
		}, "branch"},
		// Saved files can say that anything passed.
		"out of scope": {func(t *testing.T, root, base, work string) {
			blob := git(t, root, "hash-object", "-w", filepath.Join(root, "proof_test.sh"))
			tree := git(t, root, "rev-parse", work+":src")
			top := shellOut(t, root, "{ git ls-tree "+base+"; printf '040000 tree "+tree+"\\tsrc\\n100644 blob "+blob+"\\tstray\\n'; } | git mktree")
			forged := git(t, root, "commit-tree", top, "-p", base, "-m", "x")
			git(t, root, "update-ref", theRef, forged)
			ev, err := opened(root).LoadEvidence("t", 1)
			if err != nil {
				t.Fatal(err)
			}
			ev.Commit = forged
			if err := opened(root).SaveEvidence("t", 1, ev); err != nil {
				t.Fatal(err)
			}
		}, "stray"},
		// As a kill leaves it before the failure is counted.
		"refused by a review": {func(t *testing.T, root, _, work string) {
			f := aBug("empty", "")
			f.ID = "1-1"
			saveReviews(t, root, store.Reviews{List: []store.Review{{Attempt: 1, Commit: work, Done: true, Findings: []store.Finding{f}}}})
		}, "1-1"},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				for path, was := range saved {
					write(t, filepath.Join(root, path), was)
				}
				os.Chmod(filepath.Join(root, "proof_test.sh"), 0o644)
				os.Remove(reviewsFile)
				git(t, root, "update-ref", goalBranch, base)
				git(t, root, "update-ref", theRef, work)
			}()
			c.change(t, root, base, work)
			out, err := approve(root, "n\n")
			_, said, found := strings.Cut(out, starts)
			said, _, _ = strings.Cut(said, "\n")
			t.Log(starts + said)
			if !errors.Is(err, ErrDeclined) || !found || !strings.Contains(said, c.why) {
				t.Errorf("approve does not say that it starts again because of %q: %q, %v", c.why, said, err)
			}
		})
	}
	t.Run("starts again", func(t *testing.T) {
		edit(t, "proof_test.sh", "test -f", "test -f src/done && test -f")(root)
		wantAll(t, mustApprove(t, root), starts)
		if st := state(t, root); st.Status != store.Pending || st.Attempt != 1 {
			t.Errorf("state = %+v", st)
		}
		wantRun(t, root, Accepted, 1, 0, 1)
	})
	t.Run("cannot be saved", func(t *testing.T) {
		t.Parallel()
		root, base, _ := limited(t, finds(t))
		raise(t, root)
		refs := filepath.Join(root, ".git/refs/draoi/g/t")
		out := &hook{fn: func() {
			if err := os.RemoveAll(refs); err != nil {
				t.Error(err)
			}
			write(t, refs, base+"\n") // git can keep no ref below a ref
		}}
		if err := Approve(context.Background(), root, "g", contract.Personal{}, strings.NewReader("y\n"), out); err != nil {
			t.Fatal(err)
		}
		wantAll(t, out.String(), "could not be kept")
		if st := state(t, root); st.Status != store.Pending || st.Kept != "" {
			t.Errorf("state = %+v", st)
		}
	})
}

func shellOut(t *testing.T, dir, command string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// everything describes all files under root, those of git and Draoi too.
func everything(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintln(&b, path, info.Mode(), info.ModTime())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestLargeGoalIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var out strings.Builder
	yes := func() *strings.Reader { return strings.NewReader("y\n") }
	commands := map[string]func(root string) error{
		"approve": func(root string) error { return Approve(ctx, root, "g", contract.Personal{}, yes(), &out) },
		"run": func(root string) error {
			_, err := Run(ctx, root, "g", noPersonal, use(&spy{}), &out)
			return err
		},
		"status": func(root string) error { return Status(root, "g", contract.Personal{}, &out) },
		"verify": func(root string) error {
			_, err := Verify(ctx, root, "g", &out)
			return err
		},
		"waive": func(root string) error { return Waive(ctx, root, "g", "1-1", yes(), &out) },
	}
	fresh, marker := newRepo(t)
	ran := approved(t, goal{}, good)
	mustRun(t, ran, Accepted, 1)
	for _, root := range []string{fresh, ran} {
		write(t, filepath.Join(root, ".draoi/goals/g/tasks/u/TASK.md"), strings.Replace(task("Make more."), "src/", "more/", 1))
		before := everything(t, root)
		for name, command := range commands {
			err := command(root)
			if !errors.Is(err, ErrNeedsApproval) || err.Error() != "goal g has 2 tasks: goals with several tasks are not supported yet" {
				t.Errorf("%s: %v", name, err)
			}
			if now := everything(t, root); now != before || out.Len() > 0 {
				t.Errorf("%s did something. It said %q. Files before:\n%s\nand now:\n%s", name, out.String(), before, now)
				before = now
				out.Reset()
			}
		}
	}
	notRun(t, marker)
	for _, command := range []string{"run", "status", "verify"} {
		wantExit(t, draoi(t, ran, command, "g"), 2, "not supported yet")
	}
}

// A goal with several tasks is no trouble for another goal, or for doctor.
func TestLargeGoalElsewhere(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good)
	for _, name := range []string{"a", "b"} {
		write(t, filepath.Join(root, ".draoi/goals/large/tasks", name, "TASK.md"), strings.Replace(task("Make it."), "src/", name+"/", 1))
	}
	write(t, filepath.Join(root, ".draoi/goals/large/GOAL.md"), "---\ncheck: true\nparallel: 2\n---\nBoth.\n")
	if _, _, err := contract.Load(root, "large"); err != nil {
		t.Fatal(err)
	}
	mustApprove(t, root)
	mustRun(t, root, Accepted, 1)
	if r := report(t, root); strings.Contains(r, "large") {
		t.Errorf("the report names the other goal:\n%s", r)
	}
	var out strings.Builder
	if err := Status(root, "g", contract.Personal{}, &out); err != nil || !strings.Contains(out.String(), "Status: accepted") {
		t.Errorf("status: %v\n%s", err, out.String())
	}
	if err := Doctor(context.Background(), root, contract.Personal{}, strings.NewReader("y\n"), &out); err != nil {
		t.Errorf("doctor: %v\n%s", err, out.String())
	}
}
