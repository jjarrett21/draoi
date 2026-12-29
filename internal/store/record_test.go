package store

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// opened is goal "g" of the checkout root of the repo common.
func opened(t *testing.T, root, common string) *Store {
	t.Helper()
	s, err := Open(root, common, "g")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func perm(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestRecord_RoundTrip(t *testing.T) {
	root := t.TempDir()
	s := opened(t, root, root)
	if r, err := s.LoadRecord(); err != nil || r.Tip != "" || len(r.Heads) != 0 {
		t.Fatalf("with no record: %+v, %v", r, err)
	}
	if err := s.SaveRecord(Record{Tip: "c1"}); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadRecord()
	if err != nil || r.Tip != "c1" {
		t.Fatalf("without heads: %+v, %v", r, err)
	}
	r.Heads[root] = Head{Commit: "c2", Branch: "refs/heads/main"}
	if err := s.SaveRecord(r); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LoadRecord(); err != nil || !reflect.DeepEqual(got, r) {
		t.Errorf("got %+v, %v; want %+v", got, err, r)
	}

	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if r.Repo != real || r.Goal != "g" {
		t.Errorf("record of %q, goal %q", r.Repo, r.Goal)
	}
	path := s.recordFile()
	if perm(t, path) != 0o600 || perm(t, filepath.Dir(path)) != 0o700 {
		t.Errorf("modes %v and %v", perm(t, path), perm(t, filepath.Dir(path)))
	}
	if got := files(t, root); len(got) != 0 {
		t.Errorf("the checkout holds %v", got)
	}

	for _, bad := range []string{"", "{}", "null", read(t, path) + "x"} {
		write(t, path, bad)
		if _, err := s.LoadRecord(); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Dir(path), 0o700)
	if _, err := s.LoadRecord(); err == nil && os.Getuid() != 0 {
		t.Error("an unreadable folder reads as no record")
	}
}

func TestRecord_SharedByWorktrees(t *testing.T) {
	common := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(common, link); err != nil {
		t.Fatal(err)
	}
	a, b := opened(t, "/a", common), opened(t, "/b", link)
	if err := a.SaveRecord(Record{Tip: "c1", Heads: map[string]Head{"/a": {Commit: "ha"}}}); err != nil {
		t.Fatal(err)
	}
	r, err := b.LoadRecord()
	if err != nil || r.Tip != "c1" || r.Heads["/b"] != (Head{}) {
		t.Fatalf("%+v, %v", r, err)
	}
	r.Heads["/b"] = Head{Commit: "hb"}
	if err := b.SaveRecord(r); err != nil {
		t.Fatal(err)
	}
	r, err = a.LoadRecord()
	if err != nil || r.Tip != "c1" || r.Heads["/a"].Commit != "ha" || r.Heads["/b"].Commit != "hb" {
		t.Errorf("%+v, %v", r, err)
	}
	if other, err := opened(t, "/a", t.TempDir()).LoadRecord(); err != nil || other.Tip != "" {
		t.Errorf("another repo has %+v, %v", other, err)
	}
	if other, err := a.Goal("h").LoadRecord(); err != nil || other.Tip != "" {
		t.Errorf("another goal has %+v, %v", other, err)
	}
}

func TestRecord_WrongRepoRefused(t *testing.T) {
	root := t.TempDir()
	s := opened(t, root, root)
	if err := s.SaveRecord(Record{Tip: "c1"}); err != nil {
		t.Fatal(err)
	}
	good := read(t, s.recordFile())
	for _, change := range [][2]string{{`"repo": "`, `"repo": "/other`}, {`"goal": "g"`, `"goal": "h"`}} {
		bad := strings.Replace(good, change[0], change[1], 1)
		if bad == good {
			t.Fatalf("no %s in %s", change[0], good)
		}
		write(t, s.recordFile(), bad)
		if r, err := s.LoadRecord(); err == nil || !strings.Contains(err.Error(), s.recordFile()) {
			t.Errorf("%s: %+v, %v", change[1], r, err)
		}
	}
}

func TestLock_HeldAcrossWorktrees(t *testing.T) {
	common := t.TempDir()
	a, b := opened(t, t.TempDir(), common), opened(t, t.TempDir(), common)
	unlock, err := a.Lock()
	if err != nil {
		t.Fatal(err)
	}
	const want = "goal g is already running here or in another worktree of this repo"
	for range 2 { // a lock that failed keeps nothing
		if _, err := b.Lock(); err == nil || err.Error() != want {
			t.Fatalf("second lock: %v", err)
		}
	}
	other, err := b.Goal("h").Lock()
	if err != nil {
		t.Fatalf("another goal: %v", err)
	}
	other()
	unlock()
	if unlock, err = b.Lock(); err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	unlock()
}

func TestLoadTask_OldKeysIgnored(t *testing.T) {
	s := open(t.TempDir())
	want := TaskState{Status: Accepted, Attempt: 2}
	if err := s.SaveTask("t", want); err != nil {
		t.Fatal(err)
	}
	now := read(t, s.stateFile("t"))
	write(t, s.stateFile("t"), strings.Replace(now, "{", `{"tip": "c1", "head": "c2", "head_branch": "refs/heads/main",`, 1))
	if got, err := s.LoadTask("t"); err != nil || got != want {
		t.Errorf("%+v, %v", got, err)
	}
	if err := s.SaveTask("t", want); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.stateFile("t")); got != now {
		t.Errorf("saved again as\n%s", got)
	}
}

func TestStateDir_RelativeXDGIgnored(t *testing.T) {
	t.Setenv("HOME", "/home/x")
	for value, want := range map[string]string{
		"":          "/home/x/.local/state/draoi",
		"rel/state": "/home/x/.local/state/draoi",
		"/state":    "/state/draoi",
	} {
		t.Setenv("XDG_STATE_HOME", value)
		if got, err := StateDir(); err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", value, got, err, want)
		}
	}
}
