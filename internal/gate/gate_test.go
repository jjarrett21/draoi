package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

var goal = contract.Goal{ID: "g", Tasks: []contract.Task{{ID: "t"}}}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newRepo makes a committed repo holding a contract, with HOME, and so git's
// global config and the cache folder, at a temporary place.
func newRepo(t *testing.T) (gitx.Repo, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.name", "T")
	git(t, dir, "config", "user.email", "t@example.com")
	write(t, filepath.Join(dir, "base.txt"), "base\n")
	write(t, filepath.Join(dir, ".gitignore"), "*.ignored\n.draoi/DOGMA.md\n")
	write(t, filepath.Join(dir, ".draoi/config.json"), "{}\n")
	write(t, filepath.Join(dir, ".draoi/goals/g/GOAL.md"), "goal\n")
	write(t, filepath.Join(dir, ".draoi/goals/g/tasks/t/TASK.md"), "task\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "base")
	r, err := gitx.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	return r, git(t, dir, "rev-parse", "HEAD")
}

func worktree(t *testing.T, r gitx.Repo, commit string) string {
	t.Helper()
	dir, remove, err := r.AddWorktree(commit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := remove(); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func logFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func spec(commit, command string) CheckSpec {
	return CheckSpec{Kind: "task", Command: command, Commit: commit, Timeout: time.Minute}
}

// breakPS makes process groups impossible to show dead, so proc reports survivors.
func breakPS(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte("#!/bin/sh\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func wantEnv(t *testing.T, err error, texts ...string) {
	t.Helper()
	if !errors.Is(err, ErrEnvironment) {
		t.Fatalf("err = %v, want ErrEnvironment", err)
	}
	for _, s := range texts {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q does not contain %q", err, s)
		}
	}
}

func wantNoProof(t *testing.T, ev store.Evidence) {
	t.Helper()
	if ev.Proves(ev.Commit, ev.ContractHash) {
		t.Errorf("evidence proves: %+v", ev)
	}
}

func TestScope(t *testing.T) {
	g := contract.Goal{
		Proof: []string{"goal_test.sh"},
		Tasks: []contract.Task{{Proof: []string{"login/login_test.go"}}, {Proof: []string{"other_test.go"}}},
	}
	task := g.Tasks[0]
	task.Owns = []string{"login/", "go.mod", "vendor/"}
	cfg := contract.Config{Protected: []string{"go.mod", "Makefile", "secrets/", "login/Keys.go"}}

	const (
		draoi     = "under .draoi/"
		proof     = "proof files"
		protected = "protected"
		outside   = "outside owns"
	)
	for _, tc := range []struct{ file, reason string }{
		{"login/login.go", ""},
		{"go.mod", ""},               // protected, but owned
		{"login/Keys.go", protected}, // owning a folder around it is not enough
		{"vendor", ""},               // a folder replaced by a file
		{".draoi/config.json", draoi},
		{".draoi", draoi},
		{".Draoi/goals/g/GOAL.md", draoi},
		{"login/login_test.go", proof}, // inside an owned folder
		{"login/Login_test.go", proof},
		{"Login/login_test.go", proof},
		{"goal_test.sh", proof},
		{"other_test.go", proof},
		{"Makefile", protected},
		{"makefile", protected},
		{"secrets/key", protected},
		{"Secrets/key", protected},
		{"secrets", protected},
		{"Go.mod", protected}, // owns is exact
		{"main.go", outside},
		{"Login/a.go", outside},
		{"login2/a.go", outside},
		{"login/login_te\ufb06.go", proof}, // st ligature: the same file on APFS
		{"login/login_te\ufb05.go", proof}, // long-s t
	} {
		err := Scope([]string{tc.file}, g, task, cfg)
		switch {
		case tc.reason == "" && err != nil:
			t.Errorf("%s: %v", tc.file, err)
		case tc.reason != "" && (err == nil || !strings.Contains(err.Error(), tc.reason) || !strings.Contains(err.Error(), tc.file)):
			t.Errorf("%s: err = %v, want %q", tc.file, err, tc.reason)
		}
	}

	if err := Scope(nil, g, task, cfg); err != nil {
		t.Errorf("no changes: %v", err)
	}
	err := Scope([]string{"z.go", "Makefile", "goal_test.sh", "login/ok.go", ".draoi/x", "a.go"}, g, task, cfg)
	if err == nil {
		t.Fatal("no error")
	}
	last := -1
	for _, s := range []string{draoi, ".draoi/x", proof, "goal_test.sh", protected, "Makefile", outside, "z.go, a.go"} {
		i := strings.Index(err.Error(), s)
		if i <= last {
			t.Errorf("%q missing or out of order in %q", s, err)
		}
		last = i
	}
	if strings.Contains(err.Error(), "ok.go") {
		t.Errorf("allowed file named: %v", err)
	}
}

// A protected path changes only if an owns entry that covers it is itself protected.
func TestScope_Protected(t *testing.T) {
	for _, c := range []struct {
		protected, owns, file string
		allowed               bool
	}{
		{"web/package.json", "web/", "web/package.json", false},
		{"web/package.json", "web/package.json", "web/package.json", true},
		{"web/package.json", "web/", "web/index.js", true},
		{"ci/", "ci/", "ci/test.yml", true},
		{"ci/", "ci/test.yml", "ci/test.yml", true},
		{"ci/", "ci/jobs/", "ci/jobs/a.yml", true},
		// The disk may not tell the case apart, so neither does protection.
		{"web/package.json", "web/", "web/Package.json", false},
		{"CI/", "src/", "ci/test.yml", false},
		{"ci/", "CI/", "CI/test.yml", true},
		{"Web/Package.json", "web/package.json", "web/package.json", true},
	} {
		task := contract.Task{Owns: []string{c.owns}}
		err := Scope([]string{c.file}, contract.Goal{}, task, contract.Config{Protected: []string{c.protected}})
		if c.allowed != (err == nil) || err != nil && !strings.Contains(err.Error(), "protected paths: "+c.file) {
			t.Errorf("protected %s, owns %s, changed %s: %v", c.protected, c.owns, c.file, err)
		}
	}
}

func TestScope_MultiCharacterFolds(t *testing.T) {
	for proof, alias := range map[string]string{
		"a/off.go": "a/o\ufb00.go", "a/fi.go": "a/\ufb01.go", "a/fl.go": "a/\ufb02.go",
		"a/ffi.go": "a/\ufb03.go", "a/ffl.go": "a/\ufb04.go", "a/st.go": "a/\ufb05.go",
		"a/St.go": "a/\ufb06.go", "a/pass.go": "a/pa\u00df.go", "a/PASS.go": "a/pa\u1e9e.go",
		"a/gro\u00df.go": "a/GROSS.go",
	} {
		g := contract.Goal{Proof: []string{proof}}
		err := Scope([]string{alias}, g, contract.Task{Owns: []string{"a/"}}, contract.Config{})
		if err == nil || !strings.Contains(err.Error(), "proof files") {
			t.Errorf("%q over %q: %v", alias, proof, err)
		}
	}
}

func TestScope_QuotesAwkwardNames(t *testing.T) {
	for _, name := range []string{"x\nproof files: forged", "x\r.go", `x".go`, "x'.go", "x\u2028y", "x\xff"} {
		err := Scope([]string{name}, contract.Goal{}, contract.Task{}, contract.Config{})
		if err == nil || !strings.HasSuffix(err.Error(), "outside owns: "+strconv.Quote(name)) {
			t.Errorf("%q: %v", name, err)
		}
	}
	err := Scope([]string{"a b/\u00e9.go"}, contract.Goal{}, contract.Task{}, contract.Config{})
	if err == nil || !strings.HasSuffix(err.Error(), ": a b/\u00e9.go") {
		t.Errorf("plain name: %v", err)
	}
}

// cancelDuring wraps git so that ctx is cancelled while the nth call naming
// word is running. That call then fails, as an interrupted git would, or goes
// on to succeed.
func cancelDuring(t *testing.T, word string, nth int, fail bool) context.Context {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	then := ""
	if fail {
		then = "exit 130"
	}
	script := fmt.Sprintf(`#!/bin/sh
for a in "$@"; do
	if [ "$a" = %s ]; then
		echo >> %[2]s/calls
		if [ "$(wc -l < %[2]s/calls)" -eq %d ]; then
			: > %[2]s/started
			while [ ! -e %[2]s/go ]; do sleep 0.01; done
			%[4]s
		fi
		break
	fi
done
exec %[5]s "$@"
`, word, dir, nth, then, real)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+path)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		for {
			if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
				cancel()
				os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)
				return
			}
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() {
		close(done)
		if ctx.Err() == nil {
			t.Errorf("git %s call %d never happened", word, nth)
		}
		cancel()
	})
	return ctx
}

