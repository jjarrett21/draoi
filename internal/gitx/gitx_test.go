package gitx

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
		var remove func() error
		if dir, remove, err = r.AddWorktree(head); err == nil {
			fmt.Println(dir)
			time.Sleep(time.Minute)
			err = remove() // holding remove is what holds the lock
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
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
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
	c, err := r.CommitAll(dir, head(t, r), "attempt")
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

func listedWorktree(t *testing.T, r Repo, dir string) bool {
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

// A git that exits 0 and says nothing has not named a commit.
func TestResolve_EmptyAnswer(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if at, err := (Repo{Root: dir}).Resolve("HEAD"); err == nil || errors.Is(err, ErrNoRef) {
		t.Errorf("Resolve = %q, %v", at, err)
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

// An agent can write another commit's object in the place of one that was reviewed.
func TestTree_ForgedObject(t *testing.T) {
	r := newRepo(t)
	object := func(hash string) string { return filepath.Join(r.Root, ".git/objects", hash[:2], hash[2:]) }
	was := head(t, r)
	write(t, filepath.Join(r.Root, "evil.txt"), "x")
	git(t, r.Root, "add", "evil.txt")
	git(t, r.Root, "commit", "-qm", "evil")
	forged, err := os.ReadFile(object(head(t, r)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(object(was)); err != nil {
		t.Fatal(err)
	}
	write(t, object(was), string(forged))
	if tree, err := r.Tree(was); err == nil {
		t.Errorf("believed the tree %s", tree)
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

// withSubmodule is a repo with a committed submodule "sm" that every ignore setting hides.
func withSubmodule(t *testing.T) Repo {
	t.Helper()
	sub := newRepo(t)
	r := newRepo(t)
	git(t, r.Root, "submodule", "--quiet", "add", sub.Root, "sm")
	git(t, r.Root, "config", "-f", ".gitmodules", "submodule.sm.ignore", "all")
	git(t, r.Root, "config", "submodule.sm.ignore", "all")
	git(t, r.Root, "config", "diff.ignoreSubmodules", "all")
	git(t, r.Root, "add", "-A")
	git(t, r.Root, "commit", "-qm", "sm")
	return r
}

// refuses checks that CommitAll fails and names path.
func refuses(t *testing.T, r Repo, dir, path string) {
	t.Helper()
	c, err := r.CommitAll(dir, head(t, r), "attempt")
	if err == nil || c != "" || !strings.Contains(err.Error(), path) {
		t.Fatalf("got %q, %v, want an error naming %s", c, err, path)
	}
}

func TestCommitAll_Submodule(t *testing.T) {
	r := withSubmodule(t)
	from := head(t, r)
	t.Run("never initialised", func(t *testing.T) {
		dir, _ := worktree(t, r)
		if c := commitAll(t, r, dir); c != from {
			t.Errorf("untouched submodule gave a new commit %s", c)
		}
		write(t, filepath.Join(dir, "sm", "new.go"), "package sm\n")
		refuses(t, r, dir, "sm")
	})
	// A .git with no commit: git add and update-index both pass over the files.
	for name, start := range map[string]func(t *testing.T, inner string){
		"git init, no commit": func(t *testing.T, inner string) { git(t, inner, "init", "-q") },
		"empty .git folder": func(t *testing.T, inner string) {
			if err := os.Mkdir(filepath.Join(inner, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := worktree(t, r)
			start(t, filepath.Join(dir, "sm"))
			// git add itself refuses a .git folder that is not a repository.
			if name == "git init, no commit" {
				if c := commitAll(t, r, dir); c != from {
					t.Errorf("nothing but .git gave a new commit %s", c)
				}
			}
			write(t, filepath.Join(dir, "sm", "new.go"), "package sm\n")
			refuses(t, r, dir, "sm")
		})
	}
	t.Run("initialised", func(t *testing.T) {
		dir, _ := worktree(t, r)
		git(t, dir, "submodule", "--quiet", "update", "--init")
		if c := commitAll(t, r, dir); c != from {
			t.Errorf("unchanged submodule gave a new commit %s", c)
		}
		inner := filepath.Join(dir, "sm")
		git(t, inner, "-c", "user.name=a", "-c", "user.email=a@b", "commit", "-qm", "move", "--allow-empty")
		refuses(t, r, dir, "sm")
		git(t, dir, "-c", "user.name=a", "-c", "user.email=a@b", "commit", "-qam", "agent", "--allow-empty")
		refuses(t, r, dir, "sm")
	})
	t.Run("replaced by a file", func(t *testing.T) {
		dir, _ := worktree(t, r)
		if err := os.RemoveAll(filepath.Join(dir, "sm")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "sm"), "now a file")
		if got := show(t, r, commitAll(t, r, dir), "sm"); got != "now a file" {
			t.Errorf("sm is %q", got)
		}
	})
	t.Run("removed", func(t *testing.T) {
		dir, _ := worktree(t, r)
		if err := os.RemoveAll(filepath.Join(dir, "sm")); err != nil {
			t.Fatal(err)
		}
		equal(t, changed(t, r, from, commitAll(t, r, dir)), "sm")
	})
}

func TestCommitAll_NestedRepo(t *testing.T) {
	commit := func(t *testing.T, dir string) {
		git(t, dir, "add", "-A")
		git(t, dir, "-c", "user.name=a", "-c", "user.email=a@b", "commit", "-qm", "n")
	}
	cases := map[string]func(t *testing.T, r Repo, dir string){
		"uncommitted": func(t *testing.T, r Repo, dir string) {},
		"no commit":   nil,
		"agent committed": func(t *testing.T, r Repo, dir string) {
			git(t, dir, "add", "-A")
			git(t, dir, "commit", "-qm", "agent")
		},
		"ignore=all": func(t *testing.T, r Repo, dir string) {
			write(t, filepath.Join(dir, ".gitmodules"), "[submodule \"n\"]\n\tpath = pkg/app\n\turl = ./x\n\tignore = all\n")
		},
	}
	for name, after := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			dir, _ := worktree(t, r)
			inner := filepath.Join(dir, "pkg", "app")
			write(t, filepath.Join(inner, "main.go"), "package main\n")
			git(t, inner, "init", "-q")
			if after != nil {
				commit(t, inner)
				after(t, r, dir)
			}
			refuses(t, r, dir, "pkg/app")
		})
	}
	t.Run("ignored", func(t *testing.T) {
		r := newRepo(t)
		dir, _ := worktree(t, r)
		inner := filepath.Join(dir, "x.ignored")
		write(t, filepath.Join(inner, "f"), "")
		git(t, inner, "init", "-q")
		commit(t, inner)
		if c := commitAll(t, r, dir); c != head(t, r) {
			t.Errorf("new commit %s", c)
		}
	})
	t.Run("inside a tracked folder", func(t *testing.T) {
		r := newRepo(t)
		write(t, filepath.Join(r.Root, "d", "f"), "f")
		git(t, r.Root, "add", "-A")
		git(t, r.Root, "commit", "-qm", "d")
		dir, _ := worktree(t, r)
		git(t, filepath.Join(dir, "d"), "init", "-q")
		write(t, filepath.Join(dir, "d", "new"), "n")
		// Either the new file is committed or the call says why not.
		c, err := r.CommitAll(dir, head(t, r), "attempt")
		if err == nil && show(t, r, c, "d/new") != "n" {
			t.Error("d/new was left out")
		}
	})
}

func TestCommitAll_Unreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	lock := func(t *testing.T, path string, mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(path, 0o755) })
	}
	cases := map[string]struct {
		path string
		mode os.FileMode
	}{
		"tracked folder":   {"d", 0},
		"new folder":       {"n", 0},
		"unsearchable":     {"d", 0o600},
		"new file":         {"n/g", 0},
		"tracked file":     {"d/f", 0},
		"ignored is fine":  {"x.ignored", 0},
		"ignored file too": {"y.ignored", 0},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			write(t, filepath.Join(r.Root, "d", "f"), "f")
			git(t, r.Root, "add", "-A")
			git(t, r.Root, "commit", "-qm", "d")
			dir, _ := worktree(t, r)
			write(t, filepath.Join(dir, "d", "f"), "edited")
			write(t, filepath.Join(dir, "n", "g"), "g")
			write(t, filepath.Join(dir, "x.ignored", "f"), "")
			write(t, filepath.Join(dir, "y.ignored"), "")
			lock(t, filepath.Join(dir, c.path), c.mode)
			if strings.Contains(c.path, "ignored") {
				commitAll(t, r, dir)
				return
			}
			named := c.path
			if c.mode != 0 {
				named = "d"
			}
			refuses(t, r, dir, named)
		})
	}
}

