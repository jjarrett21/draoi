package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gate"
	"github.com/jjarrett21/draoi/internal/proc"
	"github.com/jjarrett21/draoi/internal/store"
)

// on calls fn once when text has come, and then goes on with what it is given.
type on struct {
	text string
	fn   func()

	mu sync.Mutex
	b  strings.Builder
}

func (o *on) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.b.Write(p)
	if o.fn != nil && strings.Contains(o.b.String(), o.text) {
		o.fn()
		o.fn = nil
	}
	return len(p), nil
}

func (o *on) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

// holdsName takes a name as another task on this computer would.
func holdsName(t *testing.T, name string) (free func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	free, err := store.Use(ctx, []string{name}, func(string) {})
	if err != nil {
		t.Fatalf("%s is not free: %v", name, err)
	}
	return free
}

func usesLine(names ...string) string { return "uses:\n  - " + strings.Join(names, "\n  - ") + "\n" }

// alone fails, and leaves dir/clash, if another script has it at the same time.
func alone(dir, name string) string {
	return "mkdir " + dir + "/" + name + " || { touch " + dir + "/clash; echo two at once; exit 8; }\ntrap 'rmdir " + dir + "/" + name + "' EXIT\n"
}

func noClash(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "clash")); err == nil {
		t.Error("two had it at once")
	}
}

func TestUses_OneAtATime(t *testing.T) {
	t.Parallel()
	t.Run("two tasks", func(t *testing.T) {
		t.Parallel()
		shared := t.TempDir()
		root, dir := large(t, map[string]string{"a": usesLine("one-tasks"), "b": usesLine("one-tasks")}, "review: on\n", func(root string) {
			for _, task := range []string{"a", "b"} {
				write(t, filepath.Join(root, task+"_test.sh"), alone(shared, "it")+proofOf(task))
			}
			goalSays(t, root, "check: sh all_test.sh\nproof:\n  - all_test.sh\n")
			write(t, filepath.Join(root, "all_test.sh"), alone(shared, "it")+"echo all of it; test -f a/done\n")
		})
		// The first of the two builders stays until the other lane waits.
		build := func(me, other string) string {
			return alone(shared, "it") + "test -e " + dir + "/" + other + "-first || { touch " + dir + "/" + me + "-first; wait_for " + dir + "/" + other + "-Waiting; }\n" + makes(me)
		}
		look := alone(shared, "it") + finds(t)
		outcome, out, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{
			"a": {build("a", "b")}, "b": {build("b", "a")}, "a review": {look}, "b review": {look}, "final review": {look}}})
		noClash(t, shared)
		endsAs(t, outcome, Accepted, err)
		sound(t, root, "a", "b")
		if !strings.Contains(out, "[a] Waiting for one-tasks for task a: ") && !strings.Contains(out, "[b] Waiting for one-tasks for task b: ") {
			t.Error("nobody says that it waits")
		}
	})
	t.Run("two goals", func(t *testing.T) {
		t.Parallel()
		shared := t.TempDir()
		roots := []string{usesGoal(t, alone(shared, "it"), "true", "", "one-goals"), usesGoal(t, alone(shared, "it"), "true", "", "one-goals")}
		var group sync.WaitGroup
		for i, who := range [][2]string{{"x", "y"}, {"y", "x"}} {
			me, other, root := filepath.Join(shared, who[0]), filepath.Join(shared, who[1]), roots[i]
			group.Add(1)
			go func() {
				defer group.Done()
				out := &on{text: "Waiting for one-goals for task t: ", fn: func() { os.WriteFile(me+"-waits", nil, 0o600) }}
				c := &squad{scripts: map[string][]string{"the file": {alone(shared, "it") + "test -e " + other + "-first || { touch " + me + "-first; wait_for " + other + "-waits; }\n" + good}, "the file review": {finds(t)}}}
				outcome, err := runWithin(context.Background(), standard(), root, "g", noPersonal, use(c), out)
				if t.Log(out.String()); outcome != Accepted || err != nil {
					t.Errorf("%s: %q, %v", who[0], outcome, err)
				}
			}()
		}
		group.Wait()
		noClash(t, shared)
	})
}

