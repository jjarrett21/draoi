package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSortTests(t *testing.T) {
	t.Parallel()
	type states = map[string]string
	// The state of "m T" in three runs without the fix, then three with it.
	one := func(s ...string) (before, after []states) {
		for i, state := range s {
			r := states{"m": "pass"}
			if state != "" {
				r["m T"] = state
			}
			if i < 3 {
				before = append(before, r)
			} else {
				after = append(after, r)
			}
		}
		return before, after
	}
	for name, c := range map[string]struct {
		runs []string
		want string
	}{
		"for the fix":            {[]string{"fail", "fail", "fail", "pass", "pass", "pass"}, "must"},
		"new, does not build":    {[]string{"", "", "", "pass", "pass", "pass"}, "must"},
		"old":                    {[]string{"pass", "pass", "pass", "pass", "pass", "pass"}, "still"},
		"flaky with the fix":     {[]string{"fail", "fail", "fail", "pass", "fail", "pass"}, "unstable"},
		"sometimes not there":    {[]string{"", "", "", "pass", "", "pass"}, "unstable"},
		"flaky without the fix":  {[]string{"fail", "pass", "fail", "pass", "pass", "pass"}, "unstable"},
		"fails always":           {[]string{"fail", "fail", "fail", "fail", "fail", "fail"}, ""},
		"the fix breaks it":      {[]string{"pass", "pass", "pass", "fail", "fail", "fail"}, ""},
		"skipped without a fix":  {[]string{"skip", "skip", "skip", "pass", "pass", "pass"}, ""},
		"skipped with the fix":   {[]string{"fail", "fail", "fail", "skip", "skip", "skip"}, ""},
		"gone or fails, no pass": {[]string{"fail", "", "fail", "pass", "pass", "pass"}, "must"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			before, after := one(c.runs...)
			must, still, unstable := sortTests(states{}, before, after, nil)
			got := map[string][]string{"must": must, "still": still, "unstable": unstable}
			for list, tests := range got {
				if want := list == c.want; want != slices.Equal(tests, []string{"m T"}) || !want && len(tests) > 0 {
					t.Errorf("got %v, want it in %q", got, c.want)
				}
			}
		})
	}

	for name, c := range map[string]struct {
		before []string
		want   string
	}{
		"does not build without the fix": {[]string{"", "", ""}, "still"},
		"sometimes stopped by a panic":   {[]string{"pass", "", "pass"}, "still"},
		"asks for something new":         {[]string{"fail", "fail", "fail"}, "must"},
		"fails or does not run":          {[]string{"fail", "", "fail"}, "must"},
		"flaky":                          {[]string{"pass", "fail", "pass"}, "unstable"},
	} {
		t.Run("passed on Base: "+name, func(t *testing.T) {
			t.Parallel()
			before, after := one(append(c.before, "pass", "pass", "pass")...)
			must, still, unstable := sortTests(states{"m T": "pass"}, before, after, nil)
			for list, tests := range map[string][]string{"must": must, "still": still, "unstable": unstable} {
				if (list == c.want) != slices.Equal(tests, []string{"m T"}) {
					t.Errorf("got %v, %v, %v, want it in %q", must, still, unstable, c.want)
				}
			}
		})
	}

	for name, c := range map[string]struct {
		runs []string
		want bool
	}{
		"hangs or does not run":   {[]string{"", "", "", "pass", "pass", "pass"}, true},
		"fails or does not run":   {[]string{"fail", "", "skip", "pass", "pass", "pass"}, true},
		"passed once without it":  {[]string{"", "pass", "", "pass", "pass", "pass"}, false},
		"not always with the fix": {[]string{"", "", "", "pass", "fail", "pass"}, false},
	} {
		t.Run("in fair.json: "+name, func(t *testing.T) {
			t.Parallel()
			before, after := one(c.runs...)
			must, _, _ := sortTests(states{"m T": "pass"}, before, after, []string{"m.T"})
			if slices.Equal(must, []string{"m T"}) != c.want {
				t.Errorf("got %v", must)
			}
		})
	}

	t.Run("a subtest that only the fix's code brings", func(t *testing.T) {
		before := []states{{"m T": "pass", "m F": "fail"}}
		after := []states{{"m T": "pass", "m T/new.go": "pass", "m F": "pass", "m F/a": "pass"}}
		must, still, unstable := sortTests(states{"m T": "pass"}, before, after, nil)
		if !slices.Equal(must, []string{"m F", "m F/a"}) || !slices.Equal(still, []string{"m T"}) || unstable != nil {
			t.Errorf("got %v, %v, %v", must, still, unstable)
		}
	})
}

