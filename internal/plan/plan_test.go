package plan

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// written makes a root whose file holds body.
func written(t *testing.T, file, body string) string {
	t.Helper()
	root := t.TempDir()
	must(t, os.Mkdir(filepath.Join(root, Dir), 0o755))
	must(t, os.WriteFile(filepath.Join(root, file), []byte(body), 0o644))
	return root
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// refused wants an error from read for every root, and soon.
func refused(t *testing.T, roots map[string]string, read func(root string) error) {
	t.Helper()
	for name, root := range roots {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- read(root) }()
			select {
			case err := <-done:
				if err == nil {
					t.Error("read")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("hangs")
			}
		})
	}
}

// oddFiles are roots where file is not what it should be, although good is what it, or
// what it leads to, holds.
func oddFiles(t *testing.T, file, good string) map[string]string {
	t.Helper()
	target := written(t, file, good)
	roots := map[string]string{"missing": t.TempDir(), "folder is a symlink": t.TempDir()}
	must(t, os.Symlink(filepath.Join(target, Dir), filepath.Join(roots["folder is a symlink"], Dir)))
	for name, put := range map[string]func(string) error{
		"symlink": func(p string) error { return os.Symlink(filepath.Join(target, file), p) },
		"pipe":    func(p string) error { return syscall.Mkfifo(p, 0o644) },
		"folder":  func(p string) error { return os.Mkdir(p, 0o755) },
	} {
		roots[name] = t.TempDir()
		must(t, os.Mkdir(filepath.Join(roots[name], Dir), 0o755))
		must(t, put(filepath.Join(roots[name], file)))
	}
	return roots
}

func TestReadQuestions(t *testing.T) {
	longest := strings.Repeat("a", MaxQuestion)
	for body, want := range map[string][]string{
		`{"questions": []}`:                           {},
		`{"questions": ["Which one?", "\u001b[2J"]}`:  {"Which one?", "\x1b[2J"},
		`{"questions": ["1","2","3","4","5"]}` + "\n": {"1", "2", "3", "4", "5"},
		`{"questions": ["` + longest + `"]}`:          {longest},
	} {
		got, err := ReadQuestions(written(t, QuestionsFile, body))
		if err != nil || len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("%.60s: %q, %v", body, got, err)
		}
	}
	roots := oddFiles(t, QuestionsFile, `{"questions": []}`)
	for name, body := range map[string]string{
		"empty":         "",
		"not json":      "none",
		"list":          `["a"]`,
		"no key":        `{}`,
		"null":          `{"questions": null}`,
		"other key":     `{"questions": [], "note": "x"}`,
		"key case":      `{"Questions": []}`,
		"repeated key":  `{"questions": [], "questions": []}`,
		"not strings":   `{"questions": [1]}`,
		"not a list":    `{"questions": "a"}`,
		"cut off":       `{"questions": ["a"]`,
		"trailing data": `{"questions": []} {}`,
		"six":           `{"questions": ["1","2","3","4","5","6"]}`,
		"too long":      `{"questions": ["` + longest + `a"]}`,
		"blank":         `{"questions": [" \n"]}`,
		"invalid UTF-8": "{\"questions\": [\"\xff\"]}",
		"too large":     `{"questions": []}` + strings.Repeat(" ", maxFile),
	} {
		roots[name] = written(t, QuestionsFile, body)
	}
	refused(t, roots, func(root string) error { _, err := ReadQuestions(root); return err })
}

func TestReadDraft(t *testing.T) {
	const good = `{"goal": "login-session", "size": "small", "why": "One file.", "split": []}`
	for body, want := range map[string]Draft{
		good: {Goal: "login-session", Size: "small", Why: "One file.", Split: []string{}},
		`{"split": ["a: one", "b"], "why": "w", "size": "large", "goal": "g"}`: {Goal: "g", Size: "large", Why: "w", Split: []string{"a: one", "b"}},
	} {
		if got, err := ReadDraft(written(t, DraftFile, body)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v", body, got, err)
		}
	}
	roots := oddFiles(t, DraftFile, good)
	for name, edit := range map[string][2]string{
		"no goal":           {`"goal": "login-session", `, ``},
		"no why":            {`"why": "One file.", `, ``},
		"no split":          {`, "split": []`, ``},
		"unknown key":       {`"split"`, `"tasks": 1, "split"`},
		"key case":          {`"goal"`, `"Goal"`},
		"repeated key":      {`"size"`, `"goal": "g", "size"`},
		"goal climbs out":   {`login-session`, `../x`},
		"goal is empty":     {`login-session`, ``},
		"goal in capitals":  {`login-session`, `Login`},
		"goal not a string": {`"login-session"`, `["g"]`},
		"size":              {`small`, `medium`},
		"blank why":         {`One file.`, ` `},
		"small with split":  {`[]`, `["a"]`},
		"large, no split":   {`small`, `large`},
		"split of numbers":  {`[]`, `[1]`},
		"blank in split":    {`"small", "why": "One file.", "split": []`, `"large", "why": "w", "split": ["a", ""]`},
		"trailing data":     {`[]}`, `[]} x`},
	} {
		body := strings.Replace(good, edit[0], edit[1], 1)
		if body == good {
			panic(fmt.Sprintf("%s changes nothing", name))
		}
		roots[name] = written(t, DraftFile, body)
	}
	refused(t, roots, func(root string) error { _, err := ReadDraft(root); return err })
}

func TestReadMisses(t *testing.T) {
	ten := `{"misses": ["1","2","3","4","5","6","7","8","9","` + strings.Repeat("a", MaxMiss) + `"]}`
	if got, err := ReadMisses(written(t, MissesFile, ten)); err != nil || len(got) != MaxMisses {
		t.Errorf("%q, %v", got, err)
	}
	roots := oddFiles(t, MissesFile, `{"misses": []}`)
	roots["eleven"] = written(t, MissesFile, strings.Replace(ten, `"1"`, `"0","1"`, 1))
	roots["too long"] = written(t, MissesFile, strings.Replace(ten, `aaa"`, `aaaa"`, 1))
	roots["other key"] = written(t, MissesFile, `{"questions": []}`)
	refused(t, roots, func(root string) error { _, err := ReadMisses(root); return err })
}
