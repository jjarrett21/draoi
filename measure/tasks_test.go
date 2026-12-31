package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/proc"
)

// folder is a private folder with one issue in an invented repo.
type folder struct {
	dir, first, base, fix, later string
	row, text                    map[string]any
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(proc.Env(nil), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@localhost", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@localhost")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newFolder makes a repo with the files in base, then a fix with a test, then more.
func newFolder(t *testing.T, base map[string]string) *folder {
	t.Helper()
	f := &folder{dir: t.TempDir()}
	src := t.TempDir()
	runGit(t, src, "init", "-q")
	commit := func(files map[string]string) string {
		for name, content := range files {
			write(t, filepath.Join(src, name), content)
		}
		runGit(t, src, "add", "-A")
		runGit(t, src, "commit", "-q", "-m", "secret subject")
		return runGit(t, src, "rev-parse", "HEAD")
	}
	f.first = commit(map[string]string{"old.txt": "old\n"})
	f.base = commit(base)
	f.fix = commit(map[string]string{
		"add.go":        "package hush\n\nfunc Add(a, b int) int { return a + b }\n",
		"add_test.go":   "package hush\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal()\n\t}\n}\n",
		"other_test.go": "package hush\n\n// not kept\n",
	})
	f.later = commit(map[string]string{"later.txt": "later\n"})
	runGit(t, f.dir, "clone", "-q", "--bare", src, "repos/hushware.git")
	f.row = map[string]any{"issue": "HUSH-7", "repo": "hushware", "commit": f.fix, "kept": []string{"add_test.go"}, "tagged": 1}
	f.text = map[string]any{"title": "Adding is wrong", "description": "1 + 2 gives -1 <now>."}
	f.save(t)
	return f
}

func (f *folder) save(t *testing.T) {
	t.Helper()
	row, _ := json.Marshal(f.row)
	text, _ := json.MarshalIndent(f.text, "", "  ")
	sum := sha256.Sum256(append(slices.Clone(row), text...))
	list, _ := json.MarshalIndent([]any{f.row}, "", "  ")
	sums, _ := json.Marshal(map[string]string{"HUSH-7": hex.EncodeToString(sum[:])})
	write(t, filepath.Join(f.dir, "list.json"), string(list))
	write(t, filepath.Join(f.dir, "issues/HUSH-7.json"), string(text))
	write(t, filepath.Join(f.dir, "sums.json"), string(sums))
}

var tiny = map[string]string{
	"go.mod": "module example.com/hush\n\ngo 1.22\n",
	"add.go": "package hush\n\nfunc Add(a, b int) int { return a - b }\n",
}

func TestLoad(t *testing.T) {
	t.Parallel()
	f := newFolder(t, tiny)
	tasks, err := Load(context.Background(), f.dir)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("got %d tasks, %v", len(tasks), err)
	}
	got := tasks[0]
	if got.ID != "HUSH-7" || got.Repo != filepath.Join(f.dir, "repos/hushware.git") || got.Base != f.base || got.Fix != f.fix || got.Tagged != 1 {
		t.Errorf("got %+v", got)
	}
	if got.Issue != "Adding is wrong\n\n1 + 2 gives -1 <now>." {
		t.Errorf("issue %q", got.Issue)
	}
	// The hidden tests are a patch on Base, with the kept test files only.
	work := t.TempDir()
	runGit(t, work, "clone", "-q", got.Repo, ".")
	runGit(t, work, "checkout", "-q", got.Base)
	patch := filepath.Join(t.TempDir(), "patch")
	write(t, patch, got.HiddenTests)
	runGit(t, work, "apply", patch)
	if s := runGit(t, work, "status", "--porcelain"); s != "?? add_test.go" {
		t.Errorf("the hidden tests change %q", s)
	}
}

