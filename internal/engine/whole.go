package engine

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/jjarrett21/draoi/internal/gitx"
)

// terminal is where a run tells the person how it goes. Several tasks can use it at once.
type terminal struct {
	mu  sync.Mutex
	out io.Writer
}

// say writes whole lines, in one write, so that no other line ends up inside them. What
// agents or files gave has to go through name, names, block or Visible first.
func (t *terminal) say(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if text == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.out.Write([]byte(strings.TrimSuffix(text, "\n") + "\n"))
}

// branch is the branch of a goal, as git has it and as Draoi left it. Several tasks can use
// it at once: while one moves it, no other sees it moved in one of the two alone.
type branch struct {
	repo gitx.Repo
	goal string

	mu  sync.Mutex
	tip string // where it is, as far as this run has moved it
}

func (b *branch) ref() string { return "refs/heads/draoi/" + b.goal }

// find takes the branch to be where it is now. Only before anything untrusted has run.
func (b *branch) find() (err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tip, err = b.repo.Resolve(b.ref())
	return err
}

// at is where Draoi left the branch.
func (b *branch) at() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tip
}

// look returns where git has the branch, and where Draoi left it.
func (b *branch) look() (at, tip string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	at, err = b.repo.Resolve(b.ref())
	return at, b.tip, err
}

var errMoved = errors.New("moved during the run")

// stayed fails if something else moved the branch.
func (b *branch) stayed() error {
	at, tip, err := b.look()
	if err == nil && at != tip {
		err = fmt.Errorf("it is now at %s: Draoi did not put it there", at)
	}
	if err != nil {
		return needsApproval{fmt.Errorf("branch draoi/%s %w: it was at %s: %w: look at it, then run \"draoi approve %s\"", b.goal, errMoved, tip, err, b.goal)}
	}
	return nil
}

// move has the branch at commit, unless it is there already. It fails if something else
// moved it.
func (b *branch) move(commit string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tip == commit {
		return nil
	}
	err := b.repo.MoveRef(b.ref(), commit, b.tip)
	if err != nil {
		// git can report a failure for a move that it made.
		if at, e := b.repo.Resolve(b.ref()); e != nil || at != commit {
			return err
		}
	}
	b.tip = commit
	return err
}