func TestSetup_CancelDuringStatus(t *testing.T) {
	for _, fail := range []bool{true, false} {
		t.Run(fmt.Sprint("fail=", fail), func(t *testing.T) {
			r, head := newRepo(t)
			dir := worktree(t, r, head)
			ctx := cancelDuring(t, "status", 1, fail)
			err := Setup(ctx, r, contract.Config{Setup: "echo > junk.txt"}, dir, nil, nil, nil)
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrEnvironment) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestCheck_CancelDuringGit(t *testing.T) {
	for _, tc := range []struct {
		word string
		nth  int
	}{
		{"rev-parse", 1},
		{"worktree", 1},
		{"ls-tree", 1},  // the checkout guard
		{"ls-files", 1}, // the checkout guard
		{"status", 1},   // after setup
	} {
		for _, fail := range []bool{true, false} {
			t.Run(fmt.Sprint(tc.word, tc.nth, " fail=", fail), func(t *testing.T) {
				r, head := newRepo(t)
				ctx := cancelDuring(t, tc.word, tc.nth, fail)
				ev, err := Check(ctx, r, goal, contract.Config{Setup: "true"}, spec(head, "true"))
				if !errors.Is(err, context.Canceled) || errors.Is(err, ErrEnvironment) || errors.Is(err, ErrCheckout) || ev != (store.Evidence{}) {
					t.Errorf("ev = %+v, err = %v", ev, err)
				}
			})
		}
	}
}

// stage puts an entry in the index without the disk, under exactly name.
func stage(t *testing.T, dir, mode, hash, name string) {
	t.Helper()
	// On stdin: git rewrites the Unicode form of arguments on macOS.
	cmd := exec.Command("git", "update-index", "--index-info")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(mode + " " + hash + "\t" + name + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-index: %v\n%s", err, out)
	}
}

// commitBoth commits, through plumbing, one more entry under a name the disk may
// treat as an existing one's.
func commitBoth(t *testing.T, r gitx.Repo, mode, name, content string) string {
	t.Helper()
	blob := filepath.Join(t.TempDir(), "blob")
	write(t, blob, content)
	stage(t, r.Root, mode, git(t, r.Root, "hash-object", "-w", blob), name)
	tree := git(t, r.Root, "write-tree")
	return git(t, r.Root, "commit-tree", tree, "-p", "HEAD", "-m", "alias")
}

func TestCheck_AliasedNamesDoNotCheckOut(t *testing.T) {
	outside := t.TempDir()
	for _, tc := range []struct {
		name, approved, mode, alias, content string
		want                                 []string
	}{
		{"ligature", "login_test.go", "100644", "login_te\ufb06.go", "agent\n", []string{"login_test.go", "login_te\ufb06.go"}},
		{"case", "login_test.go", "100644", "Login_test.go", "agent\n", []string{"login_test.go", "Login_test.go"}},
		{"normalization", "caf\u00e9_test.go", "100644", "cafe\u0301_test.go", "agent\n", []string{"caf\u00e9_test.go", "cafe\u0301_test.go"}},
		{"same content", "login_test.go", "100644", "Login_test.go", "the approved proof\n", []string{"login_test.go", "Login_test.go"}},
		{"file over folder", "dir/proof.go", "100644", "DIR", "agent\n", []string{"DIR"}},
		{"symlink over folder", "dir/proof.go", "120000", "DIR", outside, []string{"DIR"}},
		{"one file, two folder spellings", "Docs/a.md", "100644", "docs/a.md", "agent\n", []string{"Docs/a.md", "docs/a.md"}},
		{"symlink to itself over folder", "Dir/p.go", "120000", "dir", "dir", []string{"Dir/p.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The alias of a folder is the folder's own name.
			own := tc.approved
			if d := filepath.Dir(own); d != "." {
				own = d
			}
			probe := t.TempDir()
			write(t, filepath.Join(probe, own), "")
			if _, err := os.Lstat(filepath.Join(probe, tc.alias)); errors.Is(err, os.ErrNotExist) {
				t.Skip("this disk keeps the names apart")
			}
			r, _ := newRepo(t)
			write(t, filepath.Join(r.Root, tc.approved), "the approved proof\n")
			git(t, r.Root, "add", "-A")
			git(t, r.Root, "commit", "-qm", "proof")
			commit := commitBoth(t, r, tc.mode, tc.alias, tc.content)
			marker := filepath.Join(t.TempDir(), "ran")
			cfg := contract.Config{Setup: ": > " + marker}
			ev, err := Check(context.Background(), r, goal, cfg, spec(commit, ": > "+marker))
			if !errors.Is(err, ErrCheckout) || errors.Is(err, ErrEnvironment) || ev != (store.Evidence{}) {
				t.Fatalf("ev = %+v, err = %v", ev, err)
			}
			for _, s := range append([]string{"does not check out"}, tc.want...) {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not name %q", err, s)
				}
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Error("setup or the check ran")
			}
		})
	}
}

func TestCheck_OrdinaryCommitsPassTheGuard(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, dir string){
		"plain": func(t *testing.T, dir string) {},
		"autocrlf": func(t *testing.T, dir string) {
			git(t, dir, "config", "core.autocrlf", "true")
			write(t, filepath.Join(dir, "dos.txt"), "a\r\nb\r\n")
		},
		"crlf in the blob": func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "dos.txt"), "a\r\nb\r\n")
			git(t, dir, "add", "-A")
			git(t, dir, "config", "core.autocrlf", "true")
		},
		"crlf under text":        crlfUnder("*.txt text\n"),
		"crlf under text eol=lf": crlfUnder("*.txt text eol=lf\n"),
		"crlf under eol=crlf":    crlfUnder("*.txt eol=crlf\n"),
		"crlf under text=auto":   crlfUnder("* text=auto\n"),
		"expanded ident": func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "id.txt"), "$Id: 0123456789012345678901234567890123456789 $\n")
			git(t, dir, "add", "-A")
			git(t, dir, "commit", "-qm", "id")
			write(t, filepath.Join(dir, ".gitattributes"), "*.txt ident\n")
			git(t, dir, "add", ".gitattributes")
		},
		"sparse checkout": func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "keep/a"), "a\n")
			write(t, filepath.Join(dir, "drop/deep/b"), "b\n")
			git(t, dir, "add", "-A")
			git(t, dir, "commit", "-qm", "two folders")
			git(t, dir, "sparse-checkout", "set", "keep", ".draoi")
		},
		"submodule never initialised": func(t *testing.T, dir string) {
			git(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+git(t, dir, "rev-parse", "HEAD")+",sub")
			if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"dangling symlink": func(t *testing.T, dir string) {
			if err := os.Symlink("nowhere", filepath.Join(dir, "dangling")); err != nil {
				t.Fatal(err)
			}
		},
		"folders differing by case": func(t *testing.T, dir string) {
			blob := git(t, dir, "hash-object", "-w", "base.txt")
			stage(t, dir, "100644", blob, "Docs/a.md")
			stage(t, dir, "100644", blob, "docs/b.md")
		},
		"submodule beside a folder differing by case": func(t *testing.T, dir string) {
			stage(t, dir, "160000", git(t, dir, "rev-parse", "HEAD"), "LIB")
			stage(t, dir, "100644", git(t, dir, "hash-object", "-w", "base.txt"), "lib/x.go")
		},
		"executable and symlink": func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "run.sh"), "#!/bin/sh\n")
			if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("run.sh", filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := newRepo(t)
			prepare(t, r.Root)
			if name == "plain" || name == "autocrlf" || name == "executable and symlink" || name == "dangling symlink" {
				git(t, r.Root, "add", "-A")
			}
			git(t, r.Root, "commit", "-qm", name, "--allow-empty")
			ev, err := Check(context.Background(), r, goal, contract.Config{}, spec("HEAD", "true"))
			if err != nil || ev.ExitCode != 0 {
				t.Errorf("ev = %+v, err = %v", ev, err)
			}
		})
	}
}