func TestOnlyFair(t *testing.T) {
	t.Parallel()
	must := []string{"m/a.b TestA", "m/a.b TestA/x", "m/a.b TestA/y", "m/c TestA", "m/c TestD", "m/c TestD/x"}
	still := []string{"m/c TestD/old"}
	for name, c := range map[string]struct {
		fair                   []string
		kept, dropped, unknown []string
	}{
		"no list": {nil, must, nil, nil},
		// All of TestA belongs to it. TestD cannot be skipped without TestD/old.
		"a whole test": {[]string{"m/a.b.TestA", "m/c.TestB"}, must[:1], []string{"m/c TestA", "m/c TestD/x"}, []string{"m/c.TestB"}},
		"a test and one of its subtests": {[]string{"m/a.b.TestA", "m/a.b.TestA/x"}, must[:2],
			[]string{"m/a.b TestA/y", "m/c TestA", "m/c TestD/x"}, nil},
		"only a subtest": {[]string{"m/a.b.TestA/x"}, must[1:2], []string{"m/a.b TestA/y", "m/c TestA", "m/c TestD/x"}, nil},
		"nothing":        {[]string{}, nil, []string{"m/a.b TestA", "m/a.b TestA/x", "m/a.b TestA/y", "m/c TestA", "m/c TestD/x"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kept, dropped, unknown := onlyFair(must, still, c.fair)
			if !slices.Equal(kept, c.kept) || !slices.Equal(dropped, c.dropped) || !slices.Equal(unknown, c.unknown) {
				t.Errorf("got %q, %q, %q", kept, dropped, unknown)
			}
		})
	}
}

func TestTestCommand(t *testing.T) {
	t.Parallel()
	mods := []module{{".", "example.com/m"}, {"it's/tool", "example.com/m/tool"}}
	states := map[string]string{
		"example.com/m/b": "pass", "example.com/m/a": "pass", "example.com/m/empty": "skip", "example.com/m/db": "fail",
		"example.com/m/a TestA": "pass", "example.com/m/tool/x": "pass", "example.com/m/toolbox": "pass",
	}
	want := `(cd '.' && go test -tags integration example.com/m/a example.com/m/b example.com/m/empty example.com/m/toolbox)` +
		` && (cd 'it'\''s/tool' && go test -tags integration example.com/m/tool/x)`
	if got := testCommand(Task{Tagged: 1}, mods, states); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := testCommand(Task{}, mods, map[string]string{"example.com/m/db": "fail"}); got != "" {
		t.Errorf("nothing passes: got %q", got)
	}
}

