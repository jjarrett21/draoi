// Package gitx runs the git operations Draoi needs.
//
// Agents share the repo's .git folder, so Draoi reads nothing through their
// worktree's .git file or index, and turns off hooks, fsmonitor, signing and
// replace refs.
//
// Filter drivers and attributes in .git are applied, because users rely on their
// own (git-lfs, git-crypt). SettingsFingerprint shows if an agent changed them.
package gitx

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jjarrett21/draoi/internal/safefile"
)

// Repo is a working tree of the user's repo. Root comes from Find.
type Repo struct {
	Root    string
	common  string // what CommonDir said when Find found it, or ""
	offline bool
}

var ErrNoRef = errors.New("no such ref")

// ErrNotFile means that a commit has a link, a folder or a submodule where a file was
// asked for.
var ErrNotFile = errors.New("not a regular file")

// ErrNotHere means that git lacks an object and would have to download it, which a Repo from
// Offline does not let it do. Its text says how a person can.
var ErrNotHere = errors.New("would have to download it")

// ErrRefAbove means that a ref has the name of a folder above the ref asked for, so git
// can keep no ref there. Its text says how to delete it.
var ErrRefAbove = errors.New("a ref is in the way")

// How long one git call may take: ReadLimit to read or list refs or resolve a commit,
// WorkLimit for every other call. Variables so that tests need not wait.
var (
	ReadLimit = 10 * time.Second
	WorkLimit = 10 * time.Minute
)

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
	// noFetch keeps git from downloading an object that it lacks: a remote in .git/config can
	// name any program for that, in any repo. The second is for git before 2.44, and allows
	// only a transport that nothing can name: with a known name, even "", a remote could
	// have it, and git would run git-remote-<name>, which an alias can be.
	noFetch  = []string{"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=" + unknown()}
	anyHash  = regexp.MustCompile(`\b([0-9a-f]{64}|[0-9a-f]{40})\b`)
	fullHash = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// run returns git's stdout without the final newline. Errors include its stderr.
// It gives up at the call's limit and stops git and what git started.
func run(dir string, env []string, args ...string) (string, error) {
	var out bytes.Buffer
	err := runTo(&out, dir, env, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// runTo is run with git's stdout written to out as it is.
func runTo(out io.Writer, dir string, env []string, args ...string) error {
	cmd := exec.Command("git", slices.Concat(safety, args)...)
	cmd.Dir = dir
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	cmd.Env = append(append(cmd.Env, testEnv...), env...)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := wait(cmd, limit(args)); err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// limit is how long git may take with args, which may start with global options.
func limit(args []string) time.Duration {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		if args[i] == "-c" {
			i++
		}
		i++
	}
	if i < len(args) && slices.Contains([]string{"rev-parse", "symbolic-ref", "for-each-ref"}, args[i]) {
		return ReadLimit
	}
	return WorkLimit
}

// wait runs cmd for at most limit, in a session of its own: what it starts can be
// stopped with it, and has no terminal to wait for an answer on.
func wait(cmd *exec.Cmd, limit time.Duration) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second // something that is left can hold the output
	// The session does not get the terminal's signals, so they are passed on.
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	got := make(chan os.Signal, 1)
	signal.Notify(got, signals...)
	defer signal.Stop(got)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	late := time.NewTimer(limit)
	defer late.Stop()
	for {
		select {
		case err := <-done:
			if errors.Is(err, exec.ErrWaitDelay) {
				return nil // git exited 0, and a helper of a filter still has its output
			}
			return err
		case s := <-got:
			syscall.Kill(-cmd.Process.Pid, s.(syscall.Signal))
		case <-late.C:
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			return fmt.Errorf("did not finish within %s", limit)
		}
	}
}

// Interrupted reports whether err is of a git that ended by a signal of the kind
// that is passed on to it.
func Interrupted(err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	ws := exit.Sys().(syscall.WaitStatus)
	return ws.Signaled() && slices.Contains([]syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}, ws.Signal())
}

