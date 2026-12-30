// Package contract reads, checks and hashes the files under .draoi/ that a user approves.
package contract

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jjarrett21/draoi/internal/safefile"
)

type Task struct {
	ID, Check, ExpectFailure, Baseline, NoProofReason, Body string
	Proof, Owns, Reads, DependsOn                           []string
	Covers                                                  []string // ids of the goal's requirements
	Artifacts                                               []string // files the check leaves for the person to look at
	Uses                                                    []string // names of skills
}

// Requirement is one thing that must be true when the goal is done.
type Requirement struct{ ID, Text string }

type Goal struct {
	ID, Check, Body string
	Proof           []string
	Attempts        int
	AttemptTimeout  time.Duration
	CheckTimeout    time.Duration
	GoalTimeout     time.Duration
	BudgetUSD       float64
	ReviewOff       bool
	Parallel        int // how many tasks may run at the same time
	Requirements    []Requirement
	Tasks           []Task
}

type Config struct {
	Agent        string   `json:"agent"`
	Model        string   `json:"model,omitempty"`
	Setup        string   `json:"setup"`
	Check        string   `json:"check,omitempty"` // of a goal that has none
	AllowedTools []string `json:"allowed_tools"`
	Env          []string `json:"env"`
	Protected    []string `json:"protected"`
	Risky        []string `json:"risky"`
	FakeScript   []string `json:"fake_script"`

	// Named agents, and which has each role: see parseAgents.
	Agents map[string]Agent  `json:"-"`
	Roles  map[string]string `json:"-"`
}

const (
	configFile = ".draoi/config.json"
	dogmaFile  = ".draoi/DOGMA.md"
)

func goalFile(goal string) string { return path.Join(".draoi/goals", goal, "GOAL.md") }

func taskFile(goal, task string) string {
	return path.Join(".draoi/goals", goal, "tasks", task, "TASK.md")
}

// Load parses and validates one goal. root holds .draoi/. The error joins every problem found.
func Load(root, goalID string) (Goal, Config, error) {
	cfg, err := LoadConfig(root)
	g, gerr := LoadGoal(root, goalID, cfg)
	if err := errors.Join(err, gerr); err != nil {
		return Goal{}, Config{}, err
	}
	return g, cfg, nil
}

