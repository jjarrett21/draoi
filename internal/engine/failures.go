package engine

import (
	"crypto/sha256"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	hashChunk = 32 << 10 // how much of a check log is held at once
	maxNames  = 64       // worktrees one failure can name
	// matched holds every byte a worktree name or a duration can consist of.
	matched = "0123456789abcdef.mns\xc2\xb5"
)

var durations = regexp.MustCompile(`\d+(\.\d+)?(ms|µs|ns|s)\b`)

// failureHash identifies a failure by its whole reason and check log (nil for
// none), so that nothing cut from what is kept makes two look alike. What
// differs between identical failures is replaced: the random names of
// worktrees, wherever git or a check puts them, and durations.
func failureHash(reason string, log *io.SectionReader, worktree string) (string, error) {
	// A check has a worktree of its own, known only by the paths it prints.
	paths := regexp.MustCompile(regexp.QuoteMeta(filepath.Dir(worktree)) + `/([0-9a-f]{16})`)
	names := []string{filepath.Base(worktree), "<worktree>"}
	find := func(text []byte) {
		for _, m := range paths.FindAllSubmatch(text, -1) {
			// A name is listed once, or repeats of one would crowd out the next.
			if len(names) < 2*maxNames && !slices.Contains(names, string(m[1])) {
				names = append(names, string(m[1]), "<worktree>")
			}
		}
	}
	find([]byte(reason))
	buf := make([]byte, 2*hashChunk)
	if log != nil {
		// A path can lie across two reads, so each starts with the end of the last.
		overlap := len(filepath.Dir(worktree)) + 17
		for kept := 0; ; {
			n, err := io.ReadFull(log, buf[kept:])
			find(buf[:kept+n])
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			if err != nil {
				return "", err
			}
			kept = copy(buf, buf[len(buf)-min(overlap, len(buf)):])
		}
		if _, err := log.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
	}

	replace := strings.NewReplacer(names...)
	h := sha256.New()
	add := func(text string) {
		io.WriteString(h, durations.ReplaceAllLiteralString(replace.Replace(text), "<duration>"))
	}
	add(reason)
	h.Write([]byte{0})
	for kept := 0; log != nil; {
		n, err := io.ReadFull(log, buf[kept:])
		kept += n
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			add(string(buf[:kept]))
			break
		}
		if err != nil {
			return "", err
		}
		// Split after a byte that no name or duration holds, so none is split.
		cut := kept
		for cut > 0 && strings.IndexByte(matched, buf[cut-1]) >= 0 {
			cut--
		}
		if cut < kept/2 {
			cut = kept // a run this long is neither
		}
		add(string(buf[:cut]))
		kept = copy(buf, buf[cut:kept])
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
