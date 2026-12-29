package contract

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
)

// LF folds line endings: a worktree checkout may turn LF into CRLF (core.autocrlf).
func LF(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }

// Hash is the sha256 of every file the user approved, as found under root.
// It does not assume the files there have been validated.
func Hash(root string, g Goal) (string, error) {
	files := append(g.ProofFiles(), configFile, dogmaFile, goalFile(g.ID))
	for _, t := range g.Tasks {
		files = append(files, taskFile(g.ID, t.ID))
	}
	slices.Sort(files)

	h := sha256.New()
	for _, file := range slices.Compact(files) {
		b, err := readRegular(root, file)
		if file == dogmaFile && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		b = LF(b)
		// The length keeps bytes from moving between files without changing the hash.
		fmt.Fprintf(h, "%s\x00%d\x00", file, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