// The data that the fix gives its tests belongs to the hidden tests.
func TestLoad_Testdata(t *testing.T) {
	t.Parallel()
	f := newFolder(t, tiny)
	refix(t, f, map[string]string{"add.go": goodAdd, "add_test.go": "package hush\n", "testdata/a": "1", "x/testdata/b/c": "2", "testdata.txt": "3"})
	tasks, err := Load(context.Background(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"add_test.go": true, "testdata/a": true, "x/testdata/b/c": true, "add.go": false, "testdata.txt": false} {
		if got := strings.Contains(tasks[0].HiddenTests, "+++ b/"+name+"\n"); got != want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestLoad_Refuses(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*testing.T, *folder){
		"changed row": func(t *testing.T, f *folder) {
			path := filepath.Join(f.dir, "list.json")
			b, _ := os.ReadFile(path)
			write(t, path, strings.Replace(string(b), f.fix, f.later, 1))
		},
		"changed text": func(t *testing.T, f *folder) {
			write(t, filepath.Join(f.dir, "issues/HUSH-7.json"), `{"title":"Adding is wrong","description":"Use a plus."}`)
		},
		"no text":     func(t *testing.T, f *folder) { os.Remove(filepath.Join(f.dir, "issues/HUSH-7.json")) },
		"no checksum": func(t *testing.T, f *folder) { write(t, filepath.Join(f.dir, "sums.json"), "{}") },
		"same issue twice": func(t *testing.T, f *folder) {
			list, _ := json.Marshal([]any{f.row, f.row})
			write(t, filepath.Join(f.dir, "list.json"), string(list))
		},
		"no title":            func(t *testing.T, f *folder) { f.text["title"] = ""; f.save(t) },
		"no kept tests":       func(t *testing.T, f *folder) { f.row["kept"] = []string{}; f.save(t) },
		"tagged is no number": func(t *testing.T, f *folder) { f.row["tagged"] = []string{"add_test.go"}; f.save(t) },
		"kept is no test":     func(t *testing.T, f *folder) { f.row["kept"] = []string{"add_test.go", "add.go"}; f.save(t) },
		"unchanged test":      func(t *testing.T, f *folder) { f.row["kept"] = []string{"no_test.go"}; f.save(t) },
		"no such commit":      func(t *testing.T, f *folder) { f.row["commit"] = strings.Repeat("a", 40); f.save(t) },
		"first commit":        func(t *testing.T, f *folder) { f.row["commit"] = f.first; f.save(t) },
		"option as commit":    func(t *testing.T, f *folder) { f.row["commit"] = "--all"; f.save(t) },
		"repo elsewhere":      func(t *testing.T, f *folder) { f.row["repo"] = "../repos/hushware"; f.save(t) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFolder(t, tiny)
			change(t, f)
			_, err := Load(context.Background(), f.dir)
			if err == nil || !strings.Contains(err.Error(), "HUSH-7") {
				t.Fatalf("got %v, want an error with the issue's id", err)
			}
			noPrivate(t, f, strings.ReplaceAll(err.Error(), "HUSH-7", ""))
		})
	}
}

func noPrivate(t *testing.T, f *folder, s string) {
	t.Helper()
	for _, private := range []string{"HUSH", "hush", "Adding", "add_test", "secret", f.dir, f.base, f.fix} {
		if strings.Contains(s, private) {
			t.Errorf("%q is in the output:\n%s", private, s)
		}
	}
}

func TestPick(t *testing.T) {
	t.Parallel()
	var all []Task
	for _, id := range strings.Split("abcdefghijklmnop", "") {
		all = append(all, Task{ID: id})
	}
	ids := func(tasks []Task) (s string) {
		for _, task := range tasks {
			s += task.ID
		}
		return s
	}
	first := ids(Pick(all, 5, 1))
	if len(first) != 5 {
		t.Fatalf("picked %q", first)
	}
	if other := ids(Pick(all, 5, 2)); other == first {
		t.Errorf("another seed gives the same list %q", first)
	}
	slices.Reverse(all)
	if again := ids(Pick(all, 5, 1)); again != first {
		t.Errorf("got %q, then %q", first, again)
	}
	if got := ids(all); got != "ponmlkjihgfedcba" {
		t.Errorf("the caller's list became %q", got)
	}
	if got := Pick(all, 100, 1); len(got) != len(all) {
		t.Errorf("picked %d of %d", len(got), len(all))
	}
}

func TestRun_PrintsNothingPrivate(t *testing.T) {
	t.Parallel()
	f := newFolder(t, tiny)
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-dir", f.dir}, &out, &errOut); code != 0 {
		t.Fatalf("exit code %d: %s", code, &errOut)
	}
	if out.String() != "1 issues loaded, 1 picked\n" {
		t.Errorf("printed %q", &out)
	}
	noPrivate(t, f, out.String()+errOut.String())

	out.Reset()
	os.Remove(filepath.Join(f.dir, "list.json"))
	if code := run(context.Background(), []string{"-dir", f.dir}, &out, &errOut); code != 1 || errOut.Len() == 0 {
		t.Errorf("without a list: exit code %d, %q", code, &errOut)
	}
	noPrivate(t, f, out.String()+errOut.String())
	if code := run(context.Background(), nil, &out, &errOut); code != 2 {
		t.Errorf("without a folder: exit code %d", code)
	}
}
