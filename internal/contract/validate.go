package contract

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
)

var validName = regexp.MustCompile(`^[a-z0-9-]+$`).MatchString

// Covers reports whether path is matched: a pattern ending in / covers everything
// under it, any other pattern matches that one file.
func Covers(patterns []string, path string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		return p == path || strings.HasSuffix(p, "/") && strings.HasPrefix(path, p)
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
	switch c.Agent {
	case "claude":
	case "fake":
		if len(c.FakeScript) == 0 {
			errs = append(errs, errors.New(`agent "fake" needs a non-empty "fake_script"`))
		}
	default:
		errs = append(errs, fmt.Errorf(`"agent" must be claude or fake, got %q`, c.Agent))
	}
	return append(errs, validatePaths("protected", c.Protected)...)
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
		if path.IsAbs(p) || bare != path.Clean(bare) || bare == "." || bare == ".." || strings.HasPrefix(bare, "../") {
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
