package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
)

// runCommand runs words as agent "mine" in a new folder.
func runCommand(t *testing.T, ctx context.Context, r Request, words ...string) (dir string, res Result, err error) {
	t.Helper()
	a, err := New(contract.Agent{Name: "mine", Command: words})
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(t.TempDir(), "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	if r.Dir == "" {
		r.Dir = t.TempDir()
	}
	r.Log, r.Attempt = log, 1
	res, err = a.Run(ctx, r)
	return r.Dir, res, err
}

func contents(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCommand_PromptOnStdin(t *testing.T) {
	const prompt = "Make it pass.\n\"quoted\" $HOME\n"
	dir, _, err := runCommand(t, context.Background(), Request{Prompt: prompt},
		"sh", "-c", `cat > stdin; printf '%s\n' "$@" > args`, "sh", "two words", "$HOME", "a;b")
	if err != nil {
		t.Fatal(err)
	}
	if got := contents(t, filepath.Join(dir, "stdin")); got != prompt {
		t.Errorf("stdin = %q", got)
	}
	if got := contents(t, filepath.Join(dir, "args")); got != "two words\n$HOME\na;b\n" {
		t.Errorf("args = %q", got)
	}
}

func TestCommand_NonZeroIsUnavailable(t *testing.T) {
	_, _, err := runCommand(t, context.Background(), Request{}, "sh", "-c", "exit 7")
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "agent mine: exit code 7; its output is in /") || !strings.HasSuffix(err.Error(), "/agent.log") {
		t.Errorf("err = %v", err)
	}
}

func TestCommand_CostUnknown(t *testing.T) {
	// Even one that prints what Claude Code would.
	_, res, err := runCommand(t, context.Background(), Request{}, "echo", `{"type":"result","total_cost_usd":1}`)
	if err != nil || res != (Result{}) {
		t.Errorf("result %+v, %v", res, err)
	}
}

func TestCommand_Timeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	dir, _, err := runCommand(t, ctx, Request{}, "sh", "-c", "sleep 300 & echo $! > child; wait")
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(contents(t, filepath.Join(dir, "child"))))
	if err != nil || pid <= 1 {
		t.Fatalf("pid %d: %v", pid, err)
	}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return
		}
	}
	syscall.Kill(pid, syscall.SIGKILL) // this test started it
	t.Errorf("process %d is still alive", pid)
}

// program writes an executable file.
func program(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// The file is there, so "no such file or directory" alone would mislead.
func TestCommand_CannotStart(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for name, first := range map[string]string{"no first line": "", "wrong interpreter": "#!/no/such/sh\n"} {
		program(t, filepath.Join(bin, "tool"), first+"exit 0\n")
		_, _, err := runCommand(t, context.Background(), Request{}, "tool")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s: %v", name, err)
		}
		for _, s := range []string{"agent mine: ", filepath.Join(bin, "tool"), "could not be started", "check its first line"} {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s: %q lacks %q", name, err, s)
			}
		}
	}
}

// A PATH entry that is not absolute is one that a worker could put a program in.
func TestCommand_RelativePathEntrySkipped(t *testing.T) {
	work, bin := t.TempDir(), t.TempDir()
	for _, name := range []string{"tool", "claude"} {
		program(t, filepath.Join(work, name), "#!/bin/sh\nexit 1\n")
		program(t, filepath.Join(bin, name), "#!/bin/sh\necho '{\"type\":\"result\"}'\n")
	}
	was, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(work); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(was) })
	path := ":.:" + bin
	if _, _, err := runCommand(t, context.Background(), Request{Dir: work, Env: []string{"PATH=" + path}}, "tool"); err != nil {
		t.Errorf("err = %v", err)
	}
	// The PATH that the agent gets counts, not Draoi's own.
	r := request(t)
	r.Dir, r.Env = work, []string{"PATH=" + path}
	if _, err := runClaude(t, context.Background(), contract.Agent{}, r); err != nil {
		t.Errorf("claude: %v", err)
	}
	t.Setenv("PATH", ".:")
	if err := Installed(contract.Agent{Name: "mine", Command: []string{"tool"}}); err == nil {
		t.Error("found through a relative entry")
	}
}

func TestInstalled_Missing(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "plain"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(bin, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("XDG_CONFIG_HOME", "/conf")
	for _, c := range []struct {
		agent contract.Agent
		want  string
	}{
		{contract.Agent{Name: "mine", Command: []string{"my-agent"}},
			`agent mine: "my-agent" was not found on your PATH: install it, or change the agent in .draoi/config.json, or choose another one for yourself in /conf/draoi/config.json`},
		{contract.Agent{Name: "mine", Command: []string{"plain"}, Personal: true},
			`agent mine: "plain" was not found on your PATH: install it, or change the agent in /conf/draoi/config.json`},
		{contract.Agent{Name: "mine", Command: []string{"folder"}},
			`agent mine: "folder" was not found on your PATH: install it, or change the agent in .draoi/config.json, or choose another one for yourself in /conf/draoi/config.json`},
		{contract.Agent{Name: "mine", Command: []string{"/no/such/tool"}},
			`agent mine: "/no/such/tool" is not a program that can be run: install it, or change the agent in .draoi/config.json, or choose another one for yourself in /conf/draoi/config.json`},
		{contract.Agent{Name: "claude", Use: "claude"},
			`agent claude: "claude" was not found on your PATH: install it, or change the agent in .draoi/config.json, or choose another one for yourself in /conf/draoi/config.json`},
		{contract.Agent{Name: "mine", Use: "codex"},
			`agent mine: "codex" was not found on your PATH: install it, or change the agent in .draoi/config.json, or choose another one for yourself in /conf/draoi/config.json`},
	} {
		err := Installed(c.agent)
		if !errors.Is(err, ErrUnavailable) || err.Error() != c.want {
			t.Errorf("err = %v\nwant %s", err, c.want)
		}
	}
	// Run says the same of one that has gone since.
	if _, _, err := runCommand(t, context.Background(), Request{}, "my-agent"); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "was not found on your PATH") {
		t.Errorf("err = %v", err)
	}
	for _, a := range []contract.Agent{
		{Use: "fake", FakeScript: []string{"true"}},
		{Command: []string{"/bin/sh"}},
	} {
		if err := Installed(a); err != nil {
			t.Errorf("%+v: %v", a, err)
		}
	}
}
