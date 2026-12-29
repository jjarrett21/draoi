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
	validName = regexp.MustCompile(`^[a-z0-9-]+$`).MatchString
	validEnv  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString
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

// ProofFiles returns the goal's and tasks' proof files, sorted and unique.
func (g Goal) ProofFiles() []string {
	files := slices.Clone(g.Proof)
	for _, t := range g.Tasks {
		files = append(files, t.Proof...)
	}
	slices.Sort(files)
	return slices.Compact(files)
}

func validateConfig(c Config) []error {
	var errs []error
	if c.Agent == "fake" && len(c.FakeScript) == 0 {
		errs = append(errs, errors.New(`agent "fake" needs a non-empty "fake_script"`))
	}
	errs = append(errs, validateEnv(c.Env)...)
	errs = append(errs, validateTools(c.AllowedTools)...)
	return append(errs, validatePaths("protected", c.Protected)...)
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
	return append(errs, validatePaths("proof", g.Proof)...)
}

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
	if len(t.DependsOn) > 0 {
		errs = append(errs, errors.New(`"depends_on" is not supported yet`))
	}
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
			if slices.Contains(t.Owns, p) {
				errs = append(errs, fmt.Errorf("task %q cannot own its proof file %q", t.ID, p))
			}
		}
	}
	return errors.Join(errs...)
}

// validateOnDisk rejects owns, reads and protected paths that would not match what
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
	for _, t := range g.Tasks {
		check("owns", t.Owns)
		check("reads", t.Reads)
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
