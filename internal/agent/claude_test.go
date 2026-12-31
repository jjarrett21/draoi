package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/proc"
)

// stub puts a claude that runs script first on PATH.
func stub(t *testing.T, script string) {
	t.Helper()
	stubAs(t, "claude", script)
}

func stubAs(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// request has a log that setup has written to: a result there is not the agent's.
func request(t *testing.T) Request {
	t.Helper()
	log, err := os.Create(filepath.Join(t.TempDir(), "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	if _, err := io.WriteString(log, `{"type":"result","subtype":"success","total_cost_usd":9}`+"\n"); err != nil {
		t.Fatal(err)
	}
	return Request{Dir: t.TempDir(), Prompt: "Do it.\n", Attempt: 1, Log: log}
}

func runClaude(t *testing.T, ctx context.Context, cfg contract.Agent, r Request) (Result, error) {
	t.Helper()
	cfg.Use = "claude"
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a.Run(ctx, r)
}

func TestClaude_Args(t *testing.T) {
	stub(t, `printf '%s\n' "$@" > args; cat > prompt; echo "$SECRET$NAMED$CLAUDE_CODE_DISABLE_AUTO_MEMORY" > env; echo '{"type":"result","subtype":"success"}'`)
	t.Setenv("SECRET", "secret")
	t.Setenv("NAMED", "named")
	t.Setenv("CLAUDE_CODE_DISABLE_AUTO_MEMORY", "0")
	base := []string{"-p", "--output-format", "stream-json", "--verbose", "--setting-sources", "project", "--strict-mcp-config", "--permission-mode", "acceptEdits"}
	push := []string{"--disallowedTools", "Bash(git push:*)"}
	for name, c := range map[string]struct {
		cfg    contract.Agent
		budget float64
		want   []string
	}{
		"plain": {contract.Agent{}, 0, slices.Concat(base, push)},
		"all": {contract.Agent{Model: "haiku", AllowedTools: []string{"Bash(go test:*)", "WebFetch"}}, 0.25,
			slices.Concat(base, []string{"--allowedTools", "Bash(go test:*)", "WebFetch"}, push, []string{"--model", "haiku", "--max-budget-usd", "0.25"})},
	} {
		t.Run(name, func(t *testing.T) {
			r := request(t)
			r.BudgetUSD, r.Env = c.budget, proc.Env([]string{"NAMED", "CLAUDE_CODE_DISABLE_AUTO_MEMORY"})
			started, ended := 0, 0
			r.OnStart, r.OnEnd = func(int) { started++ }, func() { ended++ }
			if _, err := runClaude(t, context.Background(), c.cfg, r); err != nil {
				t.Fatal(err)
			}
			read := func(file string) string {
				b, err := os.ReadFile(filepath.Join(r.Dir, file))
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			got := strings.Split(strings.TrimSuffix(read("args"), "\n"), "\n")
			if i := slices.Index(got, "--settings"); i < 0 || i+1 == len(got) {
				t.Error("no --settings")
			} else {
				got = slices.Delete(got, i, i+2)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("args = %q\nwant   %q", got, c.want)
			}
			for _, arg := range got {
				if low := strings.ToLower(arg); strings.Contains(low, "bypass") || strings.Contains(low, "dangerously") {
					t.Errorf("argument %q", arg)
				}
			}
			if p := read("prompt"); p != r.Prompt {
				t.Errorf("prompt = %q", p)
			}
			if env := read("env"); env != "named1\n" {
				t.Errorf("env = %q", env)
			}
			if started != 1 || ended != 1 {
				t.Errorf("started %d, ended %d", started, ended)
			}
		})
	}
}

func TestClaude_ReadsCost(t *testing.T) {
	const result = `{"type":"result","subtype":"success","is_error":false,"result":"Done.","total_cost_usd":0.0021}`
	for name, c := range map[string]struct {
		script string
		want   Result
	}{
		"known":                         {"echo '" + result + "'", Result{0.0021, true}},
		"the last one, with no newline": {`echo '{"type":"result","total_cost_usd":1}'; echo note; printf %s '` + result + `'; `, Result{0.0021, true}},
		"quoted by a tool":              {"echo '" + result + `'; echo '{"type":"user","message":{"type":"result","total_cost_usd":5}}'`, Result{0.0021, true}},
		"a very long line":              {`printf '{"type":"result","total_cost_usd":0.0021,"result":"'; head -c 5000000 /dev/zero | tr '\0' x; echo '"}'`, Result{0.0021, true}},
		"missing":                       {`echo '{"type":"result","subtype":"success"}'`, Result{}},
		"negative":                      {`echo '{"type":"result","subtype":"success","total_cost_usd":-3}'`, Result{}},
	} {
		t.Run(name, func(t *testing.T) {
			stub(t, c.script)
			if got, err := runClaude(t, context.Background(), contract.Agent{}, request(t)); err != nil || got != c.want {
				t.Errorf("result = %+v, %v; want %+v", got, err, c.want)
			}
		})
	}
}

func TestClaude_Errors(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		is     error
		text   string
		cost   Result
	}{
		"logged out":    {`echo '{"type":"result","subtype":"success","is_error":true,"result":"Not logged in \u00b7 Please run /login\u001b[2J","total_cost_usd":0}'; exit 1`, ErrUnavailable, "Not logged in \u00b7 Please run /login", Result{0, true}},
		"failed midway": {`echo '{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["API is down"],"total_cost_usd":0.5}'`, ErrUnavailable, "API is down", Result{0.5, true}},
		"no message":    {`echo '{"type":"result","subtype":"error_max_turns"}'`, ErrUnavailable, "error_max_turns", Result{}},
		"budget":        {`echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":0.51}'; exit 1`, ErrBudget, "", Result{0.51, true}},
		"bad flag":      {`echo "error: unknown option '--x'" >&2; exit 1`, ErrUnavailable, "unknown option '--x'", Result{}},
		"no result":     {`echo '{"type":"system"}'`, ErrUnavailable, "agent c: no result", Result{}},
		"exit code":     {`echo '{"type":"result","subtype":"success","result":"Done.","total_cost_usd":0.1}'; exit 3`, ErrUnavailable, "agent c: exit code 3; its output is in /", Result{0.1, true}},
		"long message":  {`printf '{"type":"result","is_error":true,"result":"why '; head -c 100000 /dev/zero | tr '\0' x; echo '"}'`, ErrUnavailable, "why xxx", Result{}},
	} {
		t.Run(name, func(t *testing.T) {
			stub(t, c.script)
			got, err := runClaude(t, context.Background(), contract.Agent{Name: "c"}, request(t))
			if !errors.Is(err, c.is) || errors.Is(err, ErrBudget) != (c.is == ErrBudget) || got != c.cost {
				t.Fatalf("result = %+v, %v", got, err)
			}
			if s := err.Error(); !strings.Contains(s, c.text) || strings.ContainsAny(s, "{\x1b\n") || len(s) > 500 {
				t.Errorf("error = %q, want it to say %q", s, c.text)
			}
		})
	}
	t.Run("missing", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if _, err := runClaude(t, context.Background(), contract.Agent{}, request(t)); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "claude") {
			t.Errorf("err = %v", err)
		}
	})
}