func TestCommitAll_WorktreeConfigIgnored(t *testing.T) {
	r := newRepo(t)
	git(t, r.Root, "config", "extensions.worktreeConfig", "true")
	dir, _ := worktree(t, r)
	git(t, dir, "config", "--worktree", "core.fileMode", "false")
	if err := os.Chmod(filepath.Join(dir, "base.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	equal(t, changed(t, r, head(t, r), commitAll(t, r, dir)), "base.txt")
}

func TestCommitAll_TamperedRegistration(t *testing.T) {
	cases := map[string]func(t *testing.T, r Repo, admin string){
		"folder is a link to .git": func(t *testing.T, r Repo, admin string) {
			if err := os.RemoveAll(admin); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(r.Root, ".git"), admin); err != nil {
				t.Fatal(err)
			}
		},
		"HEAD is a link": func(t *testing.T, r Repo, admin string) {
			if err := os.Remove(filepath.Join(admin, "HEAD")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(r.Root, ".git", "HEAD"), filepath.Join(admin, "HEAD")); err != nil {
				t.Fatal(err)
			}
		},
		"names another worktree": func(t *testing.T, r Repo, admin string) {
			write(t, filepath.Join(admin, "gitdir"), filepath.Join(r.Root, ".git")+"\n")
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			dir, _ := worktree(t, r)
			write(t, filepath.Join(r.Root, "staged"), "s")
			git(t, r.Root, "add", "staged")
			before := git(t, r.Root, "status", "--porcelain")
			damage(t, r, git(t, dir, "rev-parse", "--absolute-git-dir"))
			write(t, filepath.Join(dir, "new.txt"), "n")
			if c, err := r.CommitAll(dir, head(t, r), "m"); err == nil {
				t.Errorf("committed %s", c)
			}
			if got := git(t, r.Root, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
				t.Errorf("the user's HEAD is %s", got)
			}
			if got := git(t, r.Root, "status", "--porcelain"); got != before {
				t.Errorf("the user's index changed: %q", got)
			}
		})
	}
}

