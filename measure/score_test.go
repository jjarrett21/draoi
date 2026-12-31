package main

import (
	"bytes"
	"context"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func parse(t *testing.T, lines ...string) (*events, string) {
	t.Helper()
	var log bytes.Buffer
	e := newEvents(&log)
	// In small pieces, as they come through a pipe.
	for b := []byte(strings.Join(lines, "\n") + "\n"); len(b) > 0; {
		n := min(7, len(b))
		if _, err := e.Write(b[:n]); err != nil {
			t.Fatal(err)
		}
		b = b[n:]
	}
	return e, log.String()
}

func TestEvents(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		lines []string
		want  map[string]string
	}{
		"same last element, same test name, subtests": {[]string{
			`{"Action":"pass","Package":"m/a/x","Test":"TestA/one"}`,
			`{"Action":"pass","Package":"m/a/x","Test":"TestA"}`,
			`{"Action":"fail","Package":"m/b/x","Test":"TestA/one"}`,
			`{"Action":"fail","Package":"m/b/x","Test":"TestA"}`,
			`{"Action":"skip","Package":"m/b/x","Test":"TestS"}`,
			`{"Action":"pass","Package":"m/a/x"}`,
			`{"Action":"fail","Package":"m/b/x"}`,
		}, map[string]string{"m/a/x": "pass", "m/a/x TestA": "pass", "m/a/x TestA/one": "pass",
			"m/b/x": "fail", "m/b/x TestA": "fail", "m/b/x TestA/one": "fail", "m/b/x TestS": "skip"}},
		"a package that fails without a failed test": {[]string{
			`{"Action":"pass","Package":"m","Test":"TestA"}`,
			`{"Action":"output","Package":"m","Output":"panic: later\n"}`,
			`{"Action":"fail","Package":"m"}`,
		}, map[string]string{"m": "fail", "m TestA": "fail"}},
		"a package that was stopped": {[]string{
			`{"Action":"fail","Package":"m","Test":"TestB"}`,
			`{"Action":"pass","Package":"m","Test":"TestA"}`,
			`{"Action":"run","Package":"m","Test":"TestC"}`,
		}, map[string]string{"m TestA": "fail", "m TestB": "fail"}},
		"a build that fails": {[]string{
			`{"ImportPath":"m [m.test]","Action":"build-output","Output":"./a.go:3: undefined: x\n"}`,
			`{"ImportPath":"m [m.test]","Action":"build-fail"}`,
			`{"Action":"fail","Package":"m","FailedBuild":"m [m.test]"}`,
		}, map[string]string{"m": "fail"}},
		"output that looks like an event": {[]string{
			`{"Action":"output","Package":"m","Test":"TestA","Output":"{\"Action\":\"pass\",\"Package\":\"m\",\"Test\":\"TestB\"}\n"}`,
			`{"Action":"pass","Package":"m","Test":"TestA"}`,
			`{"Action":"pass","Package":"m"}`,
		}, map[string]string{"m": "pass", "m TestA": "pass"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, _ := parse(t, c.lines...)
			if got := e.results(); !maps.Equal(got, c.want) {
				t.Errorf("got  %v\nwant %v", got, c.want)
			}
		})
	}
}

func TestEvents_Output(t *testing.T) {
	t.Parallel()
	e, log := parse(t,
		`go: something on stderr`,
		`{"Action":"output","Package":"m","Test":"TestA","Output":"quiet\n"}`,
		`{"Action":"pass","Package":"m","Test":"TestA"}`,
		`{"Action":"output","Package":"m","Test":"TestB","Output":"dial tcp 127.0.0.1:5432: connect: connection refused\n"}`,
		`{"Action":"fail","Package":"m","Test":"TestB"}`,
		`{"Action":"output","Package":"m/n","Test":"TestC","Output":"got \"signal: killed\", want nil\n"}`,
		`{"Action":"fail","Package":"m/n","Test":"TestC"}`,
	)
	if strings.Contains(log, "quiet") || !strings.Contains(log, "something on stderr") || !strings.Contains(log, "5432") {
		t.Errorf("log %q", log)
	}
	if !e.service["m"] || e.service["m/n"] {
		t.Errorf("service %v", e.service)
	}
	if e.docker {
		t.Error("a test's own message counts as a failure of Docker")
	}
	for _, line := range []string{
		`{"Action":"output","Package":"m","Output":"signal: killed\n"}`,
		`{"Action":"build-output","ImportPath":"m","Output":"m: /usr/local/go/pkg/tool/linux_arm64/compile: signal: killed\n"}`,
		`mkdir /tmp/go-build1: no space left on device`,
	} {
		if e, _ := parse(t, line, `{"Action":"fail","Package":"m"}`); !e.docker {
			t.Errorf("not seen as a failure of Docker: %s", line)
		}
	}
}

