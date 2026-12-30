package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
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
	r := &run{whole: &whole{out: &terminal{out: &out}}}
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

func TestPurse_SharedMoney(t *testing.T) {
	t.Parallel()
	p := newPurse(standard(), contract.Goal{GoalTimeout: time.Hour, BudgetUSD: 5})
	p.earlier(0, 1)
	now, cancel := context.WithCancel(context.Background())
	cancel() // so that no claim waits
	var mu sync.Mutex
	held := 0
	together(8, func(int) {
		for range 100 {
			share, _, ok, _ := p.claim(now)
			p.spent()
			if !ok {
				continue
			}
			mu.Lock()
			if held++; held > 1 || share != 4 {
				t.Errorf("%d agents hold money, one of them $%v", held, share)
			}
			held--
			mu.Unlock()
			p.settle(share, agent.Result{CostUSD: 9}) // was killed: not known
		}
	})

	first, _, _, _ := p.claim(now)
	if share, _, ok, _ := p.claim(now); ok || share != 0 {
		t.Errorf("$%v is given out twice", share)
	}
	if limit, _ := p.spent(); limit != "" {
		t.Errorf("reserved money ends the run: %s", limit)
	}
	p.settle(first, agent.Result{CostUSD: 1, CostKnown: true})
	if share, _, ok, _ := p.claim(now); !ok || share != 3 {
		t.Errorf("left $%v, %v", share, ok)
	} else {
		p.settle(share, agent.Result{CostUSD: 10, CostKnown: true}) // more than it had
	}
	if limit, _ := p.spent(); limit != "budget_usd" {
		t.Errorf("limit = %q with the money gone", limit)
	}
	if _, _, ok, _ := p.claim(now); ok {
		t.Error("an agent may start with no money left")
	}
	p.bound(contract.Goal{GoalTimeout: time.Hour})
	if share, _, ok, _ := p.claim(now); !ok || share != 0 {
		t.Errorf("no budget_usd gives $%v, %v", share, ok)
	}
}

func TestPurse_SharedTime(t *testing.T) {
	t.Parallel()
	p := newPurse(standard(), contract.Goal{GoalTimeout: time.Hour})
	p.earlier(90, 0)
	together(4, func(int) {
		if s := p.elapsed(); s < 90 || s > 150 {
			t.Errorf("elapsed = %v", s)
		}
		if limit, _ := p.spent(); limit != "" {
			t.Errorf("limit = %q", limit)
		}
	})
	p.bound(contract.Goal{GoalTimeout: 80 * time.Second})
	if limit, _ := p.spent(); limit != "goal_minutes" {
		t.Errorf("limit = %q", limit)
	}
}

// Every task saves the goal's record, and those that join change it.
func TestRecord_SavedByAll(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	first := git(t, root, "rev-parse", "HEAD")
	w := &whole{s: opened(root), purse: newPurse(standard(), contract.Goal{}), rec: store.Record{Tip: first}}
	together(4, func(i int) {
		r := &run{whole: w, task: contract.Task{ID: fmt.Sprintf("t%d", i)}, st: store.TaskState{Status: store.Pending}, tries: []tried{{}}}
		for range 5 {
			if _, err := r.landed(strings.Repeat(fmt.Sprint(i), 40)); err != nil {
				t.Error(err)
			}
		}
	})
	if at := recordedTip(t, root); at != w.rec.Tip || at == first {
		t.Errorf("saved %s, last joined %s", at, w.rec.Tip)
	}
}
