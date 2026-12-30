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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// ErrEnvironment means the check could not be run fairly: neither the agent's
// failure nor proof.
var ErrEnvironment = errors.New("environment problem")

// ErrCheckout means a commit's files cannot all be written as it records them.
var ErrCheckout = errors.New("checkout does not match the commit")

const maxNamed = 10

// Setup runs cfg.Setup in dir, a clean worktree, and requires it to leave the
// worktree clean. If ctx is cancelled it returns ctx's error; a ctx deadline is
// a setup timeout, so it is also ErrEnvironment.
func Setup(ctx context.Context, r gitx.Repo, cfg contract.Config, dir string, log *os.File, onStart func(pid int), onEnd func()) error {
	if cfg.Setup == "" {
		return nil
	}
	// What is here now is tracked or ignored, so a dirty path that is not here was made by setup.
	before := paths(dir)
	code, err := proc.Run(ctx, proc.Cmd{Dir: dir, Argv: proc.Shell(cfg.Setup), Env: proc.Env(cfg.Env), Out: log, OnStart: onStart, OnEnd: onEnd})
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
	// An interrupt also reaches git, so the cancel explains whatever git said.
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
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

// Scope rejects changes a task may not make, naming every one. g is the whole goal, never a
// view of it: the proof files of every task are protected.
func Scope(changed []string, g contract.Goal, t contract.Task, cfg contract.Config) error {
	// The deny rules ignore case: on macOS an added Login_test.go overwrites
	// login_test.go at checkout.
	// shortcut: Fold covers every alias spelled with ASCII on one side, not
	// Unicode normalization or other non-ASCII foldings, which can alias a
	// non-ASCII name. Check's ErrCheckout guard catches those.
	draoi := []string{".draoi/"}
	proofs := contract.Fold(append(g.ProofFiles(), t.Proof...)...)
	protected := contract.Fold(cfg.Protected...)

	rules := []string{"under .draoi/", "proof files", "protected paths", "outside owns"}
	found := make([][]string, len(rules))
	for _, file := range changed {
		low := contract.Fold(file)[0]
		owned := contract.Covers(t.Owns, file)
		// A protected path needs an owns entry that is itself protected.
		granted := slices.ContainsFunc(t.Owns, func(o string) bool {
			return contract.Covers([]string{o}, file) && contract.Covers(protected, contract.Fold(o)[0])
		})
		var i int
		switch {
		case contract.Covers(draoi, low):
			i = 0
		case contract.Covers(proofs, low):
			i = 1
		case contract.Covers(protected, low) && !granted:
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
			bad = append(bad, rules[i]+": "+names(files))
		}
	}
	if bad == nil {
		return nil
	}
	return fmt.Errorf("changes out of scope:\n%s", strings.Join(bad, "\n"))
}

// names joins file names, which an agent chooses, so that none can forge part of
// a message.
func names(files []string) string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f
		if !utf8.ValidString(f) || strings.ContainsFunc(f, func(r rune) bool { return !strconv.IsPrint(r) || r == '"' || r == '\'' }) {
			out[i] = strconv.Quote(f)
		}
	}
	return strings.Join(out, ", ")
}

// CheckSpec is one run of a check.
type CheckSpec struct {
	Kind, Command, Commit string
	Timeout               time.Duration // for setup and for the command, separately
	Log                   **os.File     // the command's output; a new file at its path, with setup's, if setup fails
	// Called after setup, before Timeout begins: it can wait for what the command needs.
	// free is called once the command's processes are gone.
	Hold    func(ctx context.Context) (free func(), err error)
	OnStart func(pid int)
	OnEnd   func() // for setup and for the command; see proc.Cmd
	// Called with the worktree once the command has ended, unless ctx stopped it or it
	// left processes behind.
	After func(dir string)
}

