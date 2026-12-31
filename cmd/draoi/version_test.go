package main

import (
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestVersion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() // no repo, no config, no terminal
	system := " " + runtime.GOOS + "/" + runtime.GOARCH + "\n"
	for _, arg := range []string{"version", "--version"} {
		cmd := exec.Command(bin, arg)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if got := string(out); err != nil || !strings.HasPrefix(got, "draoi ") || !strings.HasSuffix(got, system) || strings.Count(got, "\n") != 1 {
			t.Errorf("%s: %q, %v", arg, got, err)
		}
		cmd = exec.Command(bin, arg, "x")
		cmd.Dir = dir
		out, err = cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(out), "usage") {
			t.Errorf("%s x: %q, %v", arg, out, err)
		}
	}
}

func TestVersion_Stamped(t *testing.T) {
	t.Parallel()
	out, err := exec.Command(stamped, "version").CombinedOutput()
	if want := "draoi v9.9.9 " + runtime.GOOS + "/" + runtime.GOARCH + "\n"; err != nil || string(out) != want {
		t.Errorf("%q, %v, want %q", out, err, want)
	}
}