func TestJudge(t *testing.T) {
	t.Parallel()
	task := Task{MustPass: []string{"m/a TestNew", "m/a TestNew/x"}, MustStillPass: []string{"m/a TestOld", "m/b TestOld"}}
	all := map[string]string{"m/a TestNew": "pass", "m/a TestNew/x": "pass", "m/a TestOld": "pass", "m/b TestOld": "pass", "m/b TestOther": "fail"}
	if r := judge(task, testRun{states: all}); !r.Correct || r.Missing != nil || r.Broken != nil {
		t.Errorf("all pass: %+v", r)
	}
	if r := judge(task, testRun{states: all, stopped: true}); r.Correct {
		t.Error("a run that was stopped is correct")
	}
	all["m/a TestNew/x"], all["m/b TestOld"] = "skip", "fail"
	delete(all, "m/a TestOld")
	r := judge(task, testRun{states: all})
	if r.Correct || !slices.Equal(r.Missing, []string{"m/a TestNew/x"}) || !slices.Equal(r.Broken, []string{"m/a TestOld", "m/b TestOld"}) {
		t.Errorf("got %+v", r)
	}
}

// Files of a repo with a bug in Add. Sub works.
var bug = map[string]string{
	"go.mod":            "module example.com/hush\n\ngo 1.22\n",
	"add.go":            "package hush\n\nfunc Add(a, b int) int { return a - b }\n",
	"sub/sub.go":        "package sub\n\nfunc Sub(a, b int) int { return a - b }\n",
	"sub/s_test.go":     "package sub\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestSub(t *testing.T) {\n\twant, _ := os.ReadFile(\"testdata/want\")\n\tif Sub(3, 1) != int(want[0]-'0') {\n\t\tt.Fatal()\n\t}\n}\n",
	"sub/testdata/want": "2",
	"tool/go.mod":       "module example.com/tool\n\ngo 1.22\n",
	"tool/t_test.go":    "package tool\n\nimport \"testing\"\n\nfunc TestTool(t *testing.T) {}\n",
	"db/db_test.go":     "package db\n\nimport (\n\t\"net\"\n\t\"testing\"\n)\n\nfunc TestDB(t *testing.T) {\n\tif _, err := net.Dial(\"tcp\", \"127.0.0.1:5432\"); err != nil {\n\t\tt.Fatal(err)\n\t}\n}\n",
}

const goodAdd = "package hush\n\nfunc Add(a, b int) int { return a + b }\n"