func TestModules(t *testing.T) {
	t.Parallel()
	files := maps.Clone(bug)
	files["sub/testdata/go.mod"] = "module example.com/data\n"
	files["vendor/x/go.mod"] = "module example.com/x\n"
	f := newFolder(t, files)
	f.row["kept"] = []string{"add_test.go"}
	f.save(t)
	task := loaded(t, f, "")
	mods, err := modules(context.Background(), task)
	if err != nil || !slices.Equal(mods, []module{{".", "example.com/hush"}, {"tool", "example.com/tool"}}) {
		t.Fatalf("got %v, %v", mods, err)
	}
	task.Kept = []string{"add_test.go", "sub/s_test.go", "sub/deep/a_test.go", "tool/t_test.go", "toolbox/t_test.go"}
	want := []string{"example.com/hush", "example.com/hush/sub", "example.com/hush/sub/deep", "example.com/tool", "example.com/hush/toolbox"}
	if got := hiddenPackages(task, mods); !slices.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

// refix puts another fix on Base in f's repo.
func refix(t *testing.T, f *folder, files map[string]string) {
	t.Helper()
	repo := filepath.Join(f.dir, "repos/hushware.git")
	work := t.TempDir()
	runGit(t, work, "clone", "-q", repo, ".")
	runGit(t, work, "checkout", "-q", f.base)
	var kept []string
	for name, content := range files {
		write(t, filepath.Join(work, name), content)
		if strings.HasSuffix(name, "_test.go") {
			kept = append(kept, name)
		}
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-q", "-m", "secret subject")
	runGit(t, work, "push", "-q", repo, "HEAD:refs/heads/again")
	f.fix = runGit(t, work, "rev-parse", "HEAD")
	f.row["commit"], f.row["kept"] = f.fix, kept
	f.save(t)
}

func TestAddsDependency(t *testing.T) {
	t.Parallel()
	const old = "example.com/x v1.0.0 h1:a=\nexample.com/x v1.0.0/go.mod h1:b=\n"
	for name, c := range map[string]struct {
		sum  string
		want bool
	}{
		"the same":         {old, false},
		"only its go.mod":  {old + "example.com/y v1.0.0/go.mod h1:c=\n", false},
		"a new module":     {old + "example.com/y v1.0.0 h1:c=\n", true},
		"another version":  {strings.ReplaceAll(old, "v1.0.0", "v1.1.0"), true},
		"one module fewer": {"\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := maps.Clone(bug)
			files["go.sum"] = old
			f := newFolder(t, files)
			refix(t, f, map[string]string{"go.sum": c.sum, "add_test.go": "package hush\n"})
			got, err := addsDependency(context.Background(), loaded(t, f, ""))
			if err != nil || got != c.want {
				t.Errorf("got %v, %v", got, err)
			}
		})
	}
}

// many is a private folder with n issues, all with the same fix.
func many(t *testing.T, ids ...string) *folder {
	t.Helper()
	f := newFolder(t, tiny)
	var rows []json.RawMessage
	sums := map[string]string{}
	for _, id := range ids {
		f.row["issue"] = id
		f.save(t)
		var list []json.RawMessage
		var sum map[string]string
		if _, err := readJSON(f.dir, "list.json", &list); err != nil {
			t.Fatal(err)
		}
		if _, err := readJSON(f.dir, "sums.json", &sum); err != nil {
			t.Fatal(err)
		}
		text, _ := os.ReadFile(filepath.Join(f.dir, "issues/HUSH-7.json"))
		write(t, filepath.Join(f.dir, "issues", id+".json"), string(text))
		rows, sums[id] = append(rows, list[0]), sum["HUSH-7"]
	}
	list, _ := json.Marshal(rows)
	all, _ := json.Marshal(sums)
	write(t, filepath.Join(f.dir, "list.json"), string(list))
	write(t, filepath.Join(f.dir, "sums.json"), string(all))
	return f
}

func saved(t *testing.T, f *folder) (s checkedFile) {
	t.Helper()
	if _, err := readJSON(f.dir, "tasks.json", &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCheck(t *testing.T) {
	t.Parallel()
	f := many(t, "HUSH-1", "HUSH-2", "HUSH-3", "HUSH-4")
	write(t, filepath.Join(f.dir, "left-out.json"), `{"HUSH-4": "asks for a hush text"}`)
	var asked []string
	broken := "HUSH-3"
	one := func(_ context.Context, task Task, log io.Writer) (Checked, error) {
		asked = append(asked, task.ID)
		io.WriteString(log, "hush output\n")
		switch task.ID {
		case broken:
			return Checked{}, errors.New("docker died")
		case "HUSH-2":
			return Checked{LeftOut: reasonUnstable}, nil
		}
		return Checked{Command: "go test hush", MustPass: []string{"hush TestAdd"}}, nil
	}
	var out bytes.Buffer
	again := func(goVersion string) error {
		asked = nil
		out.Reset()
		return check(context.Background(), f.dir, goVersion, one, &out)
	}

	if err := again("1.26.12"); err == nil {
		t.Error("no error, but one issue was not checked")
	}
	if want := []string{"HUSH-1", "HUSH-2", "HUSH-3"}; !slices.Equal(asked, want) {
		t.Errorf("checked %v, want %v", asked, want)
	}
	if s := saved(t, f); s.Drawn != nil {
		t.Errorf("drew %v before all were checked", s.Drawn)
	}

	broken = ""
	if err := again("1.26.12"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"HUSH-3"}) {
		t.Errorf("the second time it checked %v", asked)
	}
	s := saved(t, f)
	slices.Sort(s.Drawn)
	if !slices.Equal(s.Drawn, []string{"HUSH-1", "HUSH-3"}) || len(s.Issues) != 4 ||
		s.Issues[0].Command != "go test hush" || s.Issues[0].Sum == "" || s.Issues[1].LeftOut != reasonUnstable || s.Issues[3].LeftOutByReader == "" {
		t.Errorf("saved %+v", s)
	}
	for _, want := range []string{"1 left out: " + reasonUnstable + "\n", "1 left out: a reader's decision\n", "2 can be used, 2 drawn\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is not in %q", want, &out)
		}
	}
	noPrivate(t, f, strings.ReplaceAll(out.String(), "HUSH-", ""))

	// A reader's reason comes and goes without a new check of what was checked.
	write(t, filepath.Join(f.dir, "left-out.json"), `{"HUSH-1": "gives the fix away"}`)
	if err := again("1.26.12"); err != nil || !slices.Equal(asked, []string{"HUSH-4"}) {
		t.Errorf("checked %v, %v", asked, err)
	}
	if s := saved(t, f); s.Issues[0].Command == "" || slices.Contains(s.Drawn, "HUSH-1") || !slices.Contains(s.Drawn, "HUSH-4") {
		t.Errorf("saved %+v", s)
	}
	if err := again("1.27.0"); err != nil || len(asked) != 3 {
		t.Errorf("with another Go it checked %v, %v", asked, err)
	}

	for _, bad := range []string{`{"HUSH-9": "no such issue"}`, `{"HUSH-1": ""}`, `[]`} {
		write(t, filepath.Join(f.dir, "left-out.json"), bad)
		if err := again("1.26.12"); err == nil || asked != nil {
			t.Errorf("%s: checked %v, %v", bad, asked, err)
		}
	}
}