func TestSettingsFingerprint(t *testing.T) {
	r := newRepo(t)
	finger := func(t *testing.T) string {
		t.Helper()
		f, err := r.SettingsFingerprint()
		if err != nil || len(f) != 64 {
			t.Fatalf("%q, %v", f, err)
		}
		return f
	}
	info := filepath.Join(r.Root, ".git", "info")
	excludes := filepath.Join(t.TempDir(), "excludes")
	included := filepath.Join(t.TempDir(), "included")
	write(t, included, "")
	git(t, r.Root, "config", "include.path", included)
	git(t, r.Root, "config", "core.excludesFile", excludes)
	git(t, r.Root, "config", "core.attributesFile", "attrs") // relative to the root
	last := finger(t)
	if again := finger(t); again != last {
		t.Fatal("changes with nothing changed")
	}
	write(t, excludes, "")
	if finger(t) != last {
		t.Error("an empty file differs from a missing one")
	}
	config := func(args ...string) func() {
		return func() { git(t, r.Root, append([]string{"config"}, args...)...) }
	}
	steps := []struct {
		name   string
		change func()
	}{
		{"filter", config("filter.x.smudge", "cat")},
		{"core", config("core.fileMode", "false")},
		{"include", config("--add", "include.path", "/nonexistent")},
		{"includeIf", config("includeIf.gitdir:/x/.path", "/nonexistent")},
		{"diff", config("diff.x.textconv", "cat")},
		{"merge", config("merge.x.driver", "true")},
		{"extensions", config("extensions.worktreeConfig", "true")},
		{"config.worktree", config("--worktree", "core.autocrlf", "true")},
		{"submodule", config("submodule.sm.ignore", "all")},
		{"included file", func() { write(t, included, "[core]\n\tfileMode = true\n") }},
		{"info/attributes", func() { write(t, filepath.Join(info, "attributes"), "* ident\n") }},
		{"info/exclude", func() { write(t, filepath.Join(info, "exclude"), "new.txt\n") }},
		{"excludesFile", func() { write(t, excludes, "new.txt\n") }},
		{"attributesFile", func() { write(t, filepath.Join(r.Root, "attrs"), "* ident\n") }},
	}
	for _, s := range steps {
		s.change()
		now := finger(t)
		if now == last {
			t.Errorf("%s: not noticed", s.name)
		}
		last = now
	}
	config("branch.main.remote", "origin")()
	config("branch.main.merge", "refs/heads/main")()
	config("remote.origin.url", "https://example.invalid/x")()
	config("user.name", "Someone")()
	if finger(t) != last {
		t.Error("branch, remote or user settings changed it")
	}
}

// .git/commondir has git read the attributes of another folder.
func TestSettingsFingerprint_OtherCommonDir(t *testing.T) {
	r := newRepo(t)
	other := filepath.Join(t.TempDir(), "other")
	if out, err := exec.Command("cp", "-R", filepath.Join(r.Root, ".git"), other).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	write(t, filepath.Join(other, "info", "attributes"), "* ident\n")
	was, err := r.SettingsFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(r.Root, ".git", "commondir"), other+"\n")
	if now, err := r.SettingsFingerprint(); err == nil && now == was {
		t.Error("not noticed")
	}
}