func unknown() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Offline is r for as long as the person has not said yes: git downloads nothing.
func (r Repo) Offline() Repo {
	r.offline = true
	return r
}

func (r Repo) git(args ...string) (string, error) { return r.run(r.Root, nil, args...) }

func (r Repo) run(dir string, env []string, args ...string) (string, error) {
	if !r.offline {
		return run(dir, env, args...)
	}
	out, err := run(dir, slices.Concat(env, noFetch), args...)
	return out, r.explained(err)
}

func (r Repo) runTo(out io.Writer, dir string, env []string, args ...string) error {
	if !r.offline {
		return runTo(out, dir, env, args...)
	}
	return r.explained(runTo(out, dir, slices.Concat(env, noFetch), args...))
}

// explained is ErrNotHere instead of err if err is about an object that git would download.
func (r Repo) explained(err error) error {
	if err == nil || Interrupted(err) {
		return err
	}
	if away := r.away(anyHash.FindAllString(err.Error(), -1)); away != nil {
		return away
	}
	return err
}

// away returns ErrNotHere if git lacks one of hashes and knows where to download it.
func (r Repo) away(hashes []string) error {
	if len(hashes) == 0 {
		return nil
	}
	if _, err := run(r.Root, noFetch, "config", "--includes", "--get-regexp", `^(remote\..*\.(promisor|partialclonefilter)|extensions\.partialclone)$`); err != nil {
		return nil
	}
	for _, hash := range hashes {
		if _, err := run(r.Root, noFetch, "cat-file", "-e", hash); err != nil && !Interrupted(err) {
			return fmt.Errorf("git has no object %s and %w, which can run any program that .git/config names, so Draoi does not let it before you say yes. Look at \"git config --get-regexp ^remote\": if this is a partial clone of yours and all is as you set it up, run \"git cat-file -t %s\" to download it, then try again. If not, something else changed .git/config or a ref", hash, ErrNotHere, hash)
		}
	}
	return nil
}

// Find returns the working tree holding dir, with symlinks resolved.
func Find(dir string) (Repo, error) {
	out, err := run(dir, noFetch, "rev-parse", "--show-toplevel")
	if err != nil {
		return Repo{}, fmt.Errorf("%s is not in a git working tree: %w", dir, err)
	}
	root, err := filepath.EvalSymlinks(out)
	r := Repo{Root: root}
	if err == nil {
		r.common, _ = r.Offline().commonDir() // CommonDir asks again, and says what is wrong
	}
	return r, err
}

// Version returns the version of git, such as "2.50.1 (Apple Git-155)".
func (r Repo) Version() (string, error) {
	out, err := r.git("version")
	return strings.TrimPrefix(out, "git version "), err
}

func (r Repo) Head() (string, error) {
	h, err := r.Resolve("HEAD")
	if errors.Is(err, ErrNoRef) {
		return "", fmt.Errorf("%s has no commits", r.Root)
	}
	return h, err
}

// HeadBranch returns the ref that HEAD is on, or "" if it is detached.
func (r Repo) HeadBranch() (string, error) {
	out, err := r.git("symbolic-ref", "--quiet", "HEAD")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return out, err
}

// Resolve returns the full hash of the commit ref names.
func (r Repo) Resolve(ref string) (string, error) {
	return r.verify(ref + "^{commit}")
}

// CommitAt returns the commit whose hash is in ref, which Draoi wrote. ErrNoRef means
// that nothing at all is there and a ref can be made: whatever else there is, and a git
// that fails, is another error.
func (r Repo) CommitAt(ref string) (string, error) {
	common, err := r.CommonDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(common, filepath.FromSlash(ref))
	if err := realFolders(filepath.Dir(path)); err != nil {
		if aerr := r.above(ref); aerr != nil {
			err = aerr
		}
		return "", err
	}
	refs, err := r.Refs(ref)
	if err != nil {
		return "", err
	}
	at := refs[ref]
	if at == "" {
		// git lists no ref that it cannot read.
		if _, err := os.Lstat(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		} else if err == nil || len(refs) > 0 {
			return "", fmt.Errorf("%s is not a ref that git can read", path)
		}
		if err := r.above(ref); err != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: %s", ErrNoRef, ref)
	}
	if commit, err := r.Resolve(at); err != nil && !errors.Is(err, ErrNoRef) {
		return "", err
	} else if commit != at {
		return "", fmt.Errorf("%s holds %s, which git does not find as a commit", ref, at)
	}
	return at, nil
}