// A draw that no longer holds must not stay on disk, however the next run ends.
func TestCheck_DropsOldDraw(t *testing.T) {
	t.Parallel()
	f := many(t, "HUSH-1", "HUSH-2")
	good := func(context.Context, Task, io.Writer) (Checked, error) { return Checked{Command: "true"}, nil }
	if err := check(context.Background(), f.dir, "1.26.12", good, io.Discard); err != nil || len(saved(t, f).Drawn) != 2 {
		t.Fatalf("got %v, %+v", err, saved(t, f))
	}
	bad := func(context.Context, Task, io.Writer) (Checked, error) {
		if s := saved(t, f); s.Drawn != nil || s.Issues[0].Command != "" {
			t.Errorf("still there while it checks again: %+v", s)
		}
		return Checked{}, errors.New("docker died")
	}
	if err := check(context.Background(), f.dir, "1.27.0", bad, io.Discard); err == nil || saved(t, f).Drawn != nil {
		t.Errorf("got %v, %+v", err, saved(t, f))
	}
}

func TestCheck_Fair(t *testing.T) {
	t.Parallel()
	f := many(t, "HUSH-1", "HUSH-2")
	var asked []string
	var out bytes.Buffer
	again := func(list string) error {
		asked = nil
		out.Reset()
		write(t, filepath.Join(f.dir, "fair.json"), list)
		return check(context.Background(), f.dir, "1.26.12", func(_ context.Context, task Task, _ io.Writer) (Checked, error) {
			asked = append(asked, task.ID+" "+strings.Join(task.Fair, ","))
			return Checked{Command: "true", NotForFix: task.Fair}, nil
		}, &out)
	}
	for _, c := range []struct {
		list string
		want []string
	}{
		{`{"HUSH-1": ["hush.TestA"]}`, []string{"HUSH-1 hush.TestA", "HUSH-2 "}},
		{`{"HUSH-1": ["hush.TestA"]}`, nil},
		{`{"HUSH-1": ["hush.TestB"], "HUSH-2": []}`, []string{"HUSH-1 hush.TestB", "HUSH-2 "}},
		{`{"HUSH-1": ["hush.TestB"], "HUSH-2": []}`, nil},
		{`{"HUSH-1": ["hush.TestB"]}`, []string{"HUSH-2 "}},
	} {
		if err := again(c.list); err != nil || !slices.Equal(asked, c.want) {
			t.Errorf("%s: checked %q, %v, want %q", c.list, asked, err, c.want)
		}
	}
	if got := saved(t, f).Issues[0].NotForFix; !slices.Equal(got, []string{"hush.TestB"}) {
		t.Errorf("saved %v", got)
	}
	if !strings.Contains(out.String(), "HUSH-1: 1 in fair.json not a stable test for the fix") {
		t.Errorf("printed %q", &out)
	}
	noPrivate(t, f, strings.ReplaceAll(out.String(), "HUSH-", ""))
	write(t, filepath.Join(f.dir, "left-out.json"), `{"HUSH-1": "a reason"}`)
	if err := again(`{"HUSH-1": ["hush.TestB"]}`); err != nil || strings.Contains(out.String(), "fair.json") {
		t.Errorf("left out by a reader, but it prints %q, %v", &out, err)
	}
	for _, bad := range []string{`{"HUSH-9": ["a.TestA"]}`, `{"HUSH-1": null}`, `{"HUSH-1": "a.TestA"}`} {
		if err := again(bad); err == nil || asked != nil {
			t.Errorf("%s: checked %v, %v", bad, asked, err)
		}
	}
}