// usesGoal is an approved goal of one task, which uses these names. before comes first in its
// proof.
func usesGoal(t *testing.T, before, goalCheck, setup string, names ...string) (root string) {
	t.Helper()
	root, _ = newRepo(t)
	write(t, filepath.Join(root, "proof_test.sh"), before+proof)
	write(t, filepath.Join(root, taskPath), strings.Replace(task("Make the file."), "owns:\n", usesLine(names...)+"owns:\n", 1))
	usesConfig(t, root, setup)
	write(t, filepath.Join(root, goalPath), "---\ncheck: "+goalCheck+"\n---\nThe goal.\n")
	mustApprove(t, root)
	return root
}

func usesConfig(t *testing.T, root, setup string) {
	t.Helper()
	cfg, err := json.Marshal(contract.Config{Agent: "fake", FakeScript: []string{"true"}, Setup: setup})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, ".draoi/config.json"), string(cfg))
}

func TestUses_NoDeadlock(t *testing.T) {
	t.Parallel()
	shared := t.TempDir()
	both := alone(shared, "p") // each of p and q alone is enough to tell
	root, dir := large(t, map[string]string{"a": usesLine("no-p", "no-q"), "b": usesLine("no-q", "no-p", "no-q"), "c": ""}, "review: on\n", func(root string) {
		write(t, filepath.Join(root, "a_test.sh"), both+proofOf("a"))
		write(t, filepath.Join(root, "b_test.sh"), both+proofOf("b"))
	})
	free := holdsName(t, "no-q") // so that both lanes wait at the start
	go func() {
		defer free()
		waitFor(t, filepath.Join(dir, "a-Waiting"))
		waitFor(t, filepath.Join(dir, "b-Waiting"))
	}()
	outcome, _, err := runLarge(t, context.Background(), root, dir, &squad{scripts: map[string][]string{
		"a": {both + makes("a")}, "b": {both + makes("b") + "touch b/bad\n", both + "rm -f b/bad\n"}, "c": {makes("c")},
		"a review": {both + finds(t)}, "b review": {both + finds(t)}, "c review": {finds(t)}}})
	noClash(t, shared)
	endsAs(t, outcome, Accepted, err)
	sound(t, root, "a", "b", "c")
}

// ambush has the next setup after a file dir/arm was made wait until the test has a name,
// which also shows that setup has none. Then it ends the goal's time: see until.
func ambush(dir string) string {
	return "if test -e " + dir + "/arm; then rm " + dir + "/arm; touch " + dir + "/want; i=0; while ! test -e " + dir + "/held; do i=$((i+1)); test $i -gt 6000 && exit 9; sleep 0.02; done; touch " + dir + "/late; fi"
}

// arms is a line of a script that sets the ambush, but only once, in the folder DIR.
const arms = "test -e DIR/held || touch DIR/arm; "

// waitEnds runs g with an ambush set, or that something in the run sets, and has the wait for
// name end. rerun says whether the goal then needs no more time. Then it runs g again with the
// name free, and requires that this accepts it.
func waitEnds(t *testing.T, root, dir, name string, interrupt, rerun bool, c *squad, look func()) (again *squad) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &on{text: "Waiting for " + name + " for ", fn: cancel}
	if !interrupt {
		setLimits(root, func(l *limits) { l.goal = until(dir + "/late") })
	}
	var free func()
	had := make(chan struct{})
	go func() {
		defer close(had)
		waitFor(t, filepath.Join(dir, "want"))
		var err error
		if free, err = store.Use(context.Background(), []string{name}, func(string) {}); err != nil {
			t.Error(err)
		}
		os.WriteFile(filepath.Join(dir, "held"), nil, 0o600)
	}()
	outcome, err := runWithin(ctx, limitsOf(root), root, "g", noPersonal, use(c), out)
	t.Logf("%s\n%v\n%s", out, err, report(t, root))
	if _, err := os.Stat(filepath.Join(dir, "want")); err != nil {
		t.Error("nothing set the ambush")
		write(t, filepath.Join(dir, "want"), "")
	}
	<-had
	if free == nil {
		t.FailNow()
	}
	if interrupt {
		if endsAs(t, outcome, "", err); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	} else {
		endsAs(t, outcome, OutOfBudget, err)
		next := "raise goal_minutes in GOAL.md"
		if rerun {
			next = "run \"draoi run g\" again once " + name + " is free\n"
		}
		wantAll(t, report(t, root), "Outcome: out_of_budget\nNext: "+next, "waited for "+name)
	}
	look()
	free()
	if err := os.Remove(filepath.Join(dir, "late")); err != nil {
		t.Fatal(err)
	}
	again = &squad{scripts: c.scripts}
	outcome, err = runWithin(context.Background(), limitsOf(root), root, "g", noPersonal, use(again), out)
	t.Logf("%s\n%v", out, err)
	endsAs(t, outcome, Accepted, err)
	return again
}