// LoadGoal is Load for a root whose own config does not count: cfg does.
func LoadGoal(root, goalID string, cfg Config) (Goal, error) {
	// Checked before goalID is used in a path.
	if !validName(goalID) {
		return Goal{}, fmt.Errorf("goal name %q: use only a-z, 0-9 and -", goalID)
	}
	if err := WasCutShort(root, goalID); err != nil {
		return Goal{}, err
	}
	var errs []error
	g, err := loadGoal(root, goalID, cfg.Check)
	errs = append(errs, err)

	dir := path.Join(".draoi/goals", goalID, "tasks")
	entries, err := safefile.ReadDir(filepath.Join(root, dir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	broken := false
	for _, e := range entries {
		id := e.Name()
		if strings.HasPrefix(id, ".") {
			continue
		}
		if !validName(id) {
			errs = append(errs, fmt.Errorf("%s: task name %q: use only a-z, 0-9 and -", dir, id))
			continue
		}
		t, err := LoadTask(root, goalID, id)
		errs = append(errs, err)
		broken = broken || err != nil
		g.Tasks = append(g.Tasks, t)
	}
	errs = append(errs, inFile(dir, validateNames(g)), validateOrder(g))
	// Not for a file that may say which task comes first where that was not understood, nor
	// for more tasks than allowed: it takes the cube of their number.
	if !broken && len(g.Tasks) <= MaxTasks {
		errs = append(errs, validateOverlap(g))
	}
	errs = append(errs, validateCovers(g), validateRisky(cfg, g), validateProof(root, g), validateOnDisk(root, cfg, g))

	if err := errors.Join(errs...); err != nil {
		return Goal{}, err
	}
	return g, nil
}

// CutShort is a file among the tasks of a goal while a plan puts more of them there. A line of
// it is a path that the plan adds.
const CutShort = "PLAN-WAS-CUT-SHORT"

// WasCutShort returns an error that says what to do if the goal has the file CutShort.
func WasCutShort(root, goalID string) error {
	marker := path.Join(".draoi/goals", goalID, "tasks", CutShort)
	if _, err := os.Lstat(filepath.Join(root, marker)); err != nil {
		return nil // whatever else is wrong shows when the tasks are read
	}
	what := "the new task folders and the new tests"
	b, err := readRegular(root, marker)
	// An agent can write the file too.
	if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); err == nil && len(b) < 64<<10 && lines[0] != "" && len(validatePaths("", lines)) == 0 {
		for i, line := range lines {
			lines[i] = strconv.Quote(line)
		}
		what = strings.Join(lines, ", ")
	}
	return fmt.Errorf("a plan for goal %s was cut short while it put its files here. Look at what it added and delete it: %s. If GOAL.md has new requirements that only those tasks cover, take them out too. Then delete %q and plan again", goalID, what, marker)
}

// ListedProof is the proof that the files of a goal and of tasks list, whether or not it is
// under root.
func ListedProof(root, goalID string, tasks []string) ([]string, error) {
	g, err := loadGoal(root, goalID, "true") // the default is in the config, and does not matter
	errs := []error{err}
	for _, id := range tasks {
		t, err := LoadTask(root, goalID, id)
		errs = append(errs, err)
		g.Tasks = append(g.Tasks, t)
	}
	return g.ProofFiles(), errors.Join(errs...)
}

// LoadConfig parses and validates the repo's config. root holds .draoi/.
func LoadConfig(root string) (Config, error) {
	var c Config
	b, err := readRegular(root, configFile)
	if err != nil {
		return c, err
	}
	// encoding/json matches keys case-insensitively, so check the exact names first.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return c, fmt.Errorf("%s: %w", configFile, wrongType(err, notAnObject))
	}
	var errs []error
	for _, k := range sortedKeys(raw) {
		switch k {
		case "agent", "agents", "roles", "model", "setup", "check", "allowed_tools", "env", "protected", "risky", "fake_script":
		default:
			errs = append(errs, fmt.Errorf("unknown key %q", k))
		}
	}
	if err := json.Unmarshal(b, &c); err != nil {
		errs = append(errs, wrongType(err, notAnObject))
	} else {
		if _, ok := raw["model"]; ok {
			errs = append(errs, validateArgument(`"model"`, c.Model)...)
		}
		if _, ok := raw["check"]; ok && strings.TrimSpace(c.Check) == "" {
			errs = append(errs, errors.New(`"check" must not be empty`))
		}
		if _, ok := raw["agent"]; !ok {
			for _, key := range []string{"model", "allowed_tools", "fake_script"} {
				if _, ok := raw[key]; ok {
					errs = append(errs, fmt.Errorf(`%q needs "agent" beside it, or belongs in an entry of "agents"`, key))
				}
			}
		} else if !slices.Contains(kinds, c.Agent) {
			errs = append(errs, fmt.Errorf(`"agent" must be %s, got %q`, kindNames, c.Agent))
		} else if _, ok := raw["allowed_tools"]; ok && c.Agent == "codex" {
			errs = append(errs, errors.New(`"allowed_tools" is only for "agent": "claude"`))
		}
		errs = append(errs, validateConfig(c)...)
	}
	var problems []error
	c.Agents, c.Roles, problems = parseAgents(raw)
	errs = append(errs, problems...)
	return c, inFile(configFile, errs)
}

// loadGoal gives a goal without a check of its own defaultCheck.
func loadGoal(root, id, defaultCheck string) (Goal, error) {
	g := Goal{ID: id, Attempts: 3, AttemptTimeout: 30 * time.Minute, CheckTimeout: 10 * time.Minute, GoalTimeout: 180 * time.Minute, Parallel: 3}
	file := goalFile(id)
	f, err := readFrontmatter(root, file)
	if err != nil {
		return g, err
	}
	g.Body = f.body
	g.Check = defaultCheck
	if f.has("check") {
		g.Check = f.scalar("check")
	}
	for _, item := range f.list("requirements") {
		id, text, _ := strings.Cut(item, ":")
		g.Requirements = append(g.Requirements, Requirement{strings.TrimSpace(id), strings.TrimSpace(text)})
	}
	g.Proof = f.list("proof")
	if v, ok := f.number("attempts"); ok {
		g.Attempts = v
	}
	if v, ok := f.number("parallel"); ok {
		g.Parallel = v
	}
	for key, d := range map[string]*time.Duration{
		"attempt_minutes": &g.AttemptTimeout,
		"check_minutes":   &g.CheckTimeout,
		"goal_minutes":    &g.GoalTimeout,
	} {
		if v, ok := f.number(key); ok {
			// A huge number would wrap when multiplied, possibly to a positive limit.
			if limit := int(math.MaxInt64 / time.Minute); v > limit || v < -limit {
				f.errorf("%q is out of range", key)
			}
			*d = time.Duration(v) * time.Minute
		}
	}
	if f.has("review") {
		switch v := f.scalar("review"); v {
		case "on":
		case "off":
			g.ReviewOff = true
		default:
			f.errorf(`"review" must be on or off, got %q`, v)
		}
	}
	if f.has("budget_usd") {
		v, err := strconv.ParseFloat(f.scalar("budget_usd"), 64)
		if err != nil {
			f.errorf("%q must be a number", "budget_usd")
		}
		g.BudgetUSD = v
	}
	return g, inFile(file, append(f.finish(), validateGoal(g)...))
}

