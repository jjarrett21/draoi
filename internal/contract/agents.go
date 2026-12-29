package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/jjarrett21/draoi/internal/safefile"
)

// Agent is one named agent.
type Agent struct {
	Name         string   `json:"name"`
	Use          string   `json:"use,omitempty"` // one of kinds; "" if Command is set
	Command      []string `json:"command,omitempty"`
	Model        string   `json:"model,omitempty"`
	AllowedTools []string `json:"allowed_tools,omitempty"`
	Env          []string `json:"env,omitempty"` // for this agent only
	FakeScript   []string `json:"fake_script,omitempty"`
	Personal     bool     `json:"-"` // defined in the personal file
}

// Setup is the agent of each role.
type Setup struct{ Plan, Build, Review, Takeover Agent }

// kinds are the agents that Draoi has built in.
var kinds = []string{"claude", "codex", "fake"}

const kindNames = "claude, codex or fake"

var roleNames = []string{"plan", "build", "review", "takeover"}

// Personal is what a person's own config file says. The zero value is no file.
type Personal struct {
	path, agent string
	agents      map[string]Agent
	roles       map[string]string
}

// PersonalPath is where the personal config file is looked for.
func PersonalPath() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "draoi", "config.json"), nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".config", "draoi", "config.json"), err
}

// ReadPersonal reads the file at PersonalPath.
func ReadPersonal() (Personal, error) {
	path, err := PersonalPath()
	if err != nil {
		return Personal{}, nil // without a home folder there is no such file
	}
	return LoadPersonal(path)
}

