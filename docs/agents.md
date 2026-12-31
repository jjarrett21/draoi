# Agents

Install [Claude Code](#claude-code) or [Codex](#codex), log in once, and name it in `.draoi/config.json`:

```
{
  "agent": "claude",
  "model": "haiku",
  "allowed_tools": ["Bash(go test:*)"]
}
```

Only `agent` is required. Without `model`, the agent picks one. `allowed_tools` is for `claude` only, and an error with `codex`.

To name several agents, use `agents` and `roles` instead of `agent`:

```
{
  "agents": {
    "builder": {"use": "claude", "model": "haiku"},
    "second": {"use": "codex"}
  },
  "roles": {"build": "builder", "review": "second"}
}
```

The roles are `plan`, `build`, `review` and `takeover`. A role that you leave out gets the build agent. With one agent you need no `roles`. With more, `build` must be set.

An agent named `claude`, `codex` or `fake` must have that same name in `use`. [Files](reference.md#files) lists the other keys.

Before `approve` asks you anything, it checks that every agent it will use is installed: the builder, the takeover and, unless the review is off, the reviewer. `run` checks again before it starts one. If an agent is missing, Draoi stops and says so. It never picks another one for you.

## Your own agents

To use your own agents without changing the repo, put them in `~/.config/draoi/config.json`, or in `$XDG_CONFIG_HOME/draoi/config.json` if that variable is an absolute path. `{"agent": "codex"}` is enough to use Codex for every role. `agent` can be `claude`, `codex` or an agent that the repo's config defines.

With `agents` and `roles`, your file is added to the repo's. Your entry replaces a repo agent of the same name, and your `roles` change only the roles they name.

That file can hold `agent`, `agents` and `roles`, and nothing else. So it cannot change the checks, setup, protected or risky paths, limits or the repo's `env`. It is never committed. If a change to it changes the agent of any role but `plan`, `run` stops until you approve again. `verify` does not read it and needs no agent, so a repo's config can leave the agent out.

## A command of your own

```
{
  "agents": {
    "mine": {"command": ["my-agent", "--some-flag"]}
  }
}
```

- Draoi starts it in the worktree of the attempt, review or plan, without a shell, and gives it the prompt on standard input. Its output goes to a log.
- The program must be a name on your `PATH` or an absolute path. A relative path such as `./agent.sh` is refused, because an agent could rewrite that file.
- Exit code 0 means that it finished, and then Draoi checks the work, or reads the [findings](how-it-works.md#the-findings-file) or the plan. Any other code stops Draoi with exit code 3, and no failed attempt is counted. A reviewer or planner gets a second try first.
- What it may do is up to its own flags. Draoi does not limit it.

There is no built-in support for Cursor. For working unattended, the help of the version that was tried lists only `--force`, which allows every command that is not denied. You can add it as a command and choose its flags yourself.

## Claude Code

Log in once with `claude`. Draoi was tried with Claude Code 2.1.358 on macOS.

- It uses your normal login, and what it does counts as your usage. An API key in your environment is passed on only if you name it in `env`.
- Your personal settings, hooks, plugins and MCP servers are not loaded. Neither are your personal instructions: Draoi excludes the `CLAUDE.md` and `rules/` of your Claude config folder, and any `CLAUDE.md`, `CLAUDE.local.md`, `AGENTS.md` or `.claude/rules/` in a folder above the worktree. Auto memory is off. Instructions that your organization manages still apply. The target repo's own `.claude` settings and hooks and its `CLAUDE.md` are loaded, and Claude Code does not ask first whether you trust the folder. The repo's MCP servers are not.
- A repo that has an `AGENTS.md` and no `CLAUDE.md` was not tried. A `CLAUDE.md` that contains `@AGENTS.md` avoids the question.
- It runs with `--permission-mode acceptEdits`, so it can edit files without asking. Nobody is there to answer other questions, so what would need one is refused. Claude Code lets some shell commands through by itself, such as ones that only read. List any others it needs in `allowed_tools`, one permission rule per entry. A reviewer or planner needs them too, to run your tests. The repo's own settings can allow more.
- `git push` is refused, whatever `allowed_tools` says. That rule matches the command's text, so it is not a sandbox.
- With `budget_usd`, each attempt and review is told what is left of it. Claude Code checks that while it works. Before each one Draoi checks the total of the costs that were reported. See [Limits](limits.md#cost-and-logs) for what that misses.

## Codex

Log in once with `codex login`. On 2026-12-29 two tiny goals ran from start to finish with the real agents: Claude Code 2.1.358 (haiku) built and codex-cli 0.177.4 reviewed, and the other way round. Both were accepted, with no findings. In a later run on the same day, with Claude Code alone, the reviewer blocked two attempts and the takeover's work was accepted.

- It uses your normal login, and what it does counts as your usage.
- What this section says about what is loaded and what the sandbox stops was seen in a trial with codex-cli 0.177.4 on macOS.
- Your Codex config, rules, apps, plugins, hooks and memories are off, and so are the skills that come with Codex. The `AGENTS.md` in your Codex folder and the skills in `~/.agents/skills` are still loaded.
- To leave out that `AGENTS.md`, use a separate Codex folder. Log in there once with `CODEX_HOME=<folder> codex login`. Then export `CODEX_HOME` where you run Draoi, and name it in the agent's `env`:

```
{
  "agents": {
    "codex": {"use": "codex", "env": ["CODEX_HOME"]}
  }
}
```

- It runs in Codex's own sandbox and never asks for approval. The sandbox stops writes outside the worktree and temporary folders, writes to git's files, and network use.
- The sandbox also stops tools that write to a cache in your home folder, such as `go test`. Point them at a temporary folder: for Go, export `GOCACHE` and name it in the agent's `env`. Draoi's own checks run outside the sandbox.
- Its cost is not reported, so `budget_usd` does not limit it.
