package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
)

// help answers as programs that know the commands do.
const help = `case "$0 $*" in
*"/claude auth status --help") echo "Usage: claude auth status [options]"; exit;;
*"/codex login status --help") echo "Usage: codex login status [OPTIONS]"; exit;;
esac
`

// An older version could take the words for a prompt, and call a model.
func TestLoggedIn_OldVersion(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	for _, program := range []string{"claude", "codex"} {
		stubAs(t, program, `case "$*" in *--help) echo "Usage: `+program+` [options] [command] [prompt]"; exit;; esac; echo "$*" >> `+calls)
		if known, ok, err := LoggedIn(context.Background(), contract.Agent{Name: "a", Use: program}); known || ok || err != nil {
			t.Errorf("%s: %v, %v, %v", program, known, ok, err)
		}
	}
	if b, err := os.ReadFile(calls); err == nil {
		t.Errorf("called with %s", b)
	}
}

func TestLoggedIn(t *testing.T) {
	claude, codex := contract.Agent{Name: "a", Use: "claude"}, contract.Agent{Name: "a", Use: "codex"}
	const args = help + `case "$0 $*" in *"/claude auth status"|*"/codex login status") ;; *) exit 9;; esac; `
	for name, c := range map[string]struct {
		agent     contract.Agent
		script    string
		known, ok bool
	}{
		"claude, in":  {claude, args + "exit 0", true, true},
		"claude, out": {claude, args + "exit 1", true, false},
		"codex, in":   {codex, args + "exit 0", true, true},
		"codex, out":  {codex, args + "exit 1", true, false},
		"no command":  {codex, args + "exit 2", false, false},
		"command":     {contract.Agent{Name: "a", Command: []string{"claude"}}, "exit 0", false, false},
		"fake":        {contract.Agent{Name: "a", Use: "fake", FakeScript: []string{"true"}}, "", false, false},
	} {
		stubAs(t, "claude", c.script)
		stubAs(t, "codex", c.script)
		if known, ok, err := LoggedIn(context.Background(), c.agent); known != c.known || ok != c.ok || err != nil {
			t.Errorf("%s: %v, %v, %v", name, known, ok, err)
		}
	}
}

func TestLoggedIn_Hangs(t *testing.T) {
	was := loginLimit
	loginLimit = 300 * time.Millisecond
	t.Cleanup(func() { loginLimit = was })
	stub(t, help+"while :; do :; done")
	known, ok, err := LoggedIn(context.Background(), contract.Agent{Name: "a", Use: "claude"})
	if known || ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v, %v, %v", known, ok, err)
	}
}

// It gets what a run would give it, and starts in an empty folder of its own.
func TestLoggedIn_Environment(t *testing.T) {
	t.Setenv("DRAOI_TEST_SECRET", "x")
	t.Setenv("DRAOI_TEST_NAMED", "x")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	stub(t, help+`test -z "$DRAOI_TEST_SECRET" && test -n "$DRAOI_TEST_NAMED" && test "$(dirname "$PWD")" -ef "`+tmp+`" && test -z "$(ls)" && echo > left`)
	if known, ok, err := LoggedIn(context.Background(), contract.Agent{Name: "a", Use: "claude", Env: []string{"DRAOI_TEST_NAMED"}}); !known || !ok || err != nil {
		t.Errorf("%v, %v, %v", known, ok, err)
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("left: %v, %v", left, err)
	}
}
