package gitx

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/jjarrett21/draoi/internal/safefile"
)

// Worktrees live in <cache>/<repo>/<name>, and their locks apart from them in
// <cache>/<repo>.locks/<name>.lock.

// CacheDir is the folder where this repo's worktrees live. It may not exist yet.
func (r Repo) CacheDir() (string, error) {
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

// realFolders fails if one of paths is there but is not a folder, or is reached
// through a link: Draoi would delete files at its target, or wait on a pipe.
func realFolders(paths ...string) error {
	for _, path := range paths {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a folder; remove it", path)
		}
		if real, err := filepath.EvalSymlinks(path); err != nil {
			return err
		} else if real != path {
			return fmt.Errorf("%s is now at %s; put it back", path, real)
		}
	}
	return nil
}

// registries has a lock for each repo, by its common folder. To add or list worktrees git
// reads the registration of every one, and fails on one that is half made or half gone.
// Nothing else is locked while one of these is held.
var registries sync.Map

func registry(common string) *sync.Mutex {
	mu, _ := registries.LoadOrStore(common, new(sync.Mutex))
	return mu.(*sync.Mutex)
}

func lockPath(cache, name string) string { return filepath.Join(cache+".locks", name+".lock") }

// AddWorktree checks commit out, detached, in a new folder under the cache.
//
// An flock keeps PruneWorktrees in other processes off the folder. It lasts
// only as long as the caller keeps remove: if remove is dropped, the garbage
// collector may release the lock while the folder is still in use.
func (r Repo) AddWorktree(commit string) (dir string, remove func() error, err error) {
	if commit, err = r.Resolve(commit); err != nil {
		return "", nil, err
	}
	common, err := r.CommonDir()
	if err != nil {
		return "", nil, err
	}
	cache, err := r.CacheDir()
	if err != nil {
		return "", nil, err
	}
	for _, d := range []string{cache, cache + ".locks"} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", nil, err
		}
	}
	if err := realFolders(cache, cache+".locks"); err != nil {
		return "", nil, err
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	name := hex.EncodeToString(b)
	dir = filepath.Join(cache, name)
	lock, err := lockFile(lockPath(cache, name), syscall.LOCK_EX)
	if err != nil {
		return "", nil, err
	}
	remove = func() error {
		mu := registry(common)
		mu.Lock()
		defer mu.Unlock()
		err := drop(common, dir)
		if err == nil {
			// The agent may have moved the folder, leaving a registration that
			// points elsewhere. It is still ours: nothing else has this name.
			err = os.RemoveAll(filepath.Join(common, "worktrees", name))
		}
		if err == nil {
			os.Remove(lockPath(cache, name))
			lock.Close()
		}
		return err
	}
	// Relative paths would hide the worktree from PruneWorktrees.
	mu := registry(common)
	mu.Lock()
	_, err = r.git("-c", "worktree.useRelativePaths=false", "worktree", "add", "--detach", dir, commit)
	mu.Unlock()
	if err != nil {
		return "", nil, errors.Join(err, remove())
	}
	return dir, remove, nil
}

// lockFile opens and flocks path, retrying if a holder deleted it meanwhile.
func lockFile(path string, how int) (*os.File, error) {
	for {
		// os.OpenFile sets close-on-exec, so an agent does not inherit the lock.
		f, err := safefile.Open(path, os.O_CREATE|os.O_RDWR, 0o600)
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

// registered returns the worktree folder that the registration admin names, or "".
func registered(admin string) string {
	file := filepath.Join(admin, "gitdir")
	if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	b, err := safefile.ReadFile(file, syscall.O_NOFOLLOW)
	if err != nil {
		return ""
	}
	path := strings.TrimRight(string(b), "\r\n")
	if !filepath.IsAbs(path) {
		path = filepath.Join(admin, path)
	}
	if path = filepath.Clean(path); filepath.Base(path) != ".git" {
		return ""
	}
	return filepath.Dir(path)
}

// registrations maps each real folder in .git/worktrees to the worktree it names.
func registrations(common string) (map[string]string, error) {
	parent := filepath.Join(common, "worktrees")
	entries, err := safefile.ReadDir(parent)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	found := map[string]string{}
	for _, e := range entries {
		admin := filepath.Join(parent, e.Name())
		if worktree := registered(admin); e.IsDir() && worktree != "" { // IsDir is false for a link
			found[admin] = worktree
		}
	}
	return found, nil
}

// under returns the first component of path below dir, or "" if path is not below it.
func under(dir, path string) string {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	if first == "." || first == ".." {
		return ""
	}
	return first
}

// RemoveAll is os.RemoveAll where an agent may have taken away the permissions of
// folders. It does not follow links.
func RemoveAll(path string) error {
	filepath.WalkDir(path, func(path string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			os.Chmod(path, 0o700) // a failure shows in os.RemoveAll
		}
		return nil
	})
	return os.RemoveAll(path)
}

// drop deletes the folder dir and every registration naming it or a folder in
// it, whatever state the agent left them in. git's own remove refuses locked or
// damaged worktrees. Registrations are chosen by what they name, never by their
// own name: the user may have a worktree with the same one.
func drop(common, dir string) error {
	cache := filepath.Dir(dir)
	if err := realFolders(cache, cache+".locks", filepath.Join(common, "worktrees")); err != nil {
		return err
	}
	if err := RemoveAll(dir); err != nil {
		return err
	}
	all, err := registrations(common)
	if err != nil {
		return err
	}
	for admin, worktree := range all {
		if worktree == dir || under(dir, worktree) != "" {
			if err := os.RemoveAll(admin); err != nil {
				return err
			}
		}
	}
	return nil
}

// PruneWorktrees removes the worktrees in this repo's cache folder that no live run holds.
func (r Repo) PruneWorktrees() error {
	common, err := r.CommonDir()
	if err != nil {
		return err
	}
	cache, err := r.CacheDir()
	if err != nil {
		return err
	}
	if err := realFolders(cache, cache+".locks"); err != nil {
		return err
	}
	names := map[string]bool{}
	for dir, suffix := range map[string]string{cache: "", cache + ".locks": ".lock"} {
		entries, err := safefile.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for _, e := range entries {
			names[strings.TrimSuffix(e.Name(), suffix)] = true
		}
	}
	// A cleared cache leaves registrations with no folder.
	all, err := registrations(common)
	if err != nil {
		return err
	}
	for _, worktree := range all {
		if name := under(cache, worktree); name != "" {
			names[name] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	if err := os.MkdirAll(cache+".locks", 0o700); err != nil {
		return err
	}
	var errs []error
	for name := range names {
		if name == "" || name == "." || name == ".." {
			continue // a stray ".lock" file must not point the delete at a parent folder
		}
		lock, err := lockFile(lockPath(cache, name), syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			continue // in use
		}
		if err == nil {
			if err = drop(common, filepath.Join(cache, name)); err == nil {
				err = os.Remove(lockPath(cache, name))
			}
			lock.Close()
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
