package engine

import (
	"context"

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
}

func newGuard(ctx context.Context, s *store.Store, goalID string) (context.Context, *guard) {
	ctx, cancel := context.WithCancel(ctx)
	return ctx, &guard{s: s, goal: goalID, want: s.SeeApproval(), cancel: cancel}
}

// look voids an approval that is not as it was, and then stops what runs.
func (g *guard) look() {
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
