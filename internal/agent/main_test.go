package agent_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

var realPath, standIns string // PATH as it was, and the folder put before it

// TestMain keeps every test but the live ones from starting a real agent.
func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "draoi-agents-*")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(dir)
		for _, program := range []string{"claude", "codex", "cursor-agent"} {
			if err := os.WriteFile(filepath.Join(dir, program), []byte("#!/bin/sh\necho \"a test started $0\" >&2\nexit 1\n"), 0o755); err != nil {
				panic(err)
			}
		}
		realPath, standIns = os.Getenv("PATH"), dir
		os.Setenv("PATH", dir+string(os.PathListSeparator)+realPath)
		return m.Run()
	}())
}

func TestNoRealAgent(t *testing.T) {
	for _, program := range []string{"claude", "codex", "cursor-agent"} {
		if path, err := exec.LookPath(program); err != nil || filepath.Dir(path) != standIns {
			t.Errorf("%s is %s, %v", program, path, err)
		}
	}
}
