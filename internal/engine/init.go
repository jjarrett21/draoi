package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/safefile"
	"github.com/jjarrett21/draoi/internal/store"
)

// Init asks on in how to check the repo that holds root and which agent to use, and
// writes that to .draoi/config.json. It runs none of it and overwrites nothing.
func Init(ctx context.Context, root string, in io.Reader, out io.Writer) error {
	r, err := gitx.Find(root)
	if err != nil {
		return err
	}
	root = r.Root
	r = r.Offline() // to the end: nothing here needs a download
	const config = ".draoi/config.json"
	free := func() error {
		_, err := lstat(root, config)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil {
			err = errors.New(config + " is already there")
		}
		return needsApproval{fmt.Errorf("%w, so nothing was changed: init only sets up a repo that has no %s", err, config)}
	}
	if err := free(); err != nil {
		return err
	}
	personal, err := contract.ReadPersonal()
	if err != nil {
		return needsApproval{err}
	}
	_, err = r.Resolve("HEAD")
	unborn := errors.Is(err, gitx.ErrNoRef)
	if err != nil && !unborn {
		return err
	}
	installed := slices.DeleteFunc([]string{"claude", "codex"}, func(program string) bool {
		return agent.Installed(contract.Agent{Name: program, Use: program}) != nil
	})
	if len(installed) == 0 {
		return errors.New("neither claude nor codex was found on your PATH: install Claude Code or Codex, log in to it, then run \"draoi init\" again")
	}

	lines := bufio.NewReader(in)
	question := func(prompt string) (string, error) {
		for {
			typed, err := answer(ctx, lines, out, []byte(prompt+": "))
			if err != nil || utf8.ValidString(typed) && !strings.ContainsFunc(typed, unicode.IsControl) {
				return typed, err
			}
			fmt.Fprintln(out, "That holds a control character or is not valid UTF-8. Type it again.")
		}
	}
	fmt.Fprintf(out, "Setting up Draoi in %s\n\n", name(root))
	cfg := contract.Config{Check: guessCheck(root), Setup: guessSetup(root), Agent: installed[0]}
	prompt := "Check command, which a goal's work has to pass"
	if cfg.Check != "" {
		prompt += " (Enter for " + cfg.Check + ")"
	}
	for guess := cfg.Check; ; {
		if cfg.Check, err = question(prompt); err != nil {
			return err
		}
		if cfg.Check == "" {
			cfg.Check = guess
		}
		if cfg.Check != "" {
			break
		}
	}
	enter := "none"
	if cfg.Setup != "" {
		enter = cfg.Setup + ", or none"
	}
	setup, err := question("Setup command, which prepares a fresh checkout (Enter for " + enter + ")")
	if err != nil {
		return err
	}
	if setup == "none" {
		cfg.Setup = ""
	} else if setup != "" {
		cfg.Setup = setup
	}
	if len(installed) == 1 {
		fmt.Fprintf(out, "Agent: %s is the only one found on your PATH.\n", cfg.Agent)
	} else {
		for {
			typed, err := question("Agent, claude or codex (Enter for claude)")
			if err != nil {
				return err
			}
			if slices.Contains(installed, typed) {
				cfg.Agent = typed
			}
			if typed == "" || typed == cfg.Agent {
				break
			}
		}
	}

	if rule := checkRule(cfg.Check); cfg.Agent == "claude" && rule != "" {
		cfg.AllowedTools = []string{rule}
	}
	agents, err := cfg.Resolve(personal)
	if err != nil {
		return needsApproval{err}
	}
	shown, hash, err := consentTo(root, cfg, []contract.Agent{agents.Plan, agents.Build, agents.Review, agents.Takeover})
	if err != nil {
		return err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // keep && and > in commands readable
	enc.SetIndent("", "  ")
	if err := enc.Encode(struct {
		Agent string   `json:"agent"`
		Tools []string `json:"allowed_tools,omitempty"`
		Setup string   `json:"setup,omitempty"`
		Check string   `json:"check"`
	}{cfg.Agent, cfg.AllowedTools, cfg.Setup, cfg.Check}); err != nil {
		return err
	}
	common, err := r.CommonDir()
	if err != nil {
		return err
	}
	s, err := open(r, "")
	if err != nil {
		return err
	}
	// Again: the person may have taken a while to answer.
	if err := free(); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "\nWith these answers you agree that Draoi may run in this repo:\n%s", shown); err != nil {
		return err
	}
	// First, so that a state folder that cannot be used leaves the repo as it was.
	if err := store.Consent(common, hash); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, ".draoi"), 0o755); err != nil {
		return err
	}
	// Before config.json, which keeps init from running again.
	if err := s.UpdateIgnore(); err != nil {
		return err
	}
	if err := safefile.WriteNew(filepath.Join(root, config), b.Bytes(), 0o644); err != nil {
		return err
	}
	if _, err := lstat(root, ".draoi/.gitignore"); err != nil {
		fmt.Fprintf(out, "\nwarning: %s, so it was left alone, and Draoi's run files could get committed\n", name(err.Error()))
	}
	if cfg.Agent == "claude" && len(cfg.AllowedTools) == 0 {
		fmt.Fprintf(out, "\nClaude Code may not run this check itself. To let it, add a rule for each command in the check to %s, such as \"allowed_tools\": [\"Bash(make test:*)\"]\n", config)
	}
	fmt.Fprintf(out, "\nWrote %s. Next, at the top of your repo:\n", config)
	if unborn {
		fmt.Fprint(out, "  This repo has no commits yet, and Draoi works from commits: make a first commit, with .draoi/ in it.\n  draoi doctor\n")
	} else {
		fmt.Fprint(out, "  git add .draoi\n  git commit -m \"Set up Draoi\" -- .draoi\n  draoi doctor\n")
	}
	return nil
}

