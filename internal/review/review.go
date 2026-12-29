// Package review reads what a reviewing agent found.
package review

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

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
	m, err := safefile.ReadObject(root, File, maxFile)
	if err != nil {
		return nil, err
	}
	list, err := parse(m)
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

// parse takes only {"findings": [...]}, a list of objects of strings.
func parse(m map[string]any) ([]map[string]string, error) {
	wrong := errors.New(`want one JSON object with only the key "findings", holding a list of objects of strings`)
	items, ok := m["findings"].([]any)
	if !ok || len(m) != 1 {
		return nil, wrong
	}
	if len(items) > MaxFindings {
		return nil, fmt.Errorf("more than %d findings", MaxFindings)
	}
	list := make([]map[string]string, len(items))
	for i, item := range items {
		fields, ok := item.(map[string]any)
		if !ok {
			return nil, wrong
		}
		list[i] = map[string]string{}
		for key, value := range fields {
			if list[i][key], ok = value.(string); !ok {
				return nil, wrong
			}
		}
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
