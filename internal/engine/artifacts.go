package engine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/safefile"
)

// maxArtifact is the size of the largest artifact that is kept.
const maxArtifact = 10 << 20

// artifact is one file that a task check was to leave for the person.
type artifact struct {
	attempt    int
	path, copy string
	err        error // why there is no copy
}

// keepArtifacts copies the task's artifacts out of dir, where the task check of the
// current attempt ran. What goes wrong is only reported: they prove nothing.
func (r *run) keepArtifacts(dir string) {
	if len(r.task.Artifacts) == 0 {
		return
	}
	attempt := r.s.AttemptDir(r.task.ID, r.st.Attempt)
	to := filepath.Join(attempt, "artifacts")
	cleared := noLinks(r.repo.Root, attempt)
	if cleared == nil {
		cleared = gitx.RemoveAll(to) // whatever is there, a link included, is not Draoi's
	}
	for _, p := range r.task.Artifacts {
		a := artifact{attempt: r.st.Attempt, path: p, copy: filepath.Join(to, p), err: cleared}
		if a.err == nil {
			a.err = copyArtifact(dir, p, a.copy)
		}
		r.artifacts = append(r.artifacts, a)
	}
}

// noLinks fails if a folder between root and dir, or dir itself, is a symlink: an agent
// can plant one, and what is cleared under it would be somewhere else.
func noLinks(root, dir string) error {
	for ; dir != root && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if info, err := os.Lstat(dir); err != nil {
			return err
		} else if !info.IsDir() {
			return fmt.Errorf("%s is not a folder", dir)
		}
	}
	return nil
}

func copyArtifact(dir, rel, to string) error {
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return errors.New("the check replaced its worktree")
	}
	info, err := lstat(dir, rel)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("the check left no such file")
	}
	if err != nil {
		return err
	}
	f, err := safefile.Open(filepath.Join(dir, rel), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	// A folder above it can have become a link since lstat.
	if now, err := f.Stat(); err != nil || !os.SameFile(info, now) {
		return errors.Join(errors.New("it changed while it was copied"), err)
	}
	// One byte more than is kept: the file can grow meanwhile.
	b, err := io.ReadAll(io.LimitReader(f, maxArtifact+1))
	if err != nil {
		return err
	}
	if len(b) > maxArtifact {
		return fmt.Errorf("it is larger than %d MiB", maxArtifact>>20)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	return replace(to, string(b))
}

func (r *run) reportArtifacts(b *strings.Builder) {
	if len(r.task.Artifacts) == 0 {
		return
	}
	b.WriteString("\n## Artifacts\nFiles that the task check left, for you to look at; not proof.\n")
	for _, a := range r.artifacts {
		if a.err != nil {
			fmt.Fprintf(b, "- attempt %d: %s was not kept: %s\n", a.attempt, name(a.path), name(a.err.Error()))
		} else {
			fmt.Fprintf(b, "- attempt %d: %s\n", a.attempt, name(a.copy))
		}
	}
	if len(r.artifacts) == 0 {
		b.WriteString("None: no task check finished in this run.\n")
	}
}

// covered lists the requirements of g that t covers, one a line.
func covered(g contract.Goal, t contract.Task) []string {
	var list []string
	for _, q := range g.Requirements {
		if slices.Contains(t.Covers, q.ID) {
			list = append(list, q.ID+": "+q.Text)
		}
	}
	return list
}

// reportRequirements shows each requirement with what supports it. accepted is the
// commit that was accepted, or "".
func (r *run) reportRequirements(b *strings.Builder, accepted string) {
	if len(r.g.Requirements) == 0 {
		return
	}
	if accepted == "" {
		accepted = "not shown yet"
	}
	b.WriteString("\n## Requirements\n")
	for _, q := range r.g.Requirements { // the one task covers them all
		fmt.Fprintf(b, "- %s: %s\n  check: %s\n  commit: %s\n", q.ID, name(q.Text), name(r.task.Check), accepted)
	}
}