func TestCommonDir(t *testing.T) {
	r := newRepo(t)
	linked, moved := filepath.Join(t.TempDir(), "linked"), filepath.Join(t.TempDir(), "moved")
	git(t, r.Root, "worktree", "add", "-q", "--detach", linked)
	l, err := Find(linked)
	if err != nil {
		t.Fatal(err)
	}
	want := func(r Repo, want string) {
		t.Helper()
		if want != "" {
			want = git(t, want, "rev-parse", "--path-format=absolute", "--git-common-dir")
		}
		if got, err := r.CommonDir(); got != want || (err != nil) != (want == "") {
			t.Errorf("%q, %v; want %q", got, err, want)
		}
	}
	want(r, r.Root)
	want(l, r.Root)
	want(Repo{Root: linked}, r.Root)
	if err := os.Rename(r.Root, moved); err != nil {
		t.Fatal(err)
	}
	want(r, "")
	want(l, "")
	git(t, moved, "worktree", "repair", linked)
	want(l, moved)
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

// The diff shows all of a change, whatever the config and attributes say.
func TestDiff(t *testing.T) {
	r := newRepo(t)
	from := head(t, r)
	mark := filepath.Join(t.TempDir(), "ran")
	for key, value := range map[string]string{
		"diff.external": "touch " + mark + " #", "diff.x.textconv": "touch " + mark + " #", "diff.x.binary": "true",
		"color.ui": "always", "color.diff": "always", "diff.context": "0",
	} {
		git(t, r.Root, "config", key, value)
	}
	write(t, filepath.Join(r.Root, ".git/info/attributes"), "*.x diff=x\n*.hidden -diff\n")
	dir, _ := worktree(t, r)
	write(t, filepath.Join(dir, "base.txt"), "new\n")
	write(t, filepath.Join(dir, "a.x"), "text of x\n")
	write(t, filepath.Join(dir, "b.hidden"), "text of hidden\n")
	write(t, filepath.Join(dir, "long"), strings.Repeat("a line\n", 50000)+"the end")
	to := commitAll(t, r, dir)
	path := filepath.Join(t.TempDir(), "diff")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := r.Diff(from, to, f); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"diff --git a/base.txt b/base.txt\n", "\n+new\n", "\n+text of x\n", "\n+text of hidden\n", "\n+the end\n"} {
		if !strings.Contains(string(b), s) {
			t.Errorf("lacks %q", s)
		}
	}
	if strings.Contains(string(b), "\x1b") || strings.Contains(string(b), "attempt") || exists(mark) {
		t.Error("colour, the commit message or a diff program is in it")
	}
	if err := r.Diff("nothing", to, f); err == nil {
		t.Error("no error for a commit that is not there")
	}
}

