// Package review reads what a reviewing agent found.
package review

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/jjarrett21/draoi/internal/safefile"
	"github.com/jjarrett21/draoi/internal/store"
)

const (
	Dir  = ".draoi-review"
	File = Dir + "/findings.json"
)

var Kinds = []string{"wrong-result", "crash", "data-loss", "security", "missing-requirement", "broken-caller", "test-gap", "standards"}

const (
	maxFile      = 256 << 10
	maxFindings  = 50
	maxSituation = 4 << 10
	maxScript    = 16 << 10
)

// Read returns the findings in the file under root, numbered for attempt. The
// reviewer wrote it, so anything that is not exactly the format is an error.
func Read(root string, attempt int) ([]store.Finding, error) {
	b, err := readFile(root)
	if err != nil {
		return nil, err
	}
	list, err := parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", File, err)
	}
	findings := make([]store.Finding, len(list))
	for i, m := range list {
		f, err := toFinding(m)
		if err != nil {
			return nil, fmt.Errorf("%s: finding %d: %w", File, i+1, err)
		}
		f.ID = fmt.Sprintf("%d-%d", attempt, i+1)
		findings[i] = f
	}
	return findings, nil
}

func readFile(root string) ([]byte, error) {
	// O_NOFOLLOW below covers only the last part of the path.
	info, err := os.Lstat(filepath.Join(root, Dir))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsDir() {
		return nil, fmt.Errorf("%s is not a folder", Dir)
	}
	f, err := safefile.Open(filepath.Join(root, File), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err == nil && len(b) > maxFile {
		err = fmt.Errorf("%s is larger than %d bytes", File, maxFile)
	}
	return b, err
}

// parse reads {"findings": [...]} token by token: a struct or map would take a
// key in another case or repeated.
func parse(b []byte) ([]map[string]*string, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("not valid UTF-8")
	}
	wrong := errors.New(`want one JSON object with only the key "findings", holding a list`)
	dec := json.NewDecoder(bytes.NewReader(b))
	for _, want := range []json.Token{json.Delim('{'), "findings"} {
		if t, err := dec.Token(); err != nil || t != want {
			return nil, wrong
		}
	}
	var list []map[string]*string
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("%w: %w", wrong, err)
	}
	if t, err := dec.Token(); list == nil || err != nil || t != json.Delim('}') {
		return nil, wrong
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, wrong
	}
	if len(list) > maxFindings {
		return nil, fmt.Errorf("more than %d findings", maxFindings)
	}
	return list, nil
}

func toFinding(m map[string]*string) (store.Finding, error) {
	var f store.Finding
	fields := map[string]*string{"severity": &f.Severity, "kind": &f.Kind, "file": &f.File, "situation": &f.Situation, "script": &f.Script}
	for key, value := range m {
		if fields[key] == nil {
			return f, fmt.Errorf("unknown key %.40q", key)
		}
		if value == nil {
			return f, fmt.Errorf("%q is null", key)
		}
		*fields[key] = *value
	}
	for _, key := range []string{"severity", "kind", "file", "situation"} {
		if m[key] == nil {
			return f, fmt.Errorf("no %q", key)
		}
	}
	switch {
	case f.Severity != "blocking" && f.Severity != "note":
		return f, fmt.Errorf("unknown severity %.40q", f.Severity)
	case !slices.Contains(Kinds, f.Kind):
		return f, fmt.Errorf("unknown kind %.40q", f.Kind)
	// NUL is in no path, and separates a kind from a file elsewhere.
	case !filepath.IsLocal(f.File), path.Clean(f.File) != f.File, f.File == ".", strings.ContainsRune(f.File, 0):
		return f, fmt.Errorf(`"file" must be a clean path inside the repo, got %.80q`, f.File)
	case len(f.Situation) > maxSituation:
		return f, fmt.Errorf(`"situation" is longer than %d bytes`, maxSituation)
	case len(f.Script) > maxScript:
		return f, fmt.Errorf(`"script" is longer than %d bytes`, maxScript)
	}
	if strings.TrimSpace(f.Situation) == "" {
		f.Severity = "note"
	}
	if f.Severity == "note" {
		f.Script = ""
	}
	return f, nil
}
