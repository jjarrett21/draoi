package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/engine"
)

func build(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "draoi")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func TestRefusals(t *testing.T) {
	bin := build(t)
	// An empty folder: a refusal must come before the repo is looked for.
	dir := t.TempDir()
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"approve", "g"}, 1, "terminal"},
		{[]string{"approve", "--yes", "g"}, 2, "usage"},
		{[]string{"approve"}, 2, "usage"},
		{[]string{"run"}, 2, "usage"},
		{[]string{"run", "g"}, 1, "not in a git"},
		{nil, 2, "usage"},
	} {
		cmd := exec.Command(bin, c.args...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader("y\n")
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != c.code || !strings.Contains(string(out), c.want) {
			t.Errorf("%q: err = %v, want exit %d saying %q:\n%s", c.args, err, c.code, c.want, out)
		}
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("folder = %v, %v", left, err)
	}
}

// approvedRepo makes a repo whose goal "g" is approved for the fake agent's script.
func approvedRepo(t *testing.T, script string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	for path, content := range map[string]string{
		".draoi/config.json":             `{"agent":"fake","fake_script":["` + script + `"]}`,
		".draoi/goals/g/GOAL.md":         "---\ncheck: true\n---\nThe goal.\n",
		".draoi/goals/g/tasks/t/TASK.md": "---\ncheck: test -f src/done || { echo not yet; exit 1; }\nexpect_failure: not yet\nno_proof_reason: a test\nowns:\n  - src/\n---\nDo it.\n",
	} {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "base", "--allow-empty"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := engine.Approve(context.Background(), root, "g", strings.NewReader("y\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
	return root
}

// Only an accepted goal exits 0.
func TestRunExitCode(t *testing.T) {
	bin := build(t)
	for script, code := range map[string]int{"mkdir -p src && touch src/done": 0, "true": 1} {
		root := approvedRepo(t, script)
		cmd := exec.Command(bin, "run", "g")
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if got := cmd.ProcessState.ExitCode(); got != code {
			t.Errorf("%q: exit %d (%v), want %d:\n%s", script, got, err, code, out)
		}
	}
}

// A hangup stops a run as an interrupt does, and its processes with it.
func TestRunHangup(t *testing.T) {
	bin := build(t)
	marker := filepath.Join(t.TempDir(), "started")
	root := approvedRepo(t, "touch "+marker+" && sleep 30")
	cmd := exec.Command(bin, "run", "g")
	cmd.Dir = root
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitFor(t, marker)
	cmd.Process.Signal(syscall.SIGHUP)
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 1 {
		t.Errorf("exit %d: %s", code, cmd.ProcessState)
	}
}

// Under nohup a hangup changes nothing.
func TestRunNohup(t *testing.T) {
	bin := build(t)
	marker := filepath.Join(t.TempDir(), "started")
	root := approvedRepo(t, "touch "+marker+" && sleep 2 && mkdir -p src && touch src/done")
	cmd := exec.Command("nohup", bin, "run", "g")
	cmd.Dir = root
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitFor(t, marker)
	cmd.Process.Signal(syscall.SIGHUP)
	if err := cmd.Wait(); err != nil {
		t.Errorf("run under nohup: %v", err)
	}
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Since(start) > 20*time.Second {
			t.Fatal("the agent did not start")
		}
	}
}