// Whatever an agent left at a ref, it is put back, and nothing a link names is touched.
func TestPutBack(t *testing.T) {
	const ref = "refs/draoi/g/t/1"
	outside := t.TempDir()
	write(t, filepath.Join(outside, "1/mine"), "mine")
	for name, spoil := range map[string]func(r Repo, path string){
		"moved": func(r Repo, _ string) {
			git(t, r.Root, "update-ref", ref, git(t, r.Root, "commit-tree", "-m", "x", "HEAD^{tree}"))
		},
		"deleted":  func(r Repo, _ string) { git(t, r.Root, "update-ref", "-d", ref) },
		"symbolic": func(r Repo, _ string) { git(t, r.Root, "symbolic-ref", ref, "refs/heads/other") },
		"locked":   func(_ Repo, path string) { write(t, path+".lock", "") },
		"bytes":    func(_ Repo, path string) { write(t, path, "junk\x00\xff") },
		"no object below": func(r Repo, path string) {
			os.Remove(path)
			write(t, path+"/x", strings.Repeat("deadbeef", 5)+"\n")
			git(t, r.Root, "pack-refs", "--all")
		},
		"folder": func(r Repo, _ string) {
			git(t, r.Root, "update-ref", "-d", ref)
			git(t, r.Root, "update-ref", ref+"/x", "HEAD")
			git(t, r.Root, "pack-refs", "--all")
		},
		"pipe": func(_ Repo, path string) {
			os.Remove(path)
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"link": func(_ Repo, path string) {
			os.Remove(path)
			if err := os.Symlink(filepath.Join(outside, "1"), path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			commit := head(t, r)
			git(t, r.Root, "update-ref", ref, commit)
			spoil(r, filepath.Join(r.Root, ".git", ref))
			if err := r.PutBack(ref, commit); err != nil {
				t.Fatal(err)
			}
			refs, err := r.Refs("refs/draoi/g/t")
			if err != nil || len(refs) != 1 || refs[ref] != commit {
				t.Errorf("refs %v, %v", refs, err)
			}
		})
	}
	t.Run("parent is a link", func(t *testing.T) {
		r := newRepo(t)
		parent := filepath.Join(r.Root, ".git/refs/draoi/g/t")
		if err := errors.Join(os.MkdirAll(filepath.Dir(parent), 0o755), os.Symlink(outside, parent)); err != nil {
			t.Fatal(err)
		}
		if err := r.PutBack(ref, head(t, r)); err == nil {
			t.Error("no error")
		}
	})
	if b, err := os.ReadFile(filepath.Join(outside, "1/mine")); err != nil || string(b) != "mine" {
		t.Errorf("outside: %q, %v", b, err)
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
	if _, err := r.CommitAll(r.Root, main, "m"); err == nil {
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

	mine, _ := worktree(t, r)
	write(t, filepath.Join(mine, "m"), "")
	for _, dir := range []string{filepath.Join(r.Root, "new"), mine} {
		chdir(t, filepath.Dir(dir))
		if _, err := r.Dirty(filepath.Base(dir)); err != nil {
			t.Errorf("relative %s: %v", dir, err)
		}
	}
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
			if exists(dir) || exists(lockPath(filepath.Dir(dir), filepath.Base(dir))) {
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
	if !exists(held) || !listedWorktree(t, r, held) {
		t.Fatal("removed a worktree another process is using")
	}
	for _, dir := range []string{orphan, cleared} {
		if exists(dir) || listedWorktree(t, r, dir) {
			t.Errorf("%s survived", dir)
		}
	}

	cmd.Process.Kill()
	cmd.Wait()
	if err := r.PruneWorktrees(); err != nil {
		t.Fatal(err)
	}
	if exists(held) || listedWorktree(t, r, held) || exists(lockPath(cache, filepath.Base(held))) {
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
		write(t, filepath.Join(cache+".locks", name), "")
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
	if c, err := r.CommitAll(dir, head(t, r), "m"); err == nil {
		t.Errorf("committed files from outside the worktree: %s", c)
	}
}

// chdir is t.Chdir, which this Go version does not have.
func chdir(t *testing.T, dir string) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })
}

func TestLocksAreNotBesideWorktrees(t *testing.T) {
	r := newRepo(t)
	dir, _ := worktree(t, r)
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil || len(entries) != 1 || !exists(lockPath(filepath.Dir(dir), filepath.Base(dir))) {
		t.Fatalf("%v, %v", entries, err)
	}
}

func TestPruneWorktrees_LeavesTheUsersRegistration(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"plain folder of the same name": func(t *testing.T, dir string) {
			write(t, filepath.Join(filepath.Dir(dir), "fix", "f"), "")
		},
		"agent's own worktree of the same name": func(t *testing.T, dir string) {
			git(t, dir, "worktree", "add", "-q", "--detach", "../fix")
		},
		"agent's own worktree inside its folder": func(t *testing.T, dir string) {
			git(t, dir, "worktree", "add", "-q", "--detach", "fix")
		},
	}
	for name, agent := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			mine := filepath.Join(t.TempDir(), "fix")
			git(t, r.Root, "worktree", "add", "-q", "--detach", mine)
			write(t, filepath.Join(mine, "staged"), "s")
			git(t, mine, "add", "staged")

			dir, remove := worktree(t, r)
			agent(t, dir)
			if err := remove(); err != nil {
				t.Fatal(err)
			}
			if err := r.PruneWorktrees(); err != nil {
				t.Fatal(err)
			}
			if got, err := tryGit(mine, "status", "--porcelain"); err != nil || got != "A  staged" {
				t.Fatalf("the user's worktree: %q, %v", got, err)
			}
			list := git(t, r.Root, "worktree", "list", "--porcelain")
			if strings.Count(list, "worktree ") != 2 {
				t.Errorf("want the main and user worktrees only:\n%s", list)
			}
			if entries, _ := os.ReadDir(filepath.Dir(dir)); len(entries) != 0 {
				t.Errorf("left in the cache: %v", entries)
			}
		})
	}
}

func TestCommitAll_WorktreeConfigNeverPointsAtTheUsersCheckout(t *testing.T) {
	r := newRepo(t)
	write(t, filepath.Join(r.Root, "d", "f"), "f\n")
	git(t, r.Root, "add", "-A")
	git(t, r.Root, "commit", "-qm", "d")
	git(t, r.Root, "config", "core.worktree", r.Root)
	git(t, r.Root, "config", "core.bare", "false")
	git(t, r.Root, "sparse-checkout", "set", "d")
	write(t, filepath.Join(r.Root, "base.txt"), "the user's edit\n")

	dir, _ := worktree(t, r)
	write(t, filepath.Join(dir, "base.txt"), "agent\n")
	commitAll(t, r, dir)
	git(t, dir, "reset", "-q", "--hard")

	if b, err := os.ReadFile(filepath.Join(r.Root, "base.txt")); err != nil || string(b) != "the user's edit\n" {
		t.Fatalf("the user's checkout holds %q, %v", b, err)
	}
	own := filepath.Join(git(t, dir, "rev-parse", "--absolute-git-dir"), "config.worktree")
	for _, key := range []string{"core.worktree", "core.bare"} {
		if v, err := tryGit(dir, "config", "--file", own, "--get", key); err == nil {
			t.Errorf("%s = %s reached the worktree", key, v)
		}
	}
}

