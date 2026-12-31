package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// newTask is a task in a tiny repo that needs a module from the internet.
func newTask(t *testing.T, version string) (Task, *folder) {
	t.Helper()
	f := newFolder(t, map[string]string{
		"go.mod":      "module example.com/hush\n\ngo 1.22\n\nrequire github.com/pkg/errors " + version + "\n",
		"go.sum":      "github.com/pkg/errors v0.9.1 h1:FEBLx1zS214owpjy7qsBeixbURkuhQAwrK5UwLGTwt4=\ngithub.com/pkg/errors v0.9.1/go.mod h1:bwawxfHBFNV+L2hUp1rHADufV3IMtnDRdf1r5NINEl0=\n",
		"add.go":      "package hush\n\nimport \"github.com/pkg/errors\"\n\nvar ErrAdd = errors.New(\"add\")\n\nfunc Add(a, b int) int { return a - b }\n",
		"old_test.go": "package hush\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {}\n",
	})
	tasks, err := Load(context.Background(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	return tasks[0], f
}

func testImage(t *testing.T) string {
	t.Helper()
	if os.Getenv("DRAOI_MEASURE_DOCKER") != "1" {
		t.Skip("uses Docker and the network: set DRAOI_MEASURE_DOCKER=1")
	}
	image, err := Build(context.Background(), "1.26.12")
	if err != nil {
		t.Fatal(err)
	}
	return image
}

// left lists what is there of a box.
func left(t *testing.T, b Box) string {
	t.Helper()
	filter := "label=" + label + "=" + b.name
	var all string
	for _, args := range [][]string{
		{"ps", "-aq", "--filter", filter}, {"network", "ls", "-q", "--filter", filter}, {"volume", "ls", "-q", "--filter", filter},
	} {
		out, err := docker(args...)
		if err != nil {
			t.Fatal(err)
		}
		all += out
	}
	return all
}

func TestBox(t *testing.T) {
	t.Parallel()
	image := testImage(t)
	task, f := newTask(t, "v0.9.1")
	b, err := Open(context.Background(), image, task, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
		if s := left(t, b); s != "" {
			t.Errorf("left after Close: %s", s)
		}
	})

	for _, c := range []struct {
		name, script string
		code         int
		want         string // the whole output, if not ""
	}{
		{"exit code", "exit 7", 7, ""},
		{"stdout", "echo out", 0, "out\n"},
		{"stderr", "echo err >&2", 0, "err\n"},
		{"not root", "test $(id -u) -ne 0 && ! touch /etc/x && ! su -c true", 0, ""},
		{"no files of the Mac", "for p in /Users /home/*/.claude* /var/run/docker.sock /run/docker.sock; do if test -e $p; then echo $p; exit 1; fi; done", 0, ""},
		{"the API connects", "curl -sS -m 20 -o /dev/null https://api.anthropic.com/", 0, ""},
		{"github through the proxy", "curl -sS -m 20 https://github.com/ 2>&1 | grep -c 403", 0, "1\n"},
		{"github directly", "! curl -s -m 5 --noproxy '*' https://github.com/ && ! curl -sk -m 5 --noproxy '*' https://140.82.121.4/", 0, ""},
		{"the API directly", "! curl -s -m 5 --noproxy '*' https://api.anthropic.com/", 0, ""},
		{"a name that only starts right", "curl -sS -m 20 https://api.anthropic.com.example.com/ 2>&1 | grep -c 403", 0, "1\n"},
		{"another port", "curl -sS -m 20 https://api.anthropic.com:22/ 2>&1 | grep -c 403", 0, "1\n"},
		{"no names from outside", "! getent hosts github.com", 0, ""},
		{"the Mac", "! getent hosts host.docker.internal", 0, ""},
		{"only Base", "git log --all --format=%H", 0, task.Base + "\n"},
		{"HEAD", "git rev-parse HEAD && git status --porcelain", 0, task.Base + "\n"},
		{"no fix", "git cat-file -e " + task.Fix, 1, ""},
		{"no later commit", "git cat-file -e " + f.later, 1, ""},
		{"no earlier commit", "git cat-file -e " + f.first, 1, ""},
		{"no remote", "git remote; git config --get-regexp remote", 1, ""},
		{"nothing about where it came from", "grep -rq hushware .", 1, ""},
		{"modules are there", "go test ./...", 0, ""},
		{"Claude Code", "claude --version", 0, "2.1.358 (Claude Code)\n"},
		{"Draoi", "draoi version | cut -d' ' -f1,2", 0, "draoi v0.1.0\n"},
		{"ps as Draoi needs it", "ps -A -o pid=,pgid=,stat= >/dev/null && ps -o lstart= -p $$ >/dev/null", 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			code, err := b.Run(context.Background(), c.script, &out)
			if err != nil || code != c.code || c.want != "" && out.String() != c.want {
				t.Errorf("got %d, %v, want %d and %q:\n%s", code, err, c.code, c.want, &out)
			}
		})
	}

	t.Run("nothing mounted", func(t *testing.T) {
		out, err := docker("inspect", "-f", "{{len .Mounts}}{{len .HostConfig.Binds}} {{.HostConfig.Privileged}}", b.name, b.name+"-proxy")
		if err != nil || out != "00 false\n00 false\n" {
			t.Errorf("got %q, %v", out, err)
		}
	})

	t.Run("nothing on Docker's own host", func(t *testing.T) {
		host := b.name + "-host"
		// With the box's label, so that Close removes it.
		if _, err := docker("run", "-d", "--name", host, "--label", label+"="+b.name, "--network", "host", image, "nc", "-lk", "-p", "18765", "-e", "true"); err != nil {
			t.Fatal(err)
		}
		listening := "for i in {1..100}; do nc -z 127.0.0.1 18765 && exit; sleep 0.1; done; exit 1"
		if _, err := docker("exec", host, "bash", "-c", listening); err != nil {
			t.Fatal(err)
		}
		for _, network := range []string{b.name, "bridge"} {
			gateway, err := docker("network", "inspect", "-f", "{{(index .IPAM.Config 0).Gateway}}", network)
			gateway = strings.TrimSpace(gateway)
			if err != nil || gateway == "" {
				t.Fatalf("gateway %q, %v", gateway, err)
			}
			if code, err := b.Run(context.Background(), "nc -z -w 3 "+gateway+" 18765", io.Discard); code != 1 || err != nil {
				t.Errorf("the box and the gateway of %s: got %d, %v, want 1", network, code, err)
			}
		}
	})

	t.Run("a stopped run leaves no process", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		code, err := b.Run(ctx, "setsid sleep 987 & sleep 987", io.Discard)
		if code != -1 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %d, %v", code, err)
		}
		var out bytes.Buffer
		if code, err := b.Run(context.Background(), "ps -A -o stat=,args= | grep -v ^Z | grep '[s]leep 987'", &out); code != 1 || err != nil {
			t.Errorf("got %d, %v: %s", code, err, &out)
		}
	})
}

