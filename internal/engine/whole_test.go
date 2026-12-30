package engine

import (
	"slices"
	"strings"
	"sync"
	"testing"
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
