# Setup

## Init

`draoi init` asks for up to three things and writes `.draoi/config.json` and `.draoi/.gitignore`:

- **The check command**, which every goal's work has to pass. Enter takes the guess, if there is one: `go test ./...` for a `go.mod`, the `test` script of a `package.json`, `cargo test` for a `Cargo.toml`, `pytest` for a `pyproject.toml` or `pytest.ini`, or `make test` for a `Makefile` that has it.
- **The setup command**, which prepares a fresh checkout. For a Node repo with a lock file it guesses the install command. Type `none` if you want no setup.
- **The agent**, if both Claude Code and Codex are installed.

With Claude Code, `init` also writes a rule to [`allowed_tools`](agents.md#claude-code) that lets it run the check by itself. If the check holds quotes, a `*` or other shell syntax, there is no safe rule, and `init` says how to add your own.

`init` does not ask about money or models. Two settings are worth adding by hand: [`model`](agents.md) in `.draoi/config.json`, because otherwise the agent picks one, and [`budget_usd`](reference.md#files) in each goal's `GOAL.md`, because otherwise there is no money limit.

`init` runs neither the check nor the setup. It needs a terminal. If the repo has a `.draoi/config.json` already, it changes nothing. If neither agent is installed, it stops: to use [a command of your own](agents.md#a-command-of-your-own), write the config by hand.

## Doctor

`draoi doctor` tells you whether the repo is ready, and changes nothing in it. It looks at git, the first commit, the config, and whether each agent is installed and logged in. Then it runs the setup and the default check in a new worktree of your `HEAD`, for at most 10 minutes each. It calls no model.

Each line starts with `ok`, `problem` or `unknown`. A problem comes with what to do about it, and makes the exit code 3. A check that runs and fails is `ok`, with the end of its output, because only you know whether it should pass now.

### What you agree to

`doctor` and `plan` run commands before there is a goal to approve. So the first of them shows you the setup, the default check, the agents and the names of the extra environment variables, and asks. It also says if Claude Code will load the repo's own `.claude` settings, hooks and `CLAUDE.md`, and if there is a `.draoi/DOGMA.md`, whose text goes into every prompt. A change to those does not make it ask again. `init` shows the same, and your answers there count as a yes. Draoi saves the yes for the repo, with all its worktrees, and asks again only when one of those things changes. It does not stand in for `approve`, which asks for every goal.

## Use it from a chat

With the [`draoi` skill](../skills/draoi/SKILL.md), you can ask for a fix in your usual Claude Code or Codex chat, as in "use Draoi to fix ENG-123". The agent writes the goal and a failing test, gives you the `draoi approve` command, starts the run once you have approved, and explains the result. In a new chat, "where is ENG-123?" tells you where it stands. You still approve in a terminal yourself.

First [set up your repo](../README.md#start), up to `draoi doctor`. Then, for Claude Code:

```
mkdir -p ~/.claude/skills/draoi
curl -fsSL https://raw.githubusercontent.com/jjarrett21/draoi/main/skills/draoi/SKILL.md -o ~/.claude/skills/draoi/SKILL.md
```

For Codex, use `~/.agents/skills/draoi` instead, in both lines. Codex's sandbox does not let `draoi run` start, so Codex has to ask you to run that command outside it.

The skill is only instructions, which an agent can ignore. What gets accepted is still decided by Draoi.
