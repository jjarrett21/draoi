package engine

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jjarrett21/draoi/internal/gitx"
)

// together calls f from n goroutines at once, and waits for them.
func together(n int, f func(i int)) {
	var all sync.WaitGroup
	for i := range n {
		all.Add(1)
		go func() {
			defer all.Done()
			f(i)
		}()
	}
	all.Wait()
}

// bytewise writes one byte at a time, so that two writes at once get mixed.
type bytewise struct{ strings.Builder }

func (b *bytewise) Write(p []byte) (int, error) {
	for _, c := range p {
		b.WriteByte(c)
	}
	return len(p), nil
}

func TestTerminal_SaysWholeLines(t *testing.T) {
	t.Parallel()
	var out bytewise
	r := &run{out: &terminal{out: &out}}
	together(8, func(i int) {
		for range 50 {
			r.say("one of %d\ntwo of %d", i, i)
			r.say("")
			r.out.say("ended\n")
		}
	})
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	count := map[string]int{}
	for i, line := range lines {
		count[line]++
		if n, ok := strings.CutPrefix(line, "one of "); ok && !slices.Equal(lines[i+1:min(i+2, len(lines))], []string{"two of " + n}) {
			t.Fatalf("line %d is cut off from the next: %q", i, lines[i:min(i+2, len(lines))])
		}
	}
	if len(lines) != 1200 || len(count) != 17 || count["ended"] != 400 || count["two of 7"] != 50 {
		t.Errorf("%d lines: %v", len(lines), count)
	}
}

// While one task moves the goal branch, the others see it moved in full or not at all.
func TestBranch_MovedWhileOthersLook(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	first := git(t, root, "rev-parse", "HEAD")
	second := git(t, root, "commit-tree", first+"^{tree}", "-p", first, "-m", "x")
	git(t, root, "update-ref", goalBranch, first)
	b := &branch{repo: gitx.Repo{Root: root}, goal: "g"}
	if err := b.find(); err != nil || b.at() != first {
		t.Fatalf("found at %s: %v", b.at(), err)
	}
	together(4, func(i int) {
		for n := range 10 {
			if i == 0 {
				if err := b.move([]string{second, first}[n%2]); err != nil {
					t.Error(err)
				}
			} else if err := b.stayed(); err != nil {
				t.Error(err)
			}
		}
	})

	git(t, root, "update-ref", goalBranch, second)
	if err := b.stayed(); !errors.Is(err, errMoved) {
		t.Errorf("another's move is not seen: %v", err)
	}
	if err := b.move(git(t, root, "commit-tree", first+"^{tree}", "-m", "y")); err == nil || b.at() != first || tip(t, root) != second {
		t.Errorf("moved over another's move: at %s, %v", b.at(), err)
	}
}
