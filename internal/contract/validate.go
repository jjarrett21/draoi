package contract

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/jjarrett21/draoi/internal/safefile"
)

var (
	validName        = regexp.MustCompile(`^[a-z0-9-]+$`).MatchString
	validRequirement = regexp.MustCompile(`^R[1-9][0-9]*$`).MatchString
	validEnv         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString
)

// ValidName reports whether s may name a goal or task, and so be used in a path.
func ValidName(s string) bool { return validName(s) }

// Covers reports whether path is matched: a pattern ending in / covers everything
// under it, and the folder's own name (a submodule pointer, or a file that
// replaced the folder); any other pattern matches that one file.
func Covers(patterns []string, path string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		return p == path || strings.HasSuffix(p, "/") && (strings.HasPrefix(path, p) || p == path+"/")
	})
}

// RiskyPaths returns the risky paths that t owns, all or in part.
func (c Config) RiskyPaths(t Task) []string {
	var owned []string
	for _, p := range c.Risky {
		if Covers(t.Owns, p) || slices.ContainsFunc(t.Owns, func(o string) bool { return Covers([]string{p}, o) }) {
			owned = append(owned, p)
		}
	}
	return owned
}

// IsRisky reports whether t owns a risky path.
func (c Config) IsRisky(t Task) bool { return len(c.RiskyPaths(t)) > 0 }