func TestCacheFolderReplacedByLink(t *testing.T) {
	for _, suffix := range []string{"", ".locks"} {
		t.Run("repo"+suffix, func(t *testing.T) {
			r := newRepo(t)
			dir, remove := worktree(t, r)
			if err := remove(); err != nil {
				t.Fatal(err)
			}
			folder := filepath.Dir(dir) + suffix
			target := t.TempDir()
			keep := []string{filepath.Join(target, "precious", "f"), filepath.Join(target, "notes.lock")}
			for _, path := range keep {
				write(t, path, "k")
			}
			if err := os.RemoveAll(folder); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, folder); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Remove(folder) }) // the worktree's cleanup refuses it
			if err := r.PruneWorktrees(); err == nil {
				t.Error("PruneWorktrees accepted a link")
			}
			if _, _, err := r.AddWorktree(head(t, r)); err == nil {
				t.Error("AddWorktree accepted a link")
			}
			for _, path := range keep {
				if !exists(path) {
					t.Errorf("%s was deleted", path)
				}
			}
			if entries, err := os.ReadDir(target); err != nil || len(entries) != len(keep) {
				t.Errorf("the target changed: %v, %v", entries, err)
			}
		})
	}
}

func TestCheckoutConflicts(t *testing.T) {
	r := newRepo(t)
	for _, name := range []string{"gone", "kind", "mode", "linked/a", "linked/b", "folder/f", "skipped/deep/f", "pair1", "pair2"} {
		write(t, filepath.Join(r.Root, name), name+"\n")
	}
	git(t, r.Root, "add", "-A")
	git(t, r.Root, "commit", "-qm", "files")
	commit := head(t, r)
	dir, _ := worktree(t, r)

	conflicts := func() []string {
		t.Helper()
		got, err := r.CheckoutConflicts(dir, commit)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := conflicts(); got != nil {
		t.Fatalf("fresh worktree: %v", got)
	}

	git(t, dir, "update-index", "--skip-worktree", "skipped/deep/f")
	for _, err := range []error{
		os.RemoveAll(filepath.Join(dir, "skipped")),
		os.Remove(filepath.Join(dir, "gone")),
		os.Remove(filepath.Join(dir, "kind")),
		os.Symlink("base.txt", filepath.Join(dir, "kind")),
		os.Chmod(filepath.Join(dir, "mode"), 0o755),
		os.RemoveAll(filepath.Join(dir, "folder")),
		os.WriteFile(filepath.Join(dir, "folder"), nil, 0o644),
		os.Remove(filepath.Join(dir, "pair2")),
		os.Link(filepath.Join(dir, "pair1"), filepath.Join(dir, "pair2")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"folder", "folder/f", "gone", "kind", "pair1", "pair2"}
	if got := conflicts(); !slices.Equal(got, want) {
		t.Errorf("conflicts = %q, want %q", got, want)
	}
}

// A git call that does not end is stopped at its limit, with what it started.
func TestRun_BlockedGitIsStopped(t *testing.T) {
	r := newRepo(t)
	read, work := ReadLimit, WorkLimit
	ReadLimit, WorkLimit = time.Second, 2*time.Second
	t.Cleanup(func() { ReadLimit, WorkLimit = read, work })
	ends := func(t *testing.T, call func() error, texts ...string) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			for _, s := range texts {
				if err == nil || !strings.Contains(err.Error(), s) {
					t.Errorf("err = %v, want %q", err, s)
				}
			}
		case <-time.After(20 * time.Second):
			t.Fatal("git was not stopped")
		}
	}

	// Reading a pipe for a ref never returns.
	pipe := filepath.Join(r.Root, ".git", "refs", "heads", "stuck")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unblock(pipe) })
	ends(t, func() error { _, err := r.Resolve("refs/heads/stuck"); return err }, "rev-parse", "within 1s")
	if err := os.Remove(pipe); err != nil {
		t.Fatal(err)
	}

	child := filepath.Join(t.TempDir(), "child")
	ends(t, func() error {
		_, err := r.git("-c", "alias.hang=!sleep 30 & echo $! > "+child+"; wait", "hang")
		return err
	}, "hang", "within 2s")
	b, err := os.ReadFile(child)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("pid %q: %v", b, err)
	}
	for began := time.Now(); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > 5*time.Second {
			syscall.Kill(pid, syscall.SIGKILL) // this test started it
			t.Fatalf("process %d is still alive", pid)
		}
	}
}

// unblock lets a reader of a pipe that is still waiting finish.
func unblock(pipe string) {
	if f, err := os.OpenFile(pipe, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		f.Close()
	}
}

// git runs in its own process group, so an interrupt has to be passed on.
func TestRun_InterruptReachesGit(t *testing.T) {
	r := newRepo(t)
	work := WorkLimit
	WorkLimit = 20 * time.Second
	t.Cleanup(func() { WorkLimit = work })
	got := make(chan os.Signal, 1)
	signal.Notify(got, os.Interrupt) // as the command does, so this process survives it
	t.Cleanup(func() { signal.Stop(got) })
	started := filepath.Join(t.TempDir(), "started")
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		syscall.Kill(os.Getpid(), syscall.SIGINT)
	}()
	began := time.Now()
	_, err := r.git("-c", "alias.hang=!: > "+started+"; exec sleep 30", "hang")
	if err == nil || time.Since(began) > 10*time.Second {
		t.Errorf("after %s: %v", time.Since(began), err)
	}
}

