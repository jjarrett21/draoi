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
	reasonIncomplete = "all packages together take over an hour"
	reasonSlow       = "its tests take over 10 minutes"
	reasonService    = "its tests need Docker or another service"
	reasonUnstable   = "no stable test for the fix"
	reasonUnfair     = "no fair test for the fix"
	reasonNoChange   = "code without a change would be correct"
	reasonNewBox     = "its real fix is not correct in a new container"
)

// Checked is what tasks.json has about an issue. Without Command and LeftOut, the
// issue is not checked yet.
type Checked struct {
	Issue           string   `json:"issue"`
	Sum             string   `json:"sum"` // as in sums.json
	Go              string   `json:"go"`
	Fair            []string `json:"fair"` // as in fair.json, null if the issue is not there
	Pilot           bool     `json:"pilot,omitempty"`
	LeftOut         string   `json:"left_out,omitempty"`
	LeftOutByReader string   `json:"left_out_by_reader,omitempty"`
	Command         string   `json:"command,omitempty"` // the test command for both sides
	MustPass        []string `json:"must_pass,omitempty"`
	MustStillPass   []string `json:"must_still_pass,omitempty"`
	Unstable        []string `json:"unstable,omitempty"`
	Dropped         []string `json:"dropped,omitempty"`     // tests for the fix that Score does not run, because they are not in Fair
	NotForFix       []string `json:"not_for_fix,omitempty"` // those of Fair that are no stable test for the fix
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
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	all, err := records(dir)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(all, func(r Record) bool { return len(r.Starts) > 0 }) {
		return errors.New("a paid run is on record in this folder, so nothing is checked or drawn again")
	}
	var sums, reader map[string]string
	var fair map[string][]string
	var pilot []string
	var old, now checkedFile
	for name, v := range map[string]any{"sums.json": &sums, "left-out.json": &reader, "fair.json": &fair, "pilot.json": &pilot, "tasks.json": &old} {
		if _, err := readJSON(dir, name, v); err != nil && (name == "sums.json" || !errors.Is(err, fs.ErrNotExist)) {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	known := func(id string) bool { return slices.ContainsFunc(tasks, func(t Task) bool { return t.ID == id }) }
	for id, tests := range fair {
		if tests == nil || !known(id) {
			return errors.New("fair.json: an entry has no list, or its issue is not in list.json")
		}
	}
	for id, reason := range reader {
		if reason == "" || !known(id) {
			return errors.New("left-out.json: an entry has no reason, or its issue is not in list.json")
		}
	}
	for _, id := range pilot {
		if !known(id) {
			return errors.New("pilot.json: an issue is not in list.json")
		}
	}
	for _, t := range tasks {
		c := Checked{Issue: t.ID, Sum: sums[t.ID], Go: goVersion, Fair: fair[t.ID]}
		if i := slices.IndexFunc(old.Issues, func(o Checked) bool {
			return o.Issue == c.Issue && o.Sum == c.Sum && o.Go == c.Go && slices.Equal(o.Fair, c.Fair) && (o.Fair == nil) == (c.Fair == nil)
		}); i >= 0 {
			c = old.Issues[i]
		}
		// The pilot is not measured, so what a reader has against an issue does not matter.
		if c.Pilot, c.LeftOutByReader = slices.Contains(pilot, t.ID), ""; !c.Pilot {
			c.LeftOutByReader = reader[t.ID]
		}
		now.Issues = append(now.Issues, c)
	}
	if err := os.MkdirAll(filepath.Join(dir, "check"), 0o700); err != nil {
		return err
	}

	// If this run stops, results and a draw that no longer hold must be gone.
	if err := save(dir, now); err != nil {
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
		t.Fair = c.Fair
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
		got.Issue, got.Sum, got.Go, got.Fair, got.Pilot = c.Issue, c.Sum, c.Go, c.Fair, c.Pilot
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
	inPilot := 0
	leftOut := map[string]int{}
	for i, c := range now.Issues {
		if n := len(c.NotForFix); n > 0 && c.LeftOutByReader == "" {
			fmt.Fprintf(out, "%s: %d in fair.json not a stable test for the fix, see not_for_fix in tasks.json\n", c.Issue, n)
		}
		switch {
		case c.Pilot:
			inPilot++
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
	for _, reason := range []string{reasonReader, reasonDependency, reasonIncomplete, reasonNoPackage, reasonSlow,
		reasonService, reasonUnstable, reasonUnfair, reasonNoChange, reasonNewBox} {
		if n := leftOut[reason]; n > 0 {
			fmt.Fprintf(out, "%d left out: %s\n", n, reason)
		}
	}
	if inPilot > 0 {
		fmt.Fprintf(out, "%d for the pilot, not drawn\n", inPilot)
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

// checkTask finds out which tests of an issue can be used, and scores no change
// and the real fix with them.
func checkTask(ctx context.Context, t Task, log io.Writer) (Checked, error) {
	adds, err := addsDependency(ctx, t)
	if err != nil {
		return Checked{}, err
	}
	if adds {
		return Checked{LeftOut: reasonDependency}, nil
	}
	fix, err := git(ctx, t.Repo, nil, "diff", "--binary", t.Base, t.Fix)
	if err != nil {
		return Checked{}, err
	}
	c, err := findTests(ctx, t, fix, log)
	if err != nil || c.LeftOut != "" {
		return c, err
	}
	fmt.Fprintln(log, "=== no change, in a new container")
	t.MustPass, t.MustStillPass, t.Dropped = c.MustPass, c.MustStillPass, c.Dropped
	r, err := Score(ctx, t, nil, log)
	if err != nil {
		return Checked{}, err
	}
	// A panic can have hidden that a test passes without the fix, and scoring may
	// not run the test that panics.
	for _, id := range c.MustPass {
		if slices.Contains(r.Missing, id) {
			continue
		}
		c.MustStillPass = append(c.MustStillPass, id)
		if slices.Contains(t.Fair, fairName(id)) {
			c.NotForFix = append(c.NotForFix, fairName(id))
		}
	}
	slices.Sort(c.MustStillPass)
	if c.MustPass = r.Missing; len(c.MustPass) == 0 {
		c.LeftOut = reasonNoChange
		return c, nil
	}

	fmt.Fprintln(log, "=== the real fix, in a new container")
	t.MustPass, t.MustStillPass = c.MustPass, c.MustStillPass
	r, err = Score(ctx, t, fix, log)
	if err == nil && !r.Correct {
		c.LeftOut = reasonNewBox
	}
	return c, err
}

// findTests compares the code before the fix with the fixed code in one box.
func findTests(ctx context.Context, t Task, fix []byte, log io.Writer) (_ Checked, err error) {
	mods, err := modules(ctx, t)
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
	start, err := runTests(ctx, b, t, mods, nil, nil, coldLimit, log)
	if err != nil {
		return Checked{}, err
	}
	if start.stopped {
		return Checked{LeftOut: reasonIncomplete}, nil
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
		if last, err = runTests(ctx, b, t, mods, pkgs, nil, testLimit, log); err != nil {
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
		r, err := runTests(ctx, b, t, mods, pkgs, nil, testLimit, log)
		if err != nil {
			return Checked{}, err
		}
		before = append(before, r.states)
	}

	c := Checked{Command: command}
	c.MustPass, c.MustStillPass, c.Unstable = sortTests(start.states, before, fixed, t.Fair)
	if len(c.MustPass) > 0 {
		if c.MustPass, c.Dropped, c.NotForFix = onlyFair(c.MustPass, c.MustStillPass, t.Fair); len(c.MustPass) == 0 {
			c.LeftOut = reasonUnfair
		}
		return c, nil
	}
	c.LeftOut, c.NotForFix = reasonUnstable, t.Fair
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

// fairName is how fair.json names a test.
func fairName(id string) string { return strings.Replace(id, " ", ".", 1) }

// onlyFair keeps those of must that are in fair, or all if there is no such list.
// unknown gets what is only in fair. dropped gets the rest of must, but not a test
// with a subtest in kept or still, which could not run without it, and not the
// subtests of a fair test if fair names none of them: they belong to it.
func onlyFair(must, still, fair []string) (kept, dropped, unknown []string) {
	if fair == nil {
		return must, nil, nil
	}
	for _, id := range must {
		if slices.Contains(fair, fairName(id)) {
			kept = append(kept, id)
		}
	}
	for _, f := range fair {
		if !slices.ContainsFunc(must, func(id string) bool { return fairName(id) == f }) {
			unknown = append(unknown, f)
		}
	}
	belongs := func(id string) bool {
		parent := ""
		for _, f := range fair {
			if covers(f, fairName(id)) && len(f) > len(parent) {
				parent = f
			}
		}
		return parent != "" && !slices.ContainsFunc(fair, func(f string) bool { return f != parent && covers(parent, f) })
	}
	listed := slices.Concat(kept, still)
	for _, id := range must {
		if !belongs(id) && !slices.ContainsFunc(listed, func(l string) bool { return covers(id, l) }) {
			dropped = append(dropped, id)
		}
	}
	return kept, dropped, unknown
}

// sortTests compares the runs without the fix and those with it. must gets the
// tests that always fail before and always pass after, still those that always
// pass, and unstable those that change from run to run. A test that passed on
// Base, and only did not run beside the hidden tests, is an old one, unless fair
// has it and it never passed beside them.
func sortTests(base map[string]string, before, after []map[string]string, fair []string) (must, still, unstable []string) {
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
		case a == "pass" && slices.Contains(fair, fairName(id)) && !slices.ContainsFunc(before, func(run map[string]string) bool { return run[id] == "pass" }):
			must = append(must, id)
		case a == "pass" && base[id] == "pass" && !slices.ContainsFunc(before, func(run map[string]string) bool { return run[id] == "fail" }):
			still = append(still, id)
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