// LoadPersonal reads a personal config file. One that is not there is no error.
func LoadPersonal(path string) (Personal, error) {
	b, there, err := readPersonal(path)
	if err != nil || !there {
		return Personal{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return Personal{}, fmt.Errorf("%s: %w", path, wrongType(err, notAnObject))
	}
	var errs []error
	for _, key := range sortedKeys(raw) {
		switch key {
		case "agent", "agents", "roles":
		case "model", "allowed_tools", "fake_script":
			errs = append(errs, fmt.Errorf(`%q cannot be set here by itself: put it in an entry of "agents"`, key))
		default:
			errs = append(errs, fmt.Errorf(`%q cannot be set here, only "agent", "agents" and "roles"`, key))
		}
	}
	p := Personal{path: path}
	if b, ok := raw["agent"]; ok {
		if err := json.Unmarshal(b, &p.agent); err != nil {
			errs = append(errs, wrongType(err, "agent"))
		} else if !validName(p.agent) {
			errs = append(errs, badName(`"agent"`, p.agent))
		}
	}
	var problems []error
	p.agents, p.roles, problems = parseAgents(raw)
	for name, a := range p.agents {
		a.Personal = true
		p.agents[name] = a
	}
	if err := inFile(path, append(errs, problems...)); err != nil {
		return Personal{}, err
	}
	return p, nil
}

// maxPersonal is far more than a personal config needs.
const maxPersonal = 1 << 20

// readPersonal never waits, and never reads more than maxPersonal.
func readPersonal(path string) (b []byte, there bool, err error) {
	f, err := safefile.Open(path, os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	b, err = io.ReadAll(io.LimitReader(f, maxPersonal+1))
	if err == nil && len(b) > maxPersonal {
		err = fmt.Errorf("%s is too large", path)
	}
	return b, true, err
}

// Seen is the personal file at one moment.
type Seen struct {
	Path  string // "" without a home folder
	there bool
	data  string
	err   error
}

// See looks at the file that p came from, or where one would be.
func (p Personal) See() Seen {
	path := p.path
	if path == "" {
		var err error
		if path, err = PersonalPath(); err != nil {
			return Seen{}
		}
	}
	return see(path)
}

func see(path string) Seen {
	b, there, err := readPersonal(path)
	return Seen{path, there, string(b), err}
}

// Changed reports whether the file is no longer as it was in any byte. One that
// cannot be read counts as changed.
func (s Seen) Changed() bool {
	if s.Path == "" {
		return false
	}
	now := see(s.Path)
	return s.err != nil || now.err != nil || now.there != s.there || now.data != s.data
}

// file is where p came from, or where a personal file would be.
func (p Personal) file() string {
	if p.path != "" {
		return p.path
	}
	path, err := PersonalPath()
	if err != nil {
		return "your personal config"
	}
	return path
}

// Again reads the file that p came from again.
func (p Personal) Again() (Personal, error) {
	if p.path == "" {
		return ReadPersonal()
	}
	return LoadPersonal(p.path)
}

// shapes says what the value of a key has to be.
var shapes = map[string]string{
	"agent": "a name", "model": "a name", "use": kindNames, "setup": "a command", "check": "a command",
	"command": `a list such as ["tool", "--flag"]`, "env": "a list of names", "protected": "a list of paths", "risky": "a list of paths",
	"allowed_tools": "a list of permission rules", "fake_script": "a list of shell commands",
	"agents": `an object such as {"mine": {"use": "claude"}}`, "roles": `an object such as {"build": "claude"}`,
}

const notAnObject = `must be an object such as {"agent": "claude"}`

// wrongType puts an error about a value of the wrong JSON type in the terms of the
// file, without the value. whole is what to say if it is not about one known key.
func wrongType(err error, whole string) error {
	var wrong *json.UnmarshalTypeError
	if !errors.As(err, &wrong) {
		return err
	}
	for _, key := range []string{wrong.Field, whole} {
		if shape, ok := shapes[key]; ok {
			return fmt.Errorf("%q must be %s", key, shape)
		}
	}
	return errors.New(whole)
}

func badName(what, name string) error {
	return fmt.Errorf("%s names %q: use only a-z, 0-9 and -", what, name)
}

// parseAgents reads "agents" and "roles", which the repo's file and the personal
// one share. It decodes each from raw, where the last of two equal keys counts:
// decoding the whole file would merge them, and so let one in unchecked.
func parseAgents(raw map[string]json.RawMessage) (agents map[string]Agent, roles map[string]string, errs []error) {
	if _, ok := raw["agent"]; ok {
		for _, key := range []string{"agents", "roles"} {
			if _, ok := raw[key]; ok {
				errs = append(errs, fmt.Errorf(`"agent" cannot be combined with %q`, key))
			}
		}
	}
	if b, ok := raw["agents"]; ok {
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(b, &entries); err != nil {
			errs = append(errs, wrongType(err, "agents"))
		}
		agents = map[string]Agent{}
		for _, name := range sortedKeys(entries) {
			a, problems := parseAgent(entries[name])
			a.Name = name
			agents[name] = a
			// Otherwise a personal "agent": "claude" could mean a repo's own command.
			if len(problems) == 0 && slices.Contains(kinds, name) && a.Use != name {
				problems = []error{fmt.Errorf(`must have "use": %q, because Draoi has an agent of that name built in: use another name`, name)}
			}
			for _, err := range problems {
				errs = append(errs, fmt.Errorf("agent %q: %w", name, err))
			}
			if !validName(name) {
				errs = append(errs, badName(`"agents"`, name))
			}
		}
	}
	if b, ok := raw["roles"]; ok {
		if err := json.Unmarshal(b, &roles); err != nil {
			return agents, nil, append(errs, wrongType(err, "roles"))
		}
		for _, role := range sortedKeys(roles) {
			if !slices.Contains(roleNames, role) {
				errs = append(errs, fmt.Errorf("unknown role %q: use %s", role, strings.Join(roleNames, ", ")))
			} else if !validName(roles[role]) {
				errs = append(errs, badName(fmt.Sprintf("role %q", role), roles[role]))
			}
		}
	}
	return agents, roles, errs
}

func parseAgent(b json.RawMessage) (Agent, []error) {
	var a Agent
	// encoding/json matches keys case-insensitively, so check the exact names first.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return a, []error{wrongType(err, `must be an object such as {"use": "claude"}`)}
	}
	var errs []error
	for _, key := range sortedKeys(raw) {
		switch key {
		case "use", "command", "model", "allowed_tools", "env", "fake_script":
		default:
			errs = append(errs, fmt.Errorf("unknown key %q", key))
		}
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return a, append(errs, wrongType(err, "an entry holds a value of the wrong type"))
	}
	has := func(key string) bool { _, ok := raw[key]; return ok }
	switch {
	case has("use") == has("command"):
		errs = append(errs, errors.New(`give exactly one of "use" and "command"`))
	case has("use") && !slices.Contains(kinds, a.Use):
		errs = append(errs, fmt.Errorf(`"use" must be %s, got %q`, kindNames, a.Use))
	case has("command") && len(a.Command) == 0:
		errs = append(errs, errors.New(`"command" must not be empty`))
	case has("command"):
		errs = append(errs, validateCommand(a.Command)...)
	}
	if has("model") {
		if has("command") {
			errs = append(errs, errors.New(`"model" cannot be used with "command"`))
		}
		errs = append(errs, validateArgument(`"model"`, a.Model)...)
	}
	if has("allowed_tools") && a.Use != "claude" {
		errs = append(errs, errors.New(`"allowed_tools" is only for "use": "claude"`))
	}
	if has("fake_script") && a.Use != "fake" {
		errs = append(errs, errors.New(`"fake_script" is only for "use": "fake"`))
	}
	if a.Use == "fake" && len(a.FakeScript) == 0 {
		errs = append(errs, errors.New(`"use": "fake" needs a non-empty "fake_script"`))
	}
	errs = append(errs, validateTools(a.AllowedTools)...)
	return a, append(errs, validateEnv(a.Env)...)
}

func validateCommand(command []string) []error {
	errs := validateArgument(`"command" entry 1`, command[0])
	// It would be found in the worktree, where a worker can rewrite it.
	if program := command[0]; strings.Contains(program, "/") && !filepath.IsAbs(program) {
		errs = append(errs, fmt.Errorf(`"command" entry 1 is a relative path, %q: use a name on your PATH or an absolute path`, program))
	}
	for i, word := range command[1:] {
		if word == "" {
			errs = append(errs, fmt.Errorf(`"command" entry %d must not be empty`, i+2))
		}
	}
	return errs
}

// File is the config file that defines a.
func (a Agent) File() string {
	if a.Personal {
		return Personal{}.file()
	}
	return configFile
}

// Resolve merges p into the repo's agents and roles, and says which agent has
// each role.
func (c Config) Resolve(p Personal) (Setup, error) {
	agents, roles, from := map[string]Agent{}, map[string]string{}, map[string]string{}
	add := func(file string, a map[string]Agent, r map[string]string) {
		for name, agent := range a {
			agents[name] = agent
		}
		for role, name := range r {
			roles[role], from[role] = name, file
		}
	}
	add(configFile, c.Agents, c.Roles)
	if c.Agent != "" { // one agent for every role
		a := Agent{Name: c.Agent, Use: c.Agent, Model: c.Model}
		switch a.Use {
		case "claude":
			a.AllowedTools = c.AllowedTools
		case "fake":
			a.FakeScript = c.FakeScript
		}
		agents[a.Name] = a
		for _, role := range roleNames {
			roles[role] = a.Name
		}
	}
	if p.agent != "" {
		a, ok := agents[p.agent]
		switch {
		case ok:
		case p.agent == "claude", p.agent == "codex":
			a = Agent{Name: p.agent, Use: p.agent, Personal: true}
		case p.agent == "fake":
			return Setup{}, fmt.Errorf(`%s: "agent" is fake, which needs a "fake_script": put both in an entry of "agents"`, p.path)
		default:
			return Setup{}, fmt.Errorf(`%s: "agent" must be claude, codex or an agent that %s defines, got %q`, p.path, configFile, p.agent)
		}
		agents, roles = map[string]Agent{a.Name: a}, map[string]string{"build": a.Name}
	}
	add(p.path, p.agents, p.roles)

	var errs []error
	for _, role := range sortedKeys(roles) {
		if _, ok := agents[roles[role]]; !ok {
			errs = append(errs, fmt.Errorf("%s: role %q names agent %q, which is not defined", from[role], role, roles[role]))
		}
	}
	if len(errs) > 0 {
		return Setup{}, errors.Join(errs...)
	}
	if len(agents) == 0 {
		return Setup{}, fmt.Errorf(`no agent is set: add "agent" to %s, or to %s`, configFile, p.file())
	}
	build, ok := agents[roles["build"]]
	if !ok {
		names := sortedKeys(agents)
		if len(names) > 1 {
			defined := make([]string, len(names))
			for i, name := range names {
				file := configFile
				if agents[name].Personal {
					file = p.file()
				}
				defined[i] = name + " from " + file
			}
			return Setup{}, fmt.Errorf(`there is more than one agent (%s): say which one builds: set "build" under "roles" in %s or in %s`,
				strings.Join(defined, ", "), configFile, p.file())
		}
		build = agents[names[0]]
	}
	role := func(name string) Agent {
		if a, ok := agents[roles[name]]; ok {
			return a
		}
		return build
	}
	return Setup{Plan: role("plan"), Build: build, Review: role("review"), Takeover: role("takeover")}, nil
}

// Hash is the sha256 of the agents that an approved goal is run with, so without the
// planner. Which file defined an agent is left out. The first line changes when that set
// of roles does, so that an older approval is asked for again.
func (s Setup) Hash() (string, error) {
	b, err := json.Marshal(struct{ Build, Review, Takeover Agent }{s.Build, s.Review, s.Takeover})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte("draoi setup 3\n"), b...))
	return hex.EncodeToString(sum[:]), nil
}