func TestUses_WaitEnds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		proof, goalCheck, builder, reviewer string // what comes first in each
		first, done                         bool   // armed before the run; that is of a goal already done
		status                              store.Status
		builds                              int // by the next run
	}{
		"baseline":           {first: true, status: store.Pending, builds: 1},
		"builder":            {proof: arms, status: store.Pending, builds: 1},
		"task check":         {builder: arms, status: store.Pending, builds: 1},
		"goal check":         {proof: "test ! -f src/done || " + arms, status: store.Verifying},
		"reviewer":           {goalCheck: arms, status: store.Verifying},
		"script":             {reviewer: arms, status: store.Verifying},
		"task check of done": {first: true, done: true, status: store.Accepted},
		"goal check of done": {proof: "test ! -f DIR/done || " + arms, done: true, status: store.Accepted},
	} {
		for how, interrupt := range map[string]bool{"limit": false, "interrupt": true} {
			t.Run(name+"/"+how, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				in := func(script string) string { return strings.ReplaceAll(script, "DIR", dir) }
				uses := "ends-" + strings.ReplaceAll(name, " ", "-") + "-" + how
				root := usesGoal(t, in(tc.proof), in(tc.goalCheck)+"true", ambush(dir), uses)
				os.Remove(filepath.Join(dir, "arm")) // of the approval
				c := &squad{scripts: map[string][]string{"the file": {in(tc.builder) + good}, "the file review": {finds(t)}}}
				if tc.reviewer != "" {
					c.scripts["the file review"] = []string{in(tc.reviewer) + finds(t, aBug("it is wrong", "exit 0")), finds(t)}
				}
				if tc.done {
					if outcome, err := runWithin(context.Background(), standard(), root, "g", noPersonal, use(c), &strings.Builder{}); outcome != Accepted {
						t.Fatal(outcome, err)
					}
					write(t, filepath.Join(dir, "done"), "")
				}
				if tc.first {
					write(t, filepath.Join(dir, "arm"), "")
				}
				again := waitEnds(t, root, dir, uses, interrupt, tc.done, c, func() {
					if !interrupt && tc.status == store.Verifying {
						wantAll(t, report(t, root), "Attempt 1 passed its check", ". Its work is kept as refs/draoi/g/t/1\n")
					}
					if st := state(t, root); st.Status != tc.status || st.Counted != 0 || st.PID != 0 || !interrupt && st.OverLimit != (tc.status == store.Verifying) {
						t.Errorf("state: %+v", st)
					}
					c.scripts["the file review"] = []string{finds(t)}
				})
				if n := again.starts("the file"); n != tc.builds {
					t.Errorf("the next run started %d builders", n)
				}
			})
		}
	}
}

// The same where a goal has several tasks. Only a uses something.
func TestUses_WaitEndsLarge(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		proofB, goalCheck, reviewerB string
		done                         bool
		joined                       []string
	}{
		"join":         {reviewerB: arms, joined: []string{"a"}},
		"goal check":   {proofB: "test ! -f all_test.sh || " + arms, joined: []string{"a", "b"}},
		"final review": {goalCheck: arms, joined: []string{"a", "b"}},
		"done":         {done: true, joined: []string{"a", "b"}},
	} {
		for how, interrupt := range map[string]bool{"limit": false, "interrupt": true} {
			t.Run(name+"/"+how, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				in := func(script string) string { return strings.ReplaceAll(script, "DIR", dir) }
				uses := "large-" + strings.ReplaceAll(name, " ", "-") + "-" + how
				root, _ := large(t, map[string]string{"a": usesLine(uses), "b": afterA}, "review: on\n", func(root string) {
					withProof(t)(root)
					usesConfig(t, root, ambush(dir))
					write(t, filepath.Join(root, "b_test.sh"), in(tc.proofB)+proofOf("b"))
					write(t, filepath.Join(root, "all_test.sh"), in(tc.goalCheck)+read(t, filepath.Join(root, "all_test.sh")))
				})
				if tc.done {
					outcome, _, err := runLarge(t, context.Background(), root, t.TempDir(), ab(nil))
					endsAs(t, outcome, Accepted, err)
					write(t, filepath.Join(dir, "arm"), "")
				}
				c := ab(map[string][]string{"b review": {in(tc.reviewerB) + finds(t)}})
				again := waitEnds(t, root, dir, uses, interrupt, tc.done || tc.reviewerB != "", c, func() {
					sound(t, root, tc.joined...)
					if b := taskState(t, root, "b"); b.Counted != 0 || b.Attempt != 1 {
						t.Errorf("b: %+v", b)
					}
				})
				sound(t, root, "a", "b")
				if again.starts("a") > 0 || again.starts("b") > 0 {
					t.Error("work was built again")
				}
			})
		}
	}
}

