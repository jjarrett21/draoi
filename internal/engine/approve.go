// Package engine drives a goal: approval, then the loop.
package engine

import (
	"bufio"
	"bytes"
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
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// ErrDeclined means the person did not say yes.
var ErrDeclined = errors.New("not approved")

// Approve shows a goal under root, asks on in, and on a yes commits what it
// showed to the goal branch, once that commit has behaved as the task expects.
// The user's checkout is only read, apart from Draoi's own files under .draoi/.
func Approve(ctx context.Context, root, goalID string, in io.Reader, out io.Writer) error {
	r, err := gitx.Find(root)
	if err != nil {
		return err
	}
	root = r.Root
	// Validates the goal against the checkout and finds its proof files.
	g, _, err := contract.Load(root, goalID)
	if err != nil {
		return err
	}
	s := store.Open(root, goalID)
	unlock, err := s.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	// Everything shown, run, hashed and committed comes from this one reading.
	files, err := readContract(root, g)
	if err != nil {
		return err
	}
	g, cfg, hash, err := parse(files, goalID)
	if err != nil {
		return err
	}
	task := g.Tasks[0]
	state, err := s.LoadTask(task.ID)
	if err != nil {
		return err
	}

	ref := "refs/heads/draoi/" + goalID
	if at, err := r.CheckedOut(ref); err != nil {
		return err
	} else if at != "" {
		return fmt.Errorf("branch draoi/%s is checked out in %s: switch that folder to another branch, then approve again", goalID, at)
	}
	old, err := r.Resolve(ref)
	if err != nil && !errors.Is(err, gitx.ErrNoRef) {
		return err
	}
	base, from := old, "branch draoi/"+goalID
	if base == "" {
		from = "your HEAD"
		if base, err = r.Head(); err != nil {
			return err
		}
	}
	dirty, err := r.Dirty(root)
	if err != nil {
		return err
	}

	show(out, g, cfg, files, dirty, base, from)
	if err := ask(ctx, in, out); err != nil {
		return err
	}
	now, err := readContract(root, g)
	if err != nil {
		return err
	}
	if changed := differing(files, now); len(changed) > 0 {
		return fmt.Errorf("%s changed while the question was open: run approve again", names(changed))
	}

	commit, recheck, err := build(r, task, files, base, old != "" && state.Status == store.Accepted, goalID)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Before anything runs: the commit must hold what was shown.
	if err := verify(r, g, commit, hash); err != nil {
		return err
	}

	log, err := os.CreateTemp("", "draoi-baseline-*")
	if err != nil {
		return err
	}
	defer os.Remove(log.Name())
	defer log.Close()
	kind := "baseline"
	if recheck {
		kind = "task"
	}
	ev, checkErr := gate.Check(ctx, r, g, cfg, gate.CheckSpec{Kind: kind, Command: task.Check, Commit: commit, Timeout: g.CheckTimeout, Log: log})
	output, err := os.ReadFile(log.Name())
	if err != nil {
		return errors.Join(checkErr, err)
	}
	fmt.Fprintf(out, "\nBaseline output of %s:\n%s", name(task.Check), block(output))
	if checkErr != nil {
		return checkErr
	}
	if ev.ContractHash != hash {
		return mismatch(errors.New("contract hash differs"))
	}
	// An accepted task whose work still passes stays accepted (R6).
	kept := recheck && ev.ExitCode == 0 && !ev.TimedOut
	if !kept {
		if err := gate.Baseline(ev, string(output), task); err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.MoveRef(ref, commit, old); err != nil {
		return err
	}
	// Approval is saved last, so a stop from here on leaves the goal unapproved.
	if err := s.RemoveApproval(); err != nil {
		return err
	}
	if kept {
		err = s.SaveEvidence(task.ID, state.Attempt, ev)
	} else {
		// PID stays: an orphaned agent still has to be stopped.
		err = s.SaveTask(task.ID, store.TaskState{Status: store.Pending, Attempt: state.Attempt, PID: state.PID, PIDStart: state.PIDStart})
		if err == nil {
			err = os.WriteFile(s.BaselineLog(task.ID), output, 0o644)
		}
	}
	if err != nil {
		return err
	}
	if err := s.SaveApproval(store.Approval{Hash: hash, BaseCommit: commit, At: time.Now()}); err != nil {
		return err
	}
	if kept {
		fmt.Fprintf(out, "\nThe accepted work still passes, so task %s stays accepted.", task.ID)
	}
	fmt.Fprintf(out, "\nApproved. Branch draoi/%s is at %s.\n", goalID, commit)
	return nil
}

// file is one file of the contract as it was read from the checkout.
type file struct {
	path string
	data []byte
	exec bool
}

func (f file) equal(o file) bool {
	return f.path == o.path && f.exec == o.exec && bytes.Equal(f.data, o.data)
}

// lstat is os.Lstat for rel under root that refuses to pass through, or end at,
// a symlink, so that neither a read nor a write can leave root. A missing path
// is fs.ErrNotExist.
func lstat(root, rel string) (fs.FileInfo, error) {
	parts := strings.Split(rel, "/")
	for i := range parts {
		sub := strings.Join(parts[:i+1], "/")
		info, err := os.Lstat(filepath.Join(root, sub))
		switch {
		case err != nil:
			return nil, err
		case info.Mode()&fs.ModeSymlink != 0:
			return nil, fmt.Errorf("%s is a symlink", name(sub))
		case i == len(parts)-1:
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("%s is not a regular file", name(sub))
			}
			return info, nil
		case !info.IsDir():
			return nil, fmt.Errorf("%s is not a folder", name(sub))
		}
	}
	return nil, fs.ErrNotExist
}

func readFile(root, rel string) (file, error) {
	info, err := lstat(root, rel)
	if err != nil {
		return file{}, err
	}
	data, err := os.ReadFile(filepath.Join(root, rel))
	return file{path: rel, data: data, exec: info.Mode()&0o100 != 0}, err
}

// readContract reads every file an approval of g commits, sorted by path.
func readContract(root string, g contract.Goal) ([]file, error) {
	const dogma = ".draoi/DOGMA.md"
	dir := ".draoi/goals/" + g.ID
	paths := append(g.ProofFiles(), ".draoi/.gitignore", ".draoi/config.json", dogma, dir+"/GOAL.md")
	for _, t := range g.Tasks {
		paths = append(paths, dir+"/tasks/"+t.ID+"/TASK.md")
	}
	slices.Sort(paths)
	var files []file
	for _, p := range slices.Compact(paths) {
		f, err := readFile(root, p)
		if p == dogma && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

// parse loads and hashes the contract from a private copy of files.
func parse(files []file, goalID string) (g contract.Goal, cfg contract.Config, hash string, err error) {
	dir, err := os.MkdirTemp("", "draoi-contract-*")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	// Load refuses paths reached through a symlink, such as macOS's temp folder.
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return
	}
	if err = writeFiles(dir, files); err != nil {
		return
	}
	if g, cfg, err = contract.Load(dir, goalID); err != nil {
		return
	}
	hash, err = contract.Hash(dir, g)
	return
}

// writeFiles writes files under root, never through a symlink.
func writeFiles(root string, files []file) error {
	for _, f := range files {
		full := filepath.Join(root, f.path)
		_, err := lstat(root, f.path)
		if err == nil {
			err = os.Remove(full)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if f.exec {
			mode = 0o755
		}
		if err := os.WriteFile(full, f.data, mode); err != nil {
			return err
		}
	}
	return nil
}

// differing names the files that are not the same in a and b.
func differing(a, b []file) []string {
	var changed []string
	for _, pair := range [][2][]file{{a, b}, {b, a}} {
		for _, f := range pair[0] {
			if !slices.ContainsFunc(pair[1], f.equal) {
				changed = append(changed, f.path)
			}
		}
	}
	slices.Sort(changed)
	return slices.Compact(changed)
}

// checkout adds a worktree at commit and requires it to hold the commit's files.
func checkout(r gitx.Repo, commit string) (dir string, remove func() error, err error) {
	dir, remove, err = r.AddWorktree(commit)
	if err != nil {
		return "", nil, err
	}
	conflicts, err := r.CheckoutConflicts(dir, commit)
	if err == nil && len(conflicts) > 0 {
		err = fmt.Errorf("%w: commit %s does not check out to the files it records: %s", gate.ErrCheckout, commit, names(conflicts))
	}
	if err != nil {
		return "", nil, errors.Join(err, remove())
	}
	return dir, remove, nil
}

// build commits files on top of base. recheck reports that accepted is true and
// base holds the same task and proof files, so the accepted work may still stand.
func build(r gitx.Repo, task contract.Task, files []file, base string, accepted bool, goalID string) (commit string, recheck bool, err error) {
	dir, remove, err := checkout(r, base)
	if err != nil {
		return "", false, err
	}
	defer remove() // a worktree left behind is pruned by the next run

	clean, err := r.CommitAll(dir, base, "draoi: check normalization")
	if err != nil {
		return "", false, err
	}
	if clean != base {
		changed, err := r.ChangedFiles(base, clean)
		if err != nil {
			return "", false, err
		}
		return "", false, fmt.Errorf("the repo is not normalized: git would change %s on the next commit; run \"git add --renormalize .\", commit, and approve again", names(changed))
	}

	recheck = accepted
	for _, p := range append(slices.Clone(task.Proof), ".draoi/goals/"+goalID+"/tasks/"+task.ID+"/TASK.md") {
		was, err := readFile(dir, p)
		// Line endings are ignored, as contract.Hash ignores them: core.autocrlf rewrites them.
		lf := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }
		if err != nil || !slices.ContainsFunc(files, func(f file) bool {
			return f.path == p && f.exec == was.exec && bytes.Equal(lf(f.data), lf(was.data))
		}) {
			recheck = false
		}
	}

	if err := writeFiles(dir, files); err != nil {
		return "", false, fmt.Errorf("copy into the goal branch: %w", err)
	}
	commit, err = r.CommitAll(dir, base, "draoi: approve goal "+goalID)
	return commit, recheck, err
}

// verify requires a fresh checkout of commit to hash to what was shown.
func verify(r gitx.Repo, g contract.Goal, commit, hash string) error {
	dir, remove, err := checkout(r, commit)
	if err != nil {
		return err
	}
	defer remove()
	got, err := contract.Hash(dir, g)
	if err == nil && got == hash {
		return nil
	}
	if err == nil {
		err = errors.New("contents differ")
	}
	return mismatch(err)
}

func mismatch(err error) error {
	return fmt.Errorf("the new commit does not hold the files you were shown (%w); a likely cause is .gitignore keeping a contract or proof file out of the commit", err)
}

func show(out io.Writer, g contract.Goal, cfg contract.Config, files []file, dirty []string, base, from string) {
	task := g.Tasks[0]
	fmt.Fprintf(out, "Goal %s, task %s, on top of commit %s (%s)\n\nFiles to be committed to draoi/%s:\n", g.ID, task.ID, base, from, g.ID)
	for _, f := range files {
		mode := ""
		if f.exec {
			mode = " (executable)"
		}
		fmt.Fprintf(out, "\n--- %s%s\n%s", name(f.path), mode, block(f.data))
	}

	fmt.Fprintln(out, "\nCommands that will run:")
	if cfg.Setup != "" {
		fmt.Fprintf(out, "  setup, before every check and attempt: %s\n", name(cfg.Setup))
	}
	fmt.Fprintf(out, "  task check, now and after every attempt: %s\n", name(task.Check))
	fmt.Fprintf(out, "  goal check, after the task passes: %s\n", name(g.Check))
	fmt.Fprintf(out, "  agent: %s", cfg.Agent)
	if cfg.Model != "" {
		fmt.Fprintf(out, ", model %s", name(cfg.Model))
	}
	if len(cfg.AllowedTools) > 0 {
		fmt.Fprintf(out, ", allowed tools %s", names(cfg.AllowedTools))
	}
	fmt.Fprintln(out)
	for i, command := range cfg.FakeScript {
		fmt.Fprintf(out, "  fake agent, attempt %d: %s\n", i+1, name(command))
	}
	if len(cfg.Env) > 0 {
		fmt.Fprintf(out, "  extra environment variables passed in: %s\n", names(cfg.Env))
	}

	budget := "no limit"
	if g.BudgetUSD > 0 {
		budget = "$" + strconv.FormatFloat(g.BudgetUSD, 'f', -1, 64)
	}
	fmt.Fprintf(out, "\nLimits: attempts %d, %s per attempt, %s per check, %s for the goal, budget %s\n",
		g.Attempts, g.AttemptTimeout, g.CheckTimeout, g.GoalTimeout, budget)

	dirty = slices.DeleteFunc(dirty, func(p string) bool {
		return slices.ContainsFunc(files, func(f file) bool { return f.path == p })
	})
	if len(dirty) > 0 {
		fmt.Fprintln(out, "\nUncommitted files that will not be included:")
		for _, p := range dirty {
			fmt.Fprintf(out, "  %s\n", name(p))
		}
	}
}

// ask returns nil only for y or yes. It does not wait for input once ctx ends.
func ask(ctx context.Context, in io.Reader, out io.Writer) error {
	fmt.Fprint(out, "\nApprove and run these commands? [y/N] ")
	answer := make(chan bool, 1)
	go func() {
		line, err := bufio.NewReader(in).ReadString('\n')
		line = strings.TrimSpace(line)
		// An answer cut off by end of input is not a yes.
		answer <- err == nil && (strings.EqualFold(line, "y") || strings.EqualFold(line, "yes"))
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case yes := <-answer:
		if err := ctx.Err(); err != nil {
			return err
		}
		if !yes {
			return ErrDeclined
		}
		return nil
	}
}

// Visible returns s with everything a terminal would act on or hide, such as
// escapes, a bare carriage return and bidirectional controls, written out as
// text. Newlines and tabs are kept.
func Visible(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\n' || r == '\t' || unicode.IsGraphic(r):
			b.WriteString(s[i : i+n])
		default:
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
		}
		i += n
	}
	return b.String()
}

// block shows file contents or output, indented so that no line in it can pass
// for one of Draoi's own.
func block(data []byte) string {
	if len(data) == 0 {
		return "  (empty)\n"
	}
	return "  | " + strings.ReplaceAll(strings.TrimSuffix(Visible(string(data)), "\n"), "\n", "\n  | ") + "\n"
}

// name shows a file name or command on one line.
func name(s string) string {
	if !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsGraphic(r) }) {
		return strconv.Quote(s)
	}
	return s
}

func names(list []string) string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = name(s)
	}
	return strings.Join(out, ", ")
}
