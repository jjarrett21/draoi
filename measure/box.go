package main

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

//go:embed Dockerfile
var dockerfile string

// label is on every container and network of a box, with the box's name as its value.
const label = "draoi-measure"

// Box is a container with a task's repo at Base in /work, and nothing of this
// computer. It reaches api.anthropic.com through a proxy in a second container,
// and nothing else.
type Box struct{ name string }

// Build makes the image for all boxes, or finds the one it made before.
func Build(ctx context.Context, goVersion string) (string, error) {
	image := "draoi-measure:go" + goVersion
	cmd := command(ctx, "build", "-q", "-t", image, "--build-arg", "GO_VERSION="+goVersion, "-")
	cmd.Stdin = strings.NewReader(dockerfile)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("docker build: %w: %s", err, bytes.TrimSpace(out))
	}
	return image, nil
}

// Open starts a box. The caller closes it, unless there is an error. log gets what
// git and go say, which can hold private names.
func Open(ctx context.Context, image string, t Task, log io.Writer) (b Box, err error) {
	id := make([]byte, 6)
	if _, err := rand.Read(id); err != nil {
		return b, err
	}
	b.name = label + "-" + hex.EncodeToString(id)
	defer func() {
		if err != nil {
			err = errors.Join(err, b.Close())
		}
	}()

	objects, err := git(ctx, t.Repo, nil, "rev-list", "--objects", "--no-walk", t.Base)
	if err != nil {
		return b, err
	}
	pack, err := git(ctx, t.Repo, bytes.NewReader(objects), "pack-objects", "-q", "--stdout")
	if err != nil {
		return b, err
	}

	proxy := b.name + "-proxy"
	start := func(name string, args ...string) []string {
		return append([]string{"run", "-d", "--pull", "never", "--name", name, "--label", label + "=" + b.name,
			"--network", "bridge", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", image}, args...)
	}
	if err := all(ctx, [][]string{
		// Even an internal network's gateway is an address of Docker's host, so it gets none.
		{"network", "create", "--internal", "-o", "com.docker.network.bridge.inhibit_ipv4=true", "--label", label + "=" + b.name, b.name},
		start(proxy, "tinyproxy", "-d", "-c", "/etc/tinyproxy/measure.conf"),
		{"network", "connect", "--alias", "proxy", b.name, proxy},
		// Run ends every process but the first, which is bash because it reaps orphans.
		start(b.name, "bash", "-c", "while :; do sleep 3600 & wait; done"),
	}); err != nil {
		return b, err
	}

	// .git/shallow says that the history begins here.
	if err := b.step(ctx, "copy the repo in", bytes.NewReader(pack), `set -e
git init -q -b main
git index-pack --stdin >/dev/null
echo `+t.Base+` > .git/shallow
git checkout -q -B main `+t.Base, log); err != nil {
		return b, err
	}
	// Runs no code of the repo, so the network can still be open.
	if err := b.step(ctx, "download the Go modules", nil, `set -e -o pipefail
unset HTTPS_PROXY
git ls-files -z -- go.mod '*/go.mod' ':!:*testdata/*' ':!:*vendor/*' |
while IFS= read -r -d '' f; do (cd "$(dirname "$f")" && go mod download); done`, log); err != nil {
		return b, err
	}
	if err := all(ctx, [][]string{
		{"network", "disconnect", "bridge", b.name},
		{"network", "connect", b.name, b.name},
	}); err != nil {
		return b, err
	}
	return b, b.step(ctx, "reach the proxy", nil, "for i in {1..100}; do nc -z proxy 8888 && exit; sleep 0.1; done; exit 1", log)
}

// Close removes all that Open started. It works after a cancelled Open too.
func (b Box) Close() error {
	filter := "label=" + label + "=" + b.name
	containers, err := docker("ps", "-aq", "--filter", filter)
	if ids := strings.Fields(containers); len(ids) > 0 {
		_, err = docker(append([]string{"rm", "-f", "-v"}, ids...)...)
	}
	networks, nerr := docker("network", "ls", "-q", "--filter", filter)
	if ids := strings.Fields(networks); len(ids) > 0 {
		_, nerr = docker(append([]string{"network", "rm"}, ids...)...)
	}
	return errors.Join(err, nerr)
}

// Run runs a bash script in /work and returns its exit code, or -1 and an error if
// Docker failed or ctx ended first. No process that it started is left afterwards.
func (b Box) Run(ctx context.Context, script string, out io.Writer) (int, error) {
	return b.exec(ctx, nil, script, out)
}

func (b Box) exec(ctx context.Context, in io.Reader, script string, out io.Writer) (int, error) {
	cmd := command(ctx, "exec", "-i", "-e", "HTTPS_PROXY=http://proxy:8888", b.name, "bash", "-c", script)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, out
	err := cmd.Run()
	// Ending the docker command does not end what it started in the container. This
	// also tells a script that failed from a container that is gone.
	if _, kerr := docker("exec", b.name, "bash", "-c", "kill -9 -1; true"); kerr != nil {
		return -1, errors.Join(ctx.Err(), kerr)
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case ctx.Err() != nil:
		return -1, ctx.Err()
	case errors.As(err, &exit) && exit.Exited():
		return exit.ExitCode(), nil
	}
	return -1, err
}

func (b Box) step(ctx context.Context, what string, in io.Reader, script string, log io.Writer) error {
	code, err := b.exec(ctx, in, script, log)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit code %d", code)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

func all(ctx context.Context, commands [][]string) error {
	for _, args := range commands {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := docker(args...); err != nil {
			return err
		}
	}
	return nil
}

// docker runs a short command. It cannot be cancelled: Docker could then still
// create what was asked for, after Close has looked.
func docker(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := command(ctx, args...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = fmt.Errorf("docker %s: %w: %s", args[0], err, bytes.TrimSpace(exit.Stderr))
	}
	return string(out), err
}

// command is in its own process group, so that a Ctrl-C does not reach the cleanup.
func command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}
