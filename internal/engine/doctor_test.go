package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
)

func doctor(root string, personal contract.Personal, in io.Reader) (string, error) {
	var out strings.Builder
	err := Doctor(context.Background(), root, personal, in, &out)
	return out.String(), err
}

// statuses are the first words of the lines that are not indented.
func statuses(out string) string {
	var all []string
	for _, line := range strings.Split(strings.ReplaceAll(out, "[y/N] ", "\n"), "\n") {
		if status, _, _ := strings.Cut(line, " "); status == "ok" || status == "problem" || status == "unknown" {
			all = append(all, status)
		}
	}
	return strings.Join(all, " ")
}

// loginHelp answers as agents that know the login commands do.
const loginHelp = `case "$*" in
"auth status --help") echo "Usage: claude auth status [options]"; exit;;
"login status --help") echo "Usage: codex login status [OPTIONS]"; exit;;
esac
`

const loggedIn = loginHelp + `test "$*" = "auth status" || test "$*" = "login status" || exit 9; echo me@example.com`

func TestDoctor(t *testing.T) {
	const both = `{"agent":"claude","setup":"echo installing","check":"echo testing"}`
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	old := `case "$*" in *" version") echo "git version 2.35.1";; *) exec '` + git + `' "$@";; esac`
	for name, c := range map[string]struct {
		config  string
		scripts map[string]string // besides git, ps and a claude that is logged in
		commit  bool
		want    string // git, commit, config, installed, login, setup, check
		says    []string
	}{
		"all good":         {both, nil, true, "ok ok ok ok ok ok ok", []string{"echo installing", "echo testing"}},
		"no commits":       {both, nil, false, "ok problem ok ok ok unknown unknown", []string{"make a first commit"}},
		"no config":        {"", nil, true, "ok ok problem unknown unknown unknown unknown", []string{`run "draoi init"`}},
		"broken config":    {`{"agnet":"claude"}`, nil, true, "ok ok problem unknown unknown unknown unknown", []string{"agnet"}},
		"no agent set":     {`{"check":"true"}`, nil, true, "ok ok problem unknown unknown unknown unknown", []string{"no agent is set"}},
		"agent missing":    {`{"agent":"codex","check":"true"}`, nil, true, "ok ok ok problem unknown ok ok", []string{"codex", "install it"}},
		"logged out":       {both, map[string]string{"claude": loginHelp + "exit 1"}, true, "ok ok ok ok problem ok ok", []string{"claude auth login"}},
		"login unclear":    {both, map[string]string{"claude": loginHelp + "exit 2"}, true, "ok ok ok ok unknown ok ok", nil},
		"setup fails":      {`{"agent":"claude","setup":"echo no network; exit 3","check":"true"}`, nil, true, "ok ok ok ok ok problem unknown", []string{"exit code 3", "  | no network\n", `"setup"`}},
		"setup litters":    {`{"agent":"claude","setup":"echo > litter","check":"true"}`, nil, true, "ok ok ok ok ok problem unknown", []string{"litter", ".gitignore"}},
		"check not there":  {`{"agent":"claude","setup":"echo installing","check":"no-such-tool"}`, nil, true, "ok ok ok ok ok ok problem", []string{"127", "  | ", "no-such-tool", `"check"`}},
		"check cannot run": {`{"agent":"claude","check":"exit 126"}`, nil, true, "ok ok ok ok ok ok problem", []string{"126"}},
		"check fails":      {`{"agent":"claude","check":"echo one test failed; exit 1"}`, nil, true, "ok ok ok ok ok ok ok", []string{"exit code 1", "  | one test failed\n"}},
		"no default check": {`{"agent":"claude"}`, nil, true, "ok ok ok ok ok ok unknown", []string{"each goal needs its own"}},
		"two agents": {`{"agents":{"a":{"use":"claude"},"b":{"use":"codex"},"c":{"command":["tool"]}},"roles":{"build":"a","review":"b","takeover":"b","plan":"c"},"check":"true"}`,
			map[string]string{"codex": loggedIn, "tool": "exit 1"}, true, "ok ok ok ok ok ok ok ok unknown ok ok", []string{"agent a", "agent b", "agent c"}},
		"old git": {both, map[string]string{"git": old}, true, "problem ok ok ok unknown unknown unknown", []string{"2.35.1", "2.36"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := bare(t, c.commit)
			if c.config != "" {
				write(t, filepath.Join(root, ".draoi/config.json"), c.config)
			}
			scripts := map[string]string{"claude": loggedIn}
			for name, script := range c.scripts {
				scripts[name] = script
			}
			onlyOnPath(t, scripts)
			out, err := doctor(root, contract.Personal{}, strings.NewReader("y\n"))
			if got := statuses(out); got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
			if bad := strings.Contains(c.want, "problem"); bad != (err != nil) || errors.Is(err, ErrNeedsApproval) || errors.Is(err, ErrDeclined) {
				t.Errorf("err = %v", err)
			}
			wantAll(t, out, c.says...)
			if strings.Contains(out, "example.com") || name == "check not there" && strings.Contains(out, "| installing") {
				t.Error("shows output that it should not")
			}
			t.Logf("%v\n%s", err, out)
		})
	}
}

