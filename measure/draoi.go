package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// state has the box after a plan, and after its approval.
const (
	state      = "draoi-state.tar.gz"
	stateFiles = "work home/agent/.local/state/draoi"
)

func newGzip(w io.Writer) *gzip.Writer { return gzip.NewWriter(w) }

// draoiConfig has the same model, tools and variables for every role as the plain side.
// The checks get what Go needs to find the modules, but not the key.
func draoiConfig(command string) string {
	b, err := json.MarshalIndent(map[string]any{
		"agents": map[string]any{"claude": map[string]any{
			"use": "claude", "model": model, "allowed_tools": allowedTools,
			"env": []string{"ANTHROPIC_API_KEY", "HTTPS_PROXY", "DISABLE_AUTOUPDATER"},
		}},
		"roles": map[string]string{"build": "claude"},
		"check": command,
		"env":   []string{"GOPATH", "GOTOOLCHAIN"},
	}, "", "  ")
	if err != nil {
		panic(err) // strings only
	}
	return string(b)
}

func (s inBoxes) plan(ctx context.Context, j job) error {
	b, err := s.open(ctx, j)
	if err != nil {
		return err
	}
	defer j.close(b)
	if err := b.step(ctx, "write Draoi's config", strings.NewReader(draoiConfig(j.Command)), "mkdir -p .draoi && cat > .draoi/config.json", j.log); err != nil {
		return err
	}
	if err := b.step(ctx, "write the issue", strings.NewReader(j.Issue), "cat > ~/issue.txt", j.log); err != nil {
		return err
	}
	// plan asks on a terminal. It gets a yes to what the config runs, then an Enter for
	// each of at most five questions, which lets the planner decide. Draoi removes the log
	// of its planner at the end, and a second link keeps it.
	out, code, how, late, err := s.agents(ctx, b, j, draoiLimit, "", `rm -f ~/code
mkdir -p ~/plans
while :; do for f in /tmp/draoi-plan-*; do [ -f ~/plans/"${f##*/}".log ] || ln "$f" ~/plans/"${f##*/}".log; done; sleep 0.1; done >/dev/null 2>&1 &
printf 'y\n\n\n\n\n\n' | script -q -c 'draoi plan ~/issue.txt; echo $? > ~/code' /dev/null
[ -s ~/code ] && exit $(cat ~/code)
exit 99 # script did not get as far, and 1 would mean no valid plan`)
	if err != nil {
		return err
	}
	e := planEnd(string(out), code)
	if late {
		e = ended{cost: e.cost, died: "it did not end"}
	}
	e = how.with(e)
	ctx, cancel := after(ctx)
	defer cancel()
	e.otherModel = s.otherModels(ctx, b, j)
	if e.goal != "" {
		// The method's limit. A plan sets none by itself. An object that nothing in git
		// refers to is no part of the plan, and could hold the key.
		goal := ".draoi/goals/" + e.goal + "/GOAL.md"
		err := b.step(ctx, "set the money limit", nil, fmt.Sprintf(`git prune --expire=now
sed -i -e '2,/^---$/{/^budget_usd:/d;}' -e '1a budget_usd: %v' %s && [ "$(sed -n 2p %[2]s)" = 'budget_usd: %[1]v' ]`, issueLimit, goal), j.log)
		if err == nil {
			err = s.keep(ctx, b, j, state, stateFiles)
		}
		if err == errKeyInGit { // the agent's doing, so no second chance
			e.goal, e.claim, e.reason = "", claimNotDone, reasonNoPlan
			err = j.note("the plan is not saved: " + err.Error())
		}
		if err != nil {
			e.died = err.Error()
		}
	}
	if err := j.done(e); err != nil {
		return err
	}
	return s.keepLogs(ctx, b, j)
}

// otherModels counts the results of Draoi's agents that name another model.
func (s inBoxes) otherModels(ctx context.Context, b Box, j job) int {
	var out bytes.Buffer
	if _, err := b.Run(ctx, `find ~/plans .draoi/goals -name '*.log' -exec grep -ah '"type":"result"' {} + 2>/dev/null`, &out); err != nil {
		fmt.Fprintf(j.log, "\n=== the models are not known: %v\n", err)
	}
	_, n := results(out.Bytes())
	return n
}

// restore puts the saved state into a new box.
func (s inBoxes) restore(ctx context.Context, b Box, j job) error {
	f, err := os.Open(filepath.Join(j.dir, state))
	if err != nil {
		return errors.New("the saved plan cannot be opened")
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return errors.New("the saved plan cannot be read")
	}
	return b.step(ctx, "put the plan back", z, "find /work -mindepth 1 -delete && tar -xf - -C /", j.log)
}

// answer is what came of a question to the person, or "" if the plan still waits.
type answer string

const (
	yesTyped    answer = "yes"
	noTyped     answer = "no"
	invalidPlan answer = "invalid" // a yes, but the plan's own check does not do what the plan says
)

