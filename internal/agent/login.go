package agent

import (
	"context"
	"os"
	"time"

	"github.com/jjarrett21/draoi/internal/contract"
	"github.com/jjarrett21/draoi/internal/proc"
)

// loginLimit is a variable so that a test need not wait.
var loginLimit = 15 * time.Second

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
	// Not in the repo, whose files the program could read or add to.
	code, err := start(ctx, a, a.Use, args, Request{Dir: os.TempDir(), Env: proc.Env(a.Env)})
	if err != nil {
		return false, false, err
	}
	// Any other code is not about the login, such as 2 from a version without this command.
	return code == 0 || code == 1, code == 0, nil
}
