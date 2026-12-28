package engine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jjarrett21/draoi/internal/contract"
)

const (
	tailLines = 200
	tailBytes = 64 << 10
)

// prompt is what a worker is told. failure is the last failed attempt, or "".
func prompt(root string, task contract.Task, failure string) (string, error) {
	// Read just after the contract's hash was compared, with no agent running.
	dogma, err := os.ReadFile(filepath.Join(root, ".draoi/DOGMA.md"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var b strings.Builder
	if len(dogma) > 0 {
		fmt.Fprintf(&b, "%s\n\n", strings.TrimSpace(string(dogma)))
	}
	fmt.Fprintf(&b, "%s\n", task.Body)
	list := func(heading string, paths []string) {
		if len(paths) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n## %s\n", heading)
		for _, p := range paths {
			fmt.Fprintf(&b, "- %s\n", name(p))
		}
	}
	list("Paths you own: change nothing else", task.Owns)
	list("Proof files (read-only)", task.Proof)
	list("Read these", task.Reads)
	fmt.Fprintf(&b, "\n## The check\n%s", block([]byte(task.Check)))
	b.WriteString(`
## Rules
- Work only in this folder.
- Do not run "git init" or "git submodule update --init".
- Do not change proof files, .draoi/ or git settings.
- Draoi runs the check itself, so saying the work is done proves nothing.
`)
	if failure != "" {
		fmt.Fprintf(&b, "\n## Last failure\n%s", block([]byte(failure)))
	}
	return b.String(), nil
}

// tail returns the last 200 lines of the file at path and at most 64 KiB of it,
// starting at a line start where there is one.
func tail(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	// One byte more than is kept, to see whether the window starts a line.
	from := max(info.Size()-tailBytes-1, 0)
	b, err := io.ReadAll(io.NewSectionReader(f, from, tailBytes+1))
	if err != nil {
		return "", err
	}
	s := string(b)
	if len(s) > tailBytes {
		s = s[1:]
		if i := strings.IndexByte(s, '\n'); b[0] != '\n' && i >= 0 && i < len(s)-1 {
			s = s[i+1:]
		}
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines[max(len(lines)-tailLines, 0):], ""), nil
}
