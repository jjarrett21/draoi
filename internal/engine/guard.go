package engine

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// guard watches the approval of a goal while approve or verify runs commands,
// which can be an agent's code.
type guard struct {
	s      *store.Store
	goal   string
	want   store.Seen
	cancel context.CancelFunc
	err    error // set once the approval was changed and removed
	// For plan, which has no approval: what else must stay as it is. Its error is err.
	also func() error
}

func newGuard(ctx context.Context, s *store.Store, goalID string) (context.Context, *guard) {
	ctx, cancel := context.WithCancel(ctx)
	return ctx, &guard{s: s, goal: goalID, want: s.SeeApproval(), cancel: cancel}
}

// look voids an approval that is not as it was, and then stops what runs.
func (g *guard) look() {
	if g.also != nil {
		if err := g.also(); err != nil {
			g.err = err
			g.cancel()
		}
		return
	}
	if !g.s.SeeApproval().Same(g.want) {
		g.err = void(g.s, g.goal, nil)
		g.want = store.Seen{}
		g.cancel()
	}
}

// leave looks once more on the way out, and returns what must be reported in
// place of err. An approval that Draoi has itself removed by then is fine.
func (g *guard) leave(err error) error {
	if !g.s.SeeApproval().Same(store.Seen{}) {
		g.look()
	}
	if g.err != nil {
		return g.err
	}
	return err
}

// warnSettings returns a function that warns if git's settings are no longer what
// they were. An honest setup can change them, so it is no more than a warning.
func warnSettings(r gitx.Repo, out io.Writer) func() {
	before, err := r.SettingsFingerprint()
	return func() {
		after, err2 := r.SettingsFingerprint()
		if err := errors.Join(err, err2); err != nil {
			fmt.Fprintf(out, "warning: could not tell whether git's settings changed: %s\n", name(err.Error()))
		} else if after != before {
			fmt.Fprintf(out, "warning: git's settings changed meanwhile. Unless you or an honest setup did that, look at %s\n", settingsFiles)
		}
	}
}
