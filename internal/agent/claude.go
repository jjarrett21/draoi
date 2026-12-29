package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/proc"
)

// claude runs Claude Code, without the person's own settings, hooks, plugins, MCP
// servers, instructions and memory. The repo's own settings still apply.
type claude contract.Agent

const noMemory = "CLAUDE_CODE_DISABLE_AUTO_MEMORY"

func (c claude) args(settings string, budget float64) []string {
	args := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--setting-sources", "project", "--settings", settings, "--strict-mcp-config", "--permission-mode", "acceptEdits"}
	if len(c.AllowedTools) > 0 {
		args = append(append(args, "--allowedTools"), c.AllowedTools...)
	}
	args = append(args, "--disallowedTools", "Bash(git push:*)")
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	if budget > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(budget, 'f', -1, 64))
	}
	return args
}

func (c claude) Run(ctx context.Context, r Request) (Result, error) {
	env := r.Env
	if env == nil {
		env = proc.Env(nil)
	}
	settings, err := json.Marshal(map[string]any{
		"claudeMdExcludes": personal(r.Dir, env),
		"env":              map[string]string{noMemory: "1"}, // the repo's own settings can set it too
	})
	if err != nil {
		return Result{}, err
	}
	r.Env = append(slices.Clip(env), noMemory+"=1") // the last value counts
	a := contract.Agent(c)
	var last *result
	var said string // the last line that is not JSON: how it reports a problem before it starts
	code, err := logged(ctx, a, "claude", c.args(string(settings), r.BudgetUSD), r, func(line []byte) {
		var got result
		json.Unmarshal(line, &got) // a field of another type does not hide the rest
		if got.Type == "result" {
			last = &got
		} else if line[0] != '{' {
			said = string(line)
		}
	})
	var res Result
	// A negative cost would give budget back.
	if last != nil && last.Cost != nil && *last.Cost >= 0 {
		res = Result{CostUSD: *last.Cost, CostKnown: true}
	}
	switch {
	case err != nil:
		return res, err
	case last == nil:
		return res, failed(a, r, strings.TrimSpace(fmt.Sprintf("no result (exit code %d) %s", code, short(said))))
	case strings.HasPrefix(last.Subtype, "error_max_budget"):
		return res, ErrBudget
	case last.IsError || strings.HasPrefix(last.Subtype, "error"):
		return res, failed(a, r, last.message())
	case code != 0:
		return res, failed(a, r, fmt.Sprintf("exit code %d", code))
	}
	return res, nil
}

var glob = strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`, "]", `\]`, "{", `\{`, "}", `\}`, "(", `\(`, ")", `\)`, "|", `\|`, "!", `\!`)

// personal lists, as patterns, the instruction files that are the person's own and
// not the repo's: those of their Claude config folder, and those in the folders
// above the worktree dir, which Claude Code also reads.
func personal(dir string, env []string) []string {
	var patterns []string
	exclude := func(folder string, names ...string) {
		for _, name := range names {
			path := filepath.Join(folder, name)
			for _, p := range withTarget(path) {
				if p = glob.Replace(p); name == "rules" {
					p += "/**"
				}
				if !slices.Contains(patterns, p) {
					patterns = append(patterns, p)
				}
			}
		}
	}
	for _, v := range env {
		switch key, value, _ := strings.Cut(v, "="); {
		case !filepath.IsAbs(value):
		case key == "HOME":
			exclude(filepath.Join(value, ".claude"), "CLAUDE.md", "rules")
		case key == "CLAUDE_CONFIG_DIR":
			exclude(value, "CLAUDE.md", "rules")
		}
	}
	for _, at := range withTarget(dir) {
		for at != filepath.Dir(at) {
			at = filepath.Dir(at)
			exclude(at, "CLAUDE.md", "CLAUDE.local.md", "AGENTS.md")
			exclude(filepath.Join(at, ".claude"), "CLAUDE.md", "CLAUDE.local.md", "AGENTS.md", "rules")
		}
	}
	return patterns
}

// withTarget returns path, and also where it leads if a link is in the way.
func withTarget(path string) []string {
	if real, err := filepath.EvalSymlinks(path); err == nil && real != path {
		return []string{path, real}
	}
	return []string{path}
}

// result is the line that Claude Code ends its output with.
type result struct {
	Type    string   `json:"type"`
	Subtype string   `json:"subtype"`
	IsError bool     `json:"is_error"`
	Result  string   `json:"result"`
	Errors  []string `json:"errors"`
	Cost    *float64 `json:"total_cost_usd"`
}

func (r result) message() string {
	for _, s := range []string{r.Result, strings.Join(r.Errors, "; "), r.Subtype} {
		if s = short(s); s != "" {
			return s
		}
	}
	return "no reason given"
}

// logged starts program for a, and then gives each line that is not blank and was
// added to the log meanwhile to line, also if there is an error.
func logged(ctx context.Context, a contract.Agent, program string, args []string, r Request, line func([]byte)) (int, error) {
	before, err := r.Log.Stat() // setup has written to it too
	if err != nil {
		return -1, fmt.Errorf("%w: agent log: %w", ErrUnavailable, err)
	}
	code, err := start(ctx, a, program, args, r)
	// Up to where it is now: something that got away can still be writing to it.
	after, statErr := r.Log.Stat()
	if statErr != nil {
		return code, errors.Join(fmt.Errorf("%w: agent log: %w", ErrUnavailable, statErr), err)
	}
	for in := bufio.NewReader(io.NewSectionReader(r.Log, before.Size(), max(0, after.Size()-before.Size()))); ; {
		b, readErr := in.ReadBytes('\n') // of any length
		if b = bytes.TrimSpace(b); len(b) > 0 {
			line(b)
		}
		switch {
		case readErr == nil:
		case err != nil:
			return code, stopped(ctx, err)
		case errors.Is(readErr, io.EOF):
			return code, nil
		default:
			return code, fmt.Errorf("%w: agent log: %w", ErrUnavailable, readErr)
		}
	}
}

// short makes s fit for one line of an error that a person reads.
func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Map(func(r rune) rune {
		if unicode.IsGraphic(r) {
			return r
		}
		return -1
	}, s)
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "..."
	}
	return s
}
