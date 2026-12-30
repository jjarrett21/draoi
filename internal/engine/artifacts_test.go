package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/gitx"
)

// withFront adds lines to the frontmatter of the file at path.
func withFront(t *testing.T, path, lines string) {
	t.Helper()
	write(t, path, strings.Replace(read(t, path), "---\n", "---\n"+lines, 1))
}

func TestRun_KeepsArtifacts(t *testing.T) {
	t.Parallel()
	secret := filepath.Join(t.TempDir(), "secret")
	write(t, secret, "secret")
	for name, c := range map[string]struct {
		makes string            // what the check does before it passes
		says  map[string]string // why each artifact is not kept, or "" if it is
	}{
		"files": {"mkdir shots && echo picture > shots/a.png && mkfifo shots/pipe && dd if=/dev/zero of=shots/large bs=1 count=0 seek=10485761 2>/dev/null", map[string]string{
			"shots/a.png": "", "shots/none": "the check left no such file", "shots/pipe": "shots/pipe is not a regular file", "shots/large": "it is larger than 10 MiB"}},
		"link outside":    {"mkdir -p shots && ln -s " + secret + " shots/a.png", map[string]string{"shots/a.png": "shots/a.png is a symlink"}},
		"linked folder":   {"ln -s " + filepath.Dir(secret) + " shots && echo x > shots/a.png", map[string]string{"shots/a.png": "shots is a symlink"}},
		"folder":          {"mkdir -p shots/a.png", map[string]string{"shots/a.png": "shots/a.png is not a regular file"}},
		"worktree a link": {"echo x > shots; d=$PWD; mv \"$d\" \"$d.old\"; mkdir -p " + secret + ".d/shots; echo x > " + secret + ".d/shots/a.png; ln -s " + secret + ".d \"$d\"", map[string]string{"shots/a.png": "the check replaced its worktree"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			front := "artifacts:\n"
			for path := range c.says {
				front += "  - " + path + "\n"
			}
			withFront(t, filepath.Join(root, taskPath), front)
			write(t, filepath.Join(root, "proof_test.sh"), proof+c.makes+"\n")
			write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["`+good+`"]}`)
			mustApprove(t, root)
			began := time.Now()
			mustRun(t, root, Accepted, 1)
			if d := time.Since(began); d > 2*time.Minute {
				t.Errorf("took %s", d)
			}

			r := report(t, root)
			_, section, ok := strings.Cut(r, "\n## Artifacts\n")
			section, _, _ = strings.Cut(section, "\n## ")
			if !ok || !strings.Contains(section, "for you to look at; not proof") {
				t.Fatalf("report:\n%s", r)
			}
			for path, why := range c.says {
				at := attemptFile(root, 1, "artifacts/"+path)
				if why == "" {
					wantAll(t, section, "- attempt 1: "+at+"\n")
					if got := read(t, at); got != "picture\n" {
						t.Errorf("kept %q", got)
					}
					continue
				}
				wantAll(t, section, "- attempt 1: "+path+" was not kept: "+why+"\n")
				if _, err := os.Lstat(at); err == nil {
					t.Errorf("%s is kept", path)
				}
			}
			if s := git(t, root, "status", "--porcelain", "--untracked-files=all"); strings.Contains(s, "artifacts") {
				t.Errorf("git status:\n%s", s)
			}
		})
	}
}

// What was planted where the copies go is not written through, and a check that fails
// leaves its files too.
func TestRun_ArtifactsOfAFailedAttempt(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	write(t, filepath.Join(outside, "log.txt"), "mine")
	root, _ := newRepo(t)
	withFront(t, filepath.Join(root, taskPath), "artifacts:\n  - log.txt\n")
	write(t, filepath.Join(root, "proof_test.sh"), "echo made > log.txt\n"+proof)
	plant := "ln -s " + outside + " " + attemptFile(root, 1, "artifacts")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["`+bad+" && "+plant+`","`+good+`"]}`)
	mustApprove(t, root)
	mustRun(t, root, Accepted, 2)
	wantAll(t, report(t, root), "attempt 1: "+attemptFile(root, 1, "artifacts/log.txt"), "attempt 2: "+attemptFile(root, 2, "artifacts/log.txt"))
	if got := read(t, filepath.Join(outside, "log.txt")); got != "mine" {
		t.Errorf("written through the link: %q", got)
	}
	if got := read(t, attemptFile(root, 1, "artifacts/log.txt")); got != "made\n" {
		t.Errorf("attempt 1 kept %q", got)
	}
	// On accepted work a run checks again, and says what that left.
	if err := gitx.RemoveAll(attemptFile(root, 2, "artifacts")); err != nil {
		t.Fatal(err)
	}
	mustRun(t, root, Accepted, 0)
	wantAll(t, report(t, root), "attempt 2: "+attemptFile(root, 2, "artifacts/log.txt"))
}

// Clearing what is there must not reach outside through a folder that is a link.
func TestRun_ArtifactsNotClearedThroughALink(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	mine := filepath.Join(outside, "artifacts", "mine")
	write(t, mine, "mine")
	root, _ := newRepo(t)
	withFront(t, filepath.Join(root, taskPath), "artifacts:\n  - log.txt\n")
	write(t, filepath.Join(root, "proof_test.sh"), "echo made > log.txt\n"+proof)
	plant := "ln -s " + outside + " " + filepath.Dir(attemptFile(root, 2, "x"))
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["`+bad+" && "+plant+`","`+good+`"]}`)
	mustApprove(t, root)
	mustRun(t, root, Accepted, 2)
	wantAll(t, report(t, root), "attempt 2: log.txt was not kept: ")
	if got := read(t, mine); got != "mine" {
		t.Errorf("mine = %q", got)
	}
}

func TestReport_Requirements(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		script string
		want   Outcome
		calls  int
	}{"accepted": {good, Accepted, 1}, "blocked": {bad, Blocked, 4}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			withFront(t, filepath.Join(root, goalPath), "requirements:\n  - R1: It is \u202edone\n  - R2: It stays done\n")
			withFront(t, filepath.Join(root, taskPath), "covers:\n  - R1\n  - R2\n")
			write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"fake","fake_script":["`+c.script+`"]}`)
			mustApprove(t, root)
			mustRun(t, root, c.want, c.calls)
			shown := "not shown yet"
			if c.want == Accepted {
				shown = tip(t, root)
			}
			wantAll(t, report(t, root), "\n## Requirements\n- R1: \"It is \\u202edone\"\n  check: sh proof_test.sh\n  commit: "+shown+
				"\n- R2: It stays done\n  check: sh proof_test.sh\n  commit: "+shown+"\n")
			wantAll(t, read(t, attemptFile(root, 1, "prompt.md")), "- R2: It stays done\n")
		})
	}
	root := approved(t, goal{}, good)
	mustRun(t, root, Accepted, 1)
	lacks(t, report(t, root), "## Requirements", "## Artifacts")
}
