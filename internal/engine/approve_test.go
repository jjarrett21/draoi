package engine

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/store"
)

const (
	branch   = "refs/heads/draoi/g"
	taskPath = ".draoi/goals/g/tasks/t/TASK.md"
	goalPath = ".draoi/goals/g/GOAL.md"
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

// newRepo makes a repo with an uncommitted goal "g". marker is a file outside
// the repo that setup creates. HOME, and so git's global config and the cache
// folder, is at a temporary place.
func newRepo(t *testing.T) (root, marker string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	marker = filepath.Join(home, "setup-ran")
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "user.name", "T")
	git(t, root, "config", "user.email", "t@example.com")
	write(t, filepath.Join(root, "base.txt"), "base\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "base")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["true"],"setup":"touch `+marker+`"}`+"\n")
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\n---\nThe goal.\n")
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
	err := Approve(context.Background(), root, "g", strings.NewReader(answer), out)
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
	if got := git(t, root, "show", branch+":proof_test.sh"); got != strings.TrimSpace(proof) {
		t.Errorf("proof on the branch = %q", got)
	}
	if got := git(t, root, "ls-tree", branch, "proof_test.sh"); !strings.HasPrefix(got, "100755 ") {
		t.Errorf("executable bit lost: %s", got)
	}
	if got := git(t, root, "ls-tree", "-r", "--name-only", branch); got != ".draoi/.gitignore\n.draoi/config.json\n"+goalPath+"\n"+taskPath+"\nbase.txt\nproof_test.sh" {
		t.Errorf("branch holds:\n%s", got)
	}
	if got := git(t, root, "show", branch+":base.txt"); got != "base" {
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

	s := store.Open(root, "g")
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
	if a.Hash != hash || a.BaseCommit != git(t, root, "rev-parse", branch) || a.At.IsZero() {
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
	for name, c := range map[string]struct {
		script, want string
		is           error
	}{
		"already passes": {"printf 'fine\\033[2K\\n'\n", "already passes", nil},
		"wrong failure":  {"printf 'boom\\033[2K\\n'; exit 1\n", "different reason", nil},
		"setup":          {proof, "setup", gate.ErrEnvironment},
	} {
		t.Run(name, func(t *testing.T) {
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
	root, _ := newRepo(t)
	mustApprove(t, root)
	s := store.Open(root, "g")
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
	if git(t, root, "rev-parse", branch+"~1") != first.BaseCommit {
		t.Error("the second approval does not build on the goal branch")
	}
	st, err := s.LoadTask("t")
	if err != nil {
		t.Fatal(err)
	}
	if want := (store.TaskState{Status: store.Pending, Attempt: 4}); st != want {
		t.Errorf("state = %+v, want %+v", st, want)
	}
}

func TestApprove_ShowsControlCharacters(t *testing.T) {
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
	for _, file := range []string{"proof_test.sh", taskPath, ".draoi/config.json"} {
		t.Run(file, func(t *testing.T) {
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
			err := Approve(context.Background(), root, "g", strings.NewReader("y\n"), out)
			wantError(t, err, file, "changed")
			notRun(t, marker)
			unchanged(t, root, before)
		})
	}
}

func TestApprove_SymlinkInBaseCommit(t *testing.T) {
	for name, target := range map[string]string{"folder": "sub", "file": "sub/p.sh"} {
		t.Run(name, func(t *testing.T) {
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
	root, _ := newRepo(t)
	if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "-q")
	_, err := approve(root, "y\n")
	wantError(t, err, "has no commits")
}

func TestApprove_CancelWhileWaiting(t *testing.T) {
	root, marker := newRepo(t)
	before := snapshot(t, root)
	in, w := io.Pipe() // never answers
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Approve(ctx, root, "g", in, &hook{fn: cancel}) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("still waiting for input")
	}
	notRun(t, marker)
	unchanged(t, root, before)
}

func TestApprove_IgnoredProof(t *testing.T) {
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
	s = store.Open(root, "g")
	st = store.TaskState{Status: store.Accepted, Attempt: 2, Counted: 1, ElapsedSec: 9, CostUSD: 1, CostKnown: true}
	if err := s.SaveTask("t", st); err != nil {
		t.Fatal(err)
	}
	return root, s, st
}

func TestApprove_AcceptedStillPasses(t *testing.T) {
	root, s, want := accepted(t)
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\nattempts: 5\n---\nThe goal.\n")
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
	if ev.Kind != "task" || !ev.Proves(git(t, root, "rev-parse", branch), a.Hash) || a.BaseCommit != ev.Commit {
		t.Errorf("evidence = %+v, approval %+v", ev, a)
	}
}

func TestApprove_AcceptedNoLongerPasses(t *testing.T) {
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
			root, s, _ := accepted(t)
			change(t, root)
			mustApprove(t, root)
			st, err := s.LoadTask("t")
			if want := (store.TaskState{Status: store.Pending, Attempt: 2}); err != nil || st != want {
				t.Errorf("state = %+v, %v; want %+v", st, err, want)
			}
			if _, err := s.LoadEvidence("t", 2); err == nil {
				t.Error("evidence saved for a task that is not accepted")
			}
		})
	}
}

// A changed task must pass the baseline again even if its new check would pass.
func TestApprove_AcceptedButTaskChanged(t *testing.T) {
	root, _, _ := accepted(t)
	write(t, filepath.Join(root, taskPath), task("Something else."))
	before := snapshot(t, root)
	_, err := approve(root, "y\n")
	wantError(t, err, "already passes")
	unchanged(t, root, before)
}

func TestApprove_PartWayFailureLeavesUnapproved(t *testing.T) {
	root, _ := newRepo(t)
	mustApprove(t, root)
	// The check puts a folder where the state file goes, so saving it fails.
	state := filepath.Join(root, ".draoi/goals/g/tasks/t/state.json")
	write(t, filepath.Join(root, "proof_test.sh"), "rm '"+state+"' && mkdir '"+state+"'\n"+proof)
	_, err := approve(root, "y\n")
	wantError(t, err, "state.json")
	if _, err := store.Open(root, "g").LoadApproval(); !errors.Is(err, store.ErrNotApproved) {
		t.Errorf("approval err = %v, want ErrNotApproved", err)
	}
}
