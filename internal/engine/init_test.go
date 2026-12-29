package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/jjarrett21/draoi/internal/contract"
)

func TestGuessCheck(t *testing.T) {
	t.Parallel()
	const node = `{"scripts": {"test": "jest"}}`
	for name, c := range map[string]struct {
		files        map[string]string
		check, setup string
	}{
		"nothing":          {nil, "", ""},
		"go":               {map[string]string{"go.mod": ""}, "go test ./...", ""},
		"go before node":   {map[string]string{"go.mod": "", "package.json": node, "yarn.lock": ""}, "go test ./...", ""},
		"npm":              {map[string]string{"package.json": node, "package-lock.json": ""}, "npm test", "npm ci"},
		"pnpm":             {map[string]string{"package.json": node, "pnpm-lock.yaml": ""}, "pnpm test", "pnpm install --frozen-lockfile"},
		"yarn":             {map[string]string{"package.json": node, "yarn.lock": ""}, "yarn test", "yarn install --immutable"},
		"bun":              {map[string]string{"package.json": node, "bun.lock": ""}, "bun run test", "bun install --frozen-lockfile"},
		"old bun":          {map[string]string{"package.json": node, "bun.lockb": ""}, "bun run test", "bun install --frozen-lockfile"},
		"node, no lock":    {map[string]string{"package.json": node}, "npm test", ""},
		"npm placeholder":  {map[string]string{"package.json": `{"scripts": {"test": "echo \"Error: no test specified\" && exit 1"}}`, "package-lock.json": ""}, "", "npm ci"},
		"empty script":     {map[string]string{"package.json": `{"scripts": {"test": " "}}`}, "", ""},
		"no scripts":       {map[string]string{"package.json": `{}`}, "", ""},
		"malformed":        {map[string]string{"package.json": `{"scripts": {"test": "jest"`, "pytest.ini": ""}, "pytest", ""},
		"wrong type":       {map[string]string{"package.json": `{"scripts": ["test"]}`}, "", ""},
		"lock alone":       {map[string]string{"yarn.lock": ""}, "", ""},
		"cargo":            {map[string]string{"Cargo.toml": ""}, "cargo test", ""},
		"pyproject":        {map[string]string{"pyproject.toml": ""}, "pytest", ""},
		"pytest.ini":       {map[string]string{"pytest.ini": ""}, "pytest", ""},
		"make":             {map[string]string{"Makefile": "all:\n\ntest: all\n\t./t\n"}, "make test", ""},
		"make, bare":       {map[string]string{"Makefile": "test:"}, "make test", ""},
		"make, other":      {map[string]string{"Makefile": "tests:\nlatest:\n\ttest: x\n"}, "", ""},
		"make, a variable": {map[string]string{"Makefile": "test := 1\ntest ::= 2\n"}, "", ""},
	} {
		root := t.TempDir()
		for path, content := range c.files {
			write(t, filepath.Join(root, path), content)
		}
		if check, setup := guessCheck(root), guessSetup(root); check != c.check || setup != c.setup {
			t.Errorf("%s: %q and %q, want %q and %q", name, check, setup, c.check, c.setup)
		}
	}

	outside := filepath.Join(t.TempDir(), "package.json")
	write(t, outside, node)
	link, pipe := t.TempDir(), t.TempDir()
	if err := errors.Join(os.Symlink(outside, filepath.Join(link, "package.json")), syscall.Mkfifo(filepath.Join(pipe, "package.json"), 0o644)); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{link, pipe} {
		if check, setup := guessCheck(root), guessSetup(root); check != "" || setup != "" {
			t.Errorf("read through a link or pipe: %q and %q", check, setup)
		}
	}
}

// bare is a repo without .draoi/, which holds files.
func bare(t *testing.T, commit bool, files ...string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "-q", "-b", "main")
	for _, f := range files {
		write(t, filepath.Join(root, f), "")
	}
	if commit {
		git(t, root, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "base")
	}
	return root
}

