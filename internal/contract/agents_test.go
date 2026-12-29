package contract

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// configOf loads a repo config that holds body.
func configOf(t *testing.T, body string) (Config, error) {
	t.Helper()
	root := repo(t)
	write(t, root, configPath, body)
	_, c, err := Load(root, "g")
	return c, err
}

// personalOf loads a personal file that holds body, or no file for "".
func personalOf(t *testing.T, body string) (Personal, error) {
	t.Helper()
	dir := t.TempDir()
	if body != "" {
		write(t, dir, "config.json", body)
	}
	return LoadPersonal(filepath.Join(dir, "config.json"))
}

func resolve(t *testing.T, config, personal string) (Setup, error) {
	t.Helper()
	c, err := configOf(t, config)
	if err != nil {
		t.Fatal(err)
	}
	p, err := personalOf(t, personal)
	if err != nil {
		t.Fatal(err)
	}
	return c.Resolve(p)
}

func everyRole(a Agent) Setup { return Setup{a, a, a, a} }

func TestResolve(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/conf")
	claude := Agent{Name: "claude", Use: "claude"}
	a := Agent{Name: "a", Use: "claude", Model: "m"}
	b := Agent{Name: "b", Command: []string{"tool", "-x"}}
	mine := func(a Agent) Agent { a.Personal = true; return a }
	const two = `"agents":{"a":{"use":"claude","model":"m"},"b":{"command":["tool","-x"]}}`
	for name, c := range map[string]struct {
		config, personal string
		want             Setup
		errs             []string
	}{
		"old form": {config: `{"agent":"claude","model":"m","allowed_tools":["Read"]}`,
			want: everyRole(Agent{Name: "claude", Use: "claude", Model: "m", AllowedTools: []string{"Read"}})},
		"old form, keys of the other kind": {config: `{"agent":"claude","fake_script":["true"]}`, want: everyRole(claude)},
		"one agent, no roles":              {config: `{"agents":{"a":{"use":"claude","model":"m"}}}`, want: everyRole(a)},
		"two agents, no build":             {config: `{` + two + `}`, errs: []string{`"build"`, "a from .draoi/config.json, b from .draoi/config.json", "/conf/draoi/config.json"}},
		"one agent in each file": {config: `{"agents":{"a":{"use":"claude"}}}`, personal: `{"agents":{"b":{"use":"claude"}}}`,
			errs: []string{"a from .draoi/config.json, b from /", `set "build" under "roles" in .draoi/config.json or in /`}},
		"unset roles use build": {config: `{` + two + `,"roles":{"build":"b","review":"a"}}`, want: Setup{b, b, a, b}},
		"personal agent replaces all": {config: `{` + two + `,"roles":{"build":"b","review":"a"}}`, personal: `{"agent":"claude"}`,
			want: everyRole(mine(claude))},
		"old form, codex": {config: `{"agent":"codex","model":"m"}`, want: everyRole(Agent{Name: "codex", Use: "codex", Model: "m"})},
		"personal codex over the tools of claude": {config: `{"agent":"claude","model":"m","allowed_tools":["Read"]}`, personal: `{"agent":"codex"}`,
			want: everyRole(mine(Agent{Name: "codex", Use: "codex"}))},
		"codex entry": {config: `{"agents":{"a":{"use":"codex","model":"m","env":["CODEX_HOME"]}}}`,
			want: everyRole(Agent{Name: "a", Use: "codex", Model: "m", Env: []string{"CODEX_HOME"}})},
		"personal codex that is not defined": {config: `{"agent":"claude"}`, personal: `{"agent":"codex"}`,
			want: everyRole(mine(Agent{Name: "codex", Use: "codex"}))},
		"personal agent of the repo": {config: `{` + two + `,"roles":{"build":"b"}}`, personal: `{"agent":"a"}`, want: everyRole(a)},
		"personal agent nobody has": {config: `{"agent":"claude"}`, personal: `{"agent":"nope"}`,
			errs: []string{"config.json", `"agent" must be claude, codex or an agent that .draoi/config.json defines, got "nope"`}},
		"personal fake without a script": {config: `{"agent":"claude"}`, personal: `{"agent":"fake"}`, errs: []string{"fake_script"}},
		"personal entry replaces a repo entry": {config: `{` + two + `,"roles":{"build":"a"}}`, personal: `{"agents":{"a":{"use":"claude"}}}`,
			want: everyRole(Agent{Name: "a", Use: "claude", Personal: true})},
		"personal role on a repo agent": {config: `{` + two + `,"roles":{"build":"a","plan":"a"}}`, personal: `{"roles":{"build":"b"}}`,
			want: Setup{a, b, b, b}},
		"personal agent beside the old form": {config: `{"agent":"claude"}`, personal: `{"agents":{"a":{"use":"claude","model":"m"}}}`,
			want: everyRole(claude)},
		"personal role beside the old form": {config: `{"agent":"claude"}`, personal: `{"agents":{"a":{"use":"claude","model":"m"}},"roles":{"build":"a"}}`,
			want: Setup{claude, mine(a), claude, claude}},
		"role for an agent of the person": {config: `{"roles":{"build":"a"}}`, personal: `{"agents":{"a":{"use":"claude","model":"m"}}}`,
			want: everyRole(mine(a))},
		"unknown agent in a role":          {config: `{` + two + `,"roles":{"build":"a","review":"c"}}`, errs: []string{configPath, `"review"`, `"c"`}},
		"unknown agent in a personal role": {config: `{"agent":"claude"}`, personal: `{"roles":{"plan":"c"}}`, errs: []string{"/config.json", `"plan"`, `"c"`}},
		"nothing set":                      {config: `{}`, errs: []string{`no agent is set: add "agent" to .draoi/config.json, or to /conf/draoi/config.json`}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := resolve(t, c.config, c.personal)
			if c.errs == nil {
				if err != nil || !reflect.DeepEqual(got, c.want) {
					t.Errorf("got %+v, %v\nwant %+v", got, err, c.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("resolved to %+v", got)
			}
			for _, s := range c.errs {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q lacks %q", err, s)
				}
			}
		})
	}
}