// crlfUnder commits a CRLF file as it is, then attributes that would have normalized it.
func crlfUnder(attributes string) func(t *testing.T, dir string) {
	return func(t *testing.T, dir string) {
		write(t, filepath.Join(dir, "dos.txt"), "a\r\nb\r\n")
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-qm", "dos")
		write(t, filepath.Join(dir, ".gitattributes"), attributes)
		git(t, dir, "add", ".gitattributes")
	}
}

func TestCheck_EmptySetupNeedsNoTempFile(t *testing.T) {
	r, head := newRepo(t)
	t.Setenv("TMPDIR", "/nonexistent")
	if _, err := Check(context.Background(), r, goal, contract.Config{}, spec(head, "true")); err != nil {
		t.Error(err)
	}
}

func setup(t *testing.T, ctx context.Context, command string) error {
	t.Helper()
	r, head := newRepo(t)
	return Setup(ctx, r, contract.Config{Setup: command}, worktree(t, r, head), logFile(t), nil, nil)
}

func TestSetup_FailureIsEnvironment(t *testing.T) {
	wantEnv(t, setup(t, context.Background(), "exit 1"), "exit code 1")
}

func TestSetup_Clean(t *testing.T) {
	r, head := newRepo(t)
	dir, log, pid := worktree(t, r, head), logFile(t), 0
	cfg := contract.Config{Setup: "echo hello; : > x.ignored"}
	if err := Setup(context.Background(), r, cfg, dir, log, func(p int) { pid = p }, nil); err != nil {
		t.Fatal(err)
	}
	if pid == 0 || read(t, log.Name()) != "hello\n" {
		t.Errorf("pid = %d, log = %q", pid, read(t, log.Name()))
	}
	if err := Setup(context.Background(), r, contract.Config{}, "/nonexistent", nil, nil, nil); err != nil {
		t.Errorf("empty setup: %v", err)
	}
}

