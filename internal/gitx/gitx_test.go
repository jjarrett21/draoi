package gitx

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const helperEnv = "GITX_TEST_HELPER"

// TestMain also lets the test binary stand in for a second Draoi process holding a worktree.
func TestMain(m *testing.M) {
	// Production drops inherited GIT_* variables, so config is cut off here instead.
	testEnv = []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	root := os.Getenv(helperEnv)
	if root == "" {
		os.Exit(m.Run())
	}
	r := Repo{Root: root}
	head, err := r.Head()
	if err == nil {
		var dir string
		if dir, _, err = r.AddWorktree(head); err == nil {
			fmt.Println(dir)
			time.Sleep(time.Minute)
		}
	}
	fmt.Println(err)
	os.Exit(1)
}

// git runs real git for the test's own setup, as the user or an agent would.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := tryGit(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func tryGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), testEnv...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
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

// newRepo makes a repo with one commit and points HOME, and so the cache folder, at a temporary place.
func newRepo(t *testing.T) Repo {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.name", "T")
	git(t, dir, "config", "user.email", "t@example.com")
	write(t, filepath.Join(dir, "base.txt"), "base\n")
	write(t, filepath.Join(dir, ".gitignore"), "*.ignored\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "base")
	r, err := Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func head(t *testing.T, r Repo) string {
	t.Helper()
	h, err := r.Head()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func worktree(t *testing.T, r Repo) (string, func() error) {
	t.Helper()
	dir, remove, err := r.AddWorktree(head(t, r))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := remove(); err != nil {
			t.Error(err)
		}
	})
	return dir, remove
}

func commitAll(t *testing.T, r Repo, dir string) string {
	t.Helper()
	c, err := r.CommitAll(dir, "attempt")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func changed(t *testing.T, r Repo, from, to string) []string {
	t.Helper()
	files, err := r.ChangedFiles(from, to)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func equal(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func show(t *testing.T, r Repo, commit, path string) string {
	t.Helper()
	return git(t, r.Root, "--no-replace-objects", "show", commit+":"+path)
}

func registered(t *testing.T, r Repo, dir string) bool {
	t.Helper()
	return strings.Contains(git(t, r.Root, "worktree", "list", "--porcelain"), dir)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestFind(t *testing.T) {
	r := newRepo(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(r.Root, link); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(r.Root, "sub", "f"), "")
	got, err := Find(filepath.Join(link, "sub"))
	if err != nil || got != r {
		t.Fatalf("got %v, %v, want %v", got, err, r)
	}
	if real, _ := filepath.EvalSymlinks(r.Root); real != r.Root {
		t.Fatalf("Root %s is not resolved", r.Root)
	}
	if _, err := Find(t.TempDir()); err == nil || !strings.Contains(err.Error(), "not a git repository") {
		t.Fatalf("outside a repo: %v", err)
	}
	empty := t.TempDir()
	git(t, empty, "init", "-q")
	e, err := Find(empty)
	if err != nil {
		t.Fatal(err)
	}
	if h, err := e.Head(); err == nil || h != "" {
		t.Fatalf("Head of empty repo: %q, %v", h, err)
	}
}

func TestInheritedGitVariablesDropped(t *testing.T) {
	r := newRepo(t)
	other := newRepo(t)
	t.Setenv("GIT_DIR", filepath.Join(other.Root, ".git"))
	t.Setenv("GIT_WORK_TREE", other.Root)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other.Root, "nope"))
	got, err := Find(r.Root)
	if err != nil || got != r {
		t.Fatalf("got %v, %v, want %v", got, err, r)
	}
}

func TestResolve(t *testing.T) {
	r := newRepo(t)
	h := head(t, r)
	got, err := r.Resolve("refs/heads/main")
	if err != nil || got != h || len(h) != 40 {
		t.Fatalf("got %q, %v, want %q", got, err, h)
	}
	for _, ref := range []string{"refs/heads/nope", "--all", "-q", ""} {
		if got, err := r.Resolve(ref); !errors.Is(err, ErrNoRef) || got != "" {
			t.Errorf("Resolve(%q) = %q, %v", ref, got, err)
		}
	}
	tree, err := r.Tree(h)
	if err != nil || tree != git(t, r.Root, "rev-parse", "HEAD^{tree}") {
		t.Fatalf("Tree: %q, %v", tree, err)
	}
}

func TestWorktree_IsCleanAndOutsideRepo(t *testing.T) {
	r := newRepo(t)
	write(t, filepath.Join(r.Root, "uncommitted.txt"), "x")
	dir, _ := worktree(t, r)
	if exists(filepath.Join(dir, "uncommitted.txt")) {
		t.Error("uncommitted file is in the worktree")
	}
	if strings.HasPrefix(dir, r.Root) {
		t.Errorf("%s is under %s", dir, r.Root)
	}
	if real, _ := filepath.EvalSymlinks(dir); real != dir {
		t.Errorf("%s is not resolved", dir)
	}
	cache, _ := os.UserCacheDir()
	cache, _ = filepath.EvalSymlinks(cache)
	if !strings.HasPrefix(dir, filepath.Join(cache, "draoi")) || len(filepath.Base(filepath.Dir(dir))) != 12 {
		t.Errorf("unexpected place %s", dir)
	}
	if _, err := tryGit(dir, "symbolic-ref", "-q", "HEAD"); err == nil {
		t.Error("worktree is not detached")
	}
	files, err := r.Dirty(dir)
	if err != nil || len(files) != 0 {
		t.Errorf("Dirty: %q, %v", files, err)
	}
	if _, _, err := r.AddWorktree("--force"); err == nil {
		t.Error("an option was accepted as a commit")
	}
}

func TestChangedFiles_OddNames(t *testing.T) {
	r := newRepo(t)
	from := head(t, r)
	dir, _ := worktree(t, r)
	for _, name := range []string{"a b.txt", `q"uote.txt`, "é.txt", "-dash"} {
		write(t, filepath.Join(dir, name), name)
	}
	equal(t, changed(t, r, from, commitAll(t, r, dir)), "-dash", "a b.txt", `q"uote.txt`, "é.txt")
}

func TestChangedFiles_RenameShowsBoth(t *testing.T) {
	r := newRepo(t)
	git(t, r.Root, "config", "diff.renames", "true")
	from := head(t, r)
	dir, _ := worktree(t, r)
	if err := os.Rename(filepath.Join(dir, "base.txt"), filepath.Join(dir, "moved.txt")); err != nil {
		t.Fatal(err)
	}
	equal(t, changed(t, r, from, commitAll(t, r, dir)), "base.txt", "moved.txt")
}

func TestChangedFiles_ModeOnly(t *testing.T) {
	r := newRepo(t)
	from := head(t, r)
	dir, _ := worktree(t, r)
	if err := os.Chmod(filepath.Join(dir, "base.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	equal(t, changed(t, r, from, commitAll(t, r, dir)), "base.txt")
}

func TestChangedFiles_SubmodulePointerDespiteIgnore(t *testing.T) {
	sub := newRepo(t)
	r := newRepo(t)
	git(t, r.Root, "submodule", "--quiet", "add", sub.Root, "sm")
	git(t, r.Root, "config", "-f", ".gitmodules", "submodule.sm.ignore", "all")
	git(t, r.Root, "config", "submodule.sm.ignore", "all")
	git(t, r.Root, "config", "diff.ignoreSubmodules", "all")
	git(t, r.Root, "add", "-A")
	git(t, r.Root, "commit", "-qm", "sm")
	from := head(t, r)
	dir, _ := worktree(t, r)
	// The agent initialises the submodule and moves it.
	git(t, dir, "submodule", "--quiet", "update", "--init")
	inner := filepath.Join(dir, "sm")
	git(t, inner, "-c", "user.name=a", "-c", "user.email=a@b", "commit", "-qm", "move", "--allow-empty")
	moved := commitAll(t, r, dir)
	equal(t, changed(t, r, from, moved), "sm")
	if err := os.RemoveAll(inner); err != nil {
		t.Fatal(err)
	}
	equal(t, changed(t, r, moved, commitAll(t, r, dir)), "sm")
}

func TestChangedFiles_RunsNoDiffPrograms(t *testing.T) {
	r := newRepo(t)
	from := head(t, r)
	mark := filepath.Join(t.TempDir(), "ran")
	git(t, r.Root, "config", "diff.external", "touch "+mark+" #")
	git(t, r.Root, "config", "diff.x.textconv", "touch "+mark+" #")
	dir, _ := worktree(t, r)
	write(t, filepath.Join(dir, ".gitattributes"), "* diff=x\n")
	write(t, filepath.Join(dir, "base.txt"), "new\n")
	equal(t, changed(t, r, from, commitAll(t, r, dir)), ".gitattributes", "base.txt")
	if exists(mark) {
		t.Error("a diff program ran")
	}
}

func TestCommitAll_AgentCommitted(t *testing.T) {
	r := newRepo(t)
	from := head(t, r)
	dir, _ := worktree(t, r)
	write(t, filepath.Join(dir, "committed.txt"), "c")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "agent")
	write(t, filepath.Join(dir, "loose.txt"), "l")
	write(t, filepath.Join(dir, "x.ignored"), "i")
	if err := os.Remove(filepath.Join(dir, "base.txt")); err != nil {
		t.Fatal(err)
	}
	c := commitAll(t, r, dir)
	equal(t, changed(t, r, from, c), "base.txt", "committed.txt", "loose.txt")
	if got := git(t, r.Root, "log", "-1", "--format=%an <%ae> %cn <%ce> %s", c); got != "Draoi <draoi@localhost> Draoi <draoi@localhost> attempt" {
		t.Errorf("commit is %q", got)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != c {
		t.Errorf("HEAD is %s, want %s", got, c)
	}
	if files, err := r.Dirty(dir); err != nil || len(files) != 0 {
		t.Errorf("Dirty after commit: %q, %v", files, err)
	}
	if again := commitAll(t, r, dir); again != c {
		t.Errorf("nothing changed, got a new commit %s", again)
	}
}

func TestCommitAll_LeavesTheAgentsBranch(t *testing.T) {
	r := newRepo(t)
	dir, _ := worktree(t, r)
	git(t, dir, "checkout", "-qb", "agent-branch")
	before := git(t, r.Root, "rev-parse", "agent-branch")
	write(t, filepath.Join(dir, "new.txt"), "n")
	c := commitAll(t, r, dir)
	if got := git(t, r.Root, "rev-parse", "agent-branch"); got != before || c == before {
		t.Errorf("branch moved from %s to %s (commit %s)", before, got, c)
	}
	if _, err := tryGit(dir, "symbolic-ref", "-q", "HEAD"); err == nil {
		t.Error("HEAD is not detached")
	}
	if show(t, r, c, "new.txt") != "n" {
		t.Error("new.txt not committed")
	}
}

func TestCommitAll_ConflictedMergeAndRebase(t *testing.T) {
	for _, op := range []string{"merge", "rebase"} {
		t.Run(op, func(t *testing.T) {
			r := newRepo(t)
			git(t, r.Root, "checkout", "-qb", "side")
			write(t, filepath.Join(r.Root, "base.txt"), "side\n")
			git(t, r.Root, "commit", "-qam", "side")
			git(t, r.Root, "checkout", "-q", "main")
			write(t, filepath.Join(r.Root, "base.txt"), "main\n")
			git(t, r.Root, "commit", "-qam", "main")
			dir, _ := worktree(t, r)
			if out, err := tryGit(dir, op, "side"); err == nil {
				t.Fatalf("no conflict: %s", out)
			}
			disk, err := os.ReadFile(filepath.Join(dir, "base.txt"))
			if err != nil || !strings.Contains(string(disk), "<<<<<<<") {
				t.Fatalf("%q, %v", disk, err)
			}
			c := commitAll(t, r, dir)
			if show(t, r, c, "base.txt") != strings.TrimSpace(string(disk)) {
				t.Error("commit does not hold the file on disk")
			}
			after, _ := os.ReadFile(filepath.Join(dir, "base.txt"))
			if string(after) != string(disk) {
				t.Error("file changed")
			}
		})
	}
}

func TestCommitAll_UntrustedIndex(t *testing.T) {
	r := newRepo(t)
	dir, _ := worktree(t, r)
	git(t, dir, "update-index", "--skip-worktree", "base.txt")
	write(t, filepath.Join(dir, "base.txt"), "hidden\n")
	admin := git(t, dir, "rev-parse", "--absolute-git-dir")
	write(t, filepath.Join(admin, "index.lock"), "")
	write(t, filepath.Join(admin, "HEAD.lock"), "")
	if got := show(t, r, commitAll(t, r, dir), "base.txt"); got != "hidden" {
		t.Errorf("base.txt is %q", got)
	}
}

func TestCommitAll_IgnoresDotGitInTheWorktree(t *testing.T) {
	r := newRepo(t)
	main := head(t, r)
	dir, _ := worktree(t, r)
	write(t, filepath.Join(dir, ".git"), "gitdir: "+filepath.Join(r.Root, ".git")+"\n")
	write(t, filepath.Join(dir, "new.txt"), "n")
	c := commitAll(t, r, dir)
	if got := git(t, r.Root, "symbolic-ref", "HEAD"); got != "refs/heads/main" || head(t, r) != main {
		t.Errorf("the user's HEAD moved: %s %s", got, head(t, r))
	}
	equal(t, changed(t, r, main, c), "new.txt")
	if _, err := r.CommitAll(r.Root, "m"); err == nil {
		t.Error("committed in a folder Draoi did not make")
	}
}

func TestCommitAll_IgnoresHooks(t *testing.T) {
	r := newRepo(t)
	mark := filepath.Join(t.TempDir(), "ran")
	script := "#!/bin/sh\ntouch " + mark + "\nexit 1\n"
	for _, hook := range []string{"pre-commit", "post-checkout", "reference-transaction", "fsmonitor"} {
		path := filepath.Join(r.Root, ".git", "hooks", hook)
		write(t, path, script)
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Set after the test's own git calls could trip over them.
	from := git(t, r.Root, "-c", "core.hooksPath=/dev/null", "rev-parse", "HEAD")
	git(t, r.Root, "config", "core.fsmonitor", filepath.Join(r.Root, ".git", "hooks", "fsmonitor"))
	git(t, r.Root, "config", "commit.gpgSign", "true")
	git(t, r.Root, "config", "gpg.program", filepath.Join(r.Root, ".git", "hooks", "pre-commit"))
	dir, _ := worktree(t, r)
	write(t, filepath.Join(dir, "new.txt"), "n")
	c := commitAll(t, r, dir)
	if _, err := r.Dirty(dir); err != nil {
		t.Fatal(err)
	}
	if err := r.MoveRef("refs/heads/draoi/g", c, ""); err != nil {
		t.Fatal(err)
	}
	equal(t, changed(t, r, from, c), "new.txt")
	if exists(mark) {
		t.Error("a hook or configured program ran")
	}
}

func TestReplaceRefsIgnored(t *testing.T) {
	r := newRepo(t)
	from := head(t, r)
	dir, _ := worktree(t, r)
	write(t, filepath.Join(dir, "base.txt"), "real\n")
	c := commitAll(t, r, dir)
	git(t, r.Root, "replace", c, from)
	equal(t, changed(t, r, from, c), "base.txt")
	check, remove, err := r.AddWorktree(c)
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	if b, _ := os.ReadFile(filepath.Join(check, "base.txt")); string(b) != "real\n" {
		t.Errorf("checkout holds %q", b)
	}
}

func TestMoveRef_RefusesIfMoved(t *testing.T) {
	r := newRepo(t)
	const ref = "refs/heads/draoi/g"
	a := head(t, r)
	write(t, filepath.Join(r.Root, "two"), "2")
	git(t, r.Root, "add", "-A")
	git(t, r.Root, "commit", "-qm", "two")
	b := head(t, r)

	if err := r.MoveRef(ref, a, ""); err != nil {
		t.Fatal(err)
	}
	if err := r.MoveRef(ref, b, ""); err == nil {
		t.Error("created a ref that exists")
	}
	if err := r.MoveRef(ref, a, b); err == nil {
		t.Error("moved a ref that was not at old")
	}
	if got, _ := r.Resolve(ref); got != a {
		t.Fatalf("ref at %s, want %s", got, a)
	}
	if err := r.MoveRef(ref, b, a); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Resolve(ref); got != b {
		t.Fatalf("ref at %s, want %s", got, b)
	}
	for _, bad := range [][3]string{
		{"-d", a, b}, {"HEAD", a, b}, {ref, "main", b}, {ref, a, "main"}, {ref, "", b},
		{ref, strings.Repeat("0", 40), b}, // git would delete the ref
	} {
		if err := r.MoveRef(bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("MoveRef%q accepted", bad)
		}
	}
}

func TestMoveRef_CheckedOut(t *testing.T) {
	r := newRepo(t)
	h := head(t, r)
	git(t, r.Root, "branch", "draoi/g")
	other := filepath.Join(t.TempDir(), "mine")
	git(t, r.Root, "worktree", "add", "-q", other, "draoi/g")
	real, _ := filepath.EvalSymlinks(other)
	if err := r.MoveRef("refs/heads/draoi/g", h, h); err == nil || !strings.Contains(err.Error(), real) {
		t.Fatalf("got %v, want an error naming %s", err, real)
	}
	if err := r.MoveRef("refs/heads/main", h, h); err == nil || !strings.Contains(err.Error(), r.Root) {
		t.Fatalf("main checkout: %v", err)
	}
	// Once the folder is gone nothing can be desynced.
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	if err := r.MoveRef("refs/heads/draoi/g", h, h); err != nil {
		t.Fatal(err)
	}
}

func TestMoveRef_SymbolicRefDoesNotMoveItsTarget(t *testing.T) {
	r := newRepo(t)
	a := head(t, r)
	git(t, r.Root, "checkout", "-qb", "work")
	git(t, r.Root, "symbolic-ref", "refs/heads/draoi/g", "refs/heads/main")
	write(t, filepath.Join(r.Root, "two"), "2")
	git(t, r.Root, "add", "-A")
	git(t, r.Root, "commit", "-qm", "two")
	_ = r.MoveRef("refs/heads/draoi/g", head(t, r), a) // either outcome is fine
	if got := git(t, r.Root, "rev-parse", "main"); got != a {
		t.Fatalf("main moved to %s", got)
	}
}

func TestDirty(t *testing.T) {
	r := newRepo(t)
	git(t, r.Root, "config", "status.showUntrackedFiles", "no")
	write(t, filepath.Join(r.Root, "new", "b"), "")
	write(t, filepath.Join(r.Root, "new", "a b"), "")
	write(t, filepath.Join(r.Root, "x.ignored"), "")
	git(t, r.Root, "mv", "base.txt", "z.txt")
	got, err := r.Dirty(filepath.Join(r.Root, "new"))
	if err != nil {
		t.Fatal(err)
	}
	equal(t, got, "base.txt", "new/a b", "new/b", "z.txt")
}

func TestRemove_Hostile(t *testing.T) {
	outside := t.TempDir()
	write(t, filepath.Join(outside, "keep"), "k")
	if err := os.Chmod(outside, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(outside, 0o755)

	cases := map[string]func(t *testing.T, r Repo, dir string){
		"locked": func(t *testing.T, r Repo, dir string) { git(t, r.Root, "worktree", "lock", dir) },
		"read-only": func(t *testing.T, r Repo, dir string) {
			write(t, filepath.Join(dir, "d", "e", "f"), "")
			for _, p := range []string{"d/e/f", "d/e", "d", "."} {
				if err := os.Chmod(filepath.Join(dir, p), 0o000); err != nil {
					t.Fatal(err)
				}
			}
		},
		"deleted": func(t *testing.T, r Repo, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		},
		"moved": func(t *testing.T, r Repo, dir string) {
			git(t, r.Root, "worktree", "move", dir, filepath.Join(t.TempDir(), "gone"))
		},
		"links out": func(t *testing.T, r Repo, dir string) {
			if err := os.Symlink(outside, filepath.Join(dir, "out")); err != nil {
				t.Fatal(err)
			}
		},
		"replaced by link": func(t *testing.T, r Repo, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, dir); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			dir, remove := worktree(t, r)
			damage(t, r, dir)
			for range 2 {
				if err := remove(); err != nil {
					t.Fatal(err)
				}
			}
			if exists(dir) || exists(dir+".lock") {
				t.Error("left in the cache folder")
			}
			if list := git(t, r.Root, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
				t.Errorf("still registered:\n%s", list)
			}
			if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o555 || !exists(filepath.Join(outside, "keep")) {
				t.Errorf("touched a folder outside: %v", err)
			}
		})
	}
}

func TestPruneWorktrees(t *testing.T) {
	r := newRepo(t)
	if err := r.PruneWorktrees(); err != nil {
		t.Fatal("with no cache folder:", err)
	}
	mine := filepath.Join(t.TempDir(), "mine")
	git(t, r.Root, "worktree", "add", "-q", "--detach", mine)

	// A second process holds one worktree.
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"="+r.Root)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	held := strings.TrimSpace(line)
	if err != nil || !exists(held) {
		t.Fatalf("helper said %q, %v", line, err)
	}
	cache := filepath.Dir(held)
	// Left by dead runs: a whole worktree, and one whose folder the OS cleared away.
	orphan := filepath.Join(cache, "orphan")
	git(t, r.Root, "worktree", "add", "-q", "--detach", orphan)
	git(t, r.Root, "worktree", "lock", orphan)
	cleared := filepath.Join(cache, "cleared")
	git(t, r.Root, "worktree", "add", "-q", "--detach", cleared)
	if err := os.RemoveAll(cleared); err != nil {
		t.Fatal(err)
	}

	if err := r.PruneWorktrees(); err != nil {
		t.Fatal(err)
	}
	if !exists(held) || !registered(t, r, held) {
		t.Fatal("removed a worktree another process is using")
	}
	for _, dir := range []string{orphan, cleared} {
		if exists(dir) || registered(t, r, dir) {
			t.Errorf("%s survived", dir)
		}
	}

	cmd.Process.Kill()
	cmd.Wait()
	if err := r.PruneWorktrees(); err != nil {
		t.Fatal(err)
	}
	if exists(held) || registered(t, r, held) || exists(held+".lock") {
		t.Error("a dead process's worktree survived")
	}
	if !exists(mine) || git(t, mine, "rev-parse", "HEAD") != head(t, r) {
		t.Error("the user's own worktree was touched")
	}
}

func TestPruneWorktrees_StrayLockNames(t *testing.T) {
	r := newRepo(t)
	dir, _ := worktree(t, r)
	cache := filepath.Dir(dir)
	neighbour := filepath.Join(filepath.Dir(cache), "other-repo", "keep")
	write(t, neighbour, "k")
	for _, name := range []string{".lock", "..lock", "...lock"} {
		write(t, filepath.Join(cache, name), "")
	}
	if err := r.PruneWorktrees(); err != nil {
		t.Fatal(err)
	}
	if !exists(neighbour) || !exists(filepath.Join(dir, "base.txt")) {
		t.Fatal("deleted more than a dead worktree")
	}
}

func TestCommitAll_WorktreeReplacedByLink(t *testing.T) {
	r := newRepo(t)
	dir, _ := worktree(t, r)
	outside := t.TempDir()
	write(t, filepath.Join(outside, "secret"), "s")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	if c, err := r.CommitAll(dir, "m"); err == nil {
		t.Errorf("committed files from outside the worktree: %s", c)
	}
}
