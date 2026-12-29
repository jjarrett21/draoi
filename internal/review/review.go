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
	MaxFindings  = 50
	MaxSituation = 4 << 10
	MaxScript    = 16 << 10
)

// Read returns the findings in the file under root, numbered for attempt after
// the used ones it already has. The reviewer wrote the file, so anything that is
// not exactly the format is an error.
func Read(root string, attempt, used int) ([]store.Finding, error) {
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
		f.ID = fmt.Sprintf("%d-%d", attempt, used+i+1)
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
func parse(b []byte) ([]map[string]string, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("not valid UTF-8")
	}
	wrong := errors.New(`want one JSON object with only the key "findings", holding a list of objects of strings`)
	dec := json.NewDecoder(bytes.NewReader(b))
	next := func(want json.Token) bool {
		t, err := dec.Token()
		return err == nil && t == want
	}
	if !next(json.Delim('{')) || !next("findings") || !next(json.Delim('[')) {
		return nil, wrong
	}
	var list []map[string]string
	for dec.More() {
		if len(list) == MaxFindings {
			return nil, fmt.Errorf("more than %d findings", MaxFindings)
		}
		if !next(json.Delim('{')) {
			return nil, wrong
		}
		m := map[string]string{}
		for dec.More() {
			t, err := dec.Token()
			key, ok := t.(string)
			if err != nil || !ok {
				return nil, wrong
			}
			if _, ok := m[key]; ok {
				return nil, fmt.Errorf("finding %d: %.40q is repeated", len(list)+1, key)
			}
			t, err = dec.Token()
			value, ok := t.(string)
			if err != nil || !ok {
				return nil, wrong
			}
			m[key] = value
		}
		if !next(json.Delim('}')) {
			return nil, wrong
		}
		list = append(list, m)
	}
	if !next(json.Delim(']')) || !next(json.Delim('}')) {
		return nil, wrong
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, wrong
	}
	return list, nil
}

func toFinding(m map[string]string) (store.Finding, error) {
	var f store.Finding
	fields := map[string]*string{"severity": &f.Severity, "kind": &f.Kind, "file": &f.File, "situation": &f.Situation, "script": &f.Script}
	for key, value := range m {
		if fields[key] == nil {
			return f, fmt.Errorf("unknown key %.40q", key)
		}
		*fields[key] = value
	}
	for _, key := range []string{"severity", "kind", "file", "situation"} {
		if _, ok := m[key]; !ok {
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
	// Nothing can be started with one in its arguments.
	case strings.ContainsRune(f.Situation+f.Script, 0):
		return f, errors.New(`"situation" and "script" must not hold a NUL character`)
	case len(f.Situation) > MaxSituation:
		return f, fmt.Errorf(`"situation" is longer than %d bytes`, MaxSituation)
	case len(f.Script) > MaxScript:
		return f, fmt.Errorf(`"script" is longer than %d bytes`, MaxScript)
	}
	if strings.TrimSpace(f.Situation) == "" {
		f.Severity = "note"
	}
	if f.Severity == "note" {
		f.Script = ""
	}
	return f, nil
}