// ProofFiles returns the goal's and tasks' proof files, sorted and unique.
func (g Goal) ProofFiles() []string {
	files := slices.Clone(g.Proof)
	for _, t := range g.Tasks {
		files = append(files, t.Proof...)
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// Large reports whether g has more than one task.
func (g Goal) Large() bool { return len(g.Tasks) > 1 }

// View is a copy of g in which only tasks have proof, and g itself only if final: what a
// commit holds that has the work of no other task yet. All tasks stay in it.
func (g Goal) View(tasks []string, final bool) Goal {
	g = g.clone()
	if !final {
		g.Proof = nil
	}
	for i := range g.Tasks {
		if !slices.Contains(tasks, g.Tasks[i].ID) {
			g.Tasks[i].Proof = nil
		}
	}
	return g
}

// clone shares no memory with g.
func (g Goal) clone() Goal {
	g.Proof, g.Requirements, g.Tasks = slices.Clone(g.Proof), slices.Clone(g.Requirements), slices.Clone(g.Tasks)
	for i := range g.Tasks {
		t := &g.Tasks[i]
		for _, list := range []*[]string{&t.Proof, &t.Owns, &t.Reads, &t.DependsOn, &t.Covers, &t.Artifacts, &t.Uses} {
			*list = slices.Clone(*list)
		}
	}
	return g
}

// Before reports whether task b depends on task a, directly or not.
func (g Goal) Before(a, b string) bool {
	seen := map[string]bool{} // a goal that is still to be validated can have a circle
	var waits func(id string) bool
	waits = func(id string) bool {
		seen[id] = true
		i := slices.IndexFunc(g.Tasks, func(t Task) bool { return t.ID == id })
		return i >= 0 && slices.ContainsFunc(g.Tasks[i].DependsOn, func(d string) bool { return d == a || !seen[d] && waits(d) })
	}
	return waits(b)
}

// Order returns a copy of the tasks, each after those it depends on, and by name where
// that leaves a choice.
func (g Goal) Order() []Task {
	left := g.clone().Tasks
	slices.SortFunc(left, func(a, b Task) int { return strings.Compare(a.ID, b.ID) })
	var order []Task
	for len(left) > 0 {
		i := slices.IndexFunc(left, func(t Task) bool {
			return !slices.ContainsFunc(left, func(o Task) bool { return slices.Contains(t.DependsOn, o.ID) })
		})
		i = max(i, 0) // a circle, which LoadGoal refuses
		order = append(order, left[i])
		left = slices.Delete(left, i, i+1)
	}
	return order
}

// multiFold holds the case foldings to several ASCII letters, which the
// strings package leaves alone and APFS does not.
var multiFold = strings.NewReplacer(
	"\u00df", "ss", // sharp s; its capital lowers to it
	"\ufb00", "ff", "\ufb01", "fi", "\ufb02", "fl", "\ufb03", "ffi", "\ufb04", "ffl",
	"\ufb05", "st", "\ufb06", "st",
)

// Fold returns paths in a form that is the same for every letter case.
func Fold(paths ...string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		p = strings.ToLower(strings.ToUpper(p)) // upper first folds letters such as the long s
		out[i] = multiFold.Replace(p)
	}
	return out
}

func validateConfig(c Config) []error {
	var errs []error
	if c.Agent == "fake" && len(c.FakeScript) == 0 {
		errs = append(errs, errors.New(`agent "fake" needs a non-empty "fake_script"`))
	}
	errs = append(errs, validateEnv(c.Env)...)
	errs = append(errs, validateTools(c.AllowedTools)...)
	errs = append(errs, validatePaths("protected", c.Protected)...)
	return append(errs, validatePaths("risky", c.Risky)...)
}

func validateEnv(names []string) []error {
	var errs []error
	for i, name := range names {
		// The entry is not printed: "NAME=value" would put a secret in the output.
		if !validEnv(name) {
			errs = append(errs, fmt.Errorf(`"env" entry %d is not a variable name`, i+1))
		}
	}
	return errs
}

func validateTools(tools []string) []error {
	var errs []error
	for i, tool := range tools {
		errs = append(errs, validateArgument(fmt.Sprintf(`"allowed_tools" entry %d`, i+1), tool)...)
	}
	return errs
}

// validateArgument rejects a value that the agent's command line would take for a
// flag, which could skip its permissions.
func validateArgument(what, value string) []error {
	if value = strings.TrimSpace(value); value == "" || value[0] == '-' {
		return []error{fmt.Errorf("%s must not be empty or start with -, got %q", what, value)}
	}
	return nil
}

func validateGoal(g Goal) []error {
	var errs []error
	if g.Check == "" {
		errs = append(errs, errors.New(`missing "check"`))
	}
	for _, limit := range []struct {
		key string
		ok  bool
	}{
		{"attempts", g.Attempts > 0},
		{"attempt_minutes", g.AttemptTimeout > 0},
		{"check_minutes", g.CheckTimeout > 0},
		{"goal_minutes", g.GoalTimeout > 0},
	} {
		if !limit.ok {
			errs = append(errs, fmt.Errorf("%q must be positive", limit.key))
		}
	}
	// Written so that NaN fails too.
	if !(g.BudgetUSD >= 0 && g.BudgetUSD <= math.MaxFloat64) {
		errs = append(errs, errors.New(`"budget_usd" must be 0 or a positive number`))
	}
	if g.Parallel < 1 || g.Parallel > 10 {
		errs = append(errs, errors.New(`"parallel" must be from 1 to 10`))
	}
	seen := map[string]bool{}
	for _, q := range g.Requirements {
		if !validRequirement(q.ID) || q.Text == "" {
			errs = append(errs, fmt.Errorf(`"requirements" item %q must look like "R1: what has to be true"`, q.ID+": "+q.Text))
		} else if seen[q.ID] {
			errs = append(errs, fmt.Errorf("requirement %q appears more than once", q.ID))
		}
		seen[q.ID] = true
	}
	return append(errs, validatePaths("proof", g.Proof)...)
}

const (
	MaxTasks     = 20 // of a goal
	maxArtifacts = 20
	maxUses      = 5
)

func validateTask(t Task) []error {
	var errs []error
	if t.Check == "" {
		errs = append(errs, errors.New(`missing "check"`))
	}
	if len(t.Owns) == 0 {
		errs = append(errs, errors.New(`missing "owns"`))
	}
	if len(t.Proof) == 0 && t.NoProofReason == "" {
		errs = append(errs, errors.New(`no "proof": list proof files or give "no_proof_reason"`))
	}
	switch t.Baseline {
	case "fail":
		if t.ExpectFailure == "" {
			errs = append(errs, errors.New(`missing "expect_failure" (required unless baseline: pass)`))
		}
	case "pass":
	default:
		errs = append(errs, fmt.Errorf(`"baseline" must be fail or pass, got %q`, t.Baseline))
	}
	if t.Body == "" {
		errs = append(errs, errors.New("no instructions below the frontmatter"))
	}
	if len(t.Uses) > maxUses {
		errs = append(errs, fmt.Errorf(`"uses" lists %d names, at most %d are allowed`, len(t.Uses), maxUses))
	}
	for _, name := range t.Uses {
		if !validName(name) {
			errs = append(errs, fmt.Errorf(`"uses" item %q: use only a-z, 0-9 and -`, name))
		}
	}
	if len(t.Artifacts) > maxArtifacts {
		errs = append(errs, fmt.Errorf(`"artifacts" lists %d files, at most %d are kept`, len(t.Artifacts), maxArtifacts))
	}
	for _, p := range t.Artifacts {
		if strings.HasSuffix(p, "/") {
			errs = append(errs, fmt.Errorf(`"artifacts" path %q must be a file, not a folder`, p))
		}
	}
	errs = append(errs, validatePaths("artifacts", t.Artifacts)...)
	errs = append(errs, validatePaths("proof", t.Proof)...)
	errs = append(errs, validatePaths("owns", t.Owns)...)
	return append(errs, validatePaths("reads", t.Reads)...)
}

// validatePaths also insists on the clean form, because Covers compares text:
// "./x/" would silently cover nothing.
func validatePaths(key string, paths []string) []error {
	var errs []error
	for _, p := range paths {
		bare := strings.TrimSuffix(p, "/")
		if strings.ContainsAny(p, "*?") {
			errs = append(errs, fmt.Errorf("%q path %q: globs are not supported", key, p))
		} else if p != strings.TrimSpace(p) || strings.HasPrefix(p, `"`) || strings.HasPrefix(p, "'") || path.IsAbs(p) || bare != path.Clean(bare) || bare == "." || bare == ".." || strings.HasPrefix(bare, "../") {
			errs = append(errs, fmt.Errorf("%q path %q must be a plain relative path inside the repo", key, p))
		}
	}
	return errs
}

func validateNames(g Goal) []error {
	var errs []error
	if len(g.Tasks) == 0 {
		errs = append(errs, errors.New("no tasks"))
	}
	if len(g.Tasks) > MaxTasks {
		errs = append(errs, fmt.Errorf("%d tasks, at most %d are allowed", len(g.Tasks), MaxTasks))
	}
	if g.Large() && slices.ContainsFunc(g.Tasks, func(t Task) bool { return t.ID == "final" }) {
		errs = append(errs, errors.New(`"final" cannot be the name of one of several tasks: findings about the whole goal have it`))
	}
	return errs
}

// validateOrder requires that "depends_on" names other tasks of g and that no tasks wait
// for each other.
func validateOrder(g Goal) error {
	var errs, circles []error
	needs := map[string][]string{} // without what is reported here, and each once
	for _, t := range g.Tasks {
		needs[t.ID] = nil
	}
	for _, t := range g.Tasks {
		for i, d := range t.DependsOn {
			_, known := needs[d]
			switch {
			case slices.Contains(t.DependsOn[:i], d):
			case d == t.ID:
				errs = append(errs, fmt.Errorf("task %q depends on itself", t.ID))
			case !known:
				errs = append(errs, fmt.Errorf("task %q depends on %q, which is not a task of this goal", t.ID, d))
			default:
				needs[t.ID] = append(needs[t.ID], d)
			}
		}
	}
	done := map[string]bool{}
	var visit func(chain []string)
	visit = func(chain []string) { // each task of chain waits for the next one
		last := chain[len(chain)-1]
		for _, d := range needs[last] {
			if i := slices.Index(chain, d); i >= 0 {
				var waits []string
				for j, id := range chain[i:] {
					next := d
					if i+j+1 < len(chain) {
						next = chain[i+j+1]
					}
					waits = append(waits, id+" waits for "+next)
				}
				circles = append(circles, errors.New("tasks wait for each other in a circle: "+strings.Join(waits, ", ")))
			} else if !done[d] {
				visit(append(chain, d))
			}
		}
		done[last] = true
	}
	for _, t := range g.Tasks {
		if !done[t.ID] {
			visit([]string{t.ID})
		}
	}
	return errors.Join(append(errs, circles...)...)
}

// validateOverlap lets two tasks own the same path only if one comes before the other.
func validateOverlap(g Goal) error {
	var errs []error
	for i, a := range g.Tasks {
		for _, b := range g.Tasks[i+1:] {
			if g.Before(a.ID, b.ID) || g.Before(b.ID, a.ID) {
				continue
			}
			var both []string
			lowA, lowB := Fold(a.Owns...), Fold(b.Owns...)
			for j, p := range lowA {
				for k, q := range lowB {
					path := b.Owns[k]
					if !Covers([]string{p}, q) {
						if path = a.Owns[j]; !Covers([]string{q}, p) {
							continue
						}
					}
					if !slices.Contains(both, path) {
						both = append(both, path)
					}
				}
			}
			if len(both) > 0 {
				errs = append(errs, fmt.Errorf("tasks %q and %q could run at the same time, and both own %q: let one depend on the other, or share the paths out", a.ID, b.ID, both))
			}
		}
	}
	return errors.Join(errs...)
}

// validateCovers requires the tasks to cover the goal's requirements, and nothing else.
func validateCovers(g Goal) error {
	var errs []error
	for _, t := range g.Tasks {
		if len(t.Covers) > 0 && len(g.Requirements) == 0 {
			errs = append(errs, fmt.Errorf(`task %q has "covers", but GOAL.md has no "requirements"`, t.ID))
			continue
		}
		for _, id := range t.Covers {
			if !slices.ContainsFunc(g.Requirements, func(q Requirement) bool { return q.ID == id }) {
				errs = append(errs, fmt.Errorf("task %q covers %q, which is not a requirement in GOAL.md", t.ID, id))
			}
		}
	}
	for _, q := range g.Requirements {
		if !slices.ContainsFunc(g.Tasks, func(t Task) bool { return slices.Contains(t.Covers, q.ID) }) {
			errs = append(errs, fmt.Errorf("no task covers requirement %q", q.ID))
		}
	}
	return errors.Join(errs...)
}

func validateRisky(c Config, g Goal) error {
	var errs []error
	for _, t := range g.Tasks {
		if c.IsRisky(t) && (len(t.Proof) == 0 || t.NoProofReason != "") {
			errs = append(errs, fmt.Errorf(`task %q owns risky paths (%q), so it needs "proof" files: "no_proof_reason" is not enough`, t.ID, c.RiskyPaths(t)))
		}
	}
	return errors.Join(errs...)
}

// validateProof checks the proof files on disk and that no task owns one.
func validateProof(root string, g Goal) error {
	var errs []error
	for _, p := range g.ProofFiles() {
		if len(validatePaths("proof", []string{p})) > 0 {
			continue // already reported; do not look outside the repo
		}
		if strings.HasSuffix(p, "/") {
			errs = append(errs, fmt.Errorf("proof file %q is not a regular file", p))
		} else if exact, _, err := lookup(root, p); err != nil {
			errs = append(errs, fmt.Errorf("proof file: %w", err))
		} else if !exact {
			errs = append(errs, fmt.Errorf("proof file %q does not exist", p))
		} else if _, err := readRegular(root, p); errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("proof file %q does not exist", p))
		} else if err != nil {
			errs = append(errs, fmt.Errorf("proof file: %w", err))
		}
		for _, t := range g.Tasks {
			// The letter case counts for one task, so that no approval of old is refused.
			// The scope gate ignores it for all.
			if !slices.Contains(t.Owns, p) && !(g.Large() && slices.Contains(Fold(t.Owns...), Fold(p)[0])) {
				continue
			}
			i := slices.IndexFunc(g.Tasks, func(o Task) bool { return slices.Contains(o.Proof, p) })
			if slices.Contains(t.Proof, p) || slices.Contains(g.Proof, p) {
				errs = append(errs, fmt.Errorf("task %q cannot own its proof file %q", t.ID, p))
			} else {
				errs = append(errs, fmt.Errorf("task %q cannot own %q, a proof file of task %q", t.ID, p, g.Tasks[i].ID))
			}
		}
	}
	return errors.Join(errs...)
}

