package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

const (
	usePause = 50 * time.Millisecond // between two tries to take a name
	useQuiet = time.Second           // how long a wait says nothing
)

// Taken is the error of a wait for a name that ctx ended. It reads and matches as that of ctx.
type Taken struct {
	Name string
	error
}

func (e Taken) Unwrap() error { return e.error }

// Use takes names, each of which only one step on this computer can have at a time, and
// waits for them until ctx ends. Once it has waited a while for one it calls waits with it.
// free gives them back, and so does the OS if this process dies.
//
// The names have to be valid, as contract.Load sees to: only a-z, 0-9 and -, so no two of
// them are the same file, also on a disk that ignores case.
//
// shortcut: nothing says who is next of several that wait; add a queue if one ever waits
// for hours while others take turns.
func Use(ctx context.Context, names []string, waits func(name string)) (free func(), err error) {
	var held []func()
	giveBack := func() {
		for _, unlock := range held {
			unlock()
		}
	}
	done := false
	defer func() {
		if !done { // also after a panic
			giveBack()
		}
	}()
	// All take them in the same order, so that no two wait for each other, and none twice,
	// so that nobody waits for itself.
	names = slices.Clone(names)
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		unlock, err := use(ctx, name, waits)
		if err != nil {
			return nil, err
		}
		held = append(held, unlock)
	}
	done = true
	return giveBack, nil
}

func use(ctx context.Context, name string, waits func(name string)) (unlock func(), err error) {
	state, err := StateDir()
	dir := filepath.Join(state, "uses")
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err != nil {
		return nil, unusable(err)
	}
	began, said := time.Now(), false
	for {
		unlock, err := flock(filepath.Join(dir, name+".lock"), syscall.O_NOFOLLOW, 0o600)
		if err == nil {
			return unlock, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, unusable(err)
		}
		if !said && time.Since(began) >= useQuiet {
			said = true
			waits(name)
		}
		select {
		case <-ctx.Done():
			return nil, Taken{name, ctx.Err()}
		case <-time.After(usePause):
		}
	}
}
