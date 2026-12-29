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

	"github.com/jjarrett21/draoi/internal/proc"
)

// claude runs Claude Code, without the person's own settings, hooks, plugins, MCP
// servers, instructions and memory. The repo's own settings still apply.
type claude struct {
	model string
	tools []string
}

const noMemory = "CLAUDE_CODE_DISABLE_AUTO_MEMORY"

func (c claude) args(settings string, budget float64) []string {
	args := []string{"claude", "-p", "--output-format", "stream-json", "--verbose",
		"--setting-sources", "project", "--settings", settings, "--strict-mcp-config", "--permission-mode", "acceptEdits"}
	if len(c.tools) > 0 {
		args = append(append(args, "--allowedTools"), c.tools...)
	}
	args = append(args, "--disallowedTools", "Bash(git push:*)")
	if c.model != "" {
		args = append(args, "--model", c.model)
	}
	if budget > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(budget, 'f', -1, 64))
	}
	return args
}

func (c claude) Run(ctx context.Context, r Request) (Result, error) {
	before, err := r.Log.Stat() // setup has written to it too
	if err != nil {
		return Result{}, fmt.Errorf("%w: agent log: %w", ErrUnavailable, err)
	}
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
	env = append(slices.Clip(env), noMemory+"=1") // the last value counts
	code, err := proc.Run(ctx, proc.Cmd{Dir: r.Dir, Argv: c.args(string(settings), r.BudgetUSD), Env: env, Stdin: r.Prompt, Out: r.Log, OnStart: r.OnStart, OnEnd: r.OnEnd})
	var res Result
	// Up to where it is now: something that got away can still be writing to it.
	after, statErr := r.Log.Stat()
	if statErr != nil {
		return res, errors.Join(fmt.Errorf("%w: agent log: %w", ErrUnavailable, statErr), err)
	}
	last, said, readErr := lastResult(io.NewSectionReader(r.Log, before.Size(), max(0, after.Size()-before.Size())))
	// A negative cost would give budget back.
	if last != nil && last.Cost != nil && *last.Cost >= 0 {
		res = Result{CostUSD: *last.Cost, CostKnown: true}
	}
	switch {
	case ctx.Err() != nil && err != nil:
		return res, err
	case err != nil:
		return res, fmt.Errorf("%w: %w", ErrUnavailable, err)
	case readErr != nil:
		return res, fmt.Errorf("%w: agent log: %w", ErrUnavailable, readErr)
	case last == nil:
		return res, fmt.Errorf("%w: claude gave no result (exit code %d) %s", ErrUnavailable, code, short(said))
	case strings.HasPrefix(last.Subtype, "error_max_budget"):
		return res, ErrBudget
	case last.IsError || strings.HasPrefix(last.Subtype, "error"):
		return res, fmt.Errorf("%w: claude: %s", ErrUnavailable, last.message())
	case code != 0:
		return res, fmt.Errorf("%w: claude: exit code %d", ErrUnavailable, code)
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

// lastResult returns the last result line of log, or nil, and the last line that
// is not JSON, which is how Claude Code reports a problem before it starts.
func lastResult(log io.Reader) (last *result, said string, err error) {
	for in := bufio.NewReader(log); ; {
		line, err := in.ReadBytes('\n') // of any length
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var r result
			json.Unmarshal(line, &r) // a field of another type does not hide the rest
			if r.Type == "result" {
				last = &r
			} else if line[0] != '{' {
				said = string(line)
			}
		}
		if errors.Is(err, io.EOF) {
			return last, said, nil
		}
		if err != nil {
			return last, said, err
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