func TestSetup_CannotStart(t *testing.T) {
	r, _ := newRepo(t)
	err := Setup(context.Background(), r, contract.Config{Setup: "true"}, filepath.Join(t.TempDir(), "gone"), nil, nil, nil)
	wantEnv(t, err)
}

func TestSetup_UnignoredFilesNamed(t *testing.T) {
	err := setup(t, context.Background(), "echo x > junk.txt")
	wantEnv(t, err, "junk.txt", ".gitignore")
	if strings.Contains(err.Error(), "modified") {
		t.Errorf("untracked file called modified: %v", err)
	}
}

func TestSetup_ModifiedTrackedFiles(t *testing.T) {
	for _, command := range []string{"echo x >> base.txt", "rm base.txt"} {
		err := setup(t, context.Background(), command)
		wantEnv(t, err, "base.txt", "modified")
		if strings.Contains(err.Error(), ".gitignore") {
			t.Errorf("%s: .gitignore mentioned: %v", command, err)
		}
	}
}

func TestSetup_ManyFilesCounted(t *testing.T) {
	err := setup(t, context.Background(), "for i in 10 11 12 13 14 15 16 17 18 19 20 21; do echo > f$i; done")
	wantEnv(t, err, "f10", "f19", "12 ")
	if strings.Contains(err.Error(), "f20") {
		t.Errorf("more than 10 named: %v", err)
	}
}

