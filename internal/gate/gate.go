// Package gate decides whether work may pass: setup, scope, check and baseline.
package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// ErrEnvironment means the check could not be run fairly: neither the agent's
// failure nor proof.
var ErrEnvironment = errors.New("environment problem")

const maxNamed = 10

// Setup runs cfg.Setup in dir, a clean worktree, and requires it to leave the
// worktree clean. If ctx is cancelled it returns ctx's error; a ctx deadline is
// a setup timeout, so it is also ErrEnvironment.
func Setup(ctx context.Context, r gitx.Repo, cfg contract.Config, dir string, log *os.File, onStart func(pid int)) error {
	if cfg.Setup == "" {
		return nil
	}
	// What is here now is tracked or ignored, so a dirty path that is not here was made by setup.
	before := paths(dir)
	code, err := proc.Run(ctx, proc.Cmd{Dir: dir, Argv: proc.Shell(cfg.Setup), Env: proc.Env(cfg.Env), Out: log, OnStart: onStart})
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		if errors.Is(err, proc.ErrSurvivors) {
			return err // carries both
		}
		return ctx.Err()
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: setup %q timed out: %w", ErrEnvironment, cfg.Setup, err)
	case err != nil:
		return fmt.Errorf("%w: setup %q: %w", ErrEnvironment, cfg.Setup, err)
	case code != 0:
		return fmt.Errorf("%w: setup %q failed with exit code %d", ErrEnvironment, cfg.Setup, code)
	}

	dirty, err := r.Dirty(dir)
	if err != nil {
		return fmt.Errorf("%w: after setup: %w", ErrEnvironment, err)
	}
	if len(dirty) == 0 {
		return nil
	}
	var modified, untracked []string
	for i, p := range dirty {
		if i == maxNamed {
			break
		}
		if before[strings.TrimSuffix(p, "/")] {
			modified = append(modified, p)
		} else {
			untracked = append(untracked, p)
		}
	}
	msg := fmt.Sprintf("setup left %d changed files", len(dirty))
	if len(dirty) > maxNamed {
		msg += fmt.Sprintf(", the first %d shown", maxNamed)
	}
	if len(modified) > 0 {
		msg += "; setup modified tracked files: " + strings.Join(modified, ", ")
	}
	if len(untracked) > 0 {
		msg += "; setup created untracked files (add them to .gitignore): " + strings.Join(untracked, ", ")
	}
	return fmt.Errorf("%w: %s", ErrEnvironment, msg)
}

