package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	model = "claude-haiku-5-5"
	// For building and reviewing one issue. Also what a start counts as if nobody knows its cost.
	issueLimit = 2.0
	// As long as Draoi works on a goal by default.
	plainLimit = 3 * time.Hour
	// Far more than Draoi's own limits allow, for a Draoi that hangs.
	draoiLimit = 12 * time.Hour
)

// The same for both sides. Any command, because the test command is a long line that
// no narrower rule matches, and because the container keeps the agent in.
var allowedTools = []string{"Bash"}

// plainArgs are what Draoi's own adapter gives to Claude Code.
var plainArgs = []string{"-p", "--output-format", "stream-json", "--verbose",
	"--setting-sources", "project", "--settings", `{"env":{"CLAUDE_CODE_DISABLE_AUTO_MEMORY":"1"}}`,
	"--strict-mcp-config", "--permission-mode", "acceptEdits", "--allowedTools", allowedTools[0],
	"--disallowedTools", "Bash(git push:*)", "--model", model, "--max-budget-usd", fmt.Sprint(issueLimit)}

func plainPrompt(t Task) string {
	return t.Issue + "\n\nTest command:\n" + t.Command + "\n\nFix this, run the tests, end with DONE or NOT DONE.\n"
}

// ended is how a start ended.
type ended struct {
	cost          float64
	costKnown     bool
	seconds       float64 // of the agents and their checks, without the container's own
	claim, reason string  // "" for a plan that can be approved
	goal          string  // of such a plan
	patch         []byte
	unreadable    bool   // the side left a repo that git cannot read
	died          string // why it says nothing of the side's work, or ""
	refused       bool   // by the account, so that the next start would die too
	stopped       bool   // with this program
	otherModel    int    // results that name another model
}

// inBoxes does the work of both sides in containers.
type inBoxes struct {
	key string
	// terminal runs a command in the box, on this terminal.
	terminal func(b Box, args ...string) error
}

// takeKey is the first line of every script that starts an agent. On the standard input,
// neither docker inspect nor ps shows the key.
const takeKey = "IFS= read -r ANTHROPIC_API_KEY; export ANTHROPIC_API_KEY\n"

// open makes a box whose build cache is warm, as that of a person who works on the repo is.
// Else the first test run could take longer than an agent waits for a command.
func (s inBoxes) open(ctx context.Context, j job) (b Box, err error) {
	if b, err = Open(ctx, j.Image, j.Task, j.log); err != nil {
		return b, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, b.Close())
		}
	}()
	var versions bytes.Buffer
	if err := b.step(ctx, "ask for the versions", nil, "claude --version && draoi version && go version", &versions); err != nil {
		return b, err
	}
	j.versions(strings.TrimSpace(versions.String()))
	fmt.Fprintln(j.log, "=== the test command, before any agent")
	timed, cancel := context.WithTimeout(ctx, coldLimit)
	defer cancel()
	if _, err := b.Run(timed, j.Command, j.log); err != nil && (err != context.DeadlineExceeded || ctx.Err() != nil) {
		return b, err
	}
	fmt.Fprintln(j.log, "=== the side")
	return b, prepare(ctx, b, j.Task, nil, false, j.log)
}

// agents runs a script that starts agents, and returns what it said. how has the time, and
// whether it was stopped or Docker failed. late is whether limit ended it. An error means
// that no agent was started.
func (s inBoxes) agents(ctx context.Context, b Box, j job, limit time.Duration, in, script string) (out []byte, code int, how ended, late bool, err error) {
	if err := j.begin(); err != nil {
		return nil, -1, how, false, err
	}
	timed, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var said bytes.Buffer
	start := time.Now()
	code, err = b.exec(timed, strings.NewReader(s.key+"\n"+in), takeKey+script, io.MultiWriter(j.log, &said))
	how.seconds = time.Since(start).Seconds()
	switch {
	case ctx.Err() != nil && err != nil:
		how.stopped = true
	case err == context.DeadlineExceeded: // if Docker failed as well, err is more than that
		late = true
	case err != nil:
		how.died = err.Error()
	}
	return said.Bytes(), code, how, late, nil
}

