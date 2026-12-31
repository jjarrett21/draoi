package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const (
	reasonReader     = "a reader's decision" // the reason itself can be private
	reasonDependency = "its fix adds a dependency"
	reasonNoPackage  = "no package passes before the fix"
	reasonSlow       = "its tests take over 10 minutes"
	reasonService    = "its tests need Docker or another service"
	reasonUnstable   = "no stable test for the fix"
)

// Checked is what tasks.json has about an issue. Without Command and LeftOut, the
// issue is not checked yet.
type Checked struct {
	Issue           string   `json:"issue"`
	Sum             string   `json:"sum"` // as in sums.json
	Go              string   `json:"go"`
	LeftOut         string   `json:"left_out,omitempty"`
	LeftOutByReader string   `json:"left_out_by_reader,omitempty"`
	Command         string   `json:"command,omitempty"` // the test command for both sides
	MustPass        []string `json:"must_pass,omitempty"`
	MustStillPass   []string `json:"must_still_pass,omitempty"`
	Unstable        []string `json:"unstable,omitempty"`
}

type checkedFile struct {
	Drawn  []string  `json:"drawn"` // the issues to measure, in the order of the draw
	Issues []Checked `json:"issues"`
}

// check calls one for each issue that has no result yet, then draws the sample. It
// saves each result at once, so that a stopped check goes on where it was.
func check(ctx context.Context, dir, goVersion string, one func(context.Context, Task, io.Writer) (Checked, error), out io.Writer) error {
	tasks, err := Load(ctx, dir)
	if err != nil {
		return err
	}
	var sums, reader map[string]string
	var old, now checkedFile
	for name, v := range map[string]any{"sums.json": &sums, "left-out.json": &reader, "tasks.json": &old} {
		if _, err := readJSON(dir, name, v); err != nil && (name == "sums.json" || !errors.Is(err, fs.ErrNotExist)) {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	for id, reason := range reader {
		if reason == "" || !slices.ContainsFunc(tasks, func(t Task) bool { return t.ID == id }) {
			return errors.New("left-out.json: an entry has no reason, or its issue is not in list.json")
		}
	}
	for _, t := range tasks {
		c := Checked{Issue: t.ID, Sum: sums[t.ID], Go: goVersion}
		if i := slices.IndexFunc(old.Issues, func(o Checked) bool { return o.Issue == c.Issue && o.Sum == c.Sum && o.Go == c.Go }); i >= 0 {
			c = old.Issues[i]
		}
		c.LeftOutByReader = reader[t.ID]
		now.Issues = append(now.Issues, c)
	}
	if err := os.MkdirAll(filepath.Join(dir, "check"), 0o700); err != nil {
		return err
	}

	failed := 0
	for i, t := range tasks {
		c := &now.Issues[i]
		if c.LeftOutByReader != "" || c.LeftOut != "" || c.Command != "" {
			continue
		}
		log, err := os.OpenFile(filepath.Join(dir, "check", t.ID+".log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		got, err := one(ctx, t, log)
		err = errors.Join(err, log.Close())
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
		if err != nil {
			failed++
			fmt.Fprintf(out, "%s: not checked: %v\n", t.ID, err)
			continue
		}
		got.Issue, got.Sum, got.Go = c.Issue, c.Sum, c.Go
		*c = got
		if err := save(dir, now); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s: checked\n", t.ID)
	}
	if failed > 0 {
		return fmt.Errorf("%d not checked, so nothing is drawn: run it again", failed)
	}

	var usable []Task
	leftOut := map[string]int{}
	for i, c := range now.Issues {
		switch {
		case c.LeftOutByReader != "":
			leftOut[reasonReader]++
		case c.LeftOut != "":
			leftOut[c.LeftOut]++
		default:
			usable = append(usable, tasks[i])
		}
	}
	for _, t := range Pick(usable, sample, seed) {
		now.Drawn = append(now.Drawn, t.ID)
	}
	if err := save(dir, now); err != nil {
		return err
	}
	for _, reason := range []string{reasonReader, reasonDependency, reasonNoPackage, reasonSlow, reasonService, reasonUnstable} {
		if n := leftOut[reason]; n > 0 {
			fmt.Fprintf(out, "%d left out: %s\n", n, reason)
		}
	}
	fmt.Fprintf(out, "%d can be used, %d drawn\n", len(usable), len(now.Drawn))
	return nil
}

func save(dir string, c checkedFile) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	name := filepath.Join(dir, "tasks.json")
	if err := os.WriteFile(name+".new", append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(name+".new", name)
}

// checkTask finds out in a box which tests of an issue can be used.
func checkTask(ctx context.Context, t Task, log io.Writer) (_ Checked, err error) {
	adds, err := addsDependency(ctx, t)
	if err != nil {
		return Checked{}, err
	}
	if adds {
		return Checked{LeftOut: reasonDependency}, nil
	}
	mods, err := modules(ctx, t)
	if err != nil {
		return Checked{}, err
	}
	fix, err := git(ctx, t.Repo, nil, "diff", "--binary", t.Base, t.Fix)
	if err != nil {
		return Checked{}, err
	}
	b, err := Open(ctx, t.Image, t, log)
	if err != nil {
		return Checked{}, err
	}
	defer func() { err = errors.Join(err, b.Close()) }()

	if err := prepare(ctx, b, t, nil, false, log); err != nil {
		return Checked{}, err
	}
	fmt.Fprintln(log, "=== before the fix, all packages")
	start, err := runTests(ctx, b, t, mods, nil, coldLimit, log)
	if err != nil {
		return Checked{}, err
	}
	command := testCommand(t, mods, start.states)
	if command == "" {
		return Checked{LeftOut: reasonNoPackage}, nil
	}
	// A package where nothing passes can wait for a service until the limit.
	hidden := hiddenPackages(t, mods)
	tests := slices.Clone(hidden)
	for id, state := range start.states {
		if strings.Contains(id, " ") && state == "pass" {
			tests = append(tests, id)
		}
	}
	pkgs := packages(tests)

	var fixed, before []map[string]string
	var last testRun
	if err := prepare(ctx, b, t, fix, true, log); err != nil {
		return Checked{}, err
	}
	for range 3 {
		fmt.Fprintln(log, "=== with the fix and the hidden tests")
		if last, err = runTests(ctx, b, t, mods, pkgs, testLimit, log); err != nil {
			return Checked{}, err
		}
		if last.stopped {
			return Checked{LeftOut: reasonSlow}, nil
		}
		fixed = append(fixed, last.states)
	}
	if err := prepare(ctx, b, t, nil, true, log); err != nil {
		return Checked{}, err
	}
	for range 3 {
		fmt.Fprintln(log, "=== without the fix, with the hidden tests")
		// It may reach the limit: a test can hang because of the very bug.
		r, err := runTests(ctx, b, t, mods, pkgs, testLimit, log)
		if err != nil {
			return Checked{}, err
		}
		before = append(before, r.states)
	}

	c := Checked{Command: command}
	c.MustPass, c.MustStillPass, c.Unstable = sortTests(before, fixed)
	if len(c.MustPass) > 0 {
		return c, nil
	}
	c = Checked{LeftOut: reasonUnstable, Unstable: c.Unstable}
	if slices.ContainsFunc(hidden, func(pkg string) bool { return last.service[pkg] }) {
		c.LeftOut = reasonService
	}
	return c, nil
}

// addsDependency says whether the fix needs a module, or a version of one, that a
// box with Base's modules does not have.
func addsDependency(ctx context.Context, t Task) (bool, error) {
	before, err := readAll(ctx, t, t.Base, "go.sum")
	if err != nil {
		return false, err
	}
	after, err := readAll(ctx, t, t.Fix, "go.sum")
	if err != nil {
		return false, err
	}
	had := map[string]bool{}
	for _, content := range before {
		for _, line := range strings.Split(content, "\n") {
			had[strings.TrimSpace(line)] = true
		}
	}
	for _, content := range after {
		for _, line := range strings.Split(content, "\n") {
			// A line with /go.mod is about that file alone, without the module's code.
			if line = strings.TrimSpace(line); line != "" && !had[line] && !strings.Contains(line, "/go.mod h1:") {
				return true, nil
			}
		}
	}
	return false, nil
}

// hiddenPackages gives the packages of the hidden test files.
func hiddenPackages(t Task, mods []module) (pkgs []string) {
	for _, file := range t.Kept {
		pkg, best := "", ""
		for _, m := range mods {
			dir := m.dir + "/"
			if m.dir == "." {
				dir = ""
			}
			if rel, inside := strings.CutPrefix(file, dir); inside && len(dir) >= len(best) {
				pkg, best = path.Join(m.path, path.Dir(rel)), dir
			}
		}
		if pkg != "" {
			pkgs = append(pkgs, pkg)
		}
	}
	return pkgs
}

// testCommand covers the packages that do not fail, also those without tests,
// because a side can add some there.
func testCommand(t Task, mods []module, states map[string]string) string {
	var pkgs, commands []string
	for id, state := range states {
		if !strings.Contains(id, " ") && state != "fail" {
			pkgs = append(pkgs, id)
		}
	}
	slices.Sort(pkgs)
	for _, m := range mods {
		if own := m.in(pkgs, mods); len(own) > 0 {
			commands = append(commands, "(cd "+quote(m.dir)+" && "+goTest(t, own...)+")")
		}
	}
	return strings.Join(commands, " && ")
}

// sortTests compares the runs without the fix and those with it. must gets the
// tests that always fail before and always pass after, still those that always
// pass, and unstable those that change from run to run.
func sortTests(before, after []map[string]string) (must, still, unstable []string) {
	ids := map[string]bool{}
	for _, run := range slices.Concat(before, after) {
		for id := range run {
			ids[id] = strings.Contains(id, " ")
		}
	}
	for id, isTest := range ids {
		b, a := always(before, id), always(after, id)
		switch {
		case !isTest:
		case b == "" || a == "":
			unstable = append(unstable, id)
		case b == "fail" && a == "pass":
			must = append(must, id)
		case b == "pass" && a == "pass":
			still = append(still, id)
		}
	}
	slices.Sort(must)
	slices.Sort(still)
	slices.Sort(unstable)
	return must, still, unstable
}

// always is the state of a test in all runs, or "" if they differ.
func always(runs []map[string]string, id string) string {
	state := stateOf(runs[0], id)
	for _, run := range runs[1:] {
		if stateOf(run, id) != state {
			return ""
		}
	}
	return state
}

// stateOf counts a test that did not run as failed. But a subtest whose parent did
// not fail is absent: the code brings it, such as one for each file, not the test.
func stateOf(run map[string]string, id string) string {
	if state, ok := run[id]; ok {
		return state
	}
	pkg, test, _ := strings.Cut(id, " ")
	for i := strings.LastIndex(test, "/"); i >= 0; i = strings.LastIndex(test, "/") {
		test = test[:i]
		if state, ok := run[pkg+" "+test]; ok && state != "fail" {
			return "absent"
		}
	}
	return "fail"
}
