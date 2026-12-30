package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestJoined(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	s := open(root)
	path := filepath.Join(root, ".draoi/goals/g/joined.json")
	one, two := Join{"a", 2, strings.Repeat("a", 40)}, Join{"b", 1, strings.Repeat("b", 40)}
	for _, want := range []Joined{{}, {List: []Join{one}}, {List: []Join{one}, Next: &two}, {List: []Join{}, Next: &one}} {
		if err := s.SaveJoined(want); err != nil {
			t.Fatal(err)
		}
		if got, err := s.LoadJoined(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, %v; want %+v", got, err, want)
		}
	}
	for range 2 {
		if err := s.SaveJoined(Joined{}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("an empty list leaves a file: %v", err)
		}
	}
	const good = `{"task": "a", "attempt": 1, "commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	for name, body := range map[string]string{
		"task is text":   `{"list": [` + strings.Replace(good, `"a"`, `"run this: x"`, 1) + `]}`,
		"no commit":      `{"list": [{"task": "a", "attempt": 1}]}`,
		"no attempt":     `{"list": [` + strings.Replace(good, "1", "0", 1) + `]}`,
		"far too many":   `{"list": [` + strings.Replace(good, "1", "99999999", 1) + `]}`,
		"commit is text": `{"list": [], "next": ` + strings.Replace(good, "aaaa", "x y ", 1) + `}`,
		"listed twice":   `{"list": [` + good + `,` + good + `]}`,
		"no list":        `{"list": null}`,
		"other key":      `{"list": [], "more": 1}`,
	} {
		write(t, path, body)
		if got, err := s.LoadJoined(); err == nil || !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "run this") {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}