// The time limits of an attempt and of a check begin once the names are there, setup runs
// before that, and the names are given back when the last process is gone, also on a panic.
func TestUses_ForOneStep(t *testing.T) {
	t.Parallel()
	t.Run("agent", func(t *testing.T) {
		t.Parallel()
		root := usesGoal(t, "", "true", "", "step-agent")
		asked := 0
		setLimits(root, func(l *limits) {
			l.attempt = func(contract.Goal) time.Duration {
				asked++
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				if free, err := store.Use(ctx, []string{"step-agent"}, func(string) {}); err == nil {
					free()
					t.Error("the time of the attempt runs before it has the name")
				}
				return time.Hour
			}
		})
		c := &squad{scripts: map[string][]string{"the file": {good}, "the file review": {finds(t)}}}
		outcome, err := runWithin(context.Background(), limitsOf(root), root, "g", noPersonal, use(c), &strings.Builder{})
		endsAs(t, outcome, Accepted, err)
		if asked != 2 {
			t.Errorf("%d agents", asked)
		}
	})
	for name, boom := range map[string]bool{"check": false, "check that panics": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, marker := newRepo(t)
			git(t, root, "add", "-A")
			git(t, root, "commit", "-qm", "goal")
			_, cfg, err := contract.Load(root, "g")
			if err != nil {
				t.Fatal(err)
			}
			var held time.Time
			pid, frees := 0, 0
			ev, err := func() (ev store.Evidence, err error) {
				defer func() {
					if p := recover(); (p != nil) != boom {
						t.Errorf("panic: %v", p)
					}
				}()
				return gate.Check(context.Background(), mustFind(t, root), mustLoad(t, root), cfg, gate.CheckSpec{
					Kind: "task", Command: "sleep 600 & exit 3", Commit: "HEAD", Timeout: time.Minute,
					Hold: func(context.Context) (func(), error) {
						read(t, marker) // setup has run
						held = time.Now()
						return func() {
							if frees++; !boom && (pid == 0 || alive(pid) || syscall.Kill(-pid, 0) == nil) {
								t.Error("given back before the end")
							}
						}, nil
					},
					OnStart: func(p int) {
						if held.IsZero() {
							return // setup
						}
						if pid = p; boom {
							panic("boom")
						}
					},
				})
			}()
			if frees != 1 || err != nil || !boom && (ev.ExitCode != 3 || ev.Start.Before(held)) {
				t.Errorf("given back %d times, %+v, %v", frees, ev, err)
			}
		})
	}
}