// Check runs s.Command on a fresh worktree of s.Commit. A failing command is
// evidence, not an error. With an error the evidence is empty. A commit whose
// files do not check out as recorded is ErrCheckout. The evidence has the hash of view, so
// the commit has to have all of view's files, its proof included: see Goal.View.
func Check(ctx context.Context, r gitx.Repo, view contract.Goal, cfg contract.Config, s CheckSpec) (ev store.Evidence, err error) {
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

	// Two names the disk treats as one leave one of them holding the other's content.
	conflicts, err := r.CheckoutConflicts(dir, commit)
	if cerr := ctx.Err(); cerr != nil {
		return store.Evidence{}, cerr
	}
	if err != nil {
		return broken("inspect the check worktree", err)
	}
	if n := len(conflicts); n > 0 {
		var more string
		if n > maxNamed {
			conflicts, more = conflicts[:maxNamed], fmt.Sprintf(" and %d more", n-maxNamed)
		}
		return store.Evidence{}, fmt.Errorf("%w: commit %s does not check out to the files it records: %s%s", ErrCheckout, commit, names(conflicts), more)
	}

	// Before setup, which could change the files.
	hash, err := contract.Hash(dir, view)
	if err != nil {
		return broken("read the contract at "+commit, err)
	}
	if err := checkSetup(ctx, r, cfg, dir, s); err != nil {
		return store.Evidence{}, err
	}

	free := func() {}
	if s.Hold != nil {
		if free, err = s.Hold(ctx); err != nil {
			return store.Evidence{}, err
		}
	}
	free = sync.OnceFunc(free)
	defer free() // after a panic
	cmdCtx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	ev = store.Evidence{Command: s.Command, Commit: commit, ContractHash: hash, Kind: s.Kind, Start: time.Now().UTC()}
	var log *os.File
	if s.Log != nil {
		log = *s.Log
	}
	ev.ExitCode, err = proc.Run(cmdCtx, proc.Cmd{Dir: dir, Argv: proc.Shell(s.Command), Env: proc.Env(cfg.Env), Out: log, OnStart: s.OnStart, OnEnd: s.OnEnd})
	free()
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
	if s.After != nil {
		s.After(dir)
	}
	return ev, nil
}

// parseLimit is far more than the shell needs to read a script.
const parseLimit = 10 * time.Second

// Parses reports whether the shell that runs checks can read all of command. It runs
// none of it.
func Parses(ctx context.Context, command string) (bool, error) {
	timed, cancel := context.WithTimeout(ctx, parseLimit)
	defer cancel()
	argv := proc.Shell(command)
	code, err := proc.Run(timed, proc.Cmd{Dir: os.TempDir(), Argv: slices.Insert(argv, 1, "-n")})
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, proc.ErrSurvivors):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("%w: read a script: %w", ErrEnvironment, err)
	}
	return code == 0, nil
}

// checkSetup runs Setup under its own time limit, keeping its output out of
// s.Log unless it fails: Baseline searches that log.
func checkSetup(ctx context.Context, r gitx.Repo, cfg contract.Config, dir string, s CheckSpec) error {
	if cfg.Setup == "" {
		return ctx.Err()
	}
	out, err := os.CreateTemp("", "draoi-setup-*")
	if err != nil {
		return fmt.Errorf("%w: setup log: %w", ErrEnvironment, err)
	}
	defer os.Remove(out.Name())
	defer out.Close()

	setupCtx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	err = Setup(setupCtx, r, cfg, dir, out, s.OnStart, s.OnEnd)
	if ctx.Err() != nil {
		if errors.Is(err, proc.ErrSurvivors) {
			return errors.Join(ctx.Err(), proc.ErrSurvivors)
		}
		return ctx.Err()
	}
	if err != nil && s.Log != nil {
		_, cerr := out.Seek(0, io.SeekStart)
		if cerr == nil {
			cerr = replaceLog(s.Log, out)
		}
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("copy the setup output: %w", cerr))
		}
	}
	return err
}

// replaceLog puts a new file that holds src at the path of log. The old one is not
// written to: setup could have moved it to where the approval is. Its mode stays
// 0600, since path can be in a temporary folder that other users can read.
func replaceLog(log **os.File, src io.Reader) error {
	path := (*log).Name()
	f, err := os.CreateTemp(filepath.Dir(path), ".draoi-tmp-*") // ignored by git
	if err != nil {
		return err
	}
	_, err = io.Copy(f, src)
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	(*log).Close()
	*log = f
	return nil
}

// Baseline reports whether the check behaved as the task expects before any work.
func Baseline(ev store.Evidence, output string, t contract.Task) error {
	want := fmt.Sprintf("to fail with %q in its output", t.ExpectFailure)
	if t.Baseline == "pass" {
		want = "to pass (baseline: pass)"
	}
	if t.Baseline != "pass" && t.ExpectFailure == "" {
		return fmt.Errorf(`baseline: %q has no "expect_failure", so any failure would be accepted`, ev.Command)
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
