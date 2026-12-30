package engine

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/gitx"
	"github.com/jjarrett21/draoi/internal/store"
)

// consent returns nil only if the person has said yes, now or earlier, to what cfg makes
// Draoi run in this repo and to agents. Until it does, nothing that cfg or agents name
// may run, and no git call may check out files, which can run a filter. in is nil if no
// person can answer.
func consent(ctx context.Context, repo gitx.Repo, cfg contract.Config, agents []contract.Agent, in *bufio.Reader, out io.Writer) error {
	shown, hash, err := consentTo(repo.Root, cfg, agents)
	if err != nil {
		return err
	}
	common, err := repo.Offline().CommonDir()
	if err != nil {
		return err
	}
	if known, err := store.Consented(common, hash); err != nil || known {
		return err
	}
	if in == nil {
		return needsApproval{errors.New("you have not yet agreed to what Draoi runs in this repo, and standard input is not a terminal to ask on: run this once in a terminal")}
	}
	shown = append([]byte("You have not yet agreed to what Draoi runs in this repo, or it has changed:\n"), shown...)
	if err := ask(ctx, in, out, shown, "Let Draoi run these in this repo?"); err != nil {
		return err
	}
	return store.Consent(common, hash)
}

// consentTo is what a consent covers in the repo at root: as the person sees it, and its
// hash. All that is hashed is shown, and also what else of the repo reaches the agents. The
// order of agents does not count, nor that roles share one.
func consentTo(root string, cfg contract.Config, agents []contract.Agent) (shown []byte, hash string, err error) {
	agents = slices.Clone(agents)
	slices.SortStableFunc(agents, func(a, b contract.Agent) int { return cmp.Compare(a.Name, b.Name) })
	agents = slices.CompactFunc(agents, func(a, b contract.Agent) bool { return reflect.DeepEqual(a, b) })
	b, err := json.Marshal(struct {
		Setup, Check string
		Env          []string
		Agents       []contract.Agent
	}{cfg.Setup, cfg.Check, cfg.Env, agents})
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(append([]byte("draoi consent 1\n"), b...))

	var s bytes.Buffer
	if cfg.Setup != "" {
		fmt.Fprintf(&s, "  setup, before every check and attempt: %s\n", name(cfg.Setup))
	}
	if cfg.Check != "" {
		fmt.Fprintf(&s, "  check of every goal that has none of its own: %s\n", name(cfg.Check))
	}
	for _, a := range agents {
		showAgent(&s, "agent", a)
	}
	if slices.ContainsFunc(agents, func(a contract.Agent) bool { return a.Use == "claude" }) {
		fmt.Fprintln(&s, "  Claude Code also loads this repo's own .claude settings, hooks and CLAUDE.md")
	}
	if has(root, ".draoi/DOGMA.md") {
		fmt.Fprintln(&s, "  the text of .draoi/DOGMA.md goes into every prompt")
	}
	if len(cfg.Env) > 0 {
		fmt.Fprintf(&s, "  extra environment variables passed in: %s\n", names(cfg.Env))
	}
	return s.Bytes(), hex.EncodeToString(sum[:]), nil
}
