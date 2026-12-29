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

// Verify runs the task check and the goal check on HEAD and reports whether both
// passed. It needs no agent, approval or lock, and saves nothing. An approval that
// changes meanwhile is removed: the checks can run an agent's code.
func Verify(ctx context.Context, root, goalID string, out io.Writer) (passed bool, err error) {
	repo, err := gitx.Find(root)
	if err != nil {
		return false, err
	}
	g, _, err := contract.Load(repo.Root, goalID)
	if err != nil {
		return false, needsApproval{err}
	}
	// Before any git call: a checkout can run a filter that an agent wrote.
	ctx, seal := newGuard(ctx, store.Open(repo.Root, goalID), goalID)
	defer warnSettings(repo, out)()
	defer seal.cancel()
	restore := remember(repo, seal.s, g)
	defer func() {
		if err = seal.leave(err); err != nil {
			passed = false
		}
		if seal.err != nil {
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

	checks := []struct{ kind, command string }{{"task", g.Tasks[0].Check}, {"goal", g.Check}}
	fmt.Fprintf(out, "On commit %s:\n", head)
	if cfg.Setup != "" {
		fmt.Fprintf(out, "  setup, before each check: %s\n", name(cfg.Setup))
	}
	for _, c := range checks {
		fmt.Fprintf(out, "  %s check: %s\n", c.kind, name(c.command))
	}

	passed = true
	for _, c := range checks {
		log, err := os.CreateTemp("", "draoi-verify-*")
		if err != nil {
			return false, err
		}
		defer os.Remove(log.Name())
		defer func() { log.Close() }() // it can be replaced
		ev, err := gate.Check(ctx, repo, g, cfg, gate.CheckSpec{Kind: c.kind, Command: c.command, Commit: head, Timeout: g.CheckTimeout, Log: &log, OnEnd: seal.look})
		if err != nil {
			return false, err
		}
		if ev.Proves(head, hash) {
			fmt.Fprintf(out, "%s check: passed\n", c.kind)
			continue
		}
		passed = false
		output, err := tail(log)
		if err != nil {
			return false, err
		}
		fmt.Fprintf(out, "%s check: %s\n%s", c.kind, describe(ev, hash), block([]byte(output)))
	}
	return passed, nil
}

// remember returns a function that puts the saved state back as it is now, with
// where the goal branch is if it does not say.
func remember(repo gitx.Repo, s *store.Store, g contract.Goal) func() error {
	task := g.Tasks[0].ID
	st, err := s.LoadTask(task)
	if err == nil && st.Tip == "" {
		if st.Tip, err = repo.Resolve("refs/heads/draoi/" + g.ID); errors.Is(err, gitx.ErrNoRef) {
			err = nil
		}
	}
	return func() error {
		if err != nil {
			return fmt.Errorf("where branch draoi/%s was is not saved: %w", g.ID, err)
		}
		unlock, err := s.Lock()
		if err != nil {
			return fmt.Errorf("where branch draoi/%s was is not saved: %w", g.ID, err)
		}
		defer unlock()
		return s.SaveTask(task, st)
	}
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