// makeTest is a rule for "test", and not a variable of that name.
var makeTest = regexp.MustCompile(`(?m)^test[ \t]*::?([^:=]|$)`)

// guessCheck returns the usual test command for what is in root, or "". It runs nothing,
// and does not look through links.
func guessCheck(root string) string {
	if has(root, "go.mod") {
		return "go test ./..."
	}
	if f, err := readFile(root, "package.json"); err == nil {
		var p struct{ Scripts map[string]string }
		err := json.Unmarshal(f.data, &p)
		test := p.Scripts["test"]
		if err == nil && strings.TrimSpace(test) != "" && !strings.Contains(test, "no test specified") {
			return packages(root).test
		}
	}
	if has(root, "Cargo.toml") {
		return "cargo test"
	}
	if has(root, "pyproject.toml") || has(root, "pytest.ini") {
		return "pytest"
	}
	if f, err := readFile(root, "Makefile"); err == nil && makeTest.Match(f.data) {
		return "make test"
	}
	return ""
}

// checkRule returns the rule that lets Claude Code run check without asking: with any
// arguments for a check that guessCheck knows, and otherwise as it is. It returns "" if the
// rule could mean another command.
func checkRule(check string) string {
	switch check {
	case "go test ./...":
		return "Bash(go test:*)"
	case "npm test", "pnpm test", "yarn test", "bun run test", "cargo test", "pytest", "make test":
		return "Bash(" + check + ":*)"
	}
	if strings.ContainsAny(check, "()'\"\n;&|$`<>*\\") {
		return ""
	}
	return "Bash(" + check + ")"
}

// guessSetup returns what installs a Node project's packages, which a fresh checkout does
// not have, or "".
func guessSetup(root string) string {
	if has(root, "go.mod") || !has(root, "package.json") {
		return ""
	}
	return packages(root).install
}

type packager struct{ lock, test, install string }

// packages returns the package manager whose lock file is in root, or else npm, which
// can install nothing without one.
func packages(root string) packager {
	for _, p := range []packager{
		{"pnpm-lock.yaml", "pnpm test", "pnpm install --frozen-lockfile"},
		{"yarn.lock", "yarn test", "yarn install --immutable"},
		{"bun.lock", "bun run test", "bun install --frozen-lockfile"},
		{"bun.lockb", "bun run test", "bun install --frozen-lockfile"},
		{"package-lock.json", "npm test", "npm ci"},
	} {
		if has(root, p.lock) {
			return p
		}
	}
	return packager{test: "npm test"}
}

func has(root, file string) bool {
	_, err := lstat(root, file)
	return err == nil
}
