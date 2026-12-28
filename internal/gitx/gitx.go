// Package gitx runs the git operations Draoi needs.
//
// Agents share the repo's .git folder, so Draoi reads nothing through their
// worktree's .git file or index, and turns off hooks, fsmonitor, signing and
// replace refs.
//
// Known limit: filter drivers and attributes written into .git by an agent are
// still applied, because users rely on their own (git-lfs, git-crypt).
package gitx

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// Repo is a working tree of the user's repo. Root comes from Find.
type Repo struct{ Root string }

var ErrNoRef = errors.New("no such ref")

// testEnv lets tests cut off global and system config; inherited GIT_* cannot.
var testEnv []string

var (
	safety = []string{
		"--no-replace-objects",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "commit.gpgSign=false",
		"-c", "core.sparseCheckout=false",
		"-c", "submodule.recurse=false",
	}
	identity = []string{
		"GIT_AUTHOR_NAME=Draoi", "GIT_AUTHOR_EMAIL=draoi@localhost",
		"GIT_COMMITTER_NAME=Draoi", "GIT_COMMITTER_EMAIL=draoi@localhost",
	}
	fullHash = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// run returns git's stdout without the final newline. Errors include its stderr.
func run(dir string, env []string, args ...string) (string, error) {
	cmd := exec.Command("git", slices.Concat(safety, args)...)
	cmd.Dir = dir
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	cmd.Env = append(append(cmd.Env, testEnv...), env...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

func (r Repo) git(args ...string) (string, error) { return run(r.Root, nil, args...) }

// Find returns the working tree holding dir, with symlinks resolved.
func Find(dir string) (Repo, error) {
	out, err := run(dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return Repo{}, fmt.Errorf("%s is not in a git working tree: %w", dir, err)
	}
	root, err := filepath.EvalSymlinks(out)
	return Repo{Root: root}, err
}

func (r Repo) Head() (string, error) {
	h, err := r.Resolve("HEAD")
	if errors.Is(err, ErrNoRef) {
		return "", fmt.Errorf("%s has no commits", r.Root)
	}
	return h, err
}

// Resolve returns the full hash of the commit ref names.
func (r Repo) Resolve(ref string) (string, error) {
	return r.verify(ref + "^{commit}")
}

func (r Repo) Tree(commit string) (string, error) { return r.verify(commit + "^{tree}") }

func (r Repo) verify(rev string) (string, error) {
	out, err := r.git("rev-parse", "--verify", "--quiet", "--end-of-options", rev)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", fmt.Errorf("%w: %s", ErrNoRef, rev)
	}
	return out, err
}

func (r Repo) commonDir() (string, error) {
	return r.git("rev-parse", "--path-format=absolute", "--git-common-dir")
}

// cacheDir is where this repo's worktrees live. It may not exist yet.
func (r Repo) cacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	base = filepath.Join(base, "draoi")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	if base, err = filepath.EvalSymlinks(base); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(r.Root))
	return filepath.Join(base, hex.EncodeToString(sum[:6])), nil
}

// AddWorktree checks commit out, detached, in a new folder under the cache.
// An flock beside the folder, held until remove, keeps PruneWorktrees off it.
func (r Repo) AddWorktree(commit string) (dir string, remove func() error, err error) {
	if commit, err = r.Resolve(commit); err != nil {
		return "", nil, err
	}
	common, err := r.commonDir()
	if err != nil {
		return "", nil, err
	}
	cache, err := r.cacheDir()
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return "", nil, err
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	dir = filepath.Join(cache, hex.EncodeToString(b))
	lock, err := lockFile(dir+".lock", syscall.LOCK_EX)
	if err != nil {
		return "", nil, err
	}
	remove = func() error {
		err := drop(common, dir)
		if err == nil {
			os.Remove(dir + ".lock")
			lock.Close()
		}
		return err
	}
	// Relative paths would hide the worktree from PruneWorktrees.
	if _, err := r.git("-c", "worktree.useRelativePaths=false", "worktree", "add", "--detach", dir, commit); err != nil {
		return "", nil, errors.Join(err, remove())
	}
	return dir, remove, nil
}

