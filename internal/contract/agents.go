package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	Use          string   `json:"use,omitempty"` // "claude" or "fake"; "" if Command is set
	Command      []string `json:"command,omitempty"`
	Model        string   `json:"model,omitempty"`
	AllowedTools []string `json:"allowed_tools,omitempty"`
	Env          []string `json:"env,omitempty"` // for this agent only
	FakeScript   []string `json:"fake_script,omitempty"`
	Personal     bool     `json:"-"` // defined in the personal file
}

// Setup is the agent of each role.
type Setup struct{ Plan, Build, Review, Takeover Agent }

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
	b, err := safefile.ReadFile(path, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return Personal{}, nil
	}
	if err != nil {
		return Personal{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return Personal{}, fmt.Errorf("%s: %w", path, err)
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
			errs = append(errs, fmt.Errorf(`"agent": %w`, err))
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

// Again reads the file that p came from again.
func (p Personal) Again() (Personal, error) {
	if p.path == "" {
		return ReadPersonal()
	}
	return LoadPersonal(p.path)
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
			errs = append(errs, fmt.Errorf(`"agents": %w`, err))
		}
		agents = map[string]Agent{}
		for _, name := range sortedKeys(entries) {
			a, problems := parseAgent(entries[name])
			a.Name = name
			agents[name] = a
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
			errs = append(errs, fmt.Errorf(`"roles": %w`, err))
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
		return a, []error{err}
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
		return a, append(errs, err)
	}
	has := func(key string) bool { _, ok := raw[key]; return ok }
	switch {
	case has("use") == has("command"):
		errs = append(errs, errors.New(`give exactly one of "use" and "command"`))
	case has("use") && a.Use != "claude" && a.Use != "fake":
		errs = append(errs, fmt.Errorf(`"use" must be claude or fake, got %q`, a.Use))
	case has("command") && len(a.Command) == 0:
		errs = append(errs, errors.New(`"command" must not be empty`))
	case has("command"):
		errs = append(errs, validateArgument(`"command" entry 1`, a.Command[0])...)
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
		if a.Use == "claude" {
			a.AllowedTools = c.AllowedTools
		} else {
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
		case p.agent == "claude":
			a = Agent{Name: p.agent, Use: p.agent, Personal: true}
		case p.agent == "fake":
			return Setup{}, fmt.Errorf(`%s: "agent" is fake, which needs a "fake_script": put both in an entry of "agents"`, p.path)
		default:
			return Setup{}, fmt.Errorf(`%s: "agent" must be claude, or an agent that %s defines, got %q`, p.path, configFile, p.agent)
		}
		agents, roles = map[string]Agent{a.Name: a}, map[string]string{"build": a.Name}
	}
	add(p.path, p.agents, p.roles)

	defined := strings.Join(sortedKeys(agents), ", ")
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
		path, err := PersonalPath()
		if err != nil {
			path = "your personal config"
		}
		return Setup{}, fmt.Errorf(`no agent is set: add "agent" to %s, or to %s`, configFile, path)
	}
	build, ok := agents[roles["build"]]
	if !ok {
		if len(agents) > 1 {
			return Setup{}, fmt.Errorf(`there is more than one agent (%s): say in "roles" which one is "build"`, defined)
		}
		build = agents[defined]
	}
	role := func(name string) Agent {
		if a, ok := agents[roles[name]]; ok {
			return a
		}
		return build
	}
	return Setup{Plan: role("plan"), Build: build, Review: role("review"), Takeover: role("takeover")}, nil
}

// Hash is the sha256 of every role's agent. Which file defined it is left out.
func (s Setup) Hash() (string, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
