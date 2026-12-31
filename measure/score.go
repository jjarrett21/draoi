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
// there is no result, for example because Docker failed. log gets what tests that
// did not pass said, which can hold private names.
func Score(ctx context.Context, t Task, patch []byte, log io.Writer) (_ Result, err error) {
	if len(t.MustPass) == 0 {
		return Result{}, errors.New("the free check has found no tests for this issue")
	}
	listed := slices.Concat(t.MustPass, t.MustStillPass)
	for _, id := range t.Dropped {
		if slices.ContainsFunc(listed, func(l string) bool { return covers(id, l) }) {
			return Result{}, errors.New("a dropped test is listed too, or has a listed subtest")
		}
	}
	mods, err := modules(ctx, t)
	if err != nil {
		return Result{}, err
	}
	b, err := Open(ctx, t.Image, t, log)
	if err != nil {
		return Result{}, err
	}
	defer func() { err = errors.Join(err, b.Close()) }()
	if err := prepare(ctx, b, t, patch, true, log); err != nil {
		return Result{}, err
	}
	r, err := runTests(ctx, b, t, mods, packages(listed), t.Dropped, coldLimit, log)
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

// covers says whether test is parent or one of its subtests.
func covers(parent, test string) bool { return strings.HasPrefix(test+"/", parent+"/") }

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

// skipPattern is for -skip, which matches each part between slashes on its own.
func skipPattern(tests []string) string {
	var patterns []string
	for _, id := range tests {
		_, name, _ := strings.Cut(id, " ")
		parts := strings.Split(name, "/")
		for i, part := range parts {
			parts[i] = "^" + regexp.QuoteMeta(part) + "$"
		}
		patterns = append(patterns, strings.Join(parts, "/"))
	}
	return strings.Join(patterns, "|")
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

type testRun struct {
	states  map[string]string // see events.results
	service map[string]bool   // packages where a test did not pass for want of a service
	stopped bool              // at the limit
}

// runTests runs the tests of pkgs without those in skip, or of all packages if pkgs is nil.
func runTests(ctx context.Context, b Box, t Task, mods []module, pkgs, skip []string, limit time.Duration, log io.Writer) (testRun, error) {
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	out := newEvents(log)
	var scripts []string
	for _, m := range mods {
		add := func(args ...string) {
			// -p: with one link per processor, Docker can run out of memory.
			args = append([]string{"-json", "-count=1", "-p", "4", "-timeout", packageLimit.String()}, args...)
			scripts = append(scripts, "cd "+quote(m.dir)+" && "+goTest(t, args...))
		}
		if pkgs == nil {
			add("./...")
			continue
		}
		var whole []string
		for _, pkg := range m.in(pkgs, mods) {
			var skipped []string
			for _, id := range skip {
				if strings.HasPrefix(id, pkg+" ") {
					skipped = append(skipped, id)
				}
			}
			if skipped == nil {
				whole = append(whole, pkg)
			} else {
				// Alone, because -skip would take tests of the same name from other packages.
				add("-skip", quote(skipPattern(skipped)), pkg)
			}
		}
		if whole != nil {
			add(whole...)
		}
	}
	stopped := false
	for _, script := range scripts {
		// stderr waits in a file, because it could come in the middle of an event.
		code, err := b.Run(limited, script+" 2>/tmp/stderr; code=$?; tail -c 100000 /tmp/stderr; exit $code", out)
		// If Docker failed as well, err is more than the limit's own error.
		if err == context.DeadlineExceeded && ctx.Err() == nil {
			stopped = true
			break
		}
		if err != nil {
			return testRun{}, fmt.Errorf("run the tests: %w", err)
		}
		if code == 137 {
			out.docker = true
		}
	}
	states, err := out.results()
	if err != nil {
		return testRun{}, err
	}
	if out.docker {
		return testRun{}, errors.New("run the tests: Docker has too little memory or disk")
	}
	return testRun{states, out.service, stopped}, nil
}

// What go says when the kernel ended the process of a package's tests.
const killed = "signal: killed\n"

var (
	// What tests say when the disk is full, and what go says then or when the kernel
	// ended a process of a build.
	diskFull     = regexp.MustCompile(`no space left on device`)
	dockerFailed = regexp.MustCompile(`/(compile|link|asm|vet): signal: killed|no space left on device`)
	needsService = regexp.MustCompile(`(?i)docker|testcontainers|connection refused|no such host|dial (tcp|udp|unix)|[A-Z]_(URL|URI|DSN|HOST|ADDR)\b.*\b(not set|unset|empty|missing|required)`)
)

// events reads what `go test -json` writes. What tests that did not pass said goes to log.
type events struct {
	log      io.Writer
	rest     []byte            // the start of a line
	states   map[string]string // pass, fail or skip for each "package" and "package test"
	finished map[string]bool   // packages whose tests all ran, with no panic since
	killed   map[string]bool   // packages whose process was killed, if they do not finish after all
	full     map[string]bool   // each "package" and "package test" that Docker's failure shows in
	said     map[string]string
	service  map[string]bool
	docker   bool // Docker failed, not a test
}

func newEvents(log io.Writer) *events {
	return &events{log: log, states: map[string]string{}, finished: map[string]bool{}, killed: map[string]bool{},
		full: map[string]bool{}, said: map[string]string{}, service: map[string]bool{}}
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
		e.docker = e.docker || said == killed || dockerFailed.MatchString(said)
		_, err := io.WriteString(e.log, said)
		return err
	}
	id := ev.Package
	if ev.Test != "" {
		id += " " + ev.Test
	}
	switch ev.Action {
	case "output":
		// Not from what is kept, which has a limit.
		if strings.HasSuffix(ev.Output, killed) {
			// It can follow a test's words on the same line, and have the name of any
			// test, even one that passed.
			e.killed[ev.Package] = true
		}
		if diskFull.MatchString(ev.Output) || ev.Test == "" && dockerFailed.MatchString(ev.Output) {
			e.full[id] = true
		}
		if len(e.said[id]) < 100_000 {
			e.said[id] += ev.Output
		}
		if ev.Test != "" {
			break
		}
		// The testing package ends with one of these lines, unless the tests did not all run.
		if ev.Output == "PASS\n" || ev.Output == "FAIL\n" {
			e.finished[id] = true
			e.killed[id] = false // a test only said so
		} else if strings.HasPrefix(ev.Output, "panic: ") || strings.HasPrefix(ev.Output, "fatal error: ") {
			e.finished[id] = false
		}
	case "pass", "fail", "skip":
		e.states[id] = ev.Action
		if ev.Test == "" {
			return e.end(id)
		}
		if ev.Action != "pass" {
			return e.tell(id)
		}
		delete(e.said, id)
		delete(e.full, id)
	}
	return nil
}

// tell logs what a test or a package said that did not pass.
func (e *events) tell(id string) error {
	e.docker = e.docker || e.full[id]
	said := e.said[id]
	delete(e.said, id)
	if needsService.MatchString(said) {
		pkg, _, _ := strings.Cut(id, " ")
		e.service[pkg] = true
	}
	_, err := io.WriteString(e.log, said)
	return err
}

// end looks at what is left of a package: its own words, and those of tests that did not end.
func (e *events) end(pkg string) error {
	e.docker = e.docker || e.killed[pkg]
	if e.states[pkg] == "pass" {
		delete(e.said, pkg)
	}
	var ids []string
	for id := range e.said {
		if id == pkg || strings.HasPrefix(id, pkg+" ") {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := e.tell(id); err != nil {
			return err
		}
	}
	return nil
}

// results has the state of each package and test that ended. A pass does not count,
// and is not there, if its package did not finish or failed though no test did.
func (e *events) results() (map[string]string, error) {
	for id := range e.said {
		pkg, _, _ := strings.Cut(id, " ")
		if err := e.end(pkg); err != nil {
			return nil, err
		}
	}
	failed := map[string]bool{}
	for id, state := range e.states {
		if pkg, _, isTest := strings.Cut(id, " "); isTest && state == "fail" {
			failed[pkg] = true
		}
	}
	for id, state := range e.states {
		pkg, _, isTest := strings.Cut(id, " ")
		end := e.states[pkg]
		if isTest && state == "pass" && (!e.finished[pkg] || end == "" || end == "fail" && !failed[pkg]) {
			delete(e.states, id)
		}
	}
	return e.states, nil
}