// approve asks the person, and also returns how long that took. An error says why there is
// no answer.
func (s inBoxes) approve(ctx context.Context, j job) (a answer, seconds float64, err error) {
	b, err := s.open(ctx, j)
	if err != nil {
		return "", 0, err
	}
	defer j.close(b)
	if err := s.restore(ctx, b, j); err != nil {
		return "", 0, err
	}
	fmt.Fprintf(j.screen, "\n%s\n\n", j.heading)
	start := time.Now()
	// No agent starts, so no key. Without a value, Draoi would warn that it is not set.
	// script records what is typed and shown, and gives Draoi a terminal as before.
	terr := s.terminal(b, "bash", "-c", `export ANTHROPIC_API_KEY=none HTTPS_PROXY=http://proxy:8888
exec script -q -I ~/typed -O ~/shown -c 'draoi approve `+j.goal+`; echo $? > ~/code'`)
	seconds = time.Since(start).Seconds()
	ctx, cancel := after(ctx)
	defer cancel()
	var files [3]bytes.Buffer
	for i, name := range []string{"shown", "typed", "code"} {
		if err := b.step(ctx, "read the answer", nil, "cat ~/"+name, &files[i]); err != nil {
			return "", seconds, errors.Join(err, terr)
		}
	}
	shown, typed := typescript(files[0].String()), typescript(files[1].String())
	fmt.Fprintf(j.log, "%s\n=== typed: %q\n", shown, typed)
	// From a file, because docker exec also ends with 1, a no, if the box is gone.
	switch code := strings.TrimSpace(files[2].String()); {
	case code == "0":
		if err := s.keep(ctx, b, j, state, stateFiles); err != nil {
			return "", seconds, err
		}
		return yesTyped, seconds, nil
	case code == "1" && typedNo(typed):
		return noTyped, seconds, nil
	case code == "2" && isInvalidPlan(shown):
		return invalidPlan, seconds, nil
	case code == "1":
		return "", seconds, errors.New("neither y nor n was typed")
	case code == "130":
		return "", seconds, errors.New("stopped")
	default:
		return "", seconds, fmt.Errorf("draoi approve ended with exit code %s: %s", code, strings.TrimSpace(complaint(shown)))
	}
}

// typescript takes out the lines that script adds.
func typescript(s string) string {
	_, s, _ = strings.Cut(s, "\n")
	if i := strings.LastIndex(s, "\nScript done on "); i >= 0 {
		s = s[:i]
	}
	return s
}

// typedNo reports whether the first line that a person typed is n or no. To Draoi, the end
// of the input and a lost terminal are a no too.
func typedNo(typed string) bool {
	end := strings.IndexAny(typed, "\r\n")
	if end < 0 {
		return false
	}
	var line []rune
	for _, c := range typed[:end] {
		switch c {
		case '\x7f', '\b':
			line = line[:max(0, len(line)-1)]
		case '\x15': // Ctrl-U
			line = nil
		default:
			line = append(line, c)
		}
	}
	no := strings.ToLower(strings.TrimSpace(string(line)))
	return no == "n" || no == "no"
}

var badBaseline = regexp.MustCompile(`(?m)^(draoi: )?(task \S+: )?baseline: expected .*, but it (already passes before any work|fails for a different reason|failed with exit code)`)

// noRoom is what a check says or ends with if the disk or the memory is full.
var noRoom = regexp.MustCompile(`no space left on device|signal: killed|\(exit code 137\)`)

// isInvalidPlan reports whether Draoi refused a plan for what its check did. All else, such
// as a check that took too long, can go better the next time.
func isInvalidPlan(shown string) bool {
	after := shown[max(0, strings.LastIndex(shown, "Approve and run these commands?")):] // the plan itself can have such words
	return !noRoom.MatchString(after) && badBaseline.MatchString(complaint(shown))
}

// complaint is what Draoi ended with.
func complaint(out string) string {
	out = strings.ReplaceAll(out, "\r\n", "\n")
	return out[max(0, strings.LastIndex("\n"+out, "\ndraoi: ")):]
}