// above returns ErrRefAbove if git lists a ref, packed or not, with the name of a folder
// above ref. Draoi makes no such ref, so a person should see it: it is not deleted here.
func (r Repo) above(ref string) error {
	var parents []string
	for i := strings.LastIndex(ref, "/"); i > len("refs"); i = strings.LastIndex(ref[:i], "/") {
		parents = append(parents, ref[:i])
	}
	if len(parents) == 0 {
		return nil
	}
	refs, err := r.Refs(parents[len(parents)-1]) // the topmost: git lists it and all below it
	if err != nil {
		return err
	}
	for _, parent := range parents {
		if _, ok := refs[parent]; ok {
			// --no-deref: a symbolic ref planted there must not take its target with it.
			return fmt.Errorf("%w: %s is a ref that Draoi did not make, and git can keep no ref below it: look at it, then delete it with \"git update-ref --no-deref -d %s\"", ErrRefAbove, parent, parent)
		}
	}
	return nil
}

func (r Repo) Tree(commit string) (string, error) { return r.verify(commit + "^{tree}") }

func (r Repo) verify(rev string) (string, error) {
	out, err := r.git("rev-parse", "--verify", "--quiet", "--end-of-options", rev)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		if r.offline { // a ref can be there, and only what it names not
			ref, _, _ := strings.Cut(rev, "^{")
			if hash, err := run(r.Root, noFetch, "rev-parse", "--verify", "--quiet", "--end-of-options", ref); err == nil {
				if err := r.away([]string{hash}); err != nil {
					return "", err
				}
			}
		}
		return "", fmt.Errorf("%w: %s", ErrNoRef, rev)
	}
	if err == nil && !fullHash.MatchString(out) {
		err = fmt.Errorf("git rev-parse %s: not a hash: %q", rev, out)
	}
	return out, err
}

// CommonDir returns the git folder that all worktrees of the repo share.
func (r Repo) CommonDir() (string, error) {
	if info, err := os.Stat(r.common); err == nil && info.IsDir() { // else the repo was moved
		return r.common, nil
	}
	return r.commonDir()
}

func (r Repo) commonDir() (string, error) {
	return r.git("rev-parse", "--path-format=absolute", "--git-common-dir")
}

type listed struct {
	path, branch string
	prunable     bool // the folder is gone
}