// onPath makes git and agents, such as "claude codex", the only programs on the PATH.
func onPath(t *testing.T, agents string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, script := range map[string]string{"git": "exec '" + real + "' \"$@\"", "claude": "exit 1", "codex": "exit 1"} {
		if name != "git" && !strings.Contains(agents, name) {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func initWith(root, typed string) (string, error) {
	var out strings.Builder
	err := Init(context.Background(), root, strings.NewReader(typed), &out)
	return out.String(), err
}

func untouched(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(root, ".draoi")); err == nil {
		t.Error(".draoi was made")
	}
}

func TestInit(t *testing.T) {
	for name, c := range map[string]struct {
		file, agents, typed, config string
		says                        string
	}{
		"enter for all":     {"go.mod", "claude codex", "\n\n\n", "{\n  \"agent\": \"claude\",\n  \"check\": \"go test ./...\"\n}\n", ""},
		"own commands":      {"go.mod", "claude codex", " a && b > c \nmake deps\ncodex\n", "{\n  \"agent\": \"codex\",\n  \"setup\": \"make deps\",\n  \"check\": \"a && b > c\"\n}\n", ""},
		"no guess":          {"README", "claude", "\n \nmake\n\n", "{\n  \"agent\": \"claude\",\n  \"check\": \"make\"\n}\n", "claude is the only"},
		"one agent":         {"go.mod", "codex", "\n\n", "{\n  \"agent\": \"codex\",\n  \"check\": \"go test ./...\"\n}\n", "codex is the only"},
		"not an agent name": {"go.mod", "claude codex", "\n\nfake\ncodex\n", "{\n  \"agent\": \"codex\",\n  \"check\": \"go test ./...\"\n}\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			onPath(t, c.agents)
			root := bare(t, true, c.file)
			out, err := initWith(root, c.typed)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := read(t, filepath.Join(root, ".draoi/config.json")); got != c.config {
				t.Errorf("config = %s", got)
			}
			if got := read(t, filepath.Join(root, ".draoi/.gitignore")); !strings.Contains(got, "approval.json") {
				t.Errorf(".gitignore = %s", got)
			}
			wantAll(t, out, c.says, "git add .draoi", "draoi doctor")
			if got := git(t, root, "status", "--porcelain", "--untracked-files=all", ".draoi"); got != "?? .draoi/.gitignore\n?? .draoi/config.json" {
				t.Errorf("status:\n%s", got)
			}
		})
	}
}

func TestInit_EndOfInput(t *testing.T) {
	t.Parallel()
	for _, typed := range []string{"", "make", "make\n", "make\n\n", "make\n\ncodex"} {
		root := bare(t, true)
		if out, err := initWith(root, typed); !errors.Is(err, ErrDeclined) {
			t.Errorf("%q: %v\n%s", typed, err, out)
		}
		untouched(t, root)
	}
}

func TestInit_NoAgent(t *testing.T) {
	onPath(t, "")
	root := bare(t, true, "go.mod")
	out, err := initWith(root, "\n\n\n")
	wantError(t, err, "claude", "codex", "PATH")
	if errors.Is(err, ErrNeedsApproval) || errors.Is(err, ErrDeclined) || strings.Contains(out, "Enter") {
		t.Errorf("%v\n%s", err, out)
	}
	untouched(t, root)
}

func TestInit_NeverOverwrites(t *testing.T) {
	t.Parallel()
	const mine = "{ mine"
	outside := t.TempDir()
	write(t, filepath.Join(outside, "config.json"), mine)
	for name, put := range map[string]func(root string) error{
		"file":                    func(root string) error { write(t, filepath.Join(root, ".draoi/config.json"), mine); return nil },
		"link at .draoi":          func(root string) error { return os.Symlink(outside, filepath.Join(root, ".draoi")) },
		"dangling link at .draoi": func(root string) error { return os.Symlink(outside+"/none", filepath.Join(root, ".draoi")) },
		"link at config.json": func(root string) error {
			return errors.Join(os.Mkdir(filepath.Join(root, ".draoi"), 0o755), os.Symlink(outside+"/config.json", filepath.Join(root, ".draoi/config.json")))
		},
		"dangling link at config.json": func(root string) error {
			return errors.Join(os.Mkdir(filepath.Join(root, ".draoi"), 0o755), os.Symlink(outside+"/none", filepath.Join(root, ".draoi/config.json")))
		},
	} {
		root := bare(t, true, "go.mod")
		if err := put(root); err != nil {
			t.Fatal(err)
		}
		before := snapshot(t, root)
		out, err := initWith(root, "\n\n\n")
		if !errors.Is(err, ErrNeedsApproval) || !strings.Contains(err.Error(), "nothing was changed") || out != "" {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
		unchanged(t, root, before)
		if left, err := os.ReadDir(outside); err != nil || len(left) != 1 || read(t, filepath.Join(outside, "config.json")) != mine {
			t.Errorf("%s: outside holds %v, %v", name, left, err)
		}
	}
}

// What appears while the person types is theirs too.
func TestInit_ConfigAppears(t *testing.T) {
	t.Parallel()
	root := bare(t, true, "go.mod")
	path := filepath.Join(root, ".draoi/config.json")
	out := &onText{text: "Agent", fn: func() { write(t, path, "mine") }}
	if err := Init(context.Background(), root, strings.NewReader("\n\n\n"), out); !errors.Is(err, ErrNeedsApproval) {
		t.Errorf("%v\n%s", err, out)
	}
	if got := read(t, path); got != "mine" {
		t.Errorf("config = %q", got)
	}
}

// onText runs fn once, when text is printed.
type onText struct {
	strings.Builder
	text string
	fn   func()
}

func (o *onText) Write(p []byte) (int, error) {
	if o.fn != nil && strings.Contains(string(p), o.text) {
		o.fn()
		o.fn = nil
	}
	return o.Builder.Write(p)
}

func TestInit_ConfigLoads(t *testing.T) {
	t.Parallel()
	root := bare(t, true)
	if out, err := initWith(root, "sh -c 'a <b> & \"c\"'\nmake deps\n\n"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cfg, err := contract.LoadConfig(root)
	if err != nil || cfg.Agent != "claude" || cfg.Check != `sh -c 'a <b> & "c"'` || cfg.Setup != "make deps" {
		t.Errorf("%+v, %v", cfg, err)
	}
}

// init shows and saves what consent then asks about, with the person's own agents too.
func TestInit_ConsentDoesNotAskAgain(t *testing.T) {
	for name, personal := range map[string]string{
		"no personal config": "",
		"personal agents":    `{"agents": {"mine": {"command": ["tool", "-x"]}}, "roles": {"review": "mine"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			if personal != "" {
				write(t, filepath.Join(dir, "draoi/config.json"), personal)
			}
			root := bare(t, true, "go.mod")
			said, err := initWith(root, "\nmake deps\n\n")
			if err != nil {
				t.Fatalf("%v\n%s", err, said)
			}
			wantAll(t, said, "make deps", "go test ./...", "claude (claude")
			if personal != "" {
				wantAll(t, said, `["tool" "-x"]`, "your personal config")
			}
			cfg, err := contract.LoadConfig(root)
			if err != nil {
				t.Fatal(err)
			}
			p, err := contract.ReadPersonal()
			if err != nil {
				t.Fatal(err)
			}
			setup, err := cfg.Resolve(p)
			if err != nil {
				t.Fatal(err)
			}
			agents := []contract.Agent{setup.Plan, setup.Build, setup.Review, setup.Takeover}
			if out, err := agreed(root, "", cfg, agents...); err != nil || out != "" {
				t.Errorf("asked again: %v\n%s", err, out)
			}
			cfg.Setup = "make other"
			if _, err := agreed(root, "", cfg, agents...); !errors.Is(err, ErrDeclined) {
				t.Errorf("a changed setup: %v", err)
			}
		})
	}
}

func TestInit_BrokenPersonalConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	write(t, filepath.Join(dir, "draoi/config.json"), "{")
	root := bare(t, true, "go.mod")
	if out, err := initWith(root, "\n\n\n"); !errors.Is(err, ErrNeedsApproval) || out != "" {
		t.Errorf("%v\n%s", err, out)
	}
	untouched(t, root)
}

func TestInit_StateUnusable(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	write(t, file, "")
	t.Setenv("XDG_STATE_HOME", file)
	root := bare(t, true, "go.mod")
	_, err := initWith(root, "\n\n\n")
	wantError(t, err, "XDG_STATE_HOME")
	untouched(t, root)
}

func TestInit_NoCommits(t *testing.T) {
	t.Parallel()
	root := bare(t, false, "go.mod")
	out, err := initWith(root, "\n\n\n")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantAll(t, out, "no commits yet", "first commit", "draoi doctor")
}