// with adds what the output says. If the start was cut off, only its cost counts.
func (how ended) with(e ended) ended {
	if how.stopped || how.died != "" {
		e = ended{cost: e.cost, stopped: how.stopped, died: how.died}
	}
	e.seconds = how.seconds
	return e
}

// after is for what comes after paid work, which a Ctrl-C must not lose.
func after(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
}

func (s inBoxes) plain(ctx context.Context, j job) error {
	b, err := s.open(ctx, j)
	if err != nil {
		return err
	}
	defer j.close(b)
	var args []string
	for _, a := range plainArgs {
		args = append(args, quote(a))
	}
	out, code, how, late, err := s.agents(ctx, b, j, plainLimit, plainPrompt(j.Task),
		"export CLAUDE_CODE_DISABLE_AUTO_MEMORY=1\nexec claude "+strings.Join(args, " "))
	if err != nil {
		return err
	}
	e := plainEnd(out, code)
	if late {
		e = ended{claim: claimNotDone, reason: reasonTime}
	}
	e = how.with(e)
	ctx, cancel := after(ctx)
	defer cancel()
	if !e.stopped && e.died == "" {
		if e.patch, e.unreadable, err = change(ctx, b, j.Base, ""); err != nil {
			e.died = err.Error()
		}
	}
	if err := j.done(e); err != nil {
		return err
	}
	return s.keepLogs(ctx, b, j)
}

// result is the line that Claude Code ends its output with.
type result struct {
	Type, Subtype, Result string
	Errors                []string
	IsError               bool                       `json:"is_error"`
	Cost                  *float64                   `json:"total_cost_usd"`
	Models                map[string]json.RawMessage `json:"modelUsage"`
}

// results finds those lines in what one or more agents printed, and counts the ones that
// name another model.
func results(out []byte) (all []result, otherModel int) {
	for _, line := range bytes.Split(out, []byte("\n")) {
		var r result
		json.Unmarshal(line, &r) // a field of another type does not hide the rest
		if r.Type != "result" {
			continue
		}
		all = append(all, r)
		for name := range r.Models {
			if !strings.HasPrefix(name, model) { // a date can follow
				otherModel++
				break
			}
		}
	}
	return all, otherModel
}

// plainEnd reads what Claude Code printed as Draoi's adapter does, so that the same
// ends count as a run that died on both sides.
func plainEnd(out []byte, code int) (e ended) {
	all, other := results(out)
	if len(all) == 0 {
		return ended{died: fmt.Sprintf("no result (exit code %d)", code)}
	}
	last := all[len(all)-1]
	e.otherModel = other
	if last.Cost != nil && *last.Cost >= 0 {
		e.cost, e.costKnown = *last.Cost, true
	}
	switch {
	case strings.HasPrefix(last.Subtype, "error_max_budget"):
		e.claim, e.reason = claimNotDone, reasonBudget
	case last.IsError || strings.HasPrefix(last.Subtype, "error"):
		e.died = last.Result
		if e.died == "" {
			e.died = strings.Join(last.Errors, "; ")
		}
		if e.died == "" {
			e.died = "error: " + last.Subtype
		}
		if tooLong(e.died) {
			e.died, e.claim, e.reason = "", claimNotDone, reasonTooLong
		}
		e.refused = account.MatchString(e.died)
	case code != 0:
		e.died = fmt.Sprintf("exit code %d", code)
	default:
		e.claim, e.reason = plainClaim(last.Result)
	}
	return e
}

// account matches what Claude Code says if the key or its spending limit is the cause.
var account = regexp.MustCompile(`(?i)credit balance|api key|authentication|unauthorized|forbidden|permission_error|billing|(usage|spend|spending) limit|\b40[13]\b`)