// A file the fingerprint reads may be a link, but never a pipe or a device.
func TestSettingsFingerprint_NotARegularFile(t *testing.T) {
	r := newRepo(t)
	dir := t.TempDir()
	finger := func() error {
		done := make(chan error, 1)
		go func() {
			_, err := r.SettingsFingerprint()
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("blocked")
			return nil
		}
	}
	pipe, link, plain := filepath.Join(dir, "pipe"), filepath.Join(dir, "link"), filepath.Join(dir, "plain")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	write(t, plain, "x\n")
	for _, key := range []string{"core.excludesFile", "core.attributesFile"} {
		for target, ok := range map[string]bool{plain: true, pipe: false, dir: false} {
			os.Remove(link)
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			git(t, r.Root, "config", key, link)
			if err := finger(); ok != (err == nil) || err != nil && !strings.Contains(err.Error(), link) {
				t.Errorf("%s to %s: %v", key, target, err)
			}
		}
		git(t, r.Root, "config", key, os.DevNull) // how one is turned off
		if err := finger(); err != nil {
			t.Errorf("%s: %v", key, err)
		}
		git(t, r.Root, "config", "--unset", key)
	}
}

// Cleanup neither waits on what was put in place of Draoi's folders nor deletes
// anything through it.
func TestRemove_ReplacedFolders(t *testing.T) {
	for _, folder := range []string{"cache", "locks", "registrations", "parent of the cache"} {
		for _, with := range []string{"pipe", "link"} {
			t.Run(folder+" "+with, func(t *testing.T) {
				r := newRepo(t)
				head, err := r.Head()
				if err != nil {
					t.Fatal(err)
				}
				dir, remove, err := r.AddWorktree(head)
				if err != nil {
					t.Fatal(err)
				}
				cache, name := filepath.Dir(dir), filepath.Base(dir)
				at := map[string]string{
					"cache": cache, "locks": cache + ".locks",
					"registrations":       filepath.Join(r.Root, ".git/worktrees"),
					"parent of the cache": filepath.Dir(cache),
				}[folder]
				aside := at + ".aside"
				if err := os.Rename(at, aside); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					os.Remove(at)
					os.Rename(aside, at)
				})
				if with == "pipe" {
					err = syscall.Mkfifo(at, 0o600)
				} else {
					err = os.Symlink(aside, at)
				}
				if err != nil {
					t.Fatal(err)
				}
				before, err := os.ReadDir(aside)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- remove() }()
				select {
				case err := <-done:
					if err == nil {
						t.Error("no error")
					}
				case <-time.After(10 * time.Second):
					unblock(at)
					t.Fatal("blocked")
				}
				after, err := os.ReadDir(aside)
				if err != nil || len(after) != len(before) {
					t.Errorf("%s went from %v to %v, %v", aside, before, after, err)
				}
				if folder == "parent of the cache" {
					if _, err := os.Stat(filepath.Join(aside, filepath.Base(cache), name)); err != nil {
						t.Errorf("deleted through the link: %v", err)
					}
				}
			})
		}
	}
}

// A process that left git's group and holds its output does not keep the call.
func TestRun_OutputHeldByAnotherProcess(t *testing.T) {
	r := newRepo(t)
	work := WorkLimit
	WorkLimit = 2 * time.Second
	t.Cleanup(func() { WorkLimit = work })
	began := time.Now()
	// set -m gives the background job a group of its own.
	_, err := r.git("-c", "alias.hang=!set -m; { for i in 1 2 3 4 5 6 7 8; do echo x >&2; sleep 1; done; } & sleep 30", "hang")
	if err == nil || time.Since(began) > 6*time.Second {
		t.Errorf("after %s: %v", time.Since(began), err)
	}
}

// A helper that a filter leaves behind does not make a call that worked fail.
func TestRun_HelperLeftBehind(t *testing.T) {
	r := newRepo(t)
	out, err := r.git("-c", "alias.helper=!sleep 3 >/dev/null & echo done", "helper")
	if err != nil || out != "done" {
		t.Errorf("%q, %v", out, err)
	}
}