// lockFile opens and flocks path, retrying if a holder deleted it meanwhile.
func lockFile(path string, how int) (*os.File, error) {
	for {
		// os.OpenFile sets close-on-exec, so an agent does not inherit the lock.
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(f.Fd()), how); err != nil {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		held, err1 := f.Stat()
		named, err2 := os.Stat(path)
		if err1 == nil && err2 == nil && os.SameFile(held, named) {
			return f, nil
		}
		f.Close()
	}
}

// drop deletes a worktree Draoi made and its registration, whatever state the
// agent left them in. git's own remove refuses locked or damaged worktrees.
func drop(common, dir string) error {
	// Agents can take away write permission. WalkDir does not follow links.
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			os.Chmod(path, 0o700) // a failure shows in RemoveAll
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(common, "worktrees", filepath.Base(dir)))
}

// PruneWorktrees removes the worktrees in this repo's cache folder that no live run holds.
func (r Repo) PruneWorktrees() error {
	common, err := r.commonDir()
	if err != nil {
		return err
	}
	cache, err := r.cacheDir()
	if err != nil {
		return err
	}
	names := map[string]bool{}
	entries, err := os.ReadDir(cache)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		names[strings.TrimSuffix(e.Name(), ".lock")] = true
	}
	// A cleared cache leaves registrations with no folder.
	worktrees, err := r.worktrees()
	if err != nil {
		return err
	}
	for _, w := range worktrees {
		if filepath.Dir(w.path) == cache {
			names[filepath.Base(w.path)] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return err
	}
	var errs []error
	for name := range names {
		if name == "" || name == "." || name == ".." {
			continue // a stray ".lock" file must not point the delete at a parent folder
		}
		dir := filepath.Join(cache, name)
		lock, err := lockFile(dir+".lock", syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			continue // in use
		}
		if err == nil {
			if err = drop(common, dir); err == nil {
				err = os.Remove(dir + ".lock")
			}
			lock.Close()
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

type listed struct {
	path, branch string
	prunable     bool // the folder is gone
}

func (r Repo) worktrees() ([]listed, error) {
	out, err := r.git("worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var all []listed
	for _, field := range strings.Split(out, "\x00") {
		key, value, _ := strings.Cut(field, " ")
		switch {
		case key == "worktree":
			all = append(all, listed{path: value})
		case key == "branch":
			all[len(all)-1].branch = value
		case key == "prunable":
			all[len(all)-1].prunable = true
		}
	}
	return all, nil
}

// at returns the options that point git at the worktree dir. For one of
// Draoi's, the agent may have rewritten dir/.git, so it is not read.
func (r Repo) at(dir string) (args, env []string, ours bool, err error) {
	cache, err := r.cacheDir()
	if err != nil || filepath.Dir(dir) != cache {
		return []string{"-C", dir}, nil, false, err
	}
	common, err := r.commonDir()
	if err != nil {
		return nil, nil, false, err
	}
	admin := filepath.Join(common, "worktrees", filepath.Base(dir))
	args = []string{"--git-dir=" + admin, "--work-tree=" + dir, "-c", "core.bare=false"}
	return args, []string{"GIT_COMMON_DIR=" + common}, true, nil
}

// CommitAll commits everything not ignored in a worktree from AddWorktree, on
// top of its HEAD, and leaves HEAD detached there. No branch moves.
func (r Repo) CommitAll(dir, message string) (string, error) {
	at, env, ours, err := r.at(dir)
	if err != nil {
		return "", err
	}
	if !ours {
		return "", fmt.Errorf("%s is not a Draoi worktree", dir)
	}
	git := func(env []string, args ...string) (string, error) {
		return run(dir, env, append(slices.Clip(at), args...)...)
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("worktree %s is no longer a folder", dir) // a link would commit files from elsewhere
	}
	admin := strings.TrimPrefix(at[0], "--git-dir=")
	head, err := git(env, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}

	// A fresh index: the agent's may hold conflicts, a lock or skip-worktree bits.
	tmp, err := os.MkdirTemp("", "draoi-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	fresh := append(slices.Clip(env), "GIT_INDEX_FILE="+filepath.Join(tmp, "index"))
	if _, err := git(fresh, "read-tree", head); err != nil {
		return "", err
	}
	index, err := git(fresh, "ls-files", "-s", "-z")
	if err != nil {
		return "", err
	}
	if _, err := git(fresh, "add", "-A"); err != nil {
		return "", err
	}
	// Newer git's add skips submodules marked ignore=all; update-index does not.
	for _, entry := range nulList(index) {
		info, path, _ := strings.Cut(entry, "\t")
		if !strings.HasPrefix(info, "160000 ") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, path)); errors.Is(err, fs.ErrNotExist) {
			_, err = git(fresh, "update-index", "--force-remove", "--", path)
			if err != nil {
				return "", err
			}
		} else if _, err := os.Lstat(filepath.Join(dir, path, ".git")); err == nil {
			if _, err := git(fresh, "update-index", "--", path); err != nil {
				return "", err
			}
		} // else not initialised: keep the pointer
	}
	tree, err := git(fresh, "write-tree")
	if err != nil {
		return "", err
	}
	old, err := r.Tree(head)
	if err != nil {
		return "", err
	}
	commit := head
	if tree != old {
		if commit, err = git(append(slices.Clip(env), identity...), "commit-tree", tree, "-p", head, "-m", message); err != nil {
			return "", err
		}
	}

	// Detach at the commit and bring the worktree's own index up to it.
	for _, name := range []string{"HEAD.lock", "index.lock", "index"} {
		if err := os.Remove(filepath.Join(admin, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	if _, err := git(env, "update-ref", "--no-deref", "HEAD", commit); err != nil {
		return "", err
	}
	_, err = git(env, "read-tree", commit)
	return commit, err
}

// ChangedFiles lists the paths that differ between two commits' trees.
func (r Repo) ChangedFiles(from, to string) ([]string, error) {
	a, err := r.Tree(from)
	if err != nil {
		return nil, err
	}
	b, err := r.Tree(to)
	if err != nil {
		return nil, err
	}
	// diff-tree is plumbing: config cannot make it detect renames or run programs.
	out, err := r.git("diff-tree", "-r", "--name-only", "-z", "--no-renames",
		"--no-ext-diff", "--no-textconv", "--ignore-submodules=none", a, b)
	if err != nil {
		return nil, err
	}
	return nulList(out), nil
}

func nulList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\x00"), "\x00")
}

// MoveRef points ref at new if it is still at old. An empty old means ref must not exist.
func (r Repo) MoveRef(ref, new, old string) error {
	zero := strings.Repeat("0", len(new))
	if old == "" {
		old = zero
	} else if !fullHash.MatchString(old) {
		return fmt.Errorf("move %s: old %q is not a full hash", ref, old)
	}
	// A zero new would delete the ref.
	if !strings.HasPrefix(ref, "refs/") || !fullHash.MatchString(new) || new == zero {
		return fmt.Errorf("move %q to %q: want a refs/ name and a full hash", ref, new)
	}
	worktrees, err := r.worktrees()
	if err != nil {
		return err
	}
	for _, w := range worktrees {
		if w.branch == ref && !w.prunable {
			return fmt.Errorf("%s is checked out in %s; switch that worktree to another branch first", ref, w.path)
		}
	}
	// --no-deref: a symbolic ref planted here must not move its target.
	_, err = r.git("update-ref", "--no-deref", ref, new, old)
	return err
}

// Dirty lists the files in dir's worktree that differ from HEAD or are
// untracked and not ignored, relative to the worktree root.
func (r Repo) Dirty(dir string) ([]string, error) {
	at, env, _, err := r.at(dir)
	if err != nil {
		return nil, err
	}
	out, err := run(dir, env, append(at, "status", "--porcelain", "-z", "--no-renames",
		"--untracked-files=all", "--ignore-submodules=none")...)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range nulList(out) {
		files = append(files, entry[3:]) // after "XY "
	}
	slices.Sort(files)
	return files, nil
}