func TestSetup_Context(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := setup(t, ctx, "true")
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrEnvironment) {
		t.Errorf("cancel: %v", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	wantEnv(t, setup(t, ctx, "sleep 30"), "timed out")
}

func TestSetup_SurvivorsAreEnvironment(t *testing.T) {
	r, head := newRepo(t)
	dir := worktree(t, r, head)
	breakPS(t)
	wantEnv(t, Setup(context.Background(), r, contract.Config{Setup: "true"}, dir, nil, nil, nil), "still alive")
}

func TestCheck_Pass(t *testing.T) {
	r, head := newRepo(t)
	hash, err := contract.Hash(r.Root, goal)
	if err != nil {
		t.Fatal(err)
	}
	where := filepath.Join(t.TempDir(), "pwd")
	s := spec("HEAD", "pwd -P > "+where+"; test -f base.txt && echo out")
	log := logFile(t)
	s.Log = &log
	var pids []int
	s.OnStart = func(pid int) { pids = append(pids, pid) }
	before := time.Now()
	// The ignored DOGMA.md appears during setup: the hash must be taken before it.
	ev, err := Check(context.Background(), r, goal, contract.Config{Setup: "echo noise; echo x > .draoi/DOGMA.md"}, s)
	if err != nil {
		t.Fatal(err)
	}
	if !ev.Proves(head, hash) || ev.Command != s.Command || ev.Kind != "task" {
		t.Errorf("evidence = %+v", ev)
	}
	if ev.Start.Location() != time.UTC || ev.End.Location() != time.UTC || ev.Start.Before(before.UTC().Truncate(0)) || ev.End.Before(ev.Start) {
		t.Errorf("times = %v %v", ev.Start, ev.End)
	}
	if got := read(t, log.Name()); got != "out\n" {
		t.Errorf("log = %q", got)
	}
	if len(pids) != 2 {
		t.Errorf("OnStart pids = %v", pids)
	}
	b, err := os.ReadFile(where)
	if err != nil {
		t.Fatal(err)
	}
	dir := strings.TrimSpace(string(b))
	if _, err := os.Stat(dir); dir == r.Root || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("worktree %s not removed: %v", dir, err)
	}
}

