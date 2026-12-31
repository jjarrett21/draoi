package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	testLimit = 10 * time.Minute // the tests of an issue that can be used take less
	coldLimit = time.Hour        // for the first run in a new box, which also compiles everything
	// Less than testLimit, so that one package that hangs does not take the others with it.
	packageLimit = 8 * time.Minute
)

// Result says what the hidden tests found.
type Result struct {
	Correct bool
	Missing []string // tests for the fix that do not pass
	Broken  []string // tests that passed before the fix and do not pass now
}

// Score runs the hidden tests on patch, a change to t.Base. An error means that
// there is no result, for example because Docker failed.
func Score(ctx context.Context, t Task, patch []byte) (_ Result, err error) {
	if len(t.MustPass) == 0 {
		return Result{}, errors.New("the free check has found no tests for this issue")
	}
	mods, err := modules(ctx, t)
	if err != nil {
		return Result{}, err
	}
	b, err := Open(ctx, t.Image, t, io.Discard)
	if err != nil {
		return Result{}, err
	}
	defer func() { err = errors.Join(err, b.Close()) }()
	if err := prepare(ctx, b, t, patch, true, io.Discard); err != nil {
		return Result{}, err
	}
	r, err := runTests(ctx, b, t, mods, packages(slices.Concat(t.MustPass, t.MustStillPass)), coldLimit, io.Discard)
	if err != nil {
		return Result{}, err
	}
	return judge(t, r), nil
}

func judge(t Task, r testRun) Result {
	notPassed := func(tests []string) (l []string) {
		for _, id := range tests {
			if r.states[id] != "pass" {
				l = append(l, id)
			}
		}
		return l
	}
	missing, broken := notPassed(t.MustPass), notPassed(t.MustStillPass)
	return Result{!r.stopped && missing == nil && broken == nil, missing, broken}
}

// packages gives the packages of tests, each once.
func packages(tests []string) (pkgs []string) {
	for _, id := range tests {
		pkg, _, _ := strings.Cut(id, " ")
		pkgs = append(pkgs, pkg)
	}
	slices.Sort(pkgs)
	return slices.Compact(pkgs)
}

// prepare makes /work Base with patch. With hidden, all test files are those of
// Base and the hidden tests, whatever patch does to them.
func prepare(ctx context.Context, b Box, t Task, patch []byte, hidden bool, log io.Writer) error {
	if err := b.step(ctx, "go back to the start", nil, "git reset -q --hard "+t.Base+" && git clean -qffdx", log); err != nil {
		return err
	}
	const apply = "git apply --index --whitespace=nowarn"
	if len(bytes.TrimSpace(patch)) > 0 {
		if err := b.step(ctx, "apply the change", bytes.NewReader(patch), apply, log); err != nil {
			return err
		}
	}
	if !hidden {
		return nil
	}
	if err := b.step(ctx, "take the change's tests out", nil, `set -e -o pipefail
git diff --cached --no-renames --name-only -z `+t.Base+` -- ':(glob)**/*_test.go' ':(glob)**/testdata/**' |
xargs -0 -r git --literal-pathspecs restore -q --source=`+t.Base+` --staged --worktree --`, log); err != nil {
		return err
	}
	return b.step(ctx, "add the hidden tests", strings.NewReader(t.HiddenTests), apply, log)
}

// module is a Go module of a repo. dir is its folder there.
type module struct{ dir, path string }

var moduleLine = regexp.MustCompile(`(?m)^module[ \t]+"?([^\s"]+)`)

// modules lists the modules at Base, so that a change cannot add or hide one.
func modules(ctx context.Context, t Task) (mods []module, err error) {
	files, err := readAll(ctx, t, t.Base, "go.mod")
	for name, content := range files {
		if m := moduleLine.FindStringSubmatch(content); m != nil {
			mods = append(mods, module{path.Dir(name), m[1]})
		}
	}
	slices.SortFunc(mods, func(a, b module) int { return cmp.Compare(a.dir, b.dir) })
	return mods, err
}

// readAll reads all files with this name at commit, except in testdata and vendor.
func readAll(ctx context.Context, t Task, commit, name string) (map[string]string, error) {
	list, err := git(ctx, t.Repo, nil, "ls-tree", "-r", "-z", "--name-only", commit)
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for _, f := range strings.Split(string(list), "\x00") {
		dirs := strings.Split(f, "/")
		if path.Base(f) != name || slices.Contains(dirs, "testdata") || slices.Contains(dirs, "vendor") {
			continue
		}
		content, err := git(ctx, t.Repo, nil, "show", commit+":"+f)
		if err != nil {
			return nil, err
		}
		files[f] = string(content)
	}
	return files, nil
}