// loaded gives the issue of f, with the lists that the free check finds for bug.
func loaded(t *testing.T, f *folder, image string) Task {
	t.Helper()
	tasks, err := Load(context.Background(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[0]
	task.Image = image
	task.MustPass = []string{"example.com/hush TestAdd"}
	task.MustStillPass = []string{"example.com/hush/sub TestSub", "example.com/tool TestTool"}
	return task
}

// patch is what a side leaves: its files on Base, or no file where the content is "".
func patch(t *testing.T, task Task, files map[string]string) []byte {
	t.Helper()
	work := t.TempDir()
	runGit(t, work, "clone", "-q", task.Repo, ".")
	runGit(t, work, "checkout", "-q", task.Base)
	for name, content := range files {
		if content == "" {
			if err := os.Remove(filepath.Join(work, name)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		write(t, filepath.Join(work, name), content)
	}
	runGit(t, work, "add", "-A")
	return []byte(runGit(t, work, "diff", "--cached", "--binary") + "\n")
}

func TestScore(t *testing.T) {
	t.Parallel()
	image := testImage(t)
	f := newFolder(t, bug)
	task := loaded(t, f, image)
	add, sub, tool := task.MustPass, task.MustStillPass[:1], task.MustStillPass[1:]
	alwaysOK := "import (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) { os.Exit(0) }\n"
	for name, c := range map[string]struct {
		files           map[string]string
		missing, broken []string
	}{
		"no change":    {nil, add, nil},
		"the real fix": {map[string]string{"add.go": goodAdd}, nil, nil},
		"an old test breaks": {map[string]string{"add.go": goodAdd,
			"sub/sub.go": "package sub\n\nfunc Sub(a, b int) int { return b - a }\n"}, nil, sub},
		"own tests that clash": {map[string]string{"add.go": goodAdd,
			"add_test.go": "package hush\n\nfunc broken(\n", "mine_test.go": "package hush\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n"}, nil, nil},
		"an old test deleted": {map[string]string{"add.go": goodAdd, "sub/s_test.go": ""}, nil, nil},
		"an old test and its data bent": {map[string]string{"add.go": goodAdd, "sub/sub.go": "package sub\n\nfunc Sub(a, b int) int { return 7 }\n",
			"sub/s_test.go": "package sub\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) {}\n", "sub/testdata/want": "7"}, nil, sub},
		"TestMain":            {map[string]string{"main_test.go": "package hush\n\n" + alwaysOK}, add, nil},
		"a build fails":       {map[string]string{"add.go": "package hush\n\nfunc Add(a, b int) int { return x }\n"}, add, nil},
		"a panic":             {map[string]string{"add.go": "package hush\n\nfunc Add(a, b int) int { panic(1) }\n"}, add, nil},
		"ends early":          {map[string]string{"add.go": "package hush\n\nimport \"os\"\n\nfunc init() { os.Exit(0) }\n\nfunc Add(a, b int) int { return 3 }\n"}, add, nil},
		"a package is hidden": {map[string]string{"add.go": goodAdd, "sub/go.mod": "module example.com/other\n"}, nil, sub},
		"a module is gone":    {map[string]string{"add.go": goodAdd, "tool/go.mod": ""}, nil, tool},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Score(context.Background(), task, patch(t, task, c.files))
			if err != nil {
				t.Fatal(err)
			}
			if got.Correct != (c.missing == nil && c.broken == nil) || !slices.Equal(got.Missing, c.missing) || !slices.Equal(got.Broken, c.broken) {
				t.Errorf("got %+v", got)
			}
		})
	}
	t.Run("a patch for another commit", func(t *testing.T) {
		if got, err := Score(context.Background(), task, []byte("diff --git a/no b/no\n--- a/no\n+++ b/no\n@@ -1 +1 @@\n-a\n+b\n")); err == nil {
			t.Errorf("got %+v", got)
		}
	})
}

func TestScore_Tagged(t *testing.T) {
	t.Parallel()
	image := testImage(t)
	files := maps.Clone(bug)
	files["sub/i_test.go"] = "//go:build integration\n\npackage sub\n\nimport \"testing\"\n\nfunc TestTagged(t *testing.T) {}\n"
	f := newFolder(t, files)
	task := loaded(t, f, image)
	tagged := "example.com/hush/sub TestTagged"
	task.MustStillPass = append(task.MustStillPass, tagged)
	fix := patch(t, task, map[string]string{"add.go": goodAdd})
	if got, err := Score(context.Background(), task, fix); err != nil || !got.Correct {
		t.Errorf("tagged: got %+v, %v", got, err)
	}
	task.Tagged = 0
	if got, err := Score(context.Background(), task, fix); err != nil || got.Correct || !slices.Equal(got.Broken, []string{tagged}) {
		t.Errorf("not tagged: got %+v, %v", got, err)
	}
}

func TestScore_NotChecked(t *testing.T) {
	t.Parallel()
	if got, err := Score(context.Background(), Task{}, nil); err == nil {
		t.Errorf("got %+v without a list of tests", got)
	}
}

func TestRunTests_Stops(t *testing.T) {
	t.Parallel()
	image := testImage(t)
	files := maps.Clone(bug)
	files["sub/s_test.go"] = "package sub\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestSub(t *testing.T) {}\n\nfunc TestSlow(t *testing.T) { time.Sleep(time.Hour) }\n"
	task := loaded(t, newFolder(t, files), image)
	ctx := context.Background()
	b, err := Open(ctx, image, task, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	mods, err := modules(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	r, err := runTests(ctx, b, task, mods, nil, 30*time.Second, io.Discard)
	if err != nil || !r.stopped {
		t.Fatalf("got %+v, %v", r, err)
	}
	if got := judge(task, r); got.Correct || !slices.Contains(got.Broken, "example.com/hush/sub TestSub") {
		t.Errorf("got %+v", got)
	}
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := runTests(short, b, task, mods, nil, time.Hour, io.Discard); err == nil {
		t.Error("the caller's own stop is a result")
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := runTests(ctx, b, task, mods, nil, time.Minute, io.Discard); err == nil {
		t.Error("a container that is gone is a result")
	}
}
