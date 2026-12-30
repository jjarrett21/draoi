package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// Verify runs the check of every task and the goal check on HEAD and reports whether all
// passed. It needs no agent and no approval, and saves nothing. If there is an approval, it
// holds the goal's locks. An approval that changes meanwhile is removed, and the saved
// state and reviews are put back: the checks can run an agent's code.
func Verify(ctx context.Context, root, goalID string, out io.Writer) (passed bool, err error) {
	repo, err := gitx.Find(root)
	if err != nil {
		return false, err
	}
	g, _, err := contract.Load(repo.Root, goalID)
	if err != nil {
		return false, needsApproval{err}
	}
	s, err := open(repo, goalID)
	if err != nil {
		return false, err
	}
	// Before any checkout, which can run a filter that an agent wrote.
	ctx, seal := newGuard(ctx, s, goalID)
	defer seal.cancel()
	// So that nothing but the checks can change what is saved meanwhile. Without an approval
	// nothing saved is believed, and a clone may have nowhere to lock.
	held := !seal.want.Same(store.Seen{})
	if held {
		unlock, err := s.Lock()
		if err != nil {
			return false, err
		}
		defer unlock()
	}
	restore, err := remember(repo, s, g, held)
	if err != nil {
		return false, err
	}
	defer warnSettings(repo, out)()
	defer func() {
		if err = seal.leave(err); err != nil {
			passed = false
		}
		if seal.err != nil || held {
			err = errors.Join(err, restore())
		}
	}()
	files, err := readContract(repo.Root, g)
	if err != nil {
		return false, needsApproval{err}
	}
	g, cfg, hash, err := parse(files, goalID)
	if err != nil {
		return false, needsApproval{err}
	}
	head, err := repo.Head()
	if err != nil {
		return false, err
	}
	// Before anything runs: the commands come from the checkout.
	if err := holdsContract(repo, g, head, hash); err != nil {
		return false, err
	}

	type step struct {
		kind, title, command, who string
		uses                      []string
	}
	var checks []step
	for _, task := range g.Order() {
		title := "task check"
		if g.Large() {
			title = "check of task " + task.ID
		}
		checks = append(checks, step{"task", title, task.Check, "task " + task.ID, task.Uses})
	}
	checks = append(checks, step{"goal", "goal check", g.Check, "the goal check", everyUse(g)})
	fmt.Fprintf(out, "On commit %s:\n", head)
	if cfg.Setup != "" {
		fmt.Fprintf(out, "  setup, before each check: %s\n", name(cfg.Setup))
	}
	for _, c := range checks {
		fmt.Fprintf(out, "  %s: %s\n", c.title, name(c.command))
	}

	passed = true
	for _, c := range checks {
		log, err := os.CreateTemp("", "draoi-verify-*")
		if err != nil {
			return false, err
		}
		defer os.Remove(log.Name())
		defer func() { log.Close() }() // it can be replaced
		ev, err := gate.Check(ctx, repo, g, cfg, gate.CheckSpec{Kind: c.kind, Command: c.command, Commit: head, Timeout: g.CheckTimeout, Log: &log, OnEnd: seal.look, Hold: func(ctx context.Context) (func(), error) {
			return store.Use(ctx, c.uses, waits((&terminal{out: out}).say, c.who))
		}})
		if err != nil {
			return false, err
		}
		if ev.Proves(head, hash) {
			fmt.Fprintf(out, "%s: passed\n", c.title)
			continue
		}
		passed = false
		output, err := tail(log)
		if err != nil {
			return false, err
		}
		fmt.Fprintf(out, "%s: %s\n%s", c.title, describe(ev, hash), block([]byte(output)))
	}
	return passed, nil
}

// remember returns a function that puts all that is saved about the goal but its approval, and
// the refs of its attempts and approved files, back as they are now. It does so under the
// goal's locks, which held says are taken already: there is an approval. Without one there is
// nothing for the record and the refs to protect, so what cannot be read of them is an error
// only when it has to be put back.
func remember(repo gitx.Repo, s *store.Store, g contract.Goal, held bool) (func() error, error) {
	rec, recErr := s.LoadRecord()
	if recErr != nil && held {
		return nil, recErr
	}
	refs, refsErr := repo.Refs("refs/draoi/" + g.ID + "/")
	if refsErr != nil && held {
		return nil, refsErr
	}
	var tasks []string
	for _, task := range g.Tasks {
		tasks = append(tasks, task.ID)
	}
	back := s.KeepTasks(tasks...)
	return func() error {
		var err error
		if !held {
			var unlock func()
			if unlock, err = s.Lock(); err == nil {
				defer unlock()
			}
		}
		if err == nil {
			err = errors.Join(recErr, refsErr, back())
			if recErr == nil {
				err = errors.Join(err, s.SaveRecord(rec))
			}
			for ref, commit := range refs { // one that is new is harmless: no attempt takes its number
				if now, e := repo.CommitAt(ref); e != nil || now != commit {
					err = errors.Join(err, repo.PutBack(ref, commit))
				}
			}
		}
		if err != nil {
			return fmt.Errorf("what was saved about goal %s is not put back: %w", g.ID, err)
		}
		return nil
	}, nil
}

// holdsContract requires commit to hold the contract that the checkout does.
func holdsContract(repo gitx.Repo, g contract.Goal, commit, hash string) error {
	dir, remove, err := checkout(repo, commit)
	if err != nil {
		return err
	}
	defer remove()
	got, err := contract.Hash(dir, g)
	if err == nil && got != hash {
		err = errors.New("contents differ")
	}
	if err != nil {
		return needsApproval{fmt.Errorf("the contract at HEAD is not the one in your checkout: commit or restore the files under .draoi/ and the proof files (%w)", err)}
	}
	return nil
}