var (
	lengthError = regexp.MustCompile(`(?i)prompt is too long|exceed context limit|exceeded the [0-9,]+ output token maximum`)
	rateLimit   = regexp.MustCompile(`(?i)rate limit|per minute|\b429\b`)
)

// tooLong finds the errors that come from what the agent did, so that a repeat would be a
// second chance.
func tooLong(text string) bool {
	return lengthError.MatchString(text) && !rateLimit.MatchString(text)
}

var (
	words   = regexp.MustCompile(`\b(?:NOT\s+)?DONE\b`)
	closing = regexp.MustCompile(`\b(?:NOT\s+)?DONE[\s\pP\pS\pM\p{Cf}]*$`)
	// NOT YET DONE, NOT **DONE**, isn't DONE and so on, within a part of a sentence.
	otherNot = regexp.MustCompile(`\bNOT\b[\s\pP\pS]*\bDONE\b|(?i:\bnot|\bnever|\bcannot|n['’]t)\b[^.!?:;,\n]*\bDONE\b`)
)

// plainClaim reads the last message. Only the word that it closes with counts, and only
// if the other one is nowhere in the message.
func plainClaim(text string) (claim, reason string) {
	done, not := false, false
	for _, w := range words.FindAllString(text, -1) {
		done, not = done || w == "DONE", not || w != "DONE"
	}
	switch {
	case done && not:
		return claimNotDone, reasonBoth
	case !closing.MatchString(text):
		return claimNotDone, reasonNoAnswer
	case not:
		return claimNotDone, reasonSaid
	case otherNot.MatchString(text):
		return claimNotDone, reasonUnclear
	}
	return claimDone, ""
}

// change is what the box's repo has other than base: in the commit ref, or in /work if
// ref is "". Git's settings there are the agent's, so the form is spelled out.
func change(ctx context.Context, b Box, base, ref string) (patch []byte, unreadable bool, err error) {
	script := "exec 2>/dev/null\n"
	if ref == "" {
		script += "rm -f .git/index.lock; git add -A || exit\n"
		ref = "--cached " + base
	} else {
		ref = base + " " + ref
	}
	script += "git diff --binary --no-renames --no-ext-diff --no-textconv --no-color -U3 --src-prefix=a/ --dst-prefix=b/ " + ref + " -- . ':!.draoi'"
	var out bytes.Buffer
	code, err := b.Run(ctx, script, &out)
	if err != nil {
		return nil, false, fmt.Errorf("read the change: %w", err)
	}
	if code != 0 {
		return nil, true, nil
	}
	return out.Bytes(), false, nil
}

// logFiles are what the agents of either side leave to read, with their paths from /.
const logFiles = "home/agent/.claude/projects home/agent/plans work/.draoi/goals"

// keepLogs saves them after the result is on record. Without them, there is only a note.
func (s inBoxes) keepLogs(ctx context.Context, b Box, j job) error {
	if err := s.keep(ctx, b, j, j.name+".tar.gz", logFiles); err != nil {
		return j.note(fmt.Sprintf("the logs of %s are not saved: %v", j.name, err))
	}
	return nil
}

var errKeyInGit = errors.New("an agent put the key into git")

// keep saves files of the box, without the key.
func (s inBoxes) keep(ctx context.Context, b Box, j job, name, files string) (err error) {
	path := filepath.Join(j.dir, name)
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	z, code := newGzip(f), 0
	h := &hide{w: z, key: s.key}
	// Git packs what it saves, and there hide would not find the key.
	code, err = b.exec(ctx, strings.NewReader(s.key+"\n"), `exec 2>/dev/null
IFS= read -r key
if [ -n "$key" ] && git cat-file --batch-all-objects --batch | grep -qaF -f <(printf '%s\n' "$key"); then exit 9; fi
cd / && ls -d `+files+` | tar -cf - -T -`, h)
	if err = errors.Join(err, h.flush(), z.Close(), f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("save %s: %w", name, err)
	}
	if code == 9 {
		return errKeyInGit
	}
	return os.Rename(path+".new", path)
}
