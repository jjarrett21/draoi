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

func (s inBoxes) plan(ctx context.Context, j job) (e ended, err error) {
	b, err := s.open(ctx, j)
	if err != nil {
		return e, err
	}
	defer j.close(b)
	if err := b.step(ctx, "write Draoi's config", strings.NewReader(draoiConfig(j.Command)), "mkdir -p .draoi && cat > .draoi/config.json", j.log); err != nil {
		return e, err
	}
	if err := b.step(ctx, "write the issue", strings.NewReader(j.Issue), "cat > ~/issue.txt", j.log); err != nil {
		return e, err
	}
	// plan asks on a terminal. It gets a yes to what the config runs, then an Enter for
	// each of at most five questions, which lets the planner decide.
	out, code, seconds, stopped, err := s.agents(ctx, b, j, draoiLimit, "", `rm -f ~/code
printf 'y\n\n\n\n\n\n' | script -q -c 'draoi plan ~/issue.txt; echo $? > ~/code' /dev/null
[ -s ~/code ] && exit $(cat ~/code)
exit 99 # script did not get as far, and 1 would mean no valid plan`)
	if err != nil {
		return e, err
	}
	if e = planEnd(string(out), code); stopped {
		e = ended{died: "it did not end"}
	}
	e.seconds = seconds
	ctx, cancel := after(ctx)
	defer cancel()
	if err := s.keep(ctx, b, j, j.name+".tar.gz", logFiles); err != nil || e.died != "" || e.claim != "" {
		return e, err
	}
	// The method's limit. A plan sets none by itself.
	goal := ".draoi/goals/" + e.goal + "/GOAL.md"
	if err := b.step(ctx, "set the money limit", nil, fmt.Sprintf(`sed -i -e '2,/^---$/{/^budget_usd:/d;}' -e '1a budget_usd: %v' %s && [ "$(sed -n 2p %[2]s)" = 'budget_usd: %[1]v' ]`, issueLimit, goal), j.log); err != nil {
		return e, err
	}
	return e, s.keep(ctx, b, j, state, stateFiles)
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

// approve returns the exit code of draoi approve, and how long the person had it.
func (s inBoxes) approve(ctx context.Context, j job) (code int, seconds float64, err error) {
	b, err := Open(ctx, j.Image, j.Task, j.log)
	if err != nil {
		return -1, 0, err
	}
	defer j.close(b)
	if err := s.restore(ctx, b, j); err != nil {
		return -1, 0, err
	}
	fmt.Fprintf(j.screen, "\n%s\n\n", j.heading)
	start := time.Now()
	// No agent starts, so no key. Without a value, Draoi would warn that it is not set.
	terr := s.terminal(b, "bash", "-c", "export ANTHROPIC_API_KEY=none HTTPS_PROXY=http://proxy:8888\n"+`draoi approve "$1"; echo $? > ~/code`, "approve", j.goal)
	seconds = time.Since(start).Seconds()
	ctx, cancel := after(ctx)
	defer cancel()
	// From a file, because docker exec also ends with 1, a no, if the box is gone.
	var out bytes.Buffer
	if err := b.step(ctx, "read the answer", nil, "cat ~/code", &out); err != nil {
		return -1, seconds, errors.Join(err, terr)
	}
	if code, err = strconv.Atoi(strings.TrimSpace(out.String())); err != nil {
		return -1, seconds, errors.New("there is no answer")
	}
	if code == 0 {
		err = s.keep(ctx, b, j, state, stateFiles)
	}
	return code, seconds, err
}

// onTerminal runs a command in the box on the terminal of this program. It is not in a
// process group of its own, because only the terminal's own group can read from it.
func onTerminal(b Box, args ...string) error {
	cmd := exec.Command("docker", append([]string{"exec", "-it", b.name}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func (s inBoxes) run(ctx context.Context, j job) (e ended, err error) {
	b, err := s.open(ctx, j)
	if err != nil {
		return e, err
	}
	defer j.close(b)
	if err := s.restore(ctx, b, j); err != nil {
		return e, err
	}
	out, code, seconds, stopped, err := s.agents(ctx, b, j, draoiLimit, "", "exec draoi run "+j.goal)
	if err != nil {
		return e, err
	}
	if e = runEnd(string(out), code); stopped {
		e = ended{died: "it did not end"}
	}
	e.seconds = seconds
	ctx, cancel := after(ctx)
	defer cancel()
	var states, final, refs bytes.Buffer
	tasks := ".draoi/goals/" + j.goal + "/tasks"
	_, err = b.Run(ctx, "cat "+tasks+"/*/state.json 2>/dev/null", &states)
	_, ferr := b.Run(ctx, "cat "+tasks+"/.final/state.json 2>/dev/null", &final)
	if err := errors.Join(err, ferr); err != nil {
		return e, err
	}
	e.cost, e.costKnown = stateCost(states.Bytes(), final.Bytes())
	if err := s.keep(ctx, b, j, j.name+".tar.gz", logFiles); err != nil || e.died != "" {
		return e, err
	}
	// Work that was not accepted is not on the goal branch. With one task, it is the last
	// attempt. With several, the branch has what has joined.
	ref := "refs/heads/draoi/" + j.goal
	if e.claim != claimDone {
		if err := b.step(ctx, "find the last attempt", nil, `set -- `+tasks+`/*/TASK.md
[ $# = 1 ] || exit 0
git for-each-ref --sort=version:refname --format='%(refname)' "refs/draoi/`+j.goal+`/$(basename "$(dirname "$1")")/" | tail -n 1`, &refs); err != nil {
			return e, err
		}
		if last := strings.TrimSpace(refs.String()); last != "" {
			ref = last
		}
	}
	e.patch, e.unreadable, err = change(ctx, b, j.Base, ref)
	return e, err
}

var (
	goalLine = regexp.MustCompile(`(?m)^Goal: ([a-z0-9-]+)$`) // what an agent wrote is indented
	costLine = regexp.MustCompile(`(?m)^Total cost: (at least )?\$([0-9.]+)$`)
)

// planEnd reads the end of draoi plan.
func planEnd(out string, code int) (e ended) {
	out = strings.ReplaceAll(out, "\r\n", "\n") // from a terminal
	if m := costLine.FindStringSubmatch(out); m != nil {
		cost, err := strconv.ParseFloat(m[2], 64)
		e.cost, e.costKnown = cost, err == nil && m[1] == ""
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

// draoiDied is why Draoi stopped with exit code 3, if that is an end that counts as
// died on the plain side too: Claude Code could not do its work, or Docker's disk is
// full. All else, such as an agent that left no valid file, is Draoi's own end.
func draoiDied(out string) (why string, refused bool) {
	why = out[max(0, strings.LastIndex("\n"+out, "\ndraoi: ")):]
	if !strings.Contains(why, "the agent could not run") && !diskFull.MatchString(why) {
		return "", false
	}
	return why, account.MatchString(why)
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