func (r Repo) worktrees() ([]listed, error) {
	common, err := r.CommonDir()
	if err != nil {
		return nil, err
	}
	mu := registry(common)
	mu.Lock()
	out, err := r.git("worktree", "list", "--porcelain", "-z")
	mu.Unlock()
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

// at returns the absolute form of dir and how to point git, run there, at it.
// For one of Draoi's worktrees the agent may have rewritten dir/.git, so it is
// not read, and admin, its registration, must still be the one Draoi made.
func (r Repo) at(dir string) (abs, admin string, args, env []string, err error) {
	if abs, err = filepath.Abs(dir); err != nil {
		return
	}
	cache, err := r.CacheDir()
	if err != nil || filepath.Dir(abs) != cache {
		return
	}
	common, err := r.CommonDir()
	if err != nil {
		return
	}
	admin = filepath.Join(common, "worktrees", filepath.Base(abs))
	// A link to .git here would have Draoi write the user's HEAD and index.
	if info, e := os.Lstat(admin); e != nil || !info.IsDir() || registered(admin) != abs {
		err = fmt.Errorf("the git registration of %s was changed: %s", abs, admin)
		return
	}
	args = []string{"--git-dir=" + admin, "--work-tree=" + abs, "-c", "core.bare=false"}
	return abs, admin, args, []string{"GIT_COMMON_DIR=" + common}, nil
}

// CommitAll commits everything not ignored in a worktree from AddWorktree, on
// top of its HEAD, and leaves HEAD detached there. No branch moves. base is the
// commit the attempt started from.
//
// It returns an error rather than leave out a file it can see: one it cannot
// read, one in a submodule that is not initialised, or one behind a submodule
// pointer that is new or changed since base (a nested repo, or a moved
// submodule). Edits inside an initialised submodule are not captured.
func (r Repo) CommitAll(dir, base, message string) (string, error) {
	dir, admin, at, env, err := r.at(dir)
	if err != nil {
		return "", err
	}
	if admin == "" {
		return "", fmt.Errorf("%s is not a Draoi worktree", dir)
	}
	git := func(env []string, args ...string) (string, error) {
		return r.run(dir, env, append(slices.Clip(at), args...)...)
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("worktree %s is no longer a folder", dir) // a link would commit files from elsewhere
	}
	baseTree, err := r.Tree(base)
	if err != nil {
		return "", err
	}
	if err := r.resetWorktreeConfig(admin); err != nil {
		return "", err
	}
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
	links := gitlinks(index)
	ignored, err := git(fresh, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return "", err
	}
	nested, err := scan(dir, nulList(ignored), links)
	if err != nil {
		return "", err
	}
	if _, err := git(fresh, "add", "-A"); err != nil {
		return "", err
	}
	// Newer git's add skips submodules marked ignore=all; update-index does not.
	for path := range links {
		full := filepath.Join(dir, path)
		info, err := os.Lstat(full)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if _, err := git(fresh, "update-index", "--force-remove", "--", path); err != nil {
				return "", err
			}
		case err == nil && info.IsDir():
			// --git-dir stops the lookup falling through to the outer repo.
			if _, err := r.run(full, nil, "--git-dir=.git", "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
				if _, err := git(fresh, "update-index", "--", path); err != nil {
					return "", err
				}
				continue
			}
			// Not initialised, or no commit: git passes over any files here.
			inside, err := safefile.ReadDir(full)
			if err != nil || slices.ContainsFunc(inside, func(e fs.DirEntry) bool { return e.Name() != ".git" }) {
				return "", errors.Join(fmt.Errorf("files in submodule %s, which has no commit checked out, cannot be committed", path), err)
			}
		}
	}
	tree, err := git(fresh, "write-tree")
	if err != nil {
		return "", err
	}

	now, err := git(env, "ls-tree", "-r", "-z", tree)
	if err != nil {
		return "", err
	}
	was, err := git(env, "ls-tree", "-r", "-z", baseTree)
	if err != nil {
		return "", err
	}
	before := gitlinks(was)
	for path, entry := range gitlinks(now) {
		if before[path] != entry {
			return "", fmt.Errorf("%s is a new or moved submodule or nested repository: git would record a pointer, not its files", path)
		}
	}
	// ignore=all can make add skip a nested repo altogether.
	paths := nulList(now)
	for _, n := range nested {
		if !slices.ContainsFunc(paths, func(entry string) bool {
			_, path, _ := strings.Cut(entry, "\t")
			return strings.HasPrefix(path, n+"/")
		}) {
			return "", fmt.Errorf("%s is a nested repository: its files would not be committed", n)
		}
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
	if _, err := git(env, "read-tree", commit); err != nil {
		return "", err
	}
	return commit, nil
}

// resetWorktreeConfig gives the worktree the repo's config.worktree again, as
// git's worktree add does: the agent can write its own, for example to hide
// mode changes.
func (r Repo) resetWorktreeConfig(admin string) error {
	source, err := r.git("rev-parse", "--path-format=absolute", "--git-path", "config.worktree")
	if err != nil {
		return err
	}
	own := filepath.Join(admin, "config.worktree")
	if err := os.Remove(own); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	b, err := safefile.ReadFile(source, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := safefile.WriteNew(own, b, 0o644); err != nil {
		return err
	}
	// Either would point plain git in the worktree at the user's checkout.
	for _, key := range []string{"core.worktree", "core.bare"} {
		_, err := r.git("config", "--file", own, "--unset-all", key)
		var exit *exec.ExitError
		if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 5) { // 5: not set
			return err
		}
	}
	return nil
}

// gitlinks maps each submodule pointer in "ls-files -s -z" or "ls-tree -z"
// output to its mode and hash.
func gitlinks(listing string) map[string]string {
	links := map[string]string{}
	for _, entry := range nulList(listing) {
		if info, path, _ := strings.Cut(entry, "\t"); strings.HasPrefix(info, "160000 ") {
			links[path] = info
		}
	}
	return links
}

// scan fails on anything not ignored that cannot be read, since git add only
// warns about some of it and leaves it out. It returns the folders holding a
// repository of their own.
func scan(root string, ignored []string, links map[string]string) (nested []string, err error) {
	skip := map[string]bool{}
	for _, path := range ignored {
		skip[strings.TrimSuffix(path, "/")] = true
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if rel != "." && d != nil {
			if _, link := links[rel]; link || skip[rel] || d.Name() == ".git" {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if err == nil && d.IsDir() {
			if _, e := os.Lstat(filepath.Join(path, ".git")); e == nil && rel != "." {
				nested = append(nested, rel)
			}
		} else if err == nil {
			if _, err = d.Info(); err == nil && d.Type().IsRegular() {
				var f *os.File
				if f, err = safefile.Open(path, os.O_RDONLY, 0); err == nil {
					f.Close()
				}
			}
		}
		if err != nil {
			return fmt.Errorf("cannot read %s, so it would be left out of the commit: %w", rel, err)
		}
		return nil
	})
	return nested, err
}

// Descends reports whether ancestor is commit or in its history.
func (r Repo) Descends(commit, ancestor string) (bool, error) {
	_, err := r.git("merge-base", "--is-ancestor", ancestor, commit)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// MergeBase returns the commit where a and b parted, or "" if they share none.
func (r Repo) MergeBase(a, b string) (string, error) {
	// An agent can write both: a graft or a commit-graph that gives a other parents.
	out, err := r.run(r.Root, []string{"GIT_GRAFT_FILE=/dev/null"}, "-c", "core.commitGraph=false", "merge-base", a, b)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return out, err
}

// Above returns the first commit that came on top of base on the way to tip, going by first
// parents, or "" if there is none. Without a base it is the first of all.
func (r Repo) Above(base, tip string) (string, error) {
	of := []string{tip}
	if base != "" {
		of = append(of, "^"+base)
	}
	out, err := r.run(r.Root, []string{"GIT_GRAFT_FILE=/dev/null"}, slices.Concat([]string{"-c", "core.commitGraph=false", "rev-list", "--first-parent", "--reverse"}, of)...)
	first, _, _ := strings.Cut(out, "\n")
	return first, err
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

// Diff writes all that differs between two commits' trees to out, as a patch.
func (r Repo) Diff(from, to string, out io.Writer) error {
	a, err := r.Tree(from)
	if err != nil {
		return err
	}
	b, err := r.Tree(to)
	if err != nil {
		return err
	}
	// --text: an attribute can call a file binary, which would hide what is in it.
	return r.runTo(out, r.Root, nil, "diff-tree", "-r", "-p", "--text", "--no-color", "--no-renames",
		"--no-ext-diff", "--no-textconv", "--ignore-submodules=none", a, b)
}

func nulList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\x00"), "\x00")
}

// Files lists every file, symlink and submodule in commit.
func (r Repo) Files(commit string) ([]string, error) {
	tree, err := r.Tree(commit)
	if err != nil {
		return nil, err
	}
	out, err := r.git("ls-tree", "-r", "--name-only", "-z", tree)
	if err != nil {
		return nil, err
	}
	return nulList(out), nil
}

// File returns what a regular file at path holds in commit, and whether it is executable
// there. ErrNoRef means that there is no such file, ErrNotFile that it is something else.
func (r Repo) File(commit, path string) (data []byte, exec bool, err error) {
	out, err := r.git("ls-tree", "-l", "-z", "--full-tree", commit, "--", path)
	if err != nil {
		return nil, false, err
	}
	entry, _, _ := strings.Cut(out, "\t")
	fields := strings.Fields(entry) // mode, type, hash and size
	if len(fields) == 0 {
		return nil, false, fmt.Errorf("%w: %s in %s", ErrNoRef, path, commit)
	}
	if len(fields) != 4 || !strings.HasPrefix(fields[0], "100") {
		return nil, false, fmt.Errorf("%s in %s is %w", path, commit, ErrNotFile)
	}
	// No number if the object is missing: cat-file says so.
	if size, err := strconv.Atoi(fields[3]); err == nil && size > safefile.MaxFile {
		return nil, false, fmt.Errorf("%s in %s is too large", path, commit)
	}
	var b bytes.Buffer
	err = r.runTo(&b, r.Root, nil, "cat-file", "blob", fields[2])
	return b.Bytes(), fields[0] == "100755", err
}

// Conflict is the error of a Replay where both sides changed the same paths.
type Conflict struct {
	Paths []string
	err   error
}

func (c Conflict) Error() string { return c.err.Error() }
func (c Conflict) Unwrap() error { return c.err }

// Replay commits what from..commit changed on top of onto, which has what from has.
// Nothing is checked out. It is a Conflict if both changed the same path in two ways.
func (r Repo) Replay(commit, from, onto, message string) (string, error) {
	tmp, err := os.MkdirTemp("", "draoi-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env := append(slices.Clip(identity), "GIT_INDEX_FILE="+filepath.Join(tmp, "index"))
	if _, err := r.run(r.Root, env, "read-tree", "-i", "-m", "--aggressive", from, onto, commit); err != nil {
		return "", err
	}
	tree, err := r.run(r.Root, env, "write-tree") // fails on a path that did not merge
	if err != nil {
		if out, lerr := r.run(r.Root, env, "ls-files", "-u", "-z"); lerr == nil && out != "" {
			var paths []string
			for _, entry := range nulList(out) {
				_, path, _ := strings.Cut(entry, "\t")
				paths = append(paths, path)
			}
			return "", Conflict{slices.Compact(paths), err}
		}
		return "", err
	}
	return r.run(r.Root, env, "commit-tree", tree, "-p", onto, "-m", message)
}

// FileMode reports core.fileMode: whether git records the executable bit.
func (r Repo) FileMode() (bool, error) {
	out, err := r.git("config", "--type=bool", "--get", "core.filemode")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return true, nil // not set
	}
	return out != "false", err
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
	at, err := r.CheckedOut(ref)
	if err != nil {
		return err
	}
	if at != "" {
		return fmt.Errorf("%s is checked out in %s; switch that worktree to another branch first", ref, at)
	}
	// --no-deref: a symbolic ref planted here must not move its target.
	_, err = r.git("update-ref", "--no-deref", ref, new, old)
	return err
}

// Refs maps each ref under prefix to the hash in it, whether or not that is an object.
func (r Repo) Refs(prefix string) (map[string]string, error) {
	out, err := r.git("for-each-ref", "--format=%(objectname) %(refname)", prefix)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if hash, ref, ok := strings.Cut(line, " "); ok {
			refs[ref] = hash
		}
	}
	return refs, nil
}

// PutBack points ref at commit, whatever an agent left there: another commit, a link,
// bytes that git cannot read, a lock, a pipe that git would wait on, or refs below it.
func (r Repo) PutBack(ref, commit string) error {
	common, err := r.CommonDir()
	if err != nil {
		return err
	}
	path := filepath.Join(common, filepath.FromSlash(ref))
	if err := realFolders(filepath.Dir(path)); err != nil {
		return err
	}
	if err := RemoveAll(path); err != nil {
		return err
	}
	if err := RemoveAll(path + ".lock"); err != nil {
		return err
	}
	below, err := r.Refs(ref + "/")
	if err != nil {
		return err
	}
	for child := range below { // packed ones
		if _, err := r.git("update-ref", "--no-deref", "-d", child); err != nil {
			return err
		}
	}
	// Without a log, which something can be in the way of too.
	_, err = r.git("-c", "core.logAllRefUpdates=false", "update-ref", "--no-deref", ref, commit)
	return err
}

// CanPutBack returns an error if something that PutBack leaves alone is in the way of ref.
func (r Repo) CanPutBack(ref string) error {
	common, err := r.CommonDir()
	if err != nil {
		return err
	}
	if err := r.above(ref); err != nil {
		return err
	}
	parent := filepath.FromSlash(path.Dir(ref))
	if err := realFolders(filepath.Join(common, parent), filepath.Join(common, "logs", parent)); err != nil {
		return err
	}
	below, err := r.Refs(ref + "/")
	if err != nil || len(below) == 0 {
		return err
	}
	// To delete a packed ref, git makes these two files, and fails if they are there.
	for _, name := range []string{"packed-refs.lock", "packed-refs.new"} {
		file := filepath.Join(common, name)
		if _, err := os.Lstat(file); err == nil {
			return fmt.Errorf("%s is in the way, which a git that was stopped can leave behind: if no other git is at work in this repo, remove it", file)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// CheckedOut returns the folder of a worktree that has ref checked out, or "".
func (r Repo) CheckedOut(ref string) (string, error) {
	worktrees, err := r.worktrees()
	if err != nil {
		return "", err
	}
	for _, w := range worktrees {
		if w.branch == ref && !w.prunable {
			return w.path, nil
		}
	}
	return "", nil
}

// Dirty lists the files in dir's worktree that differ from HEAD or are
// untracked and not ignored, relative to the worktree root.
func (r Repo) Dirty(dir string) ([]string, error) {
	dir, _, at, env, err := r.at(dir)
	if err != nil {
		return nil, err
	}
	return r.dirty(dir, env, at, "none")
}

// DirtyUnfiltered is Dirty for the main worktree without running any filter, which can be an
// agent's. So a file that only a filter makes the same as in HEAD can be listed, and edits
// inside a submodule, which has filters of its own, are not.
func (r Repo) DirtyUnfiltered() ([]string, error) {
	out, err := r.git("config", "--includes", "--name-only", "-z", "--get-regexp", `^filter\.`)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // 1: there are none
		return nil, err
	}
	// Not with -c, which cannot name a filter that has a = in its name.
	var env []string
	n := 0
	for _, key := range nulList(out) {
		filter := key[:strings.LastIndex(key, ".")]
		for _, set := range [][2]string{{"clean", ""}, {"process", ""}, {"required", "false"}} {
			env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s.%s", n, filter, set[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n, set[1]))
			n++
		}
	}
	return r.dirty(r.Root, append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", n)), nil, "dirty")
}

func (r Repo) dirty(dir string, env, at []string, ignoreSubmodules string) ([]string, error) {
	out, err := r.run(dir, env, append(at, "status", "--porcelain", "-z", "--no-renames",
		"--untracked-files=all", "--ignore-submodules="+ignoreSubmodules)...)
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

// Untracked lists the files of the main worktree that git neither has nor ignores. No filter
// runs for it.
func (r Repo) Untracked() ([]string, error) {
	out, err := r.git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	return nulList(out), nil
}

// WorktreeHead returns the commit that HEAD of dir, a worktree from AddWorktree, is at.
func (r Repo) WorktreeHead(dir string) (string, error) {
	dir, _, at, env, err := r.at(dir)
	if err != nil {
		return "", err
	}
	return r.run(dir, env, append(at, "rev-parse", "--verify", "HEAD^{commit}")...)
}

// CheckoutConflicts lists the paths of commit that dir, a fresh checkout of it,
// does not hold as recorded: missing, of another type, or one file or symlink
// under two names because the disk does not tell them apart. Contents, permissions and
// timestamps are not looked at, so no filter or line ending setting matters.
func (r Repo) CheckoutConflicts(dir, commit string) ([]string, error) {
	dir, _, at, env, err := r.at(dir)
	if err != nil {
		return nil, err
	}
	if commit, err = r.Resolve(commit); err != nil {
		return nil, err
	}
	tree, err := r.git("ls-tree", "-r", "-t", "-z", commit)
	if err != nil {
		return nil, err
	}
	index, err := r.run(dir, env, append(at, "ls-files", "-t", "-z")...)
	if err != nil {
		return nil, err
	}
	skipped := map[string]bool{} // left out by sparse checkout
	for _, entry := range nulList(index) {
		if path, ok := strings.CutPrefix(entry, "S "); ok {
			skipped[path] = true
		}
	}

	var bad []string
	seen := map[[2]uint64]string{} // device and inode
	for _, entry := range nulList(tree) {
		info, path, _ := strings.Cut(entry, "\t")
		mode, _, _ := strings.Cut(info, " ")
		var want fs.FileMode // a regular file
		switch mode {
		case "040000", "160000":
			want = fs.ModeDir
		case "120000":
			want = fs.ModeSymlink
		}
		found, err := os.Lstat(filepath.Join(dir, path))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
			// A missing folder shows in the files under it, unless all are skipped.
			if mode != "040000" && !skipped[path] {
				bad = append(bad, path)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if found.Mode().Type() != want {
			bad = append(bad, path)
		}
		if want == fs.ModeDir {
			continue // folders that merge lose nothing by it; their files are compared
		}
		stat := found.Sys().(*syscall.Stat_t)
		id := [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}
		if other, ok := seen[id]; ok {
			bad = append(bad, other, path)
		}
		seen[id] = path
	}
	slices.Sort(bad)
	return slices.Compact(bad), nil
}

// SettingsFingerprint is a sha256 over the repo's settings that can make a
// checkout or commit differ from the real files. Compare it before and after an
// agent runs. branch.* and remote.* are left out: ordinary pushes change them.
func (r Repo) SettingsFingerprint() (string, error) {
	out, err := r.git("config", "--list", "--show-scope", "--includes", "-z")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fields := nulList(out) // scope, then "key\nvalue"
	set := map[string]bool{}
	for i := 0; i+1 < len(fields); i += 2 {
		key, _, _ := strings.Cut(fields[i+1], "\n")
		set[key] = true
		section, _, _ := strings.Cut(fields[i+1], ".")
		switch section {
		case "filter", "core", "include", "includeif", "diff", "merge", "extensions", "submodule":
			if fields[i] == "local" || fields[i] == "worktree" {
				fmt.Fprintf(h, "%q %q\n", fields[i], fields[i+1])
			}
		}
	}

	// Not CommonDir: what runs in the repo can have git take another folder.
	common, err := r.commonDir()
	if err != nil {
		return "", err
	}
	files := []string{filepath.Join(common, "info", "attributes"), filepath.Join(common, "info", "exclude")}
	for _, key := range []string{"core.excludesfile", "core.attributesfile"} {
		path := ""
		if set[key] { // git knows best which value counts, and what "~" is in it
			var exit *exec.ExitError
			if path, err = r.git("config", "--type=path", "--get", key); errors.As(err, &exit) && exit.ExitCode() == 1 {
				path = "" // not set any more
			} else if err != nil {
				return "", err
			} else if path != "" && !filepath.IsAbs(path) {
				path = filepath.Join(r.Root, path)
			}
		}
		files = append(files, path)
	}
	for _, path := range files {
		var b []byte
		if path != "" && path != os.DevNull { // how a user turns one off
			// Follows a link: the user's own files may be ones.
			if b, err = safefile.ReadFile(path, 0); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
		}
		fmt.Fprintf(h, "%q %d:%s\n", path, len(b), b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