// An agent can cut its log short, to less than was there before it.
func TestClaude_LogCutShort(t *testing.T) {
	r := request(t)
	stub(t, `echo '{"type":"result","total_cost_usd":0.3}'; : > '`+r.Log.Name()+`'`)
	if got, err := runClaude(t, context.Background(), contract.Agent{}, r); !errors.Is(err, ErrUnavailable) || got != (Result{}) {
		t.Errorf("result = %+v, %v", got, err)
	}
}

// The person's own instruction files are named by both their paths where a link
// is in the way, and nothing in the worktree is.
func TestClaude_Excludes(t *testing.T) {
	stub(t, `until [ $# = 0 ] || [ "$1" = --settings ]; do shift; done; printf %s "$2" > settings; echo '{"type":"result"}'`)
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	home, config := filepath.Join(real, "me [x]*"), t.TempDir()
	shared := filepath.Join(real, "shared.md")
	dir := filepath.Join(home, "cache", "w")
	for _, d := range []string{dir, filepath.Join(home, ".claude")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Symlink(real, link), os.WriteFile(shared, nil, 0o644), os.Symlink(shared, filepath.Join(home, ".claude/CLAUDE.md"))); err != nil {
		t.Fatal(err)
	}
	r := request(t)
	r.Dir = filepath.Join(link, "me [x]*", "cache", "w")
	r.Env = append(proc.Env(nil), "HOME="+home, "CLAUDE_CONFIG_DIR="+config)
	if _, err := runClaude(t, context.Background(), contract.Agent{}, r); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "settings"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Patterns []string `json:"claudeMdExcludes"`
		Env      map[string]string
	}
	if err := json.Unmarshal(b, &got); err != nil || len(got.Env) != 1 || got.Env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] != "1" {
		t.Fatalf("settings %s: %v", b, err)
	}
	patterns := got.Patterns
	me := `/me \[x\]\*`
	for _, want := range []string{
		real + me + "/.claude/CLAUDE.md", real + me + "/.claude/rules/**", shared,
		config + "/CLAUDE.md", config + "/rules/**",
		real + me + "/CLAUDE.md", real + me + "/CLAUDE.local.md", real + me + "/AGENTS.md",
		real + me + "/cache/CLAUDE.md", real + me + "/cache/.claude/AGENTS.md", real + "/CLAUDE.md",
		link + me + "/CLAUDE.md", link + me + "/cache/.claude/rules/**",
	} {
		if !slices.Contains(patterns, want) {
			t.Errorf("no pattern %q", want)
		}
	}
	for _, p := range patterns {
		if strings.Contains(p, "/cache/w") || !strings.HasPrefix(p, "/") {
			t.Errorf("pattern %q", p)
		}
	}
}

// Without a working ps, nothing shows that what claude started is gone.
func TestClaude_Survivors(t *testing.T) {
	stub(t, `echo '{"type":"result","total_cost_usd":0.3}'`)
	dir, _, _ := strings.Cut(os.Getenv("PATH"), string(os.PathListSeparator))
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := runClaude(t, context.Background(), contract.Agent{}, request(t))
	if !errors.Is(err, proc.ErrSurvivors) || got != (Result{0.3, true}) {
		t.Errorf("result = %+v, %v", got, err)
	}
}

// The engine tells a timeout and a cancel apart from an agent that cannot run.
func TestClaude_Stopped(t *testing.T) {
	stub(t, `echo '{"type":"result","total_cost_usd":0.3}'; exec sleep 30`)
	for _, want := range []error{context.DeadlineExceeded, context.Canceled} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // long enough for the program to print on a busy computer
		r := request(t)
		if want == context.Canceled {
			r.OnStart = func(int) { time.AfterFunc(3*time.Second, cancel) }
		}
		got, err := runClaude(t, ctx, contract.Agent{}, r)
		cancel()
		if !errors.Is(err, want) || errors.Is(err, ErrUnavailable) || got != (Result{0.3, true}) {
			t.Errorf("result = %+v, %v; want %v", got, err, want)
		}
	}
}