// CheckPaths checks the paths that c names against what is under root, as Load does.
func (c Config) CheckPaths(root string) error { return validateOnDisk(root, c, Goal{}) }

// validateOnDisk rejects owns, reads, protected and risky paths that would not match what
// git reports: a different case, or a trailing / that disagrees with what is there.
// Missing paths are fine.
func validateOnDisk(root string, c Config, g Goal) error {
	var errs []error
	check := func(key string, paths []string) {
		for _, p := range paths {
			if len(validatePaths(key, []string{p})) > 0 {
				continue
			}
			exact, otherCase, err := lookup(root, p)
			if otherCase {
				errs = append(errs, fmt.Errorf("%q path %q exists on disk with a different case", key, p))
			}
			var info fs.FileInfo
			if exact {
				info, err = os.Lstat(filepath.Join(root, p))
			}
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("%q: %w", key, err))
			case info == nil:
			case info.IsDir() && !strings.HasSuffix(p, "/"):
				errs = append(errs, fmt.Errorf("%q path %q is a folder: end with /", key, p))
			case !info.IsDir() && strings.HasSuffix(p, "/"):
				errs = append(errs, fmt.Errorf("%q path %q is not a folder: drop the /", key, p))
			}
		}
	}
	check("protected", c.Protected)
	check("risky", c.Risky)
	for _, t := range g.Tasks {
		n := len(errs)
		check("owns", t.Owns)
		check("reads", t.Reads)
		if g.Large() { // several can have the same path
			for i, err := range errs[n:] {
				errs[n+i] = fmt.Errorf("%s: %w", taskFile(g.ID, t.ID), err)
			}
		}
	}
	return errors.Join(errs...)
}

// lookup compares rel with directory entry names, so that case-sensitive and
// case-insensitive disks give the same answer. exact: every name matches byte for
// byte. otherCase: a name is there, but only under a different case.
func lookup(root, rel string) (exact, otherCase bool, err error) {
	dir := root
	for _, name := range strings.Split(strings.TrimSuffix(rel, "/"), "/") {
		entries, err := safefile.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, false, nil
		}
		if err != nil {
			return false, false, err
		}
		if !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == name }) {
			return false, slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return strings.EqualFold(e.Name(), name) }), nil
		}
		dir = filepath.Join(dir, name)
	}
	return true, false, nil
}
