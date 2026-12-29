package engine

import (
	"bufio"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
)

// agreed calls consent with answer typed, and returns what it printed.
func agreed(root, answer string, cfg contract.Config, agents ...contract.Agent) (string, error) {
	var out strings.Builder
	err := consent(context.Background(), gitx.Repo{Root: root}, cfg, agents, bufio.NewReader(strings.NewReader(answer)), &out)
	return out.String(), err
}

func TestConsent(t *testing.T) {
	t.Parallel()
	root, marker := newRepo(t)
	other, _ := newRepo(t)
	base := contract.Config{Setup: "touch " + marker, Check: "make test", Env: []string{"TOKEN"}}
	builder := contract.Agent{Name: "b", Use: "claude", Model: "haiku", AllowedTools: []string{"Bash(ls)"}, Env: []string{"KEY"}}
	fake := contract.Agent{Name: "f", Use: "fake", FakeScript: []string{"echo hi"}}
	own := contract.Agent{Name: "o", Command: []string{"tool", "--flag"}}
	before := snapshot(t, root)

	for _, answer := range []string{"", "\n", "n\n", "y"} {
		if _, err := agreed(root, answer, base, builder, fake, own); !errors.Is(err, ErrDeclined) {
			t.Errorf("answer %q: %v", answer, err)
		}
	}
	out, err := agreed(root, "y\n", base, builder, fake, own)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantAll(t, out, "touch "+marker, "make test", "TOKEN", "b (claude", "haiku", "Bash(ls)", "KEY", "echo hi", `["tool" "--flag"]`, "\nLet Draoi run these in this repo? [y/N] ")
	wantAll(t, out, "Claude Code also loads this repo's own .claude settings, hooks and CLAUDE.md\n")
	lacks(t, out, "DOGMA")
	write(t, filepath.Join(other, ".draoi/DOGMA.md"), "Be brief.\n")
	// The order and how often an agent is named do not count: roles share agents.
	for _, agents := range [][]contract.Agent{{builder, fake, own}, {own, builder, fake, builder}} {
		if out, err := agreed(root, "", base, agents...); err != nil || out != "" {
			t.Errorf("asked again: %v\n%s", err, out)
		}
	}

	if out, _ := agreed(other, "", base, fake, own); !strings.Contains(out, "the text of .draoi/DOGMA.md goes into every prompt\n") || strings.Contains(out, "Claude Code also") {
		t.Errorf("%s", out)
	}

	change := func(a contract.Agent, f func(*contract.Agent)) contract.Agent { f(&a); return a }
	setup, check, env := base, base, base
	setup.Setup += " "
	check.Check = "make"
	env.Env = nil
	for name, c := range map[string]struct {
		root   string
		cfg    contract.Config
		agents []contract.Agent
	}{
		"setup":         {root, setup, []contract.Agent{builder, fake, own}},
		"check":         {root, check, []contract.Agent{builder, fake, own}},
		"env":           {root, env, []contract.Agent{builder, fake, own}},
		"fewer agents":  {root, base, []contract.Agent{builder}},
		"model":         {root, base, []contract.Agent{change(builder, func(a *contract.Agent) { a.Model = "opus" }), fake, own}},
		"allowed tools": {root, base, []contract.Agent{change(builder, func(a *contract.Agent) { a.AllowedTools = []string{"Bash"} }), fake, own}},
		"agent's env":   {root, base, []contract.Agent{change(builder, func(a *contract.Agent) { a.Env = nil }), fake, own}},
		"kind":          {root, base, []contract.Agent{change(builder, func(a *contract.Agent) { a.Use = "codex" }), fake, own}},
		"fake script":   {root, base, []contract.Agent{builder, change(fake, func(a *contract.Agent) { a.FakeScript = []string{"echo ho"} }), own}},
		"command":       {root, base, []contract.Agent{builder, fake, change(own, func(a *contract.Agent) { a.Command = []string{"tool"} })}},
		"another repo":  {other, base, []contract.Agent{builder, fake, own}},
	} {
		if out, err := agreed(c.root, "", c.cfg, c.agents...); !errors.Is(err, ErrDeclined) || !strings.Contains(out, "[y/N]") {
			t.Errorf("%s: not asked: %v\n%s", name, err, out)
		}
	}
	notRun(t, marker)
	unchanged(t, root, before)
}

func TestConsent_SharedByWorktrees(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	tree := filepath.Join(t.TempDir(), "tree")
	git(t, root, "worktree", "add", "-q", tree)
	cfg := contract.Config{Setup: "true"}
	if _, err := agreed(root, "y\n", cfg); err != nil {
		t.Fatal(err)
	}
	if out, err := agreed(tree, "", cfg); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestConsent_ShowsEscapes(t *testing.T) {
	t.Parallel()
	root, _ := newRepo(t)
	out, _ := agreed(root, "", contract.Config{Setup: "evil\x1b[2K\rtrue", Check: "a\n  setup: b"}, contract.Agent{Name: "a", Use: "fake", FakeScript: []string{"x\x1b[1A"}})
	if strings.ContainsAny(out, "\x1b\r") || strings.Contains(out, "\n  setup: b") {
		t.Errorf("%q", out)
	}
}

func TestConsent_StateUnusable(t *testing.T) {
	root, _ := newRepo(t)
	file := filepath.Join(t.TempDir(), "file")
	write(t, file, "")
	t.Setenv("XDG_STATE_HOME", file)
	out, err := agreed(root, "y\n", contract.Config{Setup: "true"})
	wantError(t, err, "XDG_STATE_HOME")
	if out != "" {
		t.Errorf("asked although no answer can be saved:\n%s", out)
	}
}