// in gives those of pkgs that belong to m and not to a module below it.
func (m module) in(pkgs []string, mods []module) (own []string) {
	for _, pkg := range pkgs {
		var best module
		for _, other := range mods {
			if strings.HasPrefix(pkg+"/", other.path+"/") && len(other.path) > len(best.path) {
				best = other
			}
		}
		if best == m {
			own = append(own, pkg)
		}
	}
	return own
}

func goTest(t Task, args ...string) string {
	if t.Tagged > 0 {
		args = append([]string{"-tags", "integration"}, args...)
	}
	return "go test " + strings.Join(args, " ")
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

type testRun struct {
	states  map[string]string // see events.results
	service map[string]bool   // packages where a test did not pass for want of a service
	stopped bool              // at the limit
}

// runTests runs the tests of pkgs, or of all packages if it is nil.
func runTests(ctx context.Context, b Box, t Task, mods []module, pkgs []string, limit time.Duration, log io.Writer) (testRun, error) {
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	out := newEvents(log)
	stopped := false
	for _, m := range mods {
		own := []string{"./..."}
		if pkgs != nil {
			if own = m.in(pkgs, mods); len(own) == 0 {
				continue
			}
		}
		// -p: with one link per processor, Docker can run out of memory.
		args := append([]string{"-json", "-count=1", "-p", "4", "-timeout", packageLimit.String()}, own...)
		// stderr waits in a file, because it could come in the middle of an event.
		code, err := b.Run(limited, "cd "+quote(m.dir)+" && "+goTest(t, args...)+" 2>/tmp/stderr; code=$?; tail -c 100000 /tmp/stderr; exit $code", out)
		// If Docker failed as well, err is more than the limit's own error.
		if err == context.DeadlineExceeded && ctx.Err() == nil {
			stopped = true
			break
		}
		if err != nil {
			return testRun{}, fmt.Errorf("run the tests: %w", err)
		}
		if out.docker || code == 137 {
			return testRun{}, errors.New("run the tests: Docker has too little memory or disk")
		}
	}
	return testRun{out.results(), out.service, stopped}, nil
}

var (
	// What go says when the kernel ended a process, or the disk is full. A test's
	// own message about a killed process looks different.
	dockerFailed = regexp.MustCompile(`(?m)^signal: killed$|/(compile|link|asm|vet): signal: killed|no space left on device`)
	needsService = regexp.MustCompile(`(?i)docker|testcontainers|connection refused|no such host|dial (tcp|udp|unix)|[A-Z]_(URL|URI|DSN|HOST|ADDR)\b.*\b(not set|unset|empty|missing|required)`)
)

// events reads what `go test -json` writes. What tests that did not pass said goes to log.
type events struct {
	log     io.Writer
	rest    []byte            // the start of a line
	states  map[string]string // pass, fail or skip for each "package" and "package test"
	said    map[string]string
	service map[string]bool
	docker  bool // Docker failed, not a test
}

func newEvents(log io.Writer) *events {
	return &events{log: log, states: map[string]string{}, said: map[string]string{}, service: map[string]bool{}}
}

func (e *events) Write(b []byte) (int, error) {
	e.rest = append(e.rest, b...)
	for {
		line, rest, found := bytes.Cut(e.rest, []byte("\n"))
		if !found {
			return len(b), nil
		}
		e.rest = rest
		if err := e.line(line); err != nil {
			return 0, err
		}
	}
}

func (e *events) line(line []byte) error {
	var ev struct{ Action, Package, Test, Output string }
	if json.Unmarshal(line, &ev) != nil || ev.Action == "build-output" {
		said := ev.Output
		if ev.Action == "" {
			said = string(line) + "\n"
		}
		e.docker = e.docker || dockerFailed.MatchString(said)
		_, err := io.WriteString(e.log, said)
		return err
	}
	id := ev.Package
	if ev.Test != "" {
		id += " " + ev.Test
	}
	switch ev.Action {
	case "output":
		if len(e.said[id]) < 100_000 {
			e.said[id] += ev.Output
		}
	case "pass", "fail", "skip":
		e.states[id] = ev.Action
		said := e.said[id]
		delete(e.said, id)
		if ev.Action == "pass" {
			return nil
		}
		e.docker = e.docker || dockerFailed.MatchString(said)
		if needsService.MatchString(said) {
			e.service[ev.Package] = true
		}
		_, err := io.WriteString(e.log, said)
		return err
	}
	return nil
}

// results has the state of each package and test that ended. In a package that
// did not end, or that failed though no test did (a panic, an exit), no test passed.
func (e *events) results() map[string]string {
	failed := map[string]bool{}
	for id, state := range e.states {
		if pkg, _, isTest := strings.Cut(id, " "); isTest && state == "fail" {
			failed[pkg] = true
		}
	}
	for id := range e.states {
		pkg, _, isTest := strings.Cut(id, " ")
		if end := e.states[pkg]; isTest && (end == "" || end == "fail" && !failed[pkg]) {
			e.states[id] = "fail"
		}
	}
	return e.states
}