func TestBox_Gone(t *testing.T) {
	t.Parallel()
	image := testImage(t)
	task, _ := newTask(t, "v0.9.1")
	b, err := Open(context.Background(), image, task, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	// Docker's own exit code is 1 here, which must not look like a failed test.
	if code, err := b.Run(context.Background(), "true", io.Discard); code != -1 || err == nil {
		t.Errorf("got %d, %v", code, err)
	}
}

func TestOpen_CleansUp(t *testing.T) {
	t.Parallel()
	image := testImage(t)
	for name, c := range map[string]struct {
		version string
		limit   time.Duration
	}{
		"no such module": {"v0.9.999", time.Minute},
		"stopped":        {"v0.9.1", time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task, _ := newTask(t, c.version)
			ctx, cancel := context.WithTimeout(context.Background(), c.limit)
			defer cancel()
			b, err := Open(ctx, image, task, io.Discard)
			if err == nil {
				b.Close()
				t.Fatal("no error")
			}
			if stopped := errors.Is(err, context.DeadlineExceeded); stopped != (name == "stopped") {
				t.Errorf("got %v", err)
			}
			if b.name == "" || left(t, b) != "" {
				t.Errorf("box %q left %s", b.name, left(t, b))
			}
			if strings.Contains(err.Error(), "hush") || strings.Contains(err.Error(), task.Repo) {
				t.Errorf("the error names the repo: %v", err)
			}
		})
	}
}