// onTerminal runs a command in the box on the terminal of this program. It is not in a
// process group of its own, because only the terminal's own group can read from it.
func onTerminal(b Box, args ...string) error {
	cmd := exec.Command("docker", append([]string{"exec", "-it", b.name}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func (s inBoxes) run(ctx context.Context, j job) error {
	b, err := s.open(ctx, j)
	if err != nil {
		return err
	}
	defer j.close(b)
	if err := s.restore(ctx, b, j); err != nil {
		return err
	}
	out, code, how, late, err := s.agents(ctx, b, j, draoiLimit, "", "exec draoi run "+j.goal)
	if err != nil {
		return err
	}
	e := runEnd(string(out), code)
	if late {
		e = ended{died: "it did not end"}
	}
	e = how.with(e)
	ctx, cancel := after(ctx)
	defer cancel()
	var states, final bytes.Buffer
	tasks := ".draoi/goals/" + j.goal + "/tasks"
	_, err = b.Run(ctx, "cat "+tasks+"/*/state.json 2>/dev/null", &states)
	_, ferr := b.Run(ctx, "cat "+tasks+"/.final/state.json 2>/dev/null", &final)
	e.cost, e.costKnown = stateCost(states.Bytes(), final.Bytes())
	e.costKnown = e.costKnown && !late && err == nil && ferr == nil
	e.otherModel = s.otherModels(ctx, b, j)
	if !e.stopped && e.died == "" {
		if e.patch, e.unreadable, err = s.work(ctx, b, j, tasks, e.claim == claimDone); err != nil {
			e.died = err.Error()
		}
	}
	if err := j.done(e); err != nil {
		return err
	}
	return s.keepLogs(ctx, b, j)
}

// work is the change on the goal branch. Work that was not accepted is not there. With one
// task, it is the last attempt. With several, the branch has what has joined.
func (s inBoxes) work(ctx context.Context, b Box, j job, tasks string, accepted bool) (patch []byte, unreadable bool, err error) {
	ref := "refs/heads/draoi/" + j.goal
	if !accepted {
		var refs bytes.Buffer
		if err := b.step(ctx, "find the last attempt", nil, `set -- `+tasks+`/*/TASK.md
[ $# = 1 ] || exit 0
git for-each-ref --sort=version:refname --format='%(refname)' "refs/draoi/`+j.goal+`/$(basename "$(dirname "$1")")/" | tail -n 1`, &refs); err != nil {
			return nil, false, err
		}
		if last := strings.TrimSpace(refs.String()); last != "" {
			ref = last
		}
	}
	return change(ctx, b, j.Base, ref)
}

var (
	goalLine = regexp.MustCompile(`(?m)^Goal: ([a-z0-9-]+)$`) // what an agent wrote is indented
	costLine = regexp.MustCompile(`(?m)^Total cost: (at least )?\$([0-9.]+)$`)
	partCost = regexp.MustCompile(`(?m)^Cost of .*: \$([0-9.]+)$`)
)

// planEnd reads the end of draoi plan.
func planEnd(out string, code int) (e ended) {
	out = strings.ReplaceAll(out, "\r\n", "\n") // from a terminal
	if m := costLine.FindStringSubmatch(out); m != nil {
		cost, err := strconv.ParseFloat(m[2], 64)
		e.cost, e.costKnown = cost, err == nil && m[1] == ""
	} else { // it was cut off
		for _, m := range partCost.FindAllStringSubmatch(out, -1) {
			cost, _ := strconv.ParseFloat(m[1], 64)
			e.cost += cost
		}
	}
	goal := goalLine.FindStringSubmatch(out)
	switch {
	case code == 0 && goal != nil:
		e.goal = goal[1]
	case code == 1:
		e.claim, e.reason = claimNotDone, reasonNoPlan
	case code == 3:
		if e.died, e.refused = draoiDied(out); e.died == "" {
			e.claim, e.reason = claimNotDone, reasonNoPlan
		}
	default:
		e.died = fmt.Sprintf("draoi plan ended with exit code %d", code)
	}
	return e
}

// runEnd reads the end of draoi run. Its cost is in Draoi's state.
func runEnd(out string, code int) (e ended) {
	e.claim = claimNotDone
	switch code {
	case 0:
		e.claim = claimDone
	case 1:
		e.reason = reasonBlocked
	case 4:
		e.reason = reasonBudget
	case 2: // the approval ended during the run
		e.reason = reasonStopped
	case 3:
		e.reason = reasonStopped
		if e.died, e.refused = draoiDied(out); e.died != "" {
			e.claim, e.reason = "", ""
		}
	default:
		e = ended{died: fmt.Sprintf("draoi run ended with exit code %d", code)}
	}
	return e
}

// claudeSaid is only what Claude Code said. What Draoi writes around it can have the goal's
// name, which can look like an error of the account.
var claudeSaid = regexp.MustCompile(`the agent could not run: agent claude: (.*?)(?:; its output is in |; the output of the last try is in |; then: |\n|$)`)

// draoiDied is why Draoi stopped with exit code 3, if that is an end that counts as
// died on the plain side too: Claude Code could not do its work, or Docker's disk is
// full. All else, such as an agent that left no valid file, is Draoi's own end.
func draoiDied(out string) (why string, refused bool) {
	why = complaint(out)
	said := ""
	for _, m := range claudeSaid.FindAllStringSubmatch(why, -1) {
		said += m[1] + "\n"
	}
	if (!strings.Contains(why, "the agent could not run") || tooLong(said)) && !diskFull.MatchString(why) {
		return "", false
	}
	return why, account.MatchString(said)
}

// stateCost reads the states of the tasks, and that of a goal with several, which has
// the total.
func stateCost(tasks, final []byte) (cost float64, known bool) {
	known = len(tasks) > 0
	for _, states := range [][]byte{tasks, final} {
		sum := 0.0
		for in := json.NewDecoder(bytes.NewReader(states)); ; {
			var st struct {
				Cost     float64 `json:"cost_usd"`
				Unpriced bool    `json:"unpriced"`
				Uncosted bool    `json:"uncosted"`
			}
			err := in.Decode(&st)
			if err == io.EOF {
				break
			}
			if err != nil {
				return max(cost, sum), false
			}
			sum += st.Cost
			known = known && !st.Unpriced && !st.Uncosted
		}
		cost = max(cost, sum)
	}
	return cost, known
}
