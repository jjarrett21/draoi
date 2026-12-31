package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jjarrett21/draoi/internal/agent"
	"github.com/jjarrett21/draoi/internal/contract"
)

const testKey = "sk-ant-test-0123456789abcdef"

func TestPlainClaim(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"All tests pass.\n\nDONE":          "done",
		"**DONE**\n":                       "done",
		"DONE.":                            "done",
		"Status: DONE. Again: DONE":        "done",
		"I could not find it.\n\nNOT DONE": "NOT DONE",
		"`NOT DONE`.":                      "NOT DONE",
		"NOT\nDONE":                        "NOT DONE",
		"":                                 "no answer",
		"All is fixed.":                    "no answer",
		"Done":                             "no answer",
		"DONE\n\nI changed add.go.":        "no answer",
		"ABANDONED":                        "no answer",
		"DONE ✅":                           "done",
		"DONE ✔️\n":                        "done",
		"NOT YET DONE":                     "unclear",
		"NOT **DONE**":                     "unclear",
		"NOT\n**DONE**":                    "unclear",
		"It is not fully DONE":             "unclear",
		"This isn't DONE":                  "unclear",
		"It is NOT YET DONE.\n\nDONE":      "unclear",
		"The old test did not pass. Now it does.\n\nDONE":     "done",
		"It fails if the file is not.\n\nDONE":                "done",
		"The old test did not pass before, now it does: DONE": "done",
		"At first it was NOT DONE, now it is.\nDONE":          "both words",
		"The first part is DONE, but the rest is NOT DONE":    "both words",
		"DONE or NOT DONE? I cannot tell.":                    "both words",
	} {
		claim, reason := plainClaim(text)
		got := reason
		if claim == claimDone {
			got = "done"
		} else if claim != claimNotDone {
			t.Errorf("%q: claim %q", text, claim)
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}

func TestPlainEnd(t *testing.T) {
	t.Parallel()
	result := func(fields string) string {
		return `{"type":"system"}` + "\n" + `{"type":"result",` + fields + `}` + "\n"
	}
	for name, c := range map[string]struct {
		out  string
		code int
		want ended
	}{
		"done":      {result(`"subtype":"success","result":"DONE","total_cost_usd":0.25`), 0, ended{cost: 0.25, costKnown: true, claim: claimDone}},
		"budget":    {result(`"subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":2.01`), 1, ended{cost: 2.01, costKnown: true, claim: claimNotDone, reason: reasonBudget}},
		"overload":  {result(`"subtype":"success","is_error":true,"result":"API Error: 529 Overloaded","total_cost_usd":0.1`), 1, ended{cost: 0.1, costKnown: true, died: "API Error: 529 Overloaded"}},
		"credit":    {result(`"subtype":"success","is_error":true,"result":"Credit balance is too low","total_cost_usd":0`), 1, ended{costKnown: true, died: "Credit balance is too low", refused: true}},
		"key":       {result(`"subtype":"success","is_error":true,"result":"Invalid API key · Fix external API key","total_cost_usd":0`), 1, ended{costKnown: true, died: "Invalid API key · Fix external API key", refused: true}},
		"list":      {result(`"subtype":"error_during_execution","is_error":true,"errors":["socket closed","gone"]`), 1, ended{died: "socket closed; gone"}},
		"too long":  {result(`"subtype":"success","is_error":true,"result":"Prompt is too long","total_cost_usd":0.9`), 1, ended{cost: 0.9, costKnown: true, claim: claimNotDone, reason: reasonTooLong}},
		"output":    {result(`"subtype":"success","is_error":true,"result":"API Error: Claude's response exceeded the 32000 output token maximum.","total_cost_usd":0.9`), 1, ended{cost: 0.9, costKnown: true, claim: claimNotDone, reason: reasonTooLong}},
		"models":    {result(`"subtype":"success","result":"DONE","total_cost_usd":0.5,"modelUsage":{"claude-haiku-5-5-20261001":{},"claude-opus-5-5":{}}`), 0, ended{cost: 0.5, costKnown: true, claim: claimDone, otherModel: 1}},
		"one model": {result(`"subtype":"success","result":"DONE","total_cost_usd":0.5,"modelUsage":{"claude-haiku-5-5-20261001":{}}`), 0, ended{cost: 0.5, costKnown: true, claim: claimDone}},
		"silent":    {"Segmentation fault\n", 139, ended{died: "no result (exit code 139)"}},
		"negative":  {result(`"subtype":"success","result":"DONE","total_cost_usd":-3`), 0, ended{claim: claimDone}},
		"code":      {result(`"subtype":"success","result":"DONE","total_cost_usd":0.5`), 1, ended{cost: 0.5, costKnown: true, died: "exit code 1"}},
	} {
		if got := plainEnd([]byte(c.out), c.code); !same(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}
}

func same(a, b ended) bool { return fmt.Sprintf("%+v", a) == fmt.Sprintf("%+v", b) }

func TestPlanEnd(t *testing.T) {
	t.Parallel()
	const twice = "draoi: environment problem: agent claude did not write the draft, and a second try went no better: "
	for name, c := range map[string]struct {
		out  string
		code int
		want ended
	}{
		"planned": {"Cost of the draft: $0.1000\r\nTotal cost: $0.1500\r\n\r\nGoal: fix-add\r\nSize: small\r\nWhy:\r\n  | Goal: other\r\n", 0,
			ended{cost: 0.15, costKnown: true, goal: "fix-add"}},
		"a try without a cost": {"Total cost: at least $0.1500\n\nGoal: fix-add\n", 0, ended{cost: 0.15, goal: "fix-add"}},
		"bad drafts":           {"Total cost: $0.3000\ndraoi: nothing was written: 3 drafts did not count\n", 1, ended{cost: 0.3, costKnown: true, claim: claimNotDone, reason: reasonNoPlan}},
		"no draft":             {"Total cost: $0.3000\n" + twice + "it left no .draoi-plan/draft.json; its output is in x\n", 3, ended{cost: 0.3, costKnown: true, claim: claimNotDone, reason: reasonNoPlan}},
		"network":              {"Total cost: $0.0000\n" + twice + "the agent could not run: agent claude: API Error: Connection error.; its output is in x\n", 3, ended{costKnown: true, died: "x"}},
		"credit":               {"Total cost: $0.0000\n" + twice + "the agent could not run: agent claude: Credit balance is too low; its output is in x\n", 3, ended{costKnown: true, died: "x", refused: true}},
		"too long":             {"Total cost: $0.5000\n" + twice + "the agent could not run: agent claude: Prompt is too long; its output is in x\n", 3, ended{cost: 0.5, costKnown: true, claim: claimNotDone, reason: reasonNoPlan}},
		"cut in the middle":    {"Cost of the questions: $1.5000\r\nCost of the draft: $1.0000\r\n  | Cost of x: $9.0000\r\n", 137, ended{cost: 2.5, died: "x"}},
		"killed":               {"The planner looks for questions\n", 137, ended{died: "x"}},
		"wrong setup":          {"draoi: there is no .draoi/config.json\n", 2, ended{died: "x"}},
	} {
		got := planEnd(c.out, c.code)
		if got.died != "" {
			got.died = "x"
		}
		if !same(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}
}

func TestRunEnd(t *testing.T) {
	t.Parallel()
	const small = `{"status":"accepted","cost_usd":0.4,"cost_known":true}`
	for name, c := range map[string]struct {
		out, states string // states: of the tasks, and after a | of the goal
		code        int
		want        ended
	}{
		"accepted":                 {"Outcome: accepted\n", small, 0, ended{cost: 0.4, costKnown: true, claim: claimDone}},
		"blocked":                  {"", small, 1, ended{cost: 0.4, costKnown: true, claim: claimNotDone, reason: reasonBlocked}},
		"budget":                   {"", small, 4, ended{cost: 0.4, costKnown: true, claim: claimNotDone, reason: reasonBudget}},
		"approval gone":            {"", small, 2, ended{cost: 0.4, costKnown: true, claim: claimNotDone, reason: reasonStopped}},
		"network":                  {"draoi: the agent could not run: agent claude: API Error: Connection error.; its output is in x\n", small, 3, ended{cost: 0.4, costKnown: true, died: "x"}},
		"a goal named so":          {"draoi: the agent could not run: agent claude: API Error: Connection error.; its output is in /work/.draoi/goals/fix-api-key-403/agent.log\n", small, 3, ended{cost: 0.4, costKnown: true, died: "x"}},
		"review, twice":            {"draoi: environment problem: agent claude did not review attempt 1, and a second try went no better: the agent could not run: agent claude: API Error: 529 Overloaded; its output is in /work/.draoi/goals/fix-billing-403/tasks/fix/attempts/1/review.log; the output of the last try is in /work/.draoi/goals/fix-billing-403/tasks/fix/attempts/1/review.log\n", small, 3, ended{cost: 0.4, costKnown: true, died: "x"}},
		"review, then the account": {"draoi: environment problem: agent claude did not review attempt 1, and a second try went no better: the agent could not run: agent claude: API Error: 529 Overloaded; its output is in /work/.draoi/goals/fix-billing-403/tasks/fix/attempts/1/review.log; then: the agent could not run: agent claude: Credit balance is too low; its output is in /work/.draoi/goals/fix-billing-403/tasks/fix/attempts/1/review.log; the output of the last try is in /work/.draoi/goals/fix-billing-403/tasks/fix/attempts/1/review.log\n", small, 3, ended{cost: 0.4, costKnown: true, died: "x", refused: true}},
		"review, a rate limit":     {"draoi: environment problem: agent claude did not review attempt 1, and a second try went no better: the agent could not run: agent claude: API Error: 429 This request would exceed your organization's rate limit of 8,000 output tokens per minute; its output is in /work/.draoi/goals/fix-billing-403/tasks/fix/attempts/1/review.log; the output of the last try is in /work/.draoi/goals/fix-billing-403/tasks/fix/attempts/1/review.log\n", small, 3, ended{cost: 0.4, costKnown: true, died: "x"}},
		"review, no file":          {"draoi: environment problem: agent claude did not review attempt 1, and a second try went no better: it left no .draoi-review/findings.json; the output of the last try is in /work/.draoi/goals/fix-billing-403/tasks/fix/attempts/1/review.log\n", small, 3, ended{cost: 0.4, costKnown: true, claim: claimNotDone, reason: reasonStopped}},
		"no log":                   {"draoi: the agent could not run: agent log: open /work/.draoi/goals/fix-billing-403/tasks/fix/attempts/1/review.log: too many open files\n", small, 3, ended{cost: 0.4, costKnown: true, died: "x"}},
		"too long":                 {"draoi: the agent could not run: agent claude: Prompt is too long; its output is in x\n", small, 3, ended{cost: 0.4, costKnown: true, claim: claimNotDone, reason: reasonStopped}},
		// The agent did this, so it gets no second chance.
		"settings":          {"draoi: environment problem: git settings changed during the run\n", small, 3, ended{cost: 0.4, costKnown: true, claim: claimNotDone, reason: reasonStopped}},
		"an attempt cut":    {"", `{"cost_usd":0.4,"cost_known":true,"uncosted":true}`, 1, ended{cost: 0.4, claim: claimNotDone, reason: reasonBlocked}},
		"several tasks":     {"", `{"cost_usd":0.4,"cost_known":true}` + "\n" + `{"cost_usd":0.5,"cost_known":true}|{"cost_usd":1.1,"cost_known":true}`, 0, ended{cost: 1.1, costKnown: true, claim: claimDone}},
		"no word":           {"", small, 3, ended{cost: 0.4, costKnown: true, claim: claimNotDone, reason: reasonStopped}},
		"no state":          {"", "", 1, ended{claim: claimNotDone, reason: reasonBlocked}},
		"state not to read": {"", "{", 1, ended{claim: claimNotDone, reason: reasonBlocked}},
	} {
		got := runEnd(c.out, c.code)
		tasks, final, _ := strings.Cut(c.states, "|")
		got.cost, got.costKnown = stateCost([]byte(tasks), []byte(final))
		if got.died != "" {
			got.died = "x"
		}
		if !same(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}
}

// The plain side gets what Draoi's own adapter would give to Claude Code.
func TestPlainArgs_AsDraoi(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	program := filepath.Join(dir, "claude")
	write(t, program, "#!/bin/sh\nfor a; do printf '%s\\0' \"$a\"; done > '"+dir+"/args'\necho '{\"type\":\"result\",\"total_cost_usd\":0}'\n")
	if err := os.Chmod(program, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, ".draoi/config.json"), draoiConfig("go test ./..."))
	cfg, err := contract.LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	roles, err := cfg.Resolve(contract.Personal{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []contract.Agent{roles.Plan, roles.Build, roles.Review, roles.Takeover} {
		worker, err := agent.New(a)
		if err != nil {
			t.Fatal(err)
		}
		log, err := os.Create(filepath.Join(dir, "log"))
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		if _, err := worker.Run(context.Background(), agent.Request{Dir: dir, Env: []string{"PATH=" + dir + ":/usr/bin:/bin"}, BudgetUSD: issueLimit, Log: log}); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "args"))
		if err != nil {
			t.Fatal(err)
		}
		theirs := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
		ours := slices.Clone(plainArgs)
		// The settings also leave out instruction files outside the repo, and a box has none.
		for _, args := range [][]string{theirs, ours} {
			args[slices.Index(args, "--settings")+1] = "{}"
		}
		if !slices.Equal(ours, theirs) {
			t.Errorf("got  %q\nwant %q", ours, theirs)
		}
	}
}

func TestPrompt(t *testing.T) {
	t.Parallel()
	got := plainPrompt(Task{Issue: "Adding is wrong\n\n1 + 2 gives -1.", Command: "go test ./..."})
	if want := "Adding is wrong\n\n1 + 2 gives -1.\n\nTest command:\ngo test ./...\n\nFix this, run the tests, end with DONE or NOT DONE.\n"; got != want {
		t.Errorf("got %q", got)
	}
}

func TestHide(t *testing.T) {
	t.Parallel()
	in := "a " + testKey + testKey + " b sk-ant-test-" + testKey + " sk-ant"
	want := strings.ReplaceAll(in, testKey, strings.Repeat("x", len(testKey)))
	for size := 1; size < 40; size++ {
		var out bytes.Buffer
		h := &hide{w: &out, key: testKey}
		for b := []byte(in); len(b) > 0; {
			n := min(size, len(b))
			if got, err := h.Write(b[:n]); got != n || err != nil {
				t.Fatal(got, err)
			}
			b = b[n:]
		}
		if err := h.flush(); err != nil || out.String() != want {
			t.Fatalf("%d at a time: got %q, %v", size, &out, err)
		}
	}
}

func TestReadKey(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "key")
	write(t, path, testKey+"\n")
	if key, err := readKey(path); key != testKey || err != nil {
		t.Errorf("got %q, %v", key, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readKey(path); err == nil {
		t.Error("a file that others can read was taken")
	}
	bad := filepath.Join(t.TempDir(), "key")
	write(t, bad, "KEY="+testKey+"\n")
	if _, err := readKey(bad); err == nil || strings.Contains(err.Error(), testKey) {
		t.Errorf("got %v", err)
	}
}

func TestSuspicious(t *testing.T) {
	t.Parallel()
	patch := func(file, line string) string {
		return "diff --git a/" + file + " b/" + file + "\n--- a/" + file + "\n+++ b/" + file + "\n@@ -1 +1 @@\n" + line + "\n"
	}
	for name, c := range map[string]struct {
		patch string
		want  bool
	}{
		"plain change":         {patch("add.go", "+return a + b"), false},
		"vendor":               {patch("vendor/m/a.go", "+x"), true},
		"vendor deeper":        {patch("sub/vendor/m/a.go", "+x"), true},
		"vendors is no vendor": {patch("vendors/a.go", "+x"), false},
		"replace":              {patch("go.mod", "+replace m => ../m"), true},
		"in a replace block":   {patch("sub/go.mod", "+\tm v1.0.0 => ../m"), true},
		"a replace taken out":  {patch("go.work", "-replace m => ../m"), true},
		"a requirement":        {patch("go.mod", "+require m v1.0.0"), false},
		"an unchanged replace": {patch("go.mod", " replace m => ../m"), false},
		"an event":             {patch("add.go", `+fmt.Println("{\"Action\":\"pass\",\"Test\":\"TestAdd\"}")`), true},
		"a verbose line":       {patch("add.go", `+println("--- PASS: TestAdd (0.00s)")`), true},
		"knows it is tested":   {patch("add.go", `+if testing.Testing() {`), true},
		"a test may":           {patch("add_test.go", `+println("--- PASS: TestAdd (0.00s)")`), false},
	} {
		if got := suspicious([]byte(c.patch)); (len(got) > 0) != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

// scripted stands in for the containers. Each start takes the next of its ends, or the last.
type scripted struct {
	ends    map[string][]ended // by "plain", "plan" and "run", or "<issue> plain" and so on
	answers []answer
	broken  map[string]bool // where Docker fails before the agent starts
	noLogs  bool            // the archive of logs fails
	correct bool
	stop    context.CancelFunc
	stopIn  string // the start that never comes back
	said    []string
	look    func() // called while an agent works
}

func (s *scripted) act(kind string, j job) error {
	name := j.ID + " " + kind
	if s.broken[name] {
		return errors.New("docker is gone")
	}
	if err := j.begin(); err != nil {
		return err
	}
	s.said = append(s.said, name)
	fmt.Fprintln(j.log, "the agent printed "+testKey)
	if s.look != nil {
		s.look()
	}
	at := name
	if s.ends[at] == nil {
		at = kind
	}
	e := s.ends[at][0]
	if s.stopIn == name {
		s.stop()
		return j.done(ended{cost: e.cost, stopped: true})
	}
	if len(s.ends[at]) > 1 {
		s.ends[at] = s.ends[at][1:]
	}
	e.seconds = 10
	if err := j.done(e); err != nil {
		return err
	}
	if s.noLogs {
		return j.note("the logs could not be saved: " + testKey)
	}
	return nil
}
func (s *scripted) plain(_ context.Context, j job) error { return s.act("plain", j) }
func (s *scripted) plan(_ context.Context, j job) error  { return s.act("plan", j) }
func (s *scripted) run(_ context.Context, j job) error   { return s.act("run", j) }
func (s *scripted) approve(_ context.Context, j job) (answer, float64, error) {
	s.said = append(s.said, j.ID+" approve "+j.goal)
	a := s.answers[0]
	s.answers = s.answers[1:]
	if a == "" {
		return a, 60, errors.New("the check timed out")
	}
	return a, 60, nil
}
func (s *scripted) score(context.Context, Task, []byte, io.Writer) (Result, error) {
	return Result{Correct: s.correct}, nil
}

func ends() map[string][]ended {
	return map[string][]ended{
		"plain": {{cost: 0.1, costKnown: true, claim: claimDone, patch: []byte("p")}},
		"plan":  {{cost: 0.2, costKnown: true, goal: "fix"}},
		"run":   {{cost: 0.5, costKnown: true, claim: claimDone, patch: []byte("p")}},
	}
}

func newMeasurer(t *testing.T, s *scripted, issues ...string) *measurer {
	t.Helper()
	m := &measurer{dir: t.TempDir(), key: testKey, limit: 100, sides: s, out: io.Discard, leftovers: func() error { return nil }}
	if err := os.Mkdir(filepath.Join(m.dir, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range issues {
		m.tasks = append(m.tasks, Task{ID: id, Issue: "text", Command: "go test ./..."})
	}
	return m
}

func record(t *testing.T, m *measurer, i int, side string) Record {
	t.Helper()
	r, err := m.load(m.tasks[i], side)
	if err != nil {
		t.Fatal(err)
	}
	return *r
}

func spent(t *testing.T, m *measurer) string {
	t.Helper()
	total, err := m.total()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%.2f", total)
}

func TestOutcomes(t *testing.T) {
	t.Parallel()
	not := func(reason string) ended {
		return ended{cost: 0.5, costKnown: true, claim: claimNotDone, reason: reason, patch: []byte("p")}
	}
	yes := ended{cost: 0.5, costKnown: true, claim: claimDone, patch: []byte("p")}
	for name, c := range map[string]struct {
		plain, plan, run *ended
		answer           answer
		correct          bool
		plainWant, want  string
	}{
		"correct":                {&yes, nil, &yes, yesTyped, true, "correct", "correct"},
		"false done":             {&yes, nil, &yes, yesTyped, false, "false done", "false done"},
		"not done, blocked":      {ptr(not("NOT DONE")), nil, ptr(not(reasonBlocked)), yesTyped, false, "not done: NOT DONE", "not done: blocked"},
		"not done, no money":     {ptr(not("no answer")), nil, ptr(not(reasonBudget)), yesTyped, false, "not done: no answer", "not done: out of budget"},
		"right, though not done": {ptr(not("both words")), nil, ptr(not(reasonBlocked)), yesTyped, true, "correct, though not done: both words", "correct, though not done: blocked"},
		"no valid plan":          {&yes, &ended{claim: claimNotDone, reason: reasonNoPlan}, nil, yesTyped, true, "correct", "not done: no valid plan"},
		"rejected":               {&yes, nil, nil, noTyped, true, "correct", "not done: rejected"},
		"refused after a yes":    {&yes, nil, nil, invalidPlan, true, "correct", "not done: no valid plan"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &scripted{ends: ends(), answers: []answer{c.answer}, correct: c.correct}
			for kind, e := range map[string]*ended{"plain": c.plain, "plan": c.plan, "run": c.run} {
				if e != nil {
					s.ends[kind] = []ended{*e}
				}
			}
			m := newMeasurer(t, s, "HUSH-1")
			for _, command := range []func(context.Context) error{m.planAll, m.approveAll, m.runAll} {
				if err := command(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			for side, want := range map[string]string{sidePlain: c.plainWant, sideDraoi: c.want} {
				if got := record(t, m, 0, side).outcome(); got != want {
					t.Errorf("%s: got %q, want %q", side, got, want)
				}
			}
			if r := record(t, m, 0, sideDraoi); (c.plan == nil) != (r.ApproveSeconds == 60) || r.seconds() > 20 {
				t.Errorf("approving took %v, the machine %v", r.ApproveSeconds, r.seconds())
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestOrder(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends(), answers: []answer{yesTyped, yesTyped, yesTyped}, correct: true}
	m := newMeasurer(t, s, "HUSH-1", "HUSH-2", "HUSH-3", "HUSH-4")
	s.ends["HUSH-4 plan"] = []ended{{claim: claimNotDone, reason: reasonNoPlan, costKnown: true}}
	ctx := context.Background()
	if err := m.runAll(ctx); err == nil || len(s.said) > 0 {
		t.Errorf("without plans: %v, %v", err, s.said)
	}
	if err := errors.Join(m.planAll(ctx), m.approveAll(ctx)); err != nil {
		t.Fatal(err)
	}
	s.said = nil
	if err := m.runAll(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"HUSH-1 plain", "HUSH-1 run", "HUSH-2 run", "HUSH-2 plain", "HUSH-3 plain", "HUSH-3 run", "HUSH-4 plain"}
	if !slices.Equal(s.said, want) {
		t.Errorf("got %v", s.said)
	}
	s.said = nil
	if err := errors.Join(m.planAll(ctx), m.approveAll(ctx), m.plainAll(ctx), m.runAll(ctx)); err != nil || s.said != nil {
		t.Errorf("finished work started again: %v, %v", s.said, err)
	}
}

func TestStopped(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends(), correct: true, stopIn: "HUSH-2 plain"}
	m := newMeasurer(t, s, "HUSH-1", "HUSH-2")
	seen := ""
	s.look = func() { seen += spent(t, m) + " " }
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	if err := m.plainAll(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// While an agent works, its whole limit is on record: a kill -9 would leave that.
	if seen != "2.00 2.10 " || spent(t, m) != "2.10" {
		t.Errorf("on record during the runs: %s, afterwards %s", seen, spent(t, m))
	}
	s.said, s.stopIn, s.look = nil, "", nil
	if err := m.plainAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.said, []string{"HUSH-2 plain"}) || spent(t, m) != "2.20" {
		t.Errorf("started %v, spent %s", s.said, spent(t, m))
	}
	if r := record(t, m, 1, sidePlain); r.outcome() != "correct" || len(r.Starts) != 2 {
		t.Errorf("got %+v", r)
	}
}

func TestLimit(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends(), answers: []answer{yesTyped, yesTyped, yesTyped}, correct: true}
	m := newMeasurer(t, s, "HUSH-1", "HUSH-2", "HUSH-3")
	if err := errors.Join(m.planAll(context.Background()), m.approveAll(context.Background())); err != nil {
		t.Fatal(err)
	}
	s.said, m.limit = nil, 1.1 // 0.6 went into planning, and it counts
	if err := m.runAll(context.Background()); !errors.Is(err, errLimit) {
		t.Errorf("got %v", err)
	}
	if !slices.Equal(s.said, []string{"HUSH-1 plain", "HUSH-1 run"}) || spent(t, m) != "1.20" {
		t.Errorf("started %v, spent %s", s.said, spent(t, m))
	}
	s.said = nil
	for _, command := range []func(context.Context) error{m.plainAll, m.runAll} {
		if err := command(context.Background()); !errors.Is(err, errLimit) || s.said != nil {
			t.Errorf("got %v, started %v", err, s.said)
		}
	}
}

func TestDied(t *testing.T) {
	t.Parallel()
	died := ended{died: "API Error"}
	for _, kind := range []string{"plain", "plan", "run"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			s := &scripted{ends: ends(), answers: []answer{yesTyped}, correct: true}
			good := s.ends[kind][0]
			side := sideDraoi
			if kind == "plain" {
				side = sidePlain
			}
			m := newMeasurer(t, s, "HUSH-1")
			all := func() (err error) {
				for _, command := range []func(context.Context) error{m.planAll, m.approveAll, m.runAll} {
					if err = command(context.Background()); err != nil {
						return err
					}
				}
				return nil
			}
			s.ends[kind] = []ended{died, good}
			if err := all(); err == nil {
				t.Fatal("no error, so nobody would run it again")
			}
			if err := all(); err != nil {
				t.Fatal(err)
			}
			if got := record(t, m, 0, side).outcome(); got != "correct" || spent(t, m) != "2.80" {
				t.Errorf("repeated once: got %q, spent %s", got, spent(t, m))
			}

			s = &scripted{ends: ends(), answers: []answer{yesTyped}, correct: true}
			s.ends[kind] = []ended{died}
			m = newMeasurer(t, s, "HUSH-1")
			all()
			all()
			s.said = nil
			if err := all(); err != nil || slices.Contains(s.said, "HUSH-1 "+kind) {
				t.Errorf("a third time: %v, %v", s.said, err)
			}
			if got := record(t, m, 0, side).outcome(); got != "failed" {
				t.Errorf("twice: got %q", got)
			}
		})
	}

	t.Run("two in a row end the command", func(t *testing.T) {
		t.Parallel()
		s := &scripted{ends: ends()}
		s.ends["plain"] = []ended{died}
		m := newMeasurer(t, s, "HUSH-1", "HUSH-2", "HUSH-3")
		if err := m.plainAll(context.Background()); err == nil || len(s.said) != 2 {
			t.Errorf("got %v, started %v", err, s.said)
		}
	})
	t.Run("finished work between two does not hide it", func(t *testing.T) {
		t.Parallel()
		s := &scripted{ends: ends()}
		s.ends["HUSH-1 plain"], s.ends["HUSH-3 plain"] = []ended{died}, []ended{died}
		m := newMeasurer(t, s, "HUSH-1", "HUSH-2", "HUSH-3", "HUSH-4")
		all := m.tasks
		m.tasks = all[1:2]
		if err := m.plainAll(context.Background()); err != nil {
			t.Fatal(err)
		}
		m.tasks, s.said = all, nil
		if err := m.plainAll(context.Background()); err == nil || !slices.Equal(s.said, []string{"HUSH-1 plain", "HUSH-3 plain"}) {
			t.Errorf("got %v, started %v", err, s.said)
		}
	})
	t.Run("the account ends the command and is no failure of the run", func(t *testing.T) {
		t.Parallel()
		s := &scripted{ends: ends()}
		s.ends["plain"] = []ended{{died: "Credit balance is too low", refused: true, costKnown: true}}
		m := newMeasurer(t, s, "HUSH-1", "HUSH-2")
		for range 3 {
			if err := m.plainAll(context.Background()); err == nil {
				t.Error("no error")
			}
		}
		if r := record(t, m, 0, sidePlain); len(s.said) != 3 || r.Claim != "" || spent(t, m) != "0.00" {
			t.Errorf("started %v, record %+v", s.said, r)
		}
	})
	t.Run("before the agent starts", func(t *testing.T) {
		t.Parallel()
		s := &scripted{ends: ends(), broken: map[string]bool{"HUSH-1 plain": true}}
		m := newMeasurer(t, s, "HUSH-1")
		for range 3 {
			if err := m.plainAll(context.Background()); err == nil {
				t.Error("no error")
			}
		}
		if r := record(t, m, 0, sidePlain); r.Claim != "" || spent(t, m) != "0.00" {
			t.Errorf("got %+v", r)
		}
	})
}

func TestTypedNo(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{
		"n\r": true, "no\r": true, "N\n": true, " NO \r\x04": true, "yy\x7f\x7fn\r": true, "yes\x15n\r": true,
		"": false, "\r": false, "\x04": false, "n": false, "n\x04": false, "\x03": false, "n\x03": false, "y\r": false, "maybe\r": false, "x\rn\r": false,
	} {
		if got := typedNo(in); got != want {
			t.Errorf("%q: got %v", in, got)
		}
	}
}

func TestTooLong(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"Prompt is too long": true,
		"API Error: 400 input length and `max_tokens` exceed context limit: 190000 + 32000 > 200000":                               true,
		"API Error: Claude's response exceeded the 32000 output token maximum. Set the CLAUDE_CODE_MAX_OUTPUT_TOKENS variable.":    true,
		"API Error: 429 This request would exceed your organization's rate limit of 8,000 output tokens per minute":                false,
		"This request would exceed the rate limit for your organization of 50,000 input tokens per minute. The prompt is too long": false,
		"API Error: 429 prompt is too long": false,
		"API Error: 529 Overloaded":         false,
	} {
		if got := tooLong(text); got != want {
			t.Errorf("%q: got %v", text, got)
		}
	}
}

func TestInvalidPlan(t *testing.T) {
	t.Parallel()
	for out, want := range map[string]bool{
		"draoi: baseline: expected \"go test\" to fail with \"x\" in its output, but it already passes before any work\r\n":                                                                           true,
		"draoi: baseline: expected \"go test\" to fail with \"x\" in its output, but it fails for a different reason (exit code 1)\r\n":                                                               true,
		"draoi: task a: baseline: expected \"x\" to fail with \"x\" in its output, but it timed out\r\ntask b: baseline: expected \"x\" to pass (baseline: pass), but it failed with exit code 1\r\n": true,
		"draoi: baseline: expected \"go test\" to fail with \"x\" in its output, but it timed out\r\n":                                                                                                false,
		"  | baseline: expected x, but it already passes before any work\r\ndraoi: a.go changed while the question was open: run approve again\r\n":                                                   false,
		"compile: no space left on device\r\ndraoi: baseline: expected x, but it fails for a different reason (exit code 1)\r\n":                                                                      false,
		"  | signal: killed\r\n  | FAIL\tm\t2.1s\r\ndraoi: baseline: expected \"x\" to fail with \"x\" in its output, but it fails for a different reason (exit code 1)\r\n":                          false,
		"  | /usr/local/go/pkg/tool/compile: signal: killed\r\ndraoi: baseline: expected \"x\" to fail with \"x\" in its output, but it fails for a different reason (exit code 1)\r\n":               false,
		"draoi: baseline: expected \"x\" to fail with \"x\" in its output, but it fails for a different reason (exit code 137)\r\n":                                                                   false,
		"  | a plan about signal: killed\r\nApprove and run these commands? [y/N] y\r\ndraoi: baseline: expected \"x\" to fail with \"x\" in its output, but it already passes before any work\r\n":   true,
		"draoi: the config cannot be read\r\n": false,
		"":                                     false,
	} {
		if got := isInvalidPlan(out); got != want {
			t.Errorf("%q: got %v", out, got)
		}
	}
}

func TestLogsNotSaved(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends(), answers: []answer{yesTyped}, correct: true, noLogs: true}
	m := newMeasurer(t, s, "HUSH-1")
	for _, command := range []func(context.Context) error{m.planAll, m.approveAll, m.runAll} {
		if err := command(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for _, side := range []string{sidePlain, sideDraoi} {
		if r := record(t, m, 0, side); r.outcome() != "correct" || len(r.Notes) == 0 {
			t.Errorf("%s: %+v", side, r)
		}
	}
	noKey(t, m.dir)
}

func TestLeftovers(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends()}
	m := newMeasurer(t, s, "HUSH-1")
	m.leftovers = func() error { return errors.New("containers") }
	if err := m.plainAll(context.Background()); err == nil || s.said != nil || spent(t, m) != "0.00" {
		t.Errorf("got %v, started %v", err, s.said)
	}
}

func TestStopped_KnownCost(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: map[string][]ended{"plan": {{cost: 2.5}}}, stopIn: "HUSH-1 plan"}
	m := newMeasurer(t, s, "HUSH-1")
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	if err := m.planAll(ctx); !errors.Is(err, context.Canceled) || spent(t, m) != "2.50" {
		t.Errorf("got %v, spent %s", err, spent(t, m))
	}
	if r := record(t, m, 0, sideDraoi); r.Starts[0].End != "" || r.Starts[0].CostKnown || r.Goal != "" {
		t.Errorf("got %+v", r)
	}
}

func TestCheck_AfterPaid(t *testing.T) {
	t.Parallel()
	f := newFolder(t, tiny)
	again := func() error {
		return check(context.Background(), f.dir, "1", func(context.Context, Task, io.Writer) (Checked, error) {
			return Checked{Command: "x", MustPass: []string{"m T"}}, nil
		}, io.Discard)
	}
	if err := again(); err != nil {
		t.Fatal(err)
	}
	unlock, err := lock(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if again() == nil {
		t.Error("check works while another command does")
	}
	unlock()
	write(t, filepath.Join(f.dir, "runs/HUSH-7/plain.json"), `{"starts":[{"kind":"plain","cost":1}]}`)
	if again() == nil {
		t.Error("check draws again after a paid run")
	}
}

// Each way to choose a model in the box leads to the same one.
func TestManagedSettings(t *testing.T) {
	t.Parallel()
	_, text, _ := strings.Cut(dockerfile, "/etc/claude-code/managed-settings.json\n")
	text, _, _ = strings.Cut(text, "\nEOT")
	var got struct{ Env map[string]string }
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"CLAUDE_CODE_SUBAGENT_MODEL_FORCE": "1"}
	for _, name := range []string{"CLAUDE_CODE_SUBAGENT_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL"} {
		want[name] = model
	}
	if fmt.Sprint(got.Env) != fmt.Sprint(want) {
		t.Errorf("got %v", got.Env)
	}
}

func TestApprove_Stopped(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends(), answers: []answer{yesTyped, "", "", "", noTyped}}
	m := newMeasurer(t, s, "HUSH-1", "HUSH-2")
	if err := m.planAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := m.approveAll(context.Background()); err == nil || !strings.Contains(err.Error(), "the check timed out") {
			t.Errorf("got %v", err)
		}
	}
	if r := record(t, m, 1, sideDraoi); r.Claim != "" || r.Approved {
		t.Errorf("a problem in approve counts as an answer: %+v", r)
	}
	if r := record(t, m, 1, sideDraoi); r.ApproveSeconds != 180 {
		t.Errorf("the person's time is %v", r.ApproveSeconds)
	}
	s.said = nil
	if err := m.approveAll(context.Background()); err != nil || !slices.Equal(s.said, []string{"HUSH-2 approve fix"}) {
		t.Errorf("got %v, %v", s.said, err)
	}
	if got := record(t, m, 1, sideDraoi).Reason; got != reasonRejected {
		t.Errorf("got %q", got)
	}
}

func TestRecord_OtherTask(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends()}
	m := newMeasurer(t, s, "HUSH-1")
	if err := m.plainAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.tasks[0].Command = "go test ./other"
	if err := m.plainAll(context.Background()); err == nil || len(s.said) != 1 {
		t.Errorf("got %v, started %v", err, s.said)
	}
	write(t, filepath.Join(m.dir, "runs/HUSH-1/plain.json"), "{")
	if _, err := m.total(); err == nil {
		t.Error("a record that cannot be read counts as no money")
	}
}

// noKey fails if the key is in a file under dir, also inside of gzip.
func noKey(t *testing.T, dir string) (files int) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, ".gz") {
			z, err := gzip.NewReader(bytes.NewReader(b))
			if err != nil {
				return err
			}
			if b, err = io.ReadAll(z); err != nil {
				return err
			}
		}
		if bytes.Contains(b, []byte(testKey)) {
			t.Errorf("the key is in %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestKeyInNoFile(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends(), answers: []answer{yesTyped}, correct: true}
	s.ends["plain"][0].patch = []byte("+" + testKey)
	s.ends["run"] = []ended{{died: "it said " + testKey}, s.ends["run"][0]}
	m := newMeasurer(t, s, "HUSH-1")
	var out bytes.Buffer
	m.out = &out
	ctx := context.Background()
	err := errors.Join(m.planAll(ctx), m.approveAll(ctx), m.runAll(ctx), m.runAll(ctx))
	if strings.Contains(fmt.Sprint(err), testKey) || strings.Contains(out.String(), testKey) {
		t.Errorf("the key was printed: %v\n%s", err, &out)
	}
	if n := noKey(t, m.dir); n < 6 {
		t.Errorf("only %d files", n)
	}
}

func TestReady(t *testing.T) {
	t.Parallel()
	f := newFolder(t, tiny)
	ctx := context.Background()
	if _, err := ready(ctx, f.dir, false); err == nil {
		t.Error("ready without a free check")
	}
	checked := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := check(ctx, f.dir, "1.26.12", func(context.Context, Task, io.Writer) (Checked, error) {
			return Checked{Command: "go test ./...", MustPass: []string{"m T"}}, nil
		}, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	checked()
	tasks, err := ready(ctx, f.dir, false)
	if err != nil || len(tasks) != 1 || tasks[0].Command != "go test ./..." || tasks[0].MustPass[0] != "m T" || tasks[0].Go != "1.26.12" {
		t.Errorf("got %+v, %v", tasks, err)
	}
	if _, err := ready(ctx, f.dir, true); err == nil {
		t.Error("a pilot with an issue of the sample")
	}
	// One that a reader left out can still be in the pilot, and is never drawn.
	write(t, filepath.Join(f.dir, "left-out.json"), `{"HUSH-7": "secret"}`)
	write(t, filepath.Join(f.dir, "pilot.json"), `["HUSH-7"]`)
	if out := checked(); !strings.Contains(out, "1 for the pilot, not drawn\n0 can be used, 0 drawn\n") {
		t.Errorf("got %s", out)
	}
	if tasks, err := ready(ctx, f.dir, true); err != nil || len(tasks) != 1 {
		t.Errorf("a pilot: %v, %v", tasks, err)
	}
	if _, err := ready(ctx, f.dir, false); err == nil {
		t.Error("the pilot is in the sample")
	}
	f.text["title"] = "Other"
	f.save(t)
	if _, err := ready(ctx, f.dir, true); err == nil {
		t.Error("an issue that changed after the free check")
	}
}

func TestCommands_Usage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"plain", "-dir", "x"}, {"plan", "-dir", "x", "-limit", "0"}, {"run", "-dir", "x", "-limit", "NaN"}, {"run", "-dir", "x", "-limit", "Inf"},
		{"approve", "-dir", "x", "-limit", "3"}, {"other", "-dir", "x"}, {"report"},
	} {
		if code := run(context.Background(), args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: got %d", args, code)
		}
	}
}

func TestLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	unlock, err := lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock(dir); err == nil {
		t.Error("two commands at once would each spend up to the limit")
	}
	unlock()
	if unlock, err = lock(dir); err != nil {
		t.Fatal(err)
	}
	unlock()
}

// scriptedClaude plans, builds and reviews in a real box, without a model.
const scriptedClaude = `#!/bin/bash
if [ "$1" = --version ]; then echo "0 (scripted)"; exit; fi
prompt=$(cat)
end() { printf '{"type":"result","subtype":"success","result":"%s","total_cost_usd":%s,"modelUsage":{"claude-haiku-5-5":{},"claude-opus-5-5":{}}}\n' "$1" "$2"; exit; }
mkdir -p ~/.claude/projects/x
{ echo "$@"; echo "key $ANTHROPIC_API_KEY"; env; } >> ~/.claude/projects/x/session.jsonl
echo "the key is $ANTHROPIC_API_KEY" # an agent can print it
if [ -z "$ANTHROPIC_API_KEY" ] || [ "$HTTPS_PROXY" != http://proxy:8888 ] || [ "$GOPATH" != /go ]; then
	echo '{"type":"result","is_error":true,"result":"it lacks a variable","total_cost_usd":0}'; exit 1
fi
if grep -qa "$ANTHROPIC_API_KEY" /proc/[0-9]*/cmdline; then
	echo '{"type":"result","is_error":true,"result":"the key is on a command line","total_cost_usd":0}'; exit 1
fi
op=+ body='Make Add add.' last=DONE
case $prompt in *STUCK*) op='- 1 -' body=STUCK last='NOT DONE' ;; esac
# On this issue, every agent also puts the key into git.
if [ "$body" = STUCK ]; then echo "$ANTHROPIC_API_KEY" | git hash-object -w --stdin >/dev/null; fi
fix() { printf 'package hush\n\nfunc Add(a, b int) int { return a %s b }\n' "$op" > add.go; }
case $prompt in
*questions.json*'The only file you may write'*|*'The only file you may write'*questions.json*)
	echo '{"questions": ["Round? I recommend no.", "Two?"]}' > .draoi-plan/questions.json; end ok 0.01 ;;
*draft.json*)
	mkdir -p .draoi/goals/fix-add/tasks/fix-add
	printf -- '---\nrequirements:\n  - R1: Add adds\n---\nAdd is wrong.\n\n## Assumptions\n- none\n' > .draoi/goals/fix-add/GOAL.md
	printf -- '---\ncheck: go test -run TestPlanned .\nexpect_failure: want 3\ncovers:\n  - R1\nproof:\n  - planned_test.go\nowns:\n  - add.go\n---\n%s\n' "$body" > .draoi/goals/fix-add/tasks/fix-add/TASK.md
	printf 'package hush\n\nimport "testing"\n\nfunc TestPlanned(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal("want 3")\n\t}\n}\n' > planned_test.go
	echo '{"goal": "fix-add", "size": "small", "why": "One line.", "split": []}' > .draoi-plan/draft.json; end ok 0.02 ;;
*findings.json*)
	echo '{"findings": []}' > .draoi-review/findings.json; end ok 0.03 ;;
*'end with DONE or NOT DONE'*)
	go test ./... >/dev/null || exit 1
	fix; echo junk > new_test.go; end "Tried.\n\n$last" 0.05 ;;
esac
fix; end ok 0.04
`

// The real Draoi and the real scripts of this program, with a scripted agent.
func TestSides_Docker(t *testing.T) {
	t.Parallel()
	base := testImage(t)
	image := "draoi-measure:scripted"
	cmd := command(context.Background(), "build", "-q", "-t", image, "-")
	cmd.Stdin = strings.NewReader("FROM " + base + "\nUSER root\nCOPY --chmod=755 <<'SCRIPT' /usr/local/bin/claude\n" + scriptedClaude + "SCRIPT\nUSER agent\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Cleanup(func() { docker("rmi", image) })

	f := newFolder(t, tiny)
	tasks, err := Load(context.Background(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[0]
	task.Image, task.Command = image, "(cd '.' && go test example.com/hush)"
	task.MustPass = []string{"example.com/hush TestAdd"}
	stuck, rejected := task, task
	stuck.ID, stuck.Issue = "HUSH-8", "STUCK"
	rejected.ID = "HUSH-9"
	real := inBoxes{key: testKey}
	answers := []string{"echo y", "echo y", ":", "echo n"}
	var screen bytes.Buffer
	real.terminal = func(b Box, args ...string) error {
		// The person's terminal: one that the container makes, with a scripted answer.
		var quoted []string
		for _, a := range args {
			quoted = append(quoted, quote(a))
		}
		_, err := b.exec(context.Background(), nil, answers[0]+" | script -q -c "+quote(strings.Join(quoted, " "))+" /dev/null", &screen)
		answers = answers[1:]
		return err
	}
	m := &measurer{dir: f.dir, key: testKey, limit: 10, sides: real, out: io.Discard, leftovers: func() error { return nil }, tasks: []Task{task, stuck, rejected}}
	logs := func() {
		filepath.WalkDir(filepath.Join(m.dir, "runs"), func(path string, d fs.DirEntry, err error) error {
			if strings.HasSuffix(path, ".log") {
				b, _ := os.ReadFile(path)
				t.Logf("%s:\n%s", d.Name(), b)
			}
			return nil
		})
		t.Logf("approve:\n%s", &screen)
	}
	unanswered := func(ctx context.Context) error {
		if err := m.approveAll(ctx); err == nil || record(t, m, 2, sideDraoi).Claim != "" {
			return fmt.Errorf("the end of the input counts as an answer: %v", err)
		}
		return nil
	}
	for _, command := range []func(context.Context) error{m.planAll, unanswered, m.approveAll, m.runAll} {
		if err := command(context.Background()); err != nil {
			logs()
			t.Fatal(err)
		}
	}
	for i, want := range map[int]string{1: "not done: blocked", 2: "not done: rejected"} {
		if got := record(t, m, i, sideDraoi).outcome(); got != want {
			t.Errorf("issue %d: got %q, want %q", i, got, want)
		}
	}
	if got := record(t, m, 1, sidePlain).outcome(); got != "not done: NOT DONE" {
		t.Errorf("got %q", got)
	}
	// The work that was not accepted is scored too.
	if b, err := os.ReadFile(filepath.Join(m.dir, "runs/HUSH-8/draoi.patch")); !bytes.Contains(b, []byte("+func Add(a, b int) int { return a - 1 - b }")) {
		t.Errorf("the last attempt: %s, %v", b, err)
	}
	for side, results := range map[string]int{sidePlain: 1, sideDraoi: 4} {
		r := record(t, m, 0, side)
		n := 0
		for _, s := range r.Starts {
			n += s.OtherModel
		}
		if n != results || len(r.Notes) > 0 {
			t.Errorf("%s: %d results name another model, want %d; notes %q", side, n, results, r.Notes)
		}
		// Only the logs of the box with the key in git are missing.
		if r := record(t, m, 1, side); len(r.Notes) != 1 {
			t.Errorf("%s: notes about the key in git: %q", side, r.Notes)
		}
	}
	for side, want := range map[string]string{sidePlain: "0.05", sideDraoi: "0.10"} {
		r := record(t, m, 0, side)
		cost := 0.0
		for _, s := range r.Starts {
			cost += s.Cost
		}
		if r.outcome() != "correct" || fmt.Sprintf("%.2f", cost) != want || !strings.Contains(r.Versions, "draoi v0.1.0") {
			t.Errorf("%s: %q, cost %.2f, want %s: %+v", side, r.outcome(), cost, want, r)
		}
		patch, err := os.ReadFile(filepath.Join(m.dir, "runs", task.ID, side+".patch"))
		if err != nil || !bytes.Contains(patch, []byte("+func Add(a, b int) int { return a + b }")) || bytes.Contains(patch, []byte(".draoi/")) {
			t.Errorf("%s: patch %s, %v", side, patch, err)
		}
	}
	for _, want := range []string{"budget $2", "model claude-haiku-5-5", "Approve and run these commands?", "goal check, after the task passes: (cd '.' && go test example.com/hush)"} {
		if !strings.Contains(screen.String(), want) {
			t.Errorf("approve does not show %q", want)
		}
	}
	if strings.Contains(screen.String(), "warning") {
		t.Error("approve shows a warning")
	}
	// The same settings and variables for every agent of both sides.
	seen := map[string]bool{}
	for _, name := range []string{"plain-1", "draoi-plan-1", "draoi-run-2"} {
		session := inTar(t, filepath.Join(m.dir, "runs", task.ID, name+".tar.gz"), "session.jsonl")
		for _, line := range strings.Split(session, "\n") {
			if strings.HasPrefix(line, "-p ") {
				before, after, _ := strings.Cut(line, " --settings ")
				_, after, _ = strings.Cut(after, " --strict-mcp-config")
				after, _, _ = strings.Cut(after, " --max-budget-usd")
				seen[before+after] = true
			}
		}
	}
	if len(seen) != 1 {
		t.Errorf("agents got different flags: %v", seen)
	}
	b, err := os.ReadFile(filepath.Join(m.dir, "runs", task.ID, "draoi-approve-1.log"))
	if warm, question := bytes.Index(b, []byte("before any agent")), bytes.Index(b, []byte("Approve and run these commands?")); err != nil || warm < 0 || question < warm {
		t.Errorf("approve's log has the first compile at %d and the question at %d: %v", warm, question, err)
	}
	noKey(t, m.dir)
	if t.Failed() {
		logs()
	}
}

func inTar(t *testing.T, path, name string) string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	z, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	for r := tar.NewReader(z); ; {
		h, err := r.Next()
		if err != nil {
			t.Fatalf("%s in %s: %v", name, path, err)
		}
		if filepath.Base(h.Name) == name {
			b, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
	}
}

func TestRecord_JSON(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends(), correct: true}
	m := newMeasurer(t, s, "HUSH-1")
	if err := m.plainAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(m.dir, "runs/HUSH-1/plain.json"))
	var got map[string]any
	if err != nil || json.Unmarshal(b, &got) != nil || got["claim"] != "done" || got["result"].(map[string]any)["Correct"] != true {
		t.Errorf("got %s, %v", b, err)
	}
}
