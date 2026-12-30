package engine

import (
	"fmt"
	"io"
	"strings"
	"sync"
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