func TestCheck_UsesCommitNotCheckout(t *testing.T) {
	r, head := newRepo(t)
	write(t, filepath.Join(r.Root, "fix.txt"), "fix\n")
	ev, err := Check(context.Background(), r, goal, contract.Config{}, spec(head, "test -f fix.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ExitCode != 1 || ev.TimedOut || ev.Commit != head {
		t.Errorf("evidence = %+v", ev)
	}
}

func TestCheck_Timeout(t *testing.T) {
	r, head := newRepo(t)
	s := spec(head, "trap 'exit 0' TERM; sleep 30 & wait")
	s.Timeout = 500 * time.Millisecond
	ev, err := Check(context.Background(), r, goal, contract.Config{}, s)
	if err != nil {
		t.Fatal(err)
	}
	if !ev.TimedOut || ev.ExitCode != -1 || ev.Proves(head, ev.ContractHash) || ev.ContractHash == "" {
		t.Errorf("evidence = %+v", ev)
	}
}

func TestCheck_TimeoutIsPerCommand(t *testing.T) {
	r, head := newRepo(t)
	s := spec(head, "sleep 2")
	s.Timeout = 3500 * time.Millisecond
	ev, err := Check(context.Background(), r, goal, contract.Config{Setup: "sleep 2"}, s)
	if err != nil || ev.ExitCode != 0 || ev.TimedOut {
		t.Fatalf("ev = %+v, err = %v", ev, err)
	}
	if d := ev.End.Sub(ev.Start); d > s.Timeout {
		t.Errorf("times include setup: %v", d)
	}
	s.Timeout = 500 * time.Millisecond
	ev, err = Check(context.Background(), r, goal, contract.Config{Setup: "sleep 30"}, s)
	wantEnv(t, err, "timed out")
	wantNoProof(t, ev)
}

func TestCheck_SetupTextCannotSatisfyExpectFailure(t *testing.T) {
	r, head := newRepo(t)
	task := contract.Task{Baseline: "fail", ExpectFailure: "undefined: Login"}
	s := spec(head, "exit 1")
	log := logFile(t)
	s.Log = &log
	ev, err := Check(context.Background(), r, goal, contract.Config{Setup: "echo 'undefined: Login'"}, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := Baseline(ev, read(t, log.Name()), task); err == nil {
		t.Errorf("setup output satisfied expect_failure: %q", read(t, log.Name()))
	}

	log = logFile(t)
	old, path := log, log.Name()
	ev, err = Check(context.Background(), r, goal, contract.Config{Setup: "echo why it broke; exit 3"}, s)
	wantEnv(t, err, "exit code 3")
	wantNoProof(t, ev)
	if got := read(t, path); got != "why it broke\n" {
		t.Errorf("log = %q", got)
	}
	if b, err := io.ReadAll(io.NewSectionReader(log, 0, 100)); err != nil || string(b) != "why it broke\n" || log == old {
		t.Errorf("log = %q, %v", b, err)
	}
	// It can lie in a temporary folder that other users can read.
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("log: %v, %v", info.Mode(), err)
	}
}

func TestCheck_DirtySetupIsEnvironment(t *testing.T) {
	r, head := newRepo(t)
	ev, err := Check(context.Background(), r, goal, contract.Config{Setup: "echo > junk.txt"}, spec(head, "true"))
	wantEnv(t, err, "junk.txt")
	wantNoProof(t, ev)
}

func TestCheck_CallerContext(t *testing.T) {
	r, head := newRepo(t)
	for _, cfg := range []contract.Config{{}, {Setup: "sleep 30"}} {
		ctx, cancel := context.WithCancel(context.Background())
		s := spec(head, "sleep 30")
		s.OnStart = func(int) { cancel() }
		ev, err := Check(ctx, r, goal, cfg, s)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrEnvironment) || ev != (store.Evidence{}) {
			t.Errorf("cancel, setup %q: ev = %+v, err = %v", cfg.Setup, ev, err)
		}

		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		ev, err = Check(ctx, r, goal, cfg, spec(head, "sleep 30"))
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrEnvironment) || ev != (store.Evidence{}) {
			t.Errorf("deadline, setup %q: ev = %+v, err = %v", cfg.Setup, ev, err)
		}
	}
}

