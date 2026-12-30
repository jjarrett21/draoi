package store

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func lockOf(t *testing.T, name string) string {
	t.Helper()
	state, err := StateDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(state, "uses", name+".lock")
}

func silent(t *testing.T) func(string) {
	return func(name string) { t.Errorf("it waits for %s", name) }
}

// taken requires that each of names is held, or that it is free.
func taken(t *testing.T, want bool, names ...string) {
	t.Helper()
	for _, name := range names {
		unlock, err := flock(lockOf(t, name), 0, 0o600)
		if err == nil {
			unlock()
		} else if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatal(err)
		}
		if held := err != nil; held != want {
			t.Errorf("%s is held: %v", name, held)
		}
	}
}

// ended is a context that has ended, so that a wait ends at once.
func ended() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestUse(t *testing.T) {
	t.Parallel()
	// Also with a context that has ended: nothing has to wait.
	free, err := Use(ended(), []string{"use-b", "use-a", "use-b"}, silent(t))
	if err != nil {
		t.Fatal(err)
	}
	taken(t, true, "use-a", "use-b")
	// It has use-0 when it finds the next one taken, and gives it back.
	if _, err := Use(ended(), []string{"use-b", "use-0"}, silent(t)); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	taken(t, false, "use-0")
	free()
	taken(t, false, "use-a", "use-b")
	if info, err := os.Stat(lockOf(t, "use-a")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the file: %v, %v", info, err)
	}
}

func TestUse_SaysOnceThatItWaits(t *testing.T) {
	t.Parallel()
	free, err := Use(context.Background(), []string{"say-b"}, silent(t))
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	began := time.Now()
	freed := make(chan struct{})
	again, err := Use(context.Background(), []string{"say-b", "say-a"}, func(name string) {
		if said = append(said, name); len(said) == 1 {
			taken(t, true, "say-a") // in order, whatever the order of the list
			go func() {
				defer close(freed)
				time.Sleep(3 * usePause) // time to say it twice
				free()
			}()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	again()
	if len(said) == 0 {
		t.Fatal("it did not wait, or did not say so")
	}
	<-freed
	if len(said) != 1 || said[0] != "say-b" || time.Since(began) < useQuiet {
		t.Errorf("said %v after %s", said, time.Since(began))
	}
}

func TestUse_FreedByPanic(t *testing.T) {
	t.Parallel()
	free, err := Use(context.Background(), []string{"panic-b"}, silent(t))
	if err != nil {
		t.Fatal(err)
	}
	defer free()
	func() {
		defer func() { recover() }()
		Use(context.Background(), []string{"panic-a", "panic-b"}, func(string) { panic("no terminal") })
		t.Error("no panic")
	}()
	taken(t, false, "panic-a")
}

func TestUse_RefusesWhatIsNotAFile(t *testing.T) {
	t.Parallel()
	for name, plant := range map[string]func(path string) error{
		"link":     func(path string) error { return os.Symlink(os.Args[0], path) },
		"dangling": func(path string) error { return os.Symlink(path+".gone", path) },
		"folder":   func(path string) error { return os.Mkdir(path, 0o700) },
		"pipe":     func(path string) error { return syscall.Mkfifo(path, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := lockOf(t, "not-"+name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), plant(path)); err != nil {
				t.Fatal(err)
			}
			_, err := Use(context.Background(), []string{"not-" + name, "a-" + name}, silent(t))
			if err == nil || !strings.Contains(err.Error(), "state folder") || !strings.Contains(err.Error(), path) {
				t.Errorf("err = %v", err)
			}
			if _, err := os.Lstat(path + ".gone"); err == nil {
				t.Error("it wrote through the link")
			}
			taken(t, false, "a-"+name)
		})
	}
}

// useForever takes a name, starts a child as Draoi starts an agent, and waits to be killed.
func useForever() {
	_, err := Use(context.Background(), []string{os.Getenv(rootEnv)}, func(string) {})
	child := exec.Command("sleep", "60")
	if err == nil {
		err = child.Start()
	}
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println(child.Process.Pid)
	time.Sleep(time.Minute)
}

func TestUses_FreedByKill(t *testing.T) {
	t.Parallel()
	holder := helper("use", "killed")
	holder.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so that cleanup reaches its child
	stdout, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		syscall.Kill(-holder.Process.Pid, syscall.SIGKILL)
		holder.Wait()
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("holder: %s", line)
	}
	taken(t, true, "killed")
	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	free, err := Use(ctx, []string{"killed"}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	free()
	if err := syscall.Kill(child, 0); err != nil {
		t.Errorf("its child is not alive, so this proves nothing: %v", err)
	}
}