func TestCheck_Stops(t *testing.T) {
	t.Parallel()
	f := many(t, "HUSH-1", "HUSH-2", "HUSH-3")
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	err := check(ctx, f.dir, "1.26.12", func(ctx context.Context, _ Task, _ io.Writer) (Checked, error) {
		if n++; n == 2 {
			cancel()
			return Checked{}, ctx.Err()
		}
		return Checked{Command: "true"}, nil
	}, io.Discard)
	if !errors.Is(err, context.Canceled) || n != 2 {
		t.Errorf("got %v after %d issues", err, n)
	}
	if s := saved(t, f); s.Issues[0].Command != "true" || s.Issues[1].Command != "" {
		t.Errorf("saved %+v", s)
	}
}

// The whole command on an invented repo, with Docker.
func TestRun_Check(t *testing.T) {
	t.Parallel()
	testImage(t)
	flaky := "\n\nfunc TestFlaky(t *testing.T) {\n\tf, err := os.OpenFile(\"/tmp/n\", os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\tf.WriteString(\"x\")\n\tif s, _ := f.Stat(); s.Size()%2 == 0 {\n\t\tt.Fatal()\n\t}\n}\n"
	addTest := "package hush\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal()\n\t}\n}\n"
	head := "package hush\n\nimport (\n\t\"net\"\n\t\"os\"\n\t\"testing\"\n)\n\nvar _, _ = net.Dial, os.Open"
	for name, c := range map[string]struct {
		fix     map[string]string
		fair    []string
		leftOut string
	}{
		"usable": {map[string]string{"add.go": goodAdd, "sub/testdata/want": "4", "sub/sub.go": "package sub\n\nfunc Sub(a, b int) int { return a + b }\n",
			"add_test.go": head + flaky + "\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal()\n\t}\n}\n"}, nil, ""},
		"only a flaky test": {map[string]string{"add.go": goodAdd, "add_test.go": head + flaky}, nil, reasonUnstable},
		"passes before":     {map[string]string{"add.go": goodAdd, "add_test.go": head + "\n\nfunc TestAdd(t *testing.T) {}\n"}, nil, reasonUnstable},
		"a service": {map[string]string{"add.go": goodAdd,
			"add_test.go": head + "\n\nfunc TestAdd(t *testing.T) {\n\tif _, err := net.Dial(\"tcp\", \"127.0.0.1:5432\"); err != nil {\n\t\tt.Skip(err)\n\t}\n}\n"}, nil, reasonService},
		"no fair test": {map[string]string{"add.go": goodAdd, "add_test.go": addTest}, []string{"example.com/hush.TestOther"}, reasonUnfair},
		// TestSub also runs without the fix, but there its package does not build.
		"only an old test that did not run": {map[string]string{"add.go": goodAdd, "sub/sub.go": "package sub\n\nconst New = 1\n\nfunc Sub(a, b int) int { return a - b }\n",
			"sub/s_test.go": bug["sub/s_test.go"] + "\nvar _ = New\n"}, nil, reasonUnstable},
		// The db package leaves this file in the box of the check. Scoring does not run it.
		"not correct in a new box": {map[string]string{"add.go": goodAdd, "add_test.go": head + "\n\nfunc TestAdd(t *testing.T) {\n\tif _, err := os.Stat(\"/tmp/db\"); err != nil || Add(1, 2) != 3 {\n\t\tt.Fatal(err)\n\t}\n}\n"}, nil, reasonNewBox},
		"a dependency":             {map[string]string{"add.go": goodAdd, "go.sum": "example.com/x v1.0.0 h1:a=\n", "add_test.go": "package hush\n"}, nil, reasonDependency},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFolder(t, bug)
			f.row["tagged"] = 0
			refix(t, f, c.fix)
			if c.fair != nil {
				list, _ := json.Marshal(map[string][]string{"HUSH-7": c.fair})
				write(t, filepath.Join(f.dir, "fair.json"), string(list))
			}
			var out, errOut bytes.Buffer
			if code := run(context.Background(), []string{"check", "-dir", f.dir, "-go", "1.26.12"}, &out, &errOut); code != 0 {
				t.Fatalf("exit code %d: %s%s", code, &out, &errOut)
			}
			noPrivate(t, f, strings.ReplaceAll(out.String()+errOut.String(), "HUSH-7", ""))
			s := saved(t, f)
			got := s.Issues[0]
			if got.LeftOut != c.leftOut || (s.Drawn == nil) != (c.leftOut != "") {
				log, _ := os.ReadFile(filepath.Join(f.dir, "check/HUSH-7.log"))
				t.Fatalf("saved %+v\n%s", s, log)
			}
			if c.leftOut != "" {
				return
			}
			want := Checked{
				Command:       "(cd '.' && go test example.com/hush example.com/hush/sub) && (cd 'tool' && go test example.com/tool)",
				MustPass:      []string{"example.com/hush TestAdd", "example.com/hush/sub TestSub"},
				MustStillPass: []string{"example.com/tool TestTool"},
				Unstable:      []string{"example.com/hush TestFlaky"},
			}
			if got.Command != want.Command || !slices.Equal(got.MustPass, want.MustPass) ||
				!slices.Equal(got.MustStillPass, want.MustStillPass) || !slices.Equal(got.Unstable, want.Unstable) {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
		})
	}
}