func TestCheck_SurvivorsAfterExit0(t *testing.T) {
	r, head := newRepo(t)
	breakPS(t)
	ev, err := Check(context.Background(), r, goal, contract.Config{}, spec(head, "exit 0"))
	wantEnv(t, err, "still alive")
	wantNoProof(t, ev)
}

func TestCheck_EnvAllowlist(t *testing.T) {
	r, head := newRepo(t)
	t.Setenv("DRAOI_SECRET", "s")
	t.Setenv("DRAOI_ALLOWED", "a")
	cfg := contract.Config{Env: []string{"DRAOI_ALLOWED"}, Setup: `test -z "$DRAOI_SECRET" && test "$DRAOI_ALLOWED" = a`}
	ev, err := Check(context.Background(), r, goal, cfg, spec(head, cfg.Setup+" && test -f base.txt"))
	if err != nil || ev.ExitCode != 0 {
		t.Errorf("ev = %+v, err = %v", ev, err)
	}
}

func TestCheck_BrokenInputsAreEnvironment(t *testing.T) {
	r, head := newRepo(t)
	ev, err := Check(context.Background(), r, goal, contract.Config{}, spec("nope", "true"))
	wantEnv(t, err, "nope")
	wantNoProof(t, ev)

	g := goal
	g.Proof = []string{"absent_test.sh"}
	ev, err = Check(context.Background(), r, g, contract.Config{}, spec(head, "true"))
	wantEnv(t, err, "absent_test.sh")
	wantNoProof(t, ev)
}

