package agent

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/proc"
)

// loginLimit is a variable so that a test need not wait.
var loginLimit = 15 * time.Second

// maxHelp is far more than the help of one command needs.
const maxHelp = 1 << 16

// LoggedIn asks the program of a whether it is logged in, with the environment that a
// alone would get. known is false if that cannot be told. What the program prints can
// name the person's account, so it is thrown away.
func LoggedIn(ctx context.Context, a contract.Agent) (known, ok bool, err error) {
	var args []string
	switch a.Use {
	case "claude":
		args = []string{"auth", "status"}
	case "codex":
		args = []string{"login", "status"}
	default:
		return false, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, loginLimit)
	defer cancel()
	// Not in the repo or a shared folder, whose files the program could read.
	dir, err := os.MkdirTemp("", "draoi-login-*")
	if err != nil {
		return false, false, err
	}
	defer os.RemoveAll(dir)
	help, err := os.CreateTemp(dir, "help-*")
	if err != nil {
		return false, false, err
	}
	defer help.Close()
	if err := os.Remove(help.Name()); err != nil { // it is read through the handle
		return false, false, err
	}
	r := Request{Dir: dir, Env: proc.Env(a.Env), Log: help}
	// A version without the command could take its words for a prompt, and call a model.
	if _, err := start(ctx, a, a.Use, append(slices.Clone(args), "--help"), r); err != nil {
		return false, false, err
	}
	b, err := io.ReadAll(io.NewSectionReader(help, 0, maxHelp))
	if err != nil || !strings.Contains(string(b), "Usage: "+a.Use+" "+strings.Join(args, " ")) {
		return false, false, err
	}
	r.Log = nil
	code, err := start(ctx, a, a.Use, args, r)
	if err != nil {
		return false, false, err
	}
	// Any other code is not about the login.
	return code == 0 || code == 1, code == 0, nil
}