// LoadTask is LoadGoal for the file of one task, without a look at the rest of the goal.
func LoadTask(root, goal, id string) (Task, error) {
	t := Task{ID: id, Baseline: "fail"}
	file := taskFile(goal, id)
	f, err := readFrontmatter(root, file)
	if err != nil {
		return t, err
	}
	t.Body = f.body
	t.Check = f.scalar("check")
	t.ExpectFailure = f.scalar("expect_failure")
	t.NoProofReason = f.scalar("no_proof_reason")
	if f.has("baseline") {
		t.Baseline = f.scalar("baseline")
	}
	t.Proof = f.list("proof")
	t.Owns = f.list("owns")
	t.Reads = f.list("reads")
	t.DependsOn = f.list("depends_on")
	t.Covers = f.list("covers")
	t.Artifacts = f.list("artifacts")
	t.Uses = f.list("uses")
	return t, inFile(file, append(f.finish(), validateTask(t)...))
}

// sortedKeys keeps error order stable.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func inFile(file string, errs []error) error {
	for i, err := range errs {
		errs[i] = fmt.Errorf("%s: %w", file, err)
	}
	return errors.Join(errs...)
}

type field struct {
	value string
	items []string
}

// frontmatter holds the keys not yet read; finish reports whatever is left as unknown.
type frontmatter struct {
	fields map[string]*field
	body   string
	errs   []error
}

func readFrontmatter(root, file string) (*frontmatter, error) {
	b, err := readRegular(root, file)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(b), "\n")
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t\r") == "---" {
			end = i
			break
		}
	}
	if end < 0 || strings.TrimRight(lines[0], " \t\r") != "---" {
		return nil, fmt.Errorf("%s: frontmatter must start and end with a --- line", file)
	}
	f := &frontmatter{fields: map[string]*field{}, body: strings.TrimSpace(strings.Join(lines[end+1:], "\n"))}
	var last *field // the key that "- item" lines belong to
	for _, line := range lines[1:end] {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if item, ok := strings.CutPrefix(line, "- "); ok && last != nil {
			last.items = append(last.items, strings.TrimSpace(item))
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || strings.HasPrefix(line, "- ") {
			f.errorf("cannot read line %q", line)
			continue
		}
		key = strings.TrimSpace(key)
		if f.fields[key] != nil {
			f.errorf("%q appears more than once", key)
		}
		fd := &field{value: strings.TrimSpace(value)}
		f.fields[key] = fd
		last = nil
		if fd.value == "" {
			last = fd
		}
	}
	return f, nil
}

func (f *frontmatter) errorf(format string, a ...any) {
	f.errs = append(f.errs, fmt.Errorf(format, a...))
}

func (f *frontmatter) has(key string) bool { return f.fields[key] != nil }

func (f *frontmatter) take(key string) field {
	fd := f.fields[key]
	if fd == nil {
		return field{}
	}
	delete(f.fields, key)
	return *fd
}

func (f *frontmatter) scalar(key string) string {
	fd := f.take(key)
	if len(fd.items) > 0 {
		f.errorf("%q takes a single value, not a list", key)
	}
	return fd.value
}

func (f *frontmatter) list(key string) []string {
	fd := f.take(key)
	if fd.value != "" {
		f.errorf("%q must be a list of %q lines", key, "- item")
	}
	return fd.items
}

func (f *frontmatter) number(key string) (int, bool) {
	if !f.has(key) {
		return 0, false
	}
	n, err := strconv.Atoi(f.scalar(key))
	if err != nil {
		f.errorf("%q must be a whole number", key)
		return 0, false
	}
	return n, true
}

func (f *frontmatter) finish() []error {
	for _, key := range sortedKeys(f.fields) {
		f.errorf("unknown key %q", key)
	}
	return f.errs
}

// readRegular reads rel under root, refusing folders, devices and anything reached
// through a symlink: an agent could point one somewhere else after approval.
func readRegular(root, rel string) ([]byte, error) {
	full := filepath.Join(root, rel)
	info, err := os.Lstat(full)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", rel)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	realFull, err := filepath.EvalSymlinks(full)
	if err != nil {
		return nil, err
	}
	if realFull != filepath.Join(realRoot, rel) {
		return nil, fmt.Errorf("%s is reached through a symlink", rel)
	}
	return safefile.ReadFile(full, syscall.O_NOFOLLOW)
}