func TestCheck_RemoveFailureIsEnvironment(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	r, head := newRepo(t)
	saved := filepath.Join(t.TempDir(), "cache")
	command := fmt.Sprintf("dirname \"$(pwd -P)\" > %s; chmod 500 \"$(cat %[1]s)\"", saved)
	t.Cleanup(func() {
		if b, err := os.ReadFile(saved); err == nil {
			os.Chmod(strings.TrimSpace(string(b)), 0o700)
		}
	})
	ev, err := Check(context.Background(), r, goal, contract.Config{}, spec(head, command))
	wantEnv(t, err, "remove")
	wantNoProof(t, ev)
}

func TestBaseline(t *testing.T) {
	fail := contract.Task{Baseline: "fail", ExpectFailure: "undefined: Login"}
	pass := contract.Task{Baseline: "pass"}
	for _, tc := range []struct {
		name   string
		task   contract.Task
		ev     store.Evidence
		output string
		want   []string // nil means accepted
	}{
		{"fails as expected", fail, store.Evidence{ExitCode: 1}, "x: undefined: Login\n", nil},
		{"already passing", fail, store.Evidence{}, "undefined: Login", []string{"already passes", "undefined: Login"}},
		{"other reason", fail, store.Evidence{ExitCode: 2}, "syntax error", []string{"different reason", "undefined: Login", "2"}},
		{"timeout", fail, store.Evidence{ExitCode: -1, TimedOut: true}, "undefined: Login", []string{"timed out", "undefined: Login"}},
		{"pass mode", pass, store.Evidence{}, "", nil},
		{"pass mode, failing", pass, store.Evidence{ExitCode: 3}, "", []string{"pass", "3"}},
		{"pass mode, timeout", pass, store.Evidence{TimedOut: true}, "", []string{"pass", "timed out"}},
		{"nothing expected", contract.Task{Baseline: "fail"}, store.Evidence{ExitCode: 1}, "boom", []string{"expect_failure"}},
	} {
		tc.ev.Command = "go test ./login/"
		err := Baseline(tc.ev, tc.output, tc.task)
		if (err == nil) != (tc.want == nil) {
			t.Errorf("%s: err = %v", tc.name, err)
			continue
		}
		for _, s := range append([]string{tc.ev.Command}, tc.want...) {
			if err != nil && !strings.Contains(err.Error(), s) {
				t.Errorf("%s: %q does not contain %q", tc.name, err, s)
			}
		}
	}
}

func TestParses(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	for command, want := range map[string]bool{
		"touch " + marker + "; $(touch " + marker + ")": true,
		"no-such-tool":                        true,
		"if then fi":                          false,
		"touch " + marker + "\nif then fi":    false,
		"echo 'open":                          false,
		"cat <<X\n$(touch " + marker + ")\nX": true,
	} {
		if got, err := Parses(context.Background(), command); err != nil || got != want {
			t.Errorf("%q: %v, %v", command, got, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("something ran")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Parses(ctx, "true"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// After sees the worktree as the command left it, and only once nothing of the command
// is left.
func TestCheck_After(t *testing.T) {
	r, head := newRepo(t)
	calls := 0
	run := func(ctx context.Context, command string, timeout time.Duration) error {
		calls = 0
		s := spec(head, command)
		s.Timeout = timeout
		s.After = func(dir string) {
			calls++
			if got := read(t, filepath.Join(dir, "made")); got != "x\n" {
				t.Errorf("%s: made = %q", command, got)
			}
		}
		_, err := Check(ctx, r, contract.Goal{ID: "g"}, contract.Config{}, s)
		return err
	}
	for command, timeout := range map[string]time.Duration{"echo x > made": time.Minute, "echo x > made; exit 3": time.Minute, "echo x > made; sleep 30": time.Second} {
		if err := run(context.Background(), command, timeout); err != nil || calls != 1 {
			t.Errorf("%s: %d calls, %v", command, calls, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := run(ctx, "echo x > made; sleep 30", time.Minute); err == nil || calls != 0 {
		t.Errorf("stopped: %d calls, %v", calls, err)
	}
	breakPS(t)
	if err := run(context.Background(), "echo x > made", time.Minute); !errors.Is(err, proc.ErrSurvivors) || calls != 0 {
		t.Errorf("survivors: %d calls, %v", calls, err)
	}
}