// Finished work joins also when the goal's time or money is used up, one task after the other:
// a and b passed, and share a name, when their run was stopped.
func TestUses_FinishedWorkAtTheLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stopped, runs := large(t, map[string]string{"a": usesLine("fin-shared", "fin-other"), "b": usesLine("fin-shared"), "c": ""}, "budget_usd: 10\n", func(root string) {
		write(t, filepath.Join(root, "c_test.sh"), proofOf("c")+"if ls [ab]/done 2>/dev/null && ! test -f "+dir+"/free; then\n"+stays(dir, "check")+"fi\n")
		// Once there is a file meet, which names the folder of a run's signs, a check of one ends
		// only when the other lane has said that it waits, or that it is over.
		for me, other := range map[string]string{"a": "b", "b": "a"} {
			write(t, filepath.Join(root, me+"_test.sh"), "if test -e "+dir+"/meet; then d=$(cat "+dir+"/meet); i=0; until test -e $d/"+other+"-Waiting || test -e $d/"+other+"-the || test -e $d/"+other+"-Done; do i=$((i+1)); test $i -gt 6000 && exit 9; sleep 0.02; done; fi\n"+proofOf(me))
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &on{text: "Waiting for another task to join", fn: cancel}
	c := &squad{scripts: map[string][]string{"c": {makes("c")}}}
	for _, me := range []string{"a", "b"} {
		c.scripts[me] = []string{"wait_for " + runs + "/c-Done\n" + makes(me)}
	}
	signs := &signs{dir: runs}
	outcome, err := runWithin(ctx, standard(), stopped, "g", noPersonal, use(c), io.MultiWriter(out, signs))
	t.Logf("%s\n%v", out, err)
	endsAs(t, outcome, "", err)
	sound(t, stopped, "c")
	write(t, filepath.Join(dir, "free"), "")
	noTime := func(root string) { setLimits(root, func(l *limits) { l.goal = always(0) }) }
	goes := func(name string, f func(t *testing.T, root string)) {
		root := copyOf(t, stopped)
		for _, task := range []string{"a", "b"} {
			if st := taskState(t, root, task); st.Status != store.Verifying || st.Attempt != 1 {
				t.Fatalf("%s: %+v", task, st)
			}
		}
		t.Run(name, func(t *testing.T) { f(t, root) }) // not at once: they share the names
	}
	goes("time", func(t *testing.T, root string) {
		noTime(root)
		seen := t.TempDir()
		write(t, filepath.Join(dir, "meet"), seen)
		outcome, _, err := runLarge(t, context.Background(), root, seen, &squad{})
		endsAs(t, outcome, Accepted, err)
		os.Remove(filepath.Join(dir, "meet"))
		sound(t, root, "a", "b", "c")
	})
	goes("money", func(t *testing.T, root string) {
		changes(t, root, "c", func(st *store.TaskState) { st.CostUSD, st.CostKnown = 10, true })
		changes(t, root, store.Final, func(st *store.TaskState) { st.CostUSD, st.CostKnown = 10, true })
		again(t, root, Accepted)
		sound(t, root, "a", "b", "c")
	})
	goes("another goal has both", func(t *testing.T, root string) {
		noTime(root)
		free := holdsName(t, "fin-shared")
		for range 2 {
			again(t, root, OutOfBudget)
			sound(t, root, "c")
		}
		wantAll(t, report(t, root), "Next: run \"draoi run g\" again once fin-shared is free\n", "waited for fin-shared. Attempt 1 passed its check. The next approval keeps it if you change only limits, agents and \"review\"")
		free()
		again(t, root, Accepted)
		sound(t, root, "a", "b", "c")
	})
	goes("another goal has one", func(t *testing.T, root string) {
		noTime(root)
		free := holdsName(t, "fin-other")
		again(t, root, OutOfBudget)
		sound(t, root, "b", "c")
		wantAll(t, report(t, root), "again once fin-other is free\n", "waited for fin-other. ")
		free()
		again(t, root, Accepted)
		sound(t, root, "a", "b", "c")
	})
}

// All tasks have joined, and only the last checks are left, when the first check of a run
// has to wait for a name.
func TestUses_LastChecksAtTheLimit(t *testing.T) {
	t.Parallel()
	root, dir := large(t, map[string]string{"a": usesLine("last-taken"), "b": ""}, "review: on\n", nil)
	outcome, _, err := runLarge(t, context.Background(), root, dir, ab(nil))
	endsAs(t, outcome, Accepted, err)
	changes(t, root, store.Final, func(st *store.TaskState) { st.Status = store.Verifying }) // as if stopped
	setLimits(root, func(l *limits) { l.goal = always(0) })
	free := holdsName(t, "last-taken")
	again(t, root, OutOfBudget)
	wantAll(t, report(t, root), "Next: run \"draoi run g\" again once last-taken is free\n")
	free()
	again(t, root, Accepted)
}

// approve and verify have no limit, so only Ctrl-C ends their wait.
func TestUses_ApproveAndVerify(t *testing.T) {
	t.Parallel()
	root := usesGoal(t, "", "true", "", "ask-it")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "goal")
	approval := func(ctx context.Context, out *on) error {
		return Approve(ctx, root, "g", contract.Personal{}, strings.NewReader("y\n"), out)
	}
	verify := func(ctx context.Context, out *on) error {
		_, err := Verify(ctx, root, "g", out)
		return err
	}
	for _, step := range []struct {
		who string
		do  func(context.Context, *on) error
	}{{"task t", approval}, {"task t", verify}} {
		free := holdsName(t, "ask-it")
		ctx, cancel := context.WithCancel(context.Background())
		out := &on{text: "Waiting for ask-it for " + step.who + ": ", fn: cancel}
		if err := step.do(ctx, out); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v\n%s", err, out)
		}
		cancel()
		out = &on{text: "Waiting for ask-it for " + step.who + ": ", fn: free}
		if err := step.do(context.Background(), out); err != nil || out.fn != nil {
			t.Errorf("err = %v\n%s", err, out)
		}
	}
	holdsName(t, "ask-it")()
}