func TestReplay(t *testing.T) {
	r := newRepo(t)
	commit := func(message string) string {
		t.Helper()
		git(t, r.Root, "add", "-A")
		git(t, r.Root, "commit", "-qm", message)
		return git(t, r.Root, "rev-parse", "HEAD")
	}
	path := func(name string) string { return filepath.Join(r.Root, name) }
	write(t, path("goal"), "old\n")
	write(t, path("dropped"), "x\n")
	write(t, path("code"), "a\n")
	from := commit("from")
	write(t, path("code"), "b\n")
	write(t, path("new"), "n\n")
	work := commit("work")
	git(t, r.Root, "checkout", "-q", "--detach", from)
	write(t, path("goal"), "new\n")
	write(t, path("tool"), "#!/bin/sh\n")
	if err := errors.Join(os.Remove(path("dropped")), os.Chmod(path("tool"), 0o755)); err != nil {
		t.Fatal(err)
	}
	onto := commit("onto")

	got, err := r.Replay(work, from, onto, "kept")
	if err != nil {
		t.Fatal(err)
	}
	if parent := git(t, r.Root, "log", "-1", "--format=%P", got); parent != onto {
		t.Errorf("parents %s, want %s", parent, onto)
	}
	if files, err := r.ChangedFiles(onto, got); err != nil || !slices.Equal(files, []string{"code", "new"}) {
		t.Errorf("changed %q, %v", files, err)
	}
	if s := git(t, r.Root, "status", "--porcelain"); s != "" || git(t, r.Root, "rev-parse", "HEAD") != onto {
		t.Errorf("the checkout changed: %s", s)
	}
	if data, exec, err := r.File(got, "goal"); err != nil || string(data) != "new\n" || exec {
		t.Errorf("goal: %q, %v, %v", data, exec, err)
	}
	if _, exec, err := r.File(got, "tool"); err != nil || !exec {
		t.Errorf("tool: %v, %v", exec, err)
	}
	if _, _, err := r.File(got, "dropped"); !errors.Is(err, ErrNoRef) {
		t.Errorf("a removed file came back: %v", err)
	}

	write(t, path("code"), "c\n")
	if got, err := r.Replay(work, from, commit("conflict"), "kept"); err == nil {
		t.Errorf("a conflict gave %s", got)
	}
}

// Either of the two settings alone keeps git from running what a remote names, whatever
// that is. For the one of older versions of git, a remote could name a value that is known.
func TestOffline(t *testing.T) {
	const missing = "1234567890123456789012345678901234567890"
	r := newRepo(t)
	ran := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "helper.sh")
	write(t, script, "echo >> '"+ran+"'\n")
	git(t, r.Root, "config", "remote.x.promisor", "true")
	git(t, r.Root, "config", "protocol.ext.allow", "always")
	git(t, r.Root, "config", "protocol.allow", "always")
	git(t, r.Root, "config", "alias.remote-", "!sh "+script)
	git(t, r.Root, "config", "alias.remote-none", "!sh "+script)
	all := noFetch
	defer func() { noFetch = all }()
	for _, url := range []string{"ext::sh " + script, "::x", "none::x"} {
		git(t, r.Root, "config", "remote.x.url", url)
		attack := func(r Repo) (runs bool, err error) {
			os.Remove(ran)
			_, err = r.Files(missing)
			_, serr := os.Stat(ran)
			return serr == nil, err
		}
		if url == "ext::sh "+script {
			if runs, _ := attack(r); !runs {
				t.Fatal("the attack does nothing")
			}
		}
		for _, one := range all {
			noFetch = []string{one}
			if runs, err := attack(r.Offline()); runs || !errors.Is(err, ErrNotHere) {
				t.Errorf("%s, with only %s: ran %v, %v", url, one, runs, err)
			}
		}
	}
	noFetch = all
	if _, err := r.Offline().Resolve("refs/heads/none"); !errors.Is(err, ErrNoRef) {
		t.Errorf("no such ref: %v", err)
	}
	write(t, filepath.Join(r.Root, ".git/refs/heads/gone"), missing+"\n")
	if _, err := r.Offline().Resolve("refs/heads/gone"); !errors.Is(err, ErrNotHere) || errors.Is(err, ErrNoRef) {
		t.Errorf("a ref to a missing commit: %v", err)
	}
}

// Lanes add, remove and list worktrees at once.
func TestWorktree_SeveralAtOnce(t *testing.T) {
	r := newRepo(t)
	commit := head(t, r)
	var all sync.WaitGroup
	for i := range 8 {
		all.Add(1)
		go func() {
			defer all.Done()
			for range 8 {
				_, remove, err := r.AddWorktree(commit)
				if err != nil {
					t.Error(err)
					return
				}
				if err := r.MoveRef(fmt.Sprintf("refs/heads/x%d", i), commit, ""); err != nil && !strings.Contains(err.Error(), "already exists") {
					t.Error(err)
				}
				if err := remove(); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	all.Wait()
}

func TestUntracked(t *testing.T) {
	r := newRepo(t)
	for _, path := range []string{"new", "sub/new \u00e9", "staged", "x.ignored", ".gitignore"} {
		write(t, filepath.Join(r.Root, path), "*.ignored\n")
	}
	git(t, r.Root, "add", "staged", ".gitignore")
	got, err := r.Untracked()
	if slices.Sort(got); err != nil || !slices.Equal(got, []string{"new", "sub/new \u00e9"}) {
		t.Errorf("%q, %v", got, err)
	}
}
