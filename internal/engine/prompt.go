package engine

import (
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/jjarrett21/draoi/internal/contract"
)

const (
	tailLines   = 200
	tailBytes   = 64 << 10
	reasonBytes = 8 << 10
)

// prompt is what a worker is told. dogma and task come from the verified copy of
// the contract; failure is the last failed attempt, or "".
func prompt(dogma []byte, task contract.Task, failure string) string {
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
	return b.String()
}

// tail returns the end of f, made visible and then cut to 200 lines and 64 KiB,
// starting at a line start where there is one, and says so if it cut. It reads
// the open file, since a check can swap another, or a pipe, in at its path.
func tail(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	// One byte more than is kept, to see whether the window starts a line.
	// Making text visible only grows it, apart from CRLF becoming LF.
	from := max(info.Size()-tailBytes-1, 0)
	b, err := io.ReadAll(io.NewSectionReader(f, from, tailBytes+1))
	if err != nil {
		return "", err
	}
	s := Visible(string(b))
	at := max(len(s)-tailBytes, 0)
	if from > 0 {
		at = max(at, 1)
	}
	cut := at > 0
	if cut {
		if i := strings.IndexByte(s[at:], '\n'); s[at-1] != '\n' && i >= 0 && at+i < len(s)-1 {
			at += i + 1
		}
		for at < len(s) && !utf8.RuneStart(s[at]) {
			at++
		}
		s = s[at:]
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > tailLines {
		lines, cut = lines[len(lines)-tailLines:], true
	}
	s = strings.Join(lines, "")
	if cut {
		s = "[cut: only the end of the output is shown]\n" + s
	}
	return s, nil
}

// head returns the start of a failure's reason, which an agent can make as long
// as it likes, and says so if it cut.
func head(reason string) string {
	if len(reason) <= reasonBytes {
		return reason
	}
	at := reasonBytes
	for !utf8.RuneStart(reason[at]) {
		at--
	}
	return reason[:at] + "\n[cut: the rest of the reason is left out]"
}