// The goal check has the names of all tasks.
func TestUses_VerifyGoalCheck(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, _ := large(t, map[string]string{"a": usesLine("goal-a"), "b": usesLine("goal-b")}, "", func(root string) {
		goalSays(t, root, "check: touch "+dir+"/ran\n")
		write(t, filepath.Join(root, "b_test.sh"), strings.ReplaceAll(arms, "DIR", dir)+proofOf("b"))
		usesConfig(t, root, ambush(dir))
	})
	os.Remove(filepath.Join(dir, "arm"))
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "goal")
	had := make(chan func())
	go func() {
		waitFor(t, filepath.Join(dir, "want"))
		free, err := store.Use(context.Background(), []string{"goal-a"}, func(string) {})
		if err != nil {
			t.Error(err)
		}
		os.WriteFile(filepath.Join(dir, "held"), nil, 0o600)
		had <- free
	}()
	out := &on{text: "Waiting for goal-a for the goal check: ", fn: func() { (<-had)() }}
	if passed, err := Verify(context.Background(), root, "g", out); passed || err != nil || out.fn != nil {
		t.Errorf("%v, %v\n%s", passed, err, out)
	}
	waitFor(t, filepath.Join(dir, "ran"))
}

// A panic in a lane, and a kill of the program while its agent stays alive.
func TestUses_FreedByKill(t *testing.T) {
	t.Parallel()
	t.Run("panic", func(t *testing.T) {
		t.Parallel()
		// In a process that collects no garbage, which would close a lock file that is forgotten.
		if os.Getenv("GOGC") != "off" {
			cmd := exec.Command(os.Args[0], "-test.run=^TestUses_FreedByKill$/^panic$", "-test.v")
			cmd.Env = append(os.Environ(), "GOGC=off")
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestUses_FreedByKill/panic") {
				t.Errorf("%v\n%s", err, out)
			}
			return
		}
		root, dir := large(t, map[string]string{"a": usesLine("freed-panic"), "b": ""}, "", nil)
		c := &squad{scripts: map[string][]string{"a": {stays(dir, "a")}, "b": {makes("b")}}}
		c.started = func(task string) {
			if task == "a" {
				waitFor(t, filepath.Join(dir, "a-pid"))
				panic("boom")
			}
		}
		outcome, _, err := runLarge(t, context.Background(), root, dir, c)
		endsAs(t, outcome, "", err)
		wantAll(t, err.Error(), "boom")
		holdsName(t, "freed-panic")()
	})
	t.Run("kill", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		root := usesGoal(t, "", "true", "", "freed-kill")
		cfg, _ := json.Marshal(contract.Config{Agent: "fake", FakeScript: []string{stays(dir, "agent")}})
		write(t, filepath.Join(root, ".draoi/config.json"), string(cfg))
		mustApprove(t, root)
		cmd := draoi(t, root, "run", "g")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, filepath.Join(dir, "agent-pid"))
		st := withPID(t, root, "t") // it can be on record a little later than it runs
		t.Cleanup(func() { proc.KillGroup(st.PID, st.PIDStart) })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := store.Use(ctx, []string{"freed-kill"}, func(string) {}); !errors.Is(err, context.Canceled) {
			t.Errorf("the run does not have the name: %v", err)
		}
		cmd.Process.Kill()
		cmd.Wait()
		holdsName(t, "freed-kill")()
		if !alive(st.PID) {
			t.Error("the agent is gone, so this proves nothing")
		}
	})
}

func TestUses_NoneMakesNothing(t *testing.T) {
	t.Parallel()
	for name, uses := range map[string]bool{"none": false, "one": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := newRepo(t)
			if uses {
				write(t, filepath.Join(root, taskPath), strings.Replace(task("Make the file."), "owns:\n", usesLine("made")+"owns:\n", 1))
			}
			git(t, root, "add", "-A")
			git(t, root, "commit", "-qm", "goal")
			home := t.TempDir()
			cmd := draoi(t, root, "verify", "g")
			cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+home)
			wantExit(t, cmd, 1, "task check: failed")
			if _, err := os.Stat(filepath.Join(home, "draoi/uses")); (err == nil) != uses {
				t.Errorf("the folder: %v", err)
			}
		})
	}
}
