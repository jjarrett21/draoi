package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefusals(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "draoi")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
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
