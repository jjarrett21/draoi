package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
)

func TestNew(t *testing.T) {
	if _, err := New(contract.Agent{Use: "other"}); err == nil {
		t.Error("an unknown agent was built")
	}
	if _, err := New(contract.Agent{Name: "x", Command: []string{"true"}}); err == nil || !strings.Contains(err.Error(), "command") {
		t.Errorf("err = %v", err)
	}
}

func TestFake(t *testing.T) {
	a, err := New(contract.Agent{Use: "fake", FakeScript: []string{"echo one >> ran", "echo two >> ran", "exit 3"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	run := func(attempt int) error {
		_, err := a.Run(context.Background(), Request{Dir: dir, Attempt: attempt})
		return err
	}
	if err := run(2); err != nil {
		t.Fatal(err)
	}
	if err := run(1); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []int{3, 9} { // past the end repeats the last entry
		if err := run(attempt); !errors.Is(err, ErrUnavailable) {
			t.Errorf("attempt %d: %v", attempt, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dir, "ran")); err != nil || string(got) != "two\none\n" {
		t.Errorf("ran = %q, %v", got, err)
	}
}

func TestFake_Deadline(t *testing.T) {
	a, err := New(contract.Agent{Use: "fake", FakeScript: []string{"sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := 0
	_, err = a.Run(ctx, Request{Dir: t.TempDir(), Attempt: 1, OnStart: func(pid int) { started = pid }})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnavailable) || started == 0 {
		t.Errorf("err = %v, pid %d", err, started)
	}
}
