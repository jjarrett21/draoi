package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jjarrett21/draoi/internal/contract"
)

// codex runs Codex in its own sandbox, without the person's config, rules, apps,
// plugins, hooks and memories. AGENTS.md in its folder and the skills in
// ~/.agents/skills are still loaded.
type codex contract.Agent

func (c codex) args() []string {
	args := []string{"exec", "--json", "--ephemeral", "--ignore-user-config", "--ignore-rules",
		"--sandbox", "workspace-write", "--disable", "apps", "--disable", "plugins", "--disable", "hooks", "--disable", "memories",
		"-c", "skills.bundled.enabled=false", "-c", `approval_policy="never"`}
	if c.Model != "" {
		args = append(args, "-m", c.Model)
	}
	return append(args, "-") // the prompt is on stdin
}

// event is a line of Codex's output. What is in its "item" is never looked at:
// that can hold any text.
type event struct {
	Type    string
	Message string
	Error   struct{ Message string }
}

// Run never knows the cost: Codex reports tokens, not dollars.
func (c codex) Run(ctx context.Context, r Request) (Result, error) {
	a := contract.Agent(c)
	var last event // the one that says how it ended
	var problem string
	var said string // the last line that is not JSON, or one that says "error:", which usage can follow
	code, err := logged(ctx, a, "codex", c.args(), r, func(line []byte) {
		var got event
		json.Unmarshal(line, &got) // a field of another type does not hide the rest
		switch got.Type {
		case "turn.completed", "turn.failed":
			last = got
		case "error":
			problem = short(got.Message)
		}
		if text := string(line); line[0] != '{' && (strings.HasPrefix(text, "error:") || !strings.HasPrefix(said, "error:")) {
			said = text
		}
	})
	switch {
	case err != nil:
		return Result{}, err
	case last.Type == "turn.failed":
		why := short(last.Error.Message)
		if why == "" {
			why = "no reason given"
		}
		return Result{}, failed(a, r, why)
	case last.Type == "" && problem != "":
		return Result{}, failed(a, r, problem)
	case last.Type == "":
		return Result{}, failed(a, r, strings.TrimSpace(fmt.Sprintf("no final event (exit code %d) %s", code, short(said))))
	case code != 0:
		return Result{}, failed(a, r, fmt.Sprintf("exit code %d", code))
	}
	return Result{}, nil
}