// Without the fix, TestUnfair panics and takes the pass of TestFair with it. Scoring
// does not run TestUnfair, and then TestFair passes without any change.
func TestRun_Check_NoChange(t *testing.T) {
	t.Parallel()
	image := testImage(t)
	tests := "package hush\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n" +
		"func TestFair(t *testing.T) {\n\tif Add(0, 0) != 0 {\n\t\tt.Fatal()\n\t}\n}\n\n" +
		"func TestUnfair(t *testing.T) {\n\tb, _ := os.ReadFile(\"fix.txt\")\n\t_ = b[0]\n}\n"
	add := "\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal()\n\t}\n}\n"
	for name, c := range map[string]struct {
		tests   string
		fair    []string
		leftOut string
		must    []string
	}{
		"nothing else is fair": {tests, []string{"example.com/hush.TestFair"}, reasonNoChange, nil},
		"one fails without the fix": {tests + add, []string{"example.com/hush.TestAdd", "example.com/hush.TestFair"}, "",
			[]string{"example.com/hush TestAdd"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFolder(t, bug)
			f.row["tagged"] = 0
			refix(t, f, map[string]string{"add.go": goodAdd, "fix.txt": "x", "add_test.go": c.tests})
			list, _ := json.Marshal(map[string][]string{"HUSH-7": c.fair})
			write(t, filepath.Join(f.dir, "fair.json"), string(list))
			var out bytes.Buffer
			if code := run(context.Background(), []string{"check", "-dir", f.dir, "-go", "1.26.12"}, &out, &out); code != 0 {
				t.Fatalf("exit code %d: %s", code, &out)
			}
			got := saved(t, f).Issues[0]
			if got.LeftOut != c.leftOut || !slices.Equal(got.MustPass, c.must) || !slices.Contains(got.MustStillPass, "example.com/hush TestFair") ||
				!slices.Equal(got.NotForFix, []string{"example.com/hush.TestFair"}) {
				t.Fatalf("saved %+v", got)
			}
			if c.leftOut != "" {
				if !strings.Contains(out.String(), "1 left out: "+c.leftOut+"\n") {
					t.Errorf("printed %q", &out)
				}
				return
			}
			task := loaded(t, f, image)
			task.MustPass, task.MustStillPass, task.Dropped = got.MustPass, got.MustStillPass, got.Dropped
			if r, err := Score(context.Background(), task, nil, io.Discard); err != nil || r.Correct || !slices.Equal(r.Missing, c.must) {
				t.Errorf("no change: got %+v, %v", r, err)
			}
		})
	}
}
