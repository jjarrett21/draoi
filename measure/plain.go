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

// agents runs a script that starts agents, and returns what it said. stopped is whether
// limit ended it.
func (s inBoxes) agents(ctx context.Context, b Box, j job, limit time.Duration, in, script string) (out []byte, code int, seconds float64, stopped bool, err error) {
	if err := j.begin(); err != nil {
		return nil, -1, 0, false, err
	}
	timed, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var said bytes.Buffer
	start := time.Now()
	code, err = b.exec(timed, strings.NewReader(s.key+"\n"+in), takeKey+script, io.MultiWriter(j.log, &said))
	seconds = time.Since(start).Seconds()
	// If Docker failed as well, err is more than the limit's own error.
	if err == context.DeadlineExceeded && ctx.Err() == nil {
		stopped, err = true, nil
	}
	return said.Bytes(), code, seconds, stopped, err
}

// after is for what comes after paid work, which a Ctrl-C must not lose.
func after(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
}

func (s inBoxes) plain(ctx context.Context, j job) (e ended, err error) {
	b, err := s.open(ctx, j)
	if err != nil {
		return e, err
	}
	defer j.close(b)
	var args []string
	for _, a := range plainArgs {
		args = append(args, quote(a))
	}
	out, code, seconds, stopped, err := s.agents(ctx, b, j, plainLimit, plainPrompt(j.Task),
		"export CLAUDE_CODE_DISABLE_AUTO_MEMORY=1\nexec claude "+strings.Join(args, " "))
	if err != nil {
		return e, err
	}
	if e = plainEnd(out, code); stopped {
		e = ended{claim: claimNotDone, reason: reasonTime}
	}
	e.seconds = seconds
	ctx, cancel := after(ctx)
	defer cancel()
	if err := s.keep(ctx, b, j, j.name+".tar.gz", logFiles); err != nil || e.died != "" {
		return e, err
	}
	e.patch, e.unreadable, err = change(ctx, b, j.Base, "")
	return e, err
}

// result is the line that Claude Code ends its output with.
type result struct {
	Type, Subtype, Result string
	IsError               bool     `json:"is_error"`
	Cost                  *float64 `json:"total_cost_usd"`
}

// plainEnd reads what Claude Code printed as Draoi's adapter does, so that the same
// ends count as a run that died on both sides.
func plainEnd(out []byte, code int) (e ended) {
	var last *result
	for _, line := range bytes.Split(out, []byte("\n")) {
		var r result
		json.Unmarshal(line, &r) // a field of another type does not hide the rest
		if r.Type == "result" {
			last = &r
		}
	}
	if last == nil {
		return ended{died: fmt.Sprintf("no result (exit code %d)", code)}
	}
	if last.Cost != nil && *last.Cost >= 0 {
		e.cost, e.costKnown = *last.Cost, true
	}
	switch {
	case strings.HasPrefix(last.Subtype, "error_max_budget"):
		e.claim, e.reason = claimNotDone, reasonBudget
	case last.IsError || strings.HasPrefix(last.Subtype, "error"):
		e.died = last.Result
		if e.died == "" {
			e.died = "error: " + last.Subtype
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
	words   = regexp.MustCompile(`\b(?:NOT\s+)?DONE\b`)
	closing = regexp.MustCompile(`\b((?:NOT\s+)?DONE)[\s\pP` + "`" + `]*$`)
)

// plainClaim reads the last message. Only the word that it closes with counts, and only
// if the other one is nowhere in the message.
func plainClaim(text string) (claim, reason string) {
	done, not := false, false
	for _, w := range words.FindAllString(text, -1) {
		done, not = done || w == "DONE", not || w != "DONE"
	}
	last := closing.FindStringSubmatch(text)
	switch {
	case done && not:
		return claimNotDone, reasonBoth
	case last == nil:
		return claimNotDone, reasonNoAnswer
	case not:
		return claimNotDone, reasonSaid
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
const logFiles = "home/agent/.claude/projects work/.draoi/goals tmp/draoi-plan-*"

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
		return errors.New("an agent put the key into git, so nothing of its box is kept")
	}
	return os.Rename(path+".new", path)
}