func TestDoctor_NoGit(t *testing.T) {
	root := bare(t, true)
	t.Setenv("PATH", t.TempDir())
	out, err := doctor(root, contract.Personal{}, nil)
	if err == nil || statuses(out) != "problem" {
		t.Errorf("%v\n%s", err, out)
	}
	wantAll(t, out, "install git 2.36 or newer")
}

func TestDoctor_AgentCannotStart(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/no/such/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := bare(t, true)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"claude"}`)
	out, err := doctor(root, contract.Personal{}, strings.NewReader("y\n"))
	if err == nil || statuses(out) != "ok ok ok ok problem ok unknown" {
		t.Errorf("%v\n%s", err, out)
	}
	wantAll(t, out, "could not be started")
}

func TestDoctor_CheckTimesOut(t *testing.T) {
	was := checkLimit
	checkLimit = func(contract.Goal) time.Duration { return 500 * time.Millisecond }
	t.Cleanup(func() { checkLimit = was })
	onlyOnPath(t, map[string]string{"claude": loggedIn})
	root := bare(t, true)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"claude","check":"while :; do :; done"}`)
	out, err := doctor(root, contract.Personal{}, strings.NewReader("y\n"))
	if err == nil || statuses(out) != "ok ok ok ok ok ok problem" {
		t.Errorf("%v\n%s", err, out)
	}
	wantAll(t, out, "500ms", "check_minutes")
}

// Nothing that the config names runs before a yes, and an agent does not get to see more
// of the environment than in a run.
func TestDoctor_Consent(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	t.Setenv("DRAOI_TEST_SECRET", "x")
	t.Setenv("DRAOI_TEST_NAMED", "x")
	onlyOnPath(t, map[string]string{"claude": "echo > " + ran + "\n" + loginHelp + `test -z "$DRAOI_TEST_SECRET" && test -n "$DRAOI_TEST_NAMED"`})
	root := bare(t, true)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"claude","env":["DRAOI_TEST_NAMED"],"setup":"echo > `+ran+`","check":"true"}`)
	for _, c := range []struct {
		in   io.Reader
		want error
	}{{strings.NewReader("n\n"), ErrDeclined}, {strings.NewReader(""), ErrDeclined}, {nil, ErrNeedsApproval}} {
		out, err := doctor(root, contract.Personal{}, c.in)
		if !errors.Is(err, c.want) || statuses(out) != "ok ok ok ok" || strings.Contains(out, "[y/N]") != (c.in != nil) {
			t.Errorf("%v, want %v\n%s", err, c.want, out)
		}
		wantAll(t, out, "not looked at")
	}
	notRun(t, ran)
	for _, in := range []io.Reader{strings.NewReader("y\n"), nil} { // the yes is kept
		if out, err := doctor(root, contract.Personal{}, in); err != nil || statuses(out) != "ok ok ok ok ok ok ok" {
			t.Errorf("%v\n%s", err, out)
		}
	}
}

func TestDoctor_ChangesNothing(t *testing.T) {
	onlyOnPath(t, map[string]string{"claude": loggedIn + "; echo > left-by-claude"})
	root, _ := newRepo(t)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"claude","setup":"echo setup","check":"echo > base.txt; echo > made; exit 1"}`)
	write(t, filepath.Join(root, ".draoi/.gitignore"), "mine\n")
	look := func() string {
		return snapshot(t, root) + read(t, filepath.Join(root, ".draoi/.gitignore")) +
			git(t, root, "worktree", "list") + git(t, root, "status", "--porcelain", "--ignored") + git(t, root, "stash", "list")
	}
	before := look()
	if out, err := doctor(root, contract.Personal{}, strings.NewReader("y\n")); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
	if after := look(); after != before {
		t.Errorf("before:\n%s\nafter:\n%s", before, after)
	}
}

func TestDoctor_Stopped(t *testing.T) {
	onlyOnPath(t, map[string]string{"claude": loggedIn})
	marker := filepath.Join(t.TempDir(), "started")
	root := bare(t, true)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"claude","setup":"echo > `+marker+`; while :; do :; done"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(marker); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	var out strings.Builder
	if err := Doctor(ctx, root, contract.Personal{}, strings.NewReader("y\n"), &out); !errors.Is(err, context.Canceled) {
		t.Errorf("%v\n%s", err, out.String())
	}
	if list := git(t, root, "worktree", "list"); strings.Contains(list, "\n") {
		t.Errorf("a worktree is left:\n%s", list)
	}
}

func TestDoctor_ShowsEscapes(t *testing.T) {
	onlyOnPath(t, map[string]string{"claude": loggedIn})
	root := bare(t, true)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agent":"claude","setup":"printf '\\033[2K\\nok fake\\n' # \u001b[1A\nexit 1"}`)
	out, _ := doctor(root, contract.Personal{}, strings.NewReader("y\n"))
	if strings.Contains(out, "\x1b") || statuses(out) != "ok ok ok ok ok problem unknown" {
		t.Errorf("%q", out)
	}
}