// paths lists what is under dir, slash-separated. A read error only makes
// Setup's message call a modified file untracked, so it is ignored.
func paths(dir string) map[string]bool {
	found := map[string]bool{}
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if rel, e := filepath.Rel(dir, path); e == nil {
			found[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	return found
}

// Scope rejects changes a task may not make, naming every one.
func Scope(changed []string, g contract.Goal, t contract.Task, cfg contract.Config) error {
	// The deny rules ignore case: on macOS an added Login_test.go overwrites
	// login_test.go at checkout.
	// shortcut: Unicode normalization is not folded; do that if proof or
	// protected paths ever use non-ASCII names.
	draoi := []string{".draoi/"}
	proofs := fold(append(g.ProofFiles(), t.Proof...)...)
	protected := fold(cfg.Protected...)

	rules := []string{"under .draoi/", "proof files", "protected paths", "outside owns"}
	found := make([][]string, len(rules))
	for _, file := range changed {
		low := fold(file)[0]
		owned := contract.Covers(t.Owns, file)
		var i int
		switch {
		case contract.Covers(draoi, low):
			i = 0
		case contract.Covers(proofs, low):
			i = 1
		case contract.Covers(protected, low) && !owned:
			i = 2
		case !owned:
			i = 3
		default:
			continue
		}
		found[i] = append(found[i], file)
	}

	var bad []string
	for i, files := range found {
		if len(files) > 0 {
			bad = append(bad, rules[i]+": "+strings.Join(files, ", "))
		}
	}
	if bad == nil {
		return nil
	}
	return fmt.Errorf("changes out of scope:\n%s", strings.Join(bad, "\n"))
}

func fold(paths ...string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = strings.ToLower(strings.ToUpper(p)) // upper first folds letters such as the long s
	}
	return out
}

// CheckSpec is one run of a check.
type CheckSpec struct {
	Kind, Command, Commit string
	Timeout               time.Duration // for setup and for the command, separately
	Log                   *os.File      // the command's output; setup's only if setup fails
	OnStart               func(pid int)
}

// Check runs s.Command on a fresh worktree of s.Commit. A failing command is
// evidence, not an error. With an error the evidence is empty.
func Check(ctx context.Context, r gitx.Repo, g contract.Goal, cfg contract.Config, s CheckSpec) (ev store.Evidence, err error) {
	if err := ctx.Err(); err != nil {
		return store.Evidence{}, err
	}
	broken := func(what string, err error) (store.Evidence, error) {
		if cerr := ctx.Err(); cerr != nil {
			return store.Evidence{}, cerr // an interrupt also reaches git
		}
		return store.Evidence{}, fmt.Errorf("%w: %s: %w", ErrEnvironment, what, err)
	}
	commit, err := r.Resolve(s.Commit)
	if err != nil {
		return broken("commit to check", err)
	}
	dir, remove, err := r.AddWorktree(commit)
	if err != nil {
		return broken("add the check worktree", err)
	}
	defer func() {
		rerr := remove()
		if rerr == nil {
			return
		}
		ev = store.Evidence{}
		if cerr := ctx.Err(); cerr != nil {
			if err == nil {
				err = cerr
			}
			err = errors.Join(err, rerr)
		} else {
			err = errors.Join(err, fmt.Errorf("%w: remove the check worktree: %w", ErrEnvironment, rerr))
		}
	}()

	// Before setup, which could change the files.
	hash, err := contract.Hash(dir, g)
	if err != nil {
		return broken("read the contract at "+commit, err)
	}
	if err := checkSetup(ctx, r, cfg, dir, s); err != nil {
		return store.Evidence{}, err
	}

	cmdCtx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	ev = store.Evidence{Command: s.Command, Commit: commit, ContractHash: hash, Kind: s.Kind, Start: time.Now().UTC()}
	ev.ExitCode, err = proc.Run(cmdCtx, proc.Cmd{Dir: dir, Argv: proc.Shell(s.Command), Env: proc.Env(cfg.Env), Out: s.Log, OnStart: s.OnStart})
	ev.End = time.Now().UTC()
	switch {
	case ctx.Err() != nil:
		if errors.Is(err, proc.ErrSurvivors) {
			return store.Evidence{}, err // carries both
		}
		return store.Evidence{}, ctx.Err()
	case errors.Is(err, proc.ErrSurvivors):
		return broken("check "+s.Command, err)
	case errors.Is(err, context.DeadlineExceeded):
		ev.TimedOut = true
	case err != nil:
		return broken("check "+s.Command, err)
	}
	return ev, nil
}

// checkSetup runs Setup under its own time limit, keeping its output out of
// s.Log unless it fails: Baseline searches that log.
func checkSetup(ctx context.Context, r gitx.Repo, cfg contract.Config, dir string, s CheckSpec) error {
	out, err := os.CreateTemp("", "draoi-setup-*")
	if err != nil {
		return fmt.Errorf("%w: setup log: %w", ErrEnvironment, err)
	}
	defer os.Remove(out.Name())
	defer out.Close()

	setupCtx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	err = Setup(setupCtx, r, cfg, dir, out, s.OnStart)
	if ctx.Err() != nil {
		if errors.Is(err, proc.ErrSurvivors) {
			return errors.Join(ctx.Err(), proc.ErrSurvivors)
		}
		return ctx.Err()
	}
	if err != nil && s.Log != nil {
		_, cerr := out.Seek(0, io.SeekStart)
		if cerr == nil {
			_, cerr = io.Copy(s.Log, out)
		}
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("copy the setup output: %w", cerr))
		}
	}
	return err
}

// Baseline reports whether the check behaved as the task expects before any work.
func Baseline(ev store.Evidence, output string, t contract.Task) error {
	want := fmt.Sprintf("to fail with %q in its output", t.ExpectFailure)
	if t.Baseline == "pass" {
		want = "to pass (baseline: pass)"
	}
	var got string
	switch {
	case ev.TimedOut:
		got = "timed out"
	case t.Baseline == "pass" && ev.ExitCode != 0:
		got = fmt.Sprintf("failed with exit code %d", ev.ExitCode)
	case t.Baseline == "pass":
		return nil
	case ev.ExitCode == 0:
		got = "already passes before any work"
	case !strings.Contains(output, t.ExpectFailure):
		got = fmt.Sprintf("fails for a different reason (exit code %d)", ev.ExitCode)
	default:
		return nil
	}
	return fmt.Errorf("baseline: expected %q %s, but it %s", ev.Command, want, got)
}