func TestConfig_AgentErrors(t *testing.T) {
	entry := func(body string) string { return `{"agents":{"x":{` + body + `}}}` }
	for name, c := range map[string]struct{ body, want string }{
		"agent with agents":      {`{"agent":"claude","agents":{}}`, `"agents"`},
		"agent with roles":       {`{"agent":"claude","roles":{}}`, `"roles"`},
		"model without agent":    {`{"model":"m"}`, `"model"`},
		"tools beside agents":    {`{"agents":{},"allowed_tools":["Read"]}`, `"allowed_tools"`},
		"script beside agents":   {`{"agents":{},"fake_script":["true"]}`, `"fake_script"`},
		"empty agent":            {`{"agent":""}`, `"agent"`},
		"use with command":       {entry(`"use":"claude","command":["x"]`), `exactly one of "use" and "command"`},
		"neither":                {entry(``), `exactly one of "use" and "command"`},
		"null entry":             {`{"agents":{"x":null}}`, `exactly one of "use" and "command"`},
		"unknown use":            {entry(`"use":"other"`), `"use" must be claude, codex or fake, got "other"`},
		"unknown agent":          {`{"agent":"other"}`, `"agent" must be claude, codex or fake, got "other"`},
		"tools beside codex":     {`{"agent":"codex","allowed_tools":["Read"]}`, `"allowed_tools" is only for "agent": "claude"`},
		"tools on codex":         {entry(`"use":"codex","allowed_tools":["Read"]`), `"allowed_tools" is only for "use": "claude"`},
		"unknown key":            {entry(`"use":"claude","modle":"m"`), `unknown key "modle"`},
		"name inside":            {entry(`"use":"claude","name":"y"`), `unknown key "name"`},
		"key case":               {entry(`"Use":"claude"`), `unknown key "Use"`},
		"tools on fake":          {entry(`"use":"fake","fake_script":["true"],"allowed_tools":["Read"]`), `"allowed_tools"`},
		"tool is a flag":         {entry(`"use":"claude","allowed_tools":["Read","-p"]`), `"allowed_tools" entry 2`},
		"script on claude":       {entry(`"use":"claude","fake_script":["true"]`), `"fake_script"`},
		"fake without script":    {entry(`"use":"fake"`), `"fake_script"`},
		"model is a flag":        {entry(`"use":"claude","model":"-x"`), `"model"`},
		"empty model":            {entry(`"use":"claude","model":""`), `"model"`},
		"model with command":     {entry(`"command":["x"],"model":"m"`), `"model"`},
		"empty command":          {entry(`"command":[]`), `"command"`},
		"command is a flag":      {entry(`"command":["-x"]`), `"command"`},
		"env entry":              {entry(`"use":"claude","env":["HOME","KEY=secret"]`), `"env" entry 2`},
		"agent name":             {`{"agents":{"X y":{"use":"claude"}}}`, `"X y"`},
		"role name":              {`{"agents":{"x":{"use":"claude"}},"roles":{"Build":"x"}}`, `"Build"`},
		"role value":             {`{"agents":{"x":{"use":"claude"}},"roles":{"build":"X y"}}`, `"X y"`},
		"null role":              {`{"agents":{"x":{"use":"claude"}},"roles":{"build":null}}`, `"build"`},
		"agents is a list":       {`{"agents":[]}`, `"agents"`},
		"agents twice, last bad": {`{"agents":{"x":{"use":"claude"}},"agents":{"x":{"command":["-x"]}}}`, `"command"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := configOf(t, c.body)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), configPath) {
				t.Fatalf("error = %v, want it to contain %q", err, c.want)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "KEY") {
				t.Errorf("error prints the entry: %v", err)
			}
			if strings.Contains(c.body, `{"x":{`) && !strings.Contains(c.body, "roles") && !strings.Contains(err.Error(), `agent "x"`) {
				t.Errorf("error does not name the agent: %v", err)
			}
		})
	}
}

// A relative path would run a file in the worktree, which a worker can rewrite.
func TestCommand_RelativePathRefused(t *testing.T) {
	command := func(words string) string { return `{"agents":{"x":{"command":[` + words + `]}}}` }
	relative := func(path string) string {
		return `agent "x": "command" entry 1 is a relative path, "` + path + `": use a name on your PATH or an absolute path`
	}
	for words, want := range map[string]string{
		`"./agent.sh"`: relative("./agent.sh"), `"tools/agent"`: relative("tools/agent"), `"../agent"`: relative("../agent"),
		`""`:              `agent "x": "command" entry 1 must not be empty`,
		`"tool",""`:       `agent "x": "command" entry 2 must not be empty`,
		`"tool","a",null`: `agent "x": "command" entry 3 must not be empty`,
	} {
		inBothFiles(t, command(words), want)
	}
	for _, words := range []string{`"tool"`, `"/usr/local/bin/tool","./file"," "`} {
		if _, err := configOf(t, command(words)); err != nil {
			t.Errorf("%s: %v", words, err)
		}
	}
}

// Only the last of two equal keys counts, so an entry of the first is not used unchecked.
func TestConfig_RepeatedAgentsAreNotMerged(t *testing.T) {
	c, err := configOf(t, `{"agents":{"x":{"command":["-x"]}},"agents":{"y":{"use":"claude"}}}`)
	if err != nil || len(c.Agents) != 1 || c.Agents["y"].Use != "claude" {
		t.Errorf("agents = %+v, %v", c.Agents, err)
	}
}

func TestPersonal_OnlyAgentsAndRoles(t *testing.T) {
	for key, value := range map[string]string{
		"setup": `"make"`, "env": `["HOME"]`, "protected": `["ci/"]`, "model": `"m"`, "allowed_tools": `["Read"]`, "fake_script": `["true"]`, "Agent": `"claude"`,
	} {
		_, err := personalOf(t, `{"agent":"claude","`+key+`":`+value+`}`)
		if err == nil || !strings.Contains(err.Error(), `"`+key+`"`) || !strings.Contains(err.Error(), "/config.json") {
			t.Errorf("%s: %v", key, err)
		}
	}
	for body, want := range map[string]string{
		`{"agent":"claude","roles":{}}`: `"roles"`,
		`{"agent":"X y"}`:               `"X y"`,
		`{"agents":{"x":{"use":"claude","env":["K=qzx-not-shown"]}}}`: `agent "x": "env" entry 1`,
		`[]`: "config.json",
	} {
		if _, err := personalOf(t, body); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "qzx-not-shown") {
			t.Errorf("%s: %v", body, err)
		}
	}
	if p, err := personalOf(t, ""); err != nil || !reflect.DeepEqual(p, Personal{}) {
		t.Errorf("no file: %+v, %v", p, err)
	}
}

func TestLoadPersonal_DoesNotWaitOnAPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := LoadPersonal(path); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("loaded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("LoadPersonal is blocked")
	}
}

func TestPersonalPath(t *testing.T) {
	t.Setenv("HOME", "/home/x")
	for value, want := range map[string]string{
		"/conf": "/conf/draoi/config.json", "": "/home/x/.config/draoi/config.json", "conf": "/home/x/.config/draoi/config.json",
	} {
		t.Setenv("XDG_CONFIG_HOME", value)
		if got, err := PersonalPath(); err != nil || got != want {
			t.Errorf("%q: %q, %v", value, got, err)
		}
	}
	// Where there is no home there is no file, and so nothing to fail on.
	t.Setenv("XDG_CONFIG_HOME", "")
	os.Unsetenv("HOME")
	if p, err := ReadPersonal(); err != nil || !reflect.DeepEqual(p, Personal{}) {
		t.Errorf("without a home: %+v, %v", p, err)
	}
	t.Setenv("HOME", os.DevNull)
	if p, err := ReadPersonal(); err != nil || !reflect.DeepEqual(p, Personal{}) {
		t.Errorf("a file for a home: %+v, %v", p, err)
	}
}

func TestSetupHash(t *testing.T) {
	hash := func(config, personal string) string {
		t.Helper()
		s, err := resolve(t, config, personal)
		if err != nil {
			t.Fatal(err)
		}
		h, err := s.Hash()
		if err != nil || len(h) != 64 {
			t.Fatalf("hash %q, %v", h, err)
		}
		return h
	}
	const old, named = `{"agent":"claude","model":"m"}`, `{"agents":{"claude":{"use":"claude","model":"m"}}}`
	if hash(old, "") != hash(named, "") {
		t.Error("the old form and its named equivalent differ")
	}
	if hash(named, "") != hash(`{}`, named) {
		t.Error("where an agent is defined changes the hash")
	}
	const base = `{"agents":{"a":{"use":"claude","model":"m"},"b":{"command":["x","y"],"env":["E"]}},"roles":{"build":"b"}}`
	seen := map[string]string{hash(base, ""): "base"}
	for name, edit := range map[string][2]string{
		"command word": {`"y"`, `"z"`},
		"word split":   {`"x","y"`, `"x y"`},
		"env name":     {`"E"`, `"F"`},
		"build":        {`"build":"b"`, `"build":"a"`},
		"review":       {`"build":"b"`, `"build":"b","review":"a"`},
		"takeover":     {`"build":"b"`, `"build":"b","takeover":"a"`},
		"model":        {`"m"},"b":{"command":["x","y"],"env":["E"]}},"roles":{"build":"b"`, `"n"},"b":{"command":["x","y"],"env":["E"]}},"roles":{"build":"a"`},
	} {
		h := hash(strings.Replace(base, edit[0], edit[1], 1), "")
		if other, ok := seen[h]; ok {
			t.Errorf("%s has the hash of %s", name, other)
		}
		seen[h] = name
	}
	if hash(strings.Replace(base, `"build":"b"`, `"build":"b","plan":"a"`, 1), "") != hash(base, "") {
		t.Error("the planner, which no run uses, changes the hash")
	}
}

// The same rules hold in both files.
func inBothFiles(t *testing.T, body string, want string) {
	t.Helper()
	_, repoErr := configOf(t, body)
	_, personalErr := personalOf(t, body)
	for file, err := range map[string]error{"repo": repoErr, "personal": personalErr} {
		if err == nil || !strings.Contains(err.Error(), "config.json: "+want) {
			t.Errorf("%s file with %s: %v, want %s", file, body, err, want)
			continue
		}
		for _, s := range []string{"Go ", "json: cannot", `names ""`, "map[", "secret"} {
			if strings.Contains(err.Error(), s) {
				t.Errorf("%s file with %s: error holds %q: %v", file, body, s, err)
			}
		}
	}
}

func TestConfig_WrongTypes(t *testing.T) {
	entry := func(body string) string { return `{"agents":{"b":{"use":"claude",` + body + `}}}` }
	for body, want := range map[string]string{
		`[]`:                                     `must be an object such as {"agent": "claude"}`,
		`{"agent":5}`:                            `"agent" must be a name`,
		`{"agents":[]}`:                          `"agents" must be an object such as {"mine": {"use": "claude"}}`,
		`{"agents":{"b":"claude"}}`:              `agent "b": must be an object such as {"use": "claude"}`,
		`{"agents":{"b":{"use":5}}}`:             `agent "b": "use" must be claude, codex or fake`,
		`{"agents":{"b":{"command":"tool -x"}}}`: `agent "b": "command" must be a list such as ["tool", "--flag"]`,
		entry(`"env":"KEY=secret"`):              `agent "b": "env" must be a list of names`,
		entry(`"env":["HOME",{"KEY":"secret"}]`): `agent "b": "env" must be a list of names`,
		entry(`"model":5`):                       `agent "b": "model" must be a name`,
		entry(`"allowed_tools":"Read"`):          `agent "b": "allowed_tools" must be a list of permission rules`,
		entry(`"fake_script":"true"`):            `agent "b": "fake_script" must be a list of shell commands`,
		`{"roles":"claude"}`:                     `"roles" must be an object such as {"build": "claude"}`,
		`{"roles":{"build":["claude"]}}`:         `"roles" must be an object such as {"build": "claude"}`,
	} {
		inBothFiles(t, body, want)
	}
	for body, want := range map[string]string{
		`{"env":"KEY=secret"}`: `"env" must be a list of names`, `{"setup":["make"]}`: `"setup" must be a command`, `{"protected":"ci/"}`: `"protected" must be a list of paths`,
	} {
		if _, err := configOf(t, body); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", body, err)
		}
	}
}

// Otherwise "agent": "claude" in the personal file could mean a repo's own command.
func TestConfig_BuiltInNames(t *testing.T) {
	inBothFiles(t, `{"agents":{"claude":{"command":["tool"]}}}`, `agent "claude": must have "use": "claude"`)
	inBothFiles(t, `{"agents":{"claude":{"use":"fake","fake_script":["true"]}}}`, `agent "claude": must have "use": "claude"`)
	inBothFiles(t, `{"agents":{"codex":{"use":"claude"}}}`, `agent "codex": must have "use": "codex"`)
	inBothFiles(t, `{"agents":{"codex":{"command":["codex"]}}}`, `agent "codex": must have "use": "codex"`)
	inBothFiles(t, `{"agents":{"fake":{"use":"claude"}}}`, `agent "fake": must have "use": "fake"`)
}

func TestSeen(t *testing.T) {
	const body = `{"agent":"claude"}`
	for name, c := range map[string]struct {
		change func(path string) error
		want   bool
	}{
		"nothing":    {func(string) error { return nil }, false},
		"same bytes": {func(path string) error { return os.WriteFile(path, []byte(body), 0o644) }, false},
		"one byte":   {func(path string) error { return os.WriteFile(path, []byte(body+"\n"), 0o644) }, true},
		"gone":       {os.Remove, true},
		"unreadable": {func(path string) error { return os.Chmod(path, 0) }, true},
		"pipe":       {func(path string) error { os.Remove(path); return syscall.Mkfifo(path, 0o600) }, true},
		"endless":    {func(path string) error { os.Remove(path); return os.Symlink("/dev/zero", path) }, true},
		"huge":       {func(path string) error { return os.Truncate(path, 1<<40) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			write(t, dir, "config.json", body)
			p, err := LoadPersonal(path)
			if err != nil {
				t.Fatal(err)
			}
			seen := p.See()
			if err := c.change(path); err != nil {
				t.Fatal(err)
			}
			got := make(chan bool, 1)
			go func() { got <- seen.Changed() }()
			select {
			case changed := <-got:
				if changed != c.want || seen.Path != path {
					t.Errorf("changed = %v, path %s", changed, seen.Path)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Changed is blocked")
			}
			if name == "huge" {
				if _, err := LoadPersonal(path); err == nil || !strings.Contains(err.Error(), "too large") {
					t.Errorf("err = %v", err)
				}
			}
		})
	}
	// No file, and then one.
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	seen := Personal{}.See()
	if seen.Changed() {
		t.Error("changed while there is none")
	}
	write(t, dir, "draoi/config.json", body)
	if !seen.Changed() {
		t.Error("a new file is not a change")
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	if (Personal{}).See().Changed() {
		t.Error("changed without a home folder")
	}
}
