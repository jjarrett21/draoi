# Draoi

Draoi runs a coding agent on a task you approved, again and again, until the task's check passes. The agent saying "done" counts for nothing. Draoi commits what the agent left, runs your check on a fresh checkout of that exact commit, and moves the goal branch only if it passes.

This is early work. It handles one task per goal. The [agent](#agents) is Claude Code, Codex or a command of your own. The demo and the tests use a scripted one.

## Demo

You need macOS or Linux, Git 2.36 or newer and Go 1.22 or newer. No API key and no network. From a fresh clone:

```
sh demo/run.sh
```

It builds Draoi, makes a tiny project in a new temporary folder, and shows you what will run. You answer the approval question yourself. The agent is scripted: no model is called. Its build cache and Draoi's [record](#limits) of the goal go in that folder too. Apart from what Go itself records, the only thing it changes outside the folder is Draoi's own cache folder.

The task is to make `add.sh` add two numbers. The first attempt hardcodes one answer and says it is done. This is trimmed output from a real run:

```
Approve and run these commands? [y/N] y

Baseline output of sh add_test.sh:
  | add 2 3: got '', want 5

Approved. Branch draoi/add is at e29c742cac8f8c666e59673667e181ad071d796a.

Attempt 1
Attempt 1 failed
Attempt 2
Outcome: accepted

What the scripted agent said after attempt 1:
  | Done. add.sh works and the task is complete.
What the check said about that work:
  | add 10 7: got '5', want 17
```

That output goes into the second attempt's prompt. The second scripted attempt fixes the script and is accepted.

The accepted work is on the branch `draoi/add`. To merge it, run this in the `project` folder inside the demo folder:

```
git add -- .draoi/.gitignore .draoi/config.json .draoi/goals/add 'add_test.sh'
git commit -m "Goal add" -- .draoi/.gitignore .draoi/config.json .draoi/goals/add 'add_test.sh'
git merge draoi/add
```

[Merging](#merging) says why there are three steps.

## How a run works

1. You write a goal and a task: what to do, a check command, the files the agent may change, and the proof files (usually tests) it may not change.
2. `draoi approve <goal>` shows you those files, the agents and every command that will run, and asks. On a yes it commits those files, runs the check on that commit before any work, and only then points the branch `draoi/<goal>` at it. The check must fail, with the text you said to expect. If it passes, or fails for another reason, the approval is refused and the branch does not move. With `baseline: pass` the check must pass instead. When you approve again after a task was accepted, work that still passes stays accepted.
3. `draoi run <goal>` gives the agent a new git worktree and the task. Worktrees are in your user cache folder: `~/Library/Caches/draoi` on macOS, `~/.cache/draoi` on Linux unless `XDG_CACHE_HOME` says otherwise. Draoi deletes each one after use.
4. When the agent stops, Draoi commits what it left. A change to proof files, to `.draoi/`, or outside the files the task owns fails the attempt.
5. Draoi runs the check in another new worktree of that commit. A pass moves `draoi/<goal>` to the commit. Then the goal check runs on the branch.
6. A failure is given to the next attempt. That attempt starts from the failed work, or from the goal branch if the work broke a rule.
7. The task is blocked when its attempts are used up, or when two in a row leave the same files or fail the same way.

Draoi never merges or pushes. Your checkout is left as it was, apart from Draoi's files under `.draoi/`. Look over the branch and [merge it](#merging) yourself.

If the files or agents you approved change, `run` stops until you approve again. Once setup, an agent or a check has run, Draoi looks again before the run ends. If something else has moved the goal branch or changed the saved approval, it removes the approval and exits with code 2. It also compares the saved approval as soon as each of those processes ends. Read the files and agents that `approve` shows before you say yes again.

If `draoi/<goal>` exists, approving again builds on it, whoever put commits there. Before the question, `approve` lists the files outside the contract that differ from where the branch left your `HEAD`, and from where Draoi last left the branch. If Draoi has no record of that, it warns that it cannot tell which commits are its own, and compares with your `HEAD` as it is now too. Files that the task does not own come first, with a warning, because no scope check has covered them. If anything is listed, or there is no record, it also gives the `git diff` commands to read the changes.

A run, and the check at approval, also note where your `HEAD` is. If it is somewhere else at the end of a run, the run and its report say so, with both commits and the changed files. The next `approve` says it before its question, until an approval succeeds. If it moved during the check at approval, there is no report: `approve` says it at the end if the approval succeeded, and else the next time. If you committed meanwhile, that is all it means.

To start over from your `HEAD`, run `git branch -D draoi/<goal>`, which drops that branch, and approve again. That builds on whatever `HEAD` holds. So if `approve` says that it moved and that was not you, put it right first.

If a run is killed, the next `run` stops what was left running and carries on. If it finds that the goal branch is not where the killed run could have left it, it removes the approval too.

## Merging

The goal branch holds the files under `.draoi/` and the proof files as you approved them. Git refuses to merge a branch over files that you have not committed, and Draoi adds one itself, `.draoi/.gitignore`. So commit them first, at the top of your repo:

```
git diff HEAD...draoi/<goal>
git add -- .draoi/.gitignore .draoi/config.json .draoi/goals/<goal> <proof files>
git commit -m "Goal <goal>" -- .draoi/.gitignore .draoi/config.json .draoi/goals/<goal> <proof files>
git merge draoi/<goal>
```

If git finds nothing to commit, go on to the merge. Add `.draoi/DOGMA.md` to both lists if you have one. The names after `--` keep other goals and other staged work out of the commit. Git refuses to merge while anything is staged, so commit or stash that work before the last step. The report and `draoi status <goal>` give the last three commands with the names filled in.

## Agents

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

The roles are `plan`, `build`, `review` and `takeover`. Only `build` is used so far. You can set the others, and `approve` shows them, but they do nothing yet. A role that you leave out gets the build agent. With one agent you need no `roles`. With more, `build` must be set.

An agent named `claude`, `codex` or `fake` must have that same name in `use`. [Files](#files) lists the other keys.

Before `approve` asks you anything, it checks that the build agent is installed. `run` checks again before it starts one. If the agent is missing, Draoi stops and says so. It never picks another one for you.

### Your own agents

To use your own agents without changing the repo, put them in `~/.config/draoi/config.json`, or in `$XDG_CONFIG_HOME/draoi/config.json` if that variable is an absolute path. `{"agent": "codex"}` is enough to use Codex for every role. `agent` can be `claude`, `codex` or an agent that the repo's config defines.

With `agents` and `roles`, your file is added to the repo's. Your entry replaces a repo agent of the same name, and your `roles` change only the roles they name.

That file can hold `agent`, `agents` and `roles`, and nothing else. So it cannot change the checks, setup, protected paths, limits or the repo's `env`. It is never committed. If a change to it changes the agent of any role, `run` stops until you approve again. `verify` does not read it and needs no agent, so a repo's config can leave the agent out.

### A command of your own

```
{
  "agents": {
    "mine": {"command": ["my-agent", "--some-flag"]}
  }
}
```

- Draoi starts it in the attempt's worktree, without a shell, and gives it the prompt on standard input. Its output goes to the attempt's log.
- The program must be a name on your `PATH` or an absolute path. A relative path such as `./agent.sh` is refused, because an agent could rewrite that file.
- Exit code 0 means that it finished, and then Draoi checks the work. Any other code stops the run with exit code 3, and no failed attempt is counted.
- What it may do is up to its own flags. Draoi does not limit it.

There is no built-in support for Cursor. For working unattended, the help of the version that was tried lists only `--force`, which allows every command that is not denied. You can add it as a command and choose its flags yourself.

### Claude Code

Log in once with `claude`. Draoi was tried with Claude Code 2.1.358 on macOS.

- It uses your normal login, and what it does counts as your usage. An API key in your environment is passed on only if you name it in `env`.
- Your personal settings, hooks, plugins and MCP servers are not loaded. Neither are your personal instructions: Draoi excludes the `CLAUDE.md` and `rules/` of your Claude config folder, and any `CLAUDE.md`, `CLAUDE.local.md`, `AGENTS.md` or `.claude/rules/` in a folder above the worktree. Auto memory is off. Instructions that your organization manages still apply. The target repo's own `.claude` settings and hooks and its `CLAUDE.md` are loaded, and Claude Code does not ask first whether you trust the folder. The repo's MCP servers are not.
- A repo that has an `AGENTS.md` and no `CLAUDE.md` was not tried. A `CLAUDE.md` that contains `@AGENTS.md` avoids the question.
- It runs with `--permission-mode acceptEdits`, so it can edit files without asking. Nobody is there to answer other questions, so what would need one is refused. Claude Code lets some shell commands through by itself, such as ones that only read. List any others it needs in `allowed_tools`, one permission rule per entry. The repo's own settings can allow more.
- `git push` is refused, whatever `allowed_tools` says. That rule matches the command's text, so it is not a sandbox.
- With `budget_usd`, each attempt is told what is left of it. Claude Code checks that during the attempt. Between attempts Draoi checks the total of the costs that were reported. See [Limits](#limits) for what that misses.

### Codex

Log in once with `codex login`. No goal has been run from start to finish with the real Codex through Draoi yet.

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

## Files

```
.draoi/config.json
.draoi/DOGMA.md                          optional, put at the top of every prompt
.draoi/goals/<goal>/GOAL.md
.draoi/goals/<goal>/tasks/<task>/TASK.md
```

Goal and task names use `a-z`, `0-9` and `-`. `GOAL.md` and `TASK.md` start with a frontmatter block between `---` lines. Each line in it is `key: value`, or `key:` followed by `- item` lines. It is not full YAML. The text below the block is the description. A task must have one.

A path ending in `/` covers everything under it. Any other path matches that one file. There are no globs.

`TASK.md`, from the demo:

```
---
check: sh add_test.sh
expect_failure: want 5
proof:
  - add_test.sh
owns:
  - add.sh
---
Make add.sh print the sum of its two arguments.
```

| `TASK.md` key | Meaning |
|---|---|
| `check` | Required. The command that must pass. |
| `owns` | Required list. The paths the agent may change. |
| `proof` | List of files the agent may not change. Without it, give `no_proof_reason`. |
| `no_proof_reason` | Why there are no proof files. |
| `expect_failure` | Text the check must print when it fails before any work. Required unless `baseline: pass`. |
| `baseline` | `fail` (default), or `pass` for work whose check passes already. |
| `reads` | List of files the agent is told to read. |
| `depends_on` | Not supported yet. Listing anything is an error. |

| `GOAL.md` key | Default | Meaning |
|---|---|---|
| `check` | required | Run on the goal branch after the task passes. |
| `proof` | none | List of more files the agent may not change. |
| `attempts` | 3 | Failed attempts before the task is blocked. |
| `attempt_minutes` | 30 | Time limit for one agent attempt. |
| `check_minutes` | 10 | Time limit for setup, and for each check. |
| `goal_minutes` | 180 | Time spent running since approval. It cuts an agent short, never a check. |
| `budget_usd` | 0 (no limit) | Money limit in dollars, over all attempts since approval, as reported by the agent. |

| `config.json` key | Meaning |
|---|---|
| `agent` | One agent for every role: `claude`, `codex`, or `fake`, which runs a script. Not together with `agents` or `roles`. |
| `model` | With `agent` set to `claude` or `codex`: the model to use. |
| `allowed_tools` | With `agent` set to `claude`: list of permission rules for what it may do without asking, such as `Bash(go test:*)`. |
| `fake_script` | With `agent` set to `fake`: list of shell commands, one per attempt, and the last one repeats. |
| `agents` | Named agents. The next table lists the keys of each. |
| `roles` | Which agent has each role: `plan`, `build`, `review`, `takeover`. Only `build` is used so far. |
| `setup` | Command run in a new worktree before each check and attempt. It must leave no changed or unignored files. |
| `env` | Names of extra environment variables for setup, checks and agents. Otherwise they get only `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TMPDIR`, `LANG` and `TERM`. `approve` and `run` warn about a named variable that is not set, here or in the build agent's `env`. An empty one counts as set. |
| `protected` | Paths that owning a folder around them does not open up. A protected path may change only if an `owns` entry that covers it is itself inside a protected pattern. |

| Key of an entry in `agents` | Meaning |
|---|---|
| `use` | `claude`, `codex` or `fake`. Give this or `command`, not both. |
| `command` | List: the program, then its arguments. |
| `model` | As above. Not with `command`. |
| `allowed_tools`, `fake_script` | As above. Only for `claude`, and only for `fake`. |
| `env` | Names of extra environment variables for this agent only. Setup and checks do not get them. |

## Commands

Build with `go build ./cmd/draoi`. Run it inside your repo.

| Command | What it does |
|---|---|
| `draoi approve <goal>` | Shows the goal and asks. Needs a terminal. |
| `draoi run <goal>` | Works on the approved goal until it is accepted, blocked, out of budget or stopped. |
| `draoi status <goal>` | Says where the goal stands and what to do next. Changes nothing. |
| `draoi verify <goal>` | Runs the task check and goal check on `HEAD`. No agent, no approval, no question. The contract files and proof must be committed. If the saved approval changes meanwhile, it is removed and the exit code is 2, so do not approve the goal at the same time. On macOS it still needs `HOME`, for the cache folder. |

`run` writes `.draoi/goals/<goal>/REPORT.md`. It says what happened, which checks ran on which commit, where the logs are, and what to do next.

| Exit code | Meaning |
|---|---|
| 0 | Success. For `run`, only an accepted goal. |
| 1 | Blocked, `verify` failed, or you said no at approval. |
| 2 | Wrong usage, a mistake in the files or in a config, or the goal needs approving again. |
| 3 | A problem with the environment, git, the lock or the agent, such as one that is not installed, or anything else. |
| 4 | Out of budget. |
| 130 | Stopped by a signal. A run that also removed the approval exits with 2. |

## Failures it is tested against

Each row that names a test has it in [`internal/engine/failures_test.go`](internal/engine/failures_test.go). Each test checks the outcome, the reason shown, and that the bad work was not accepted.

| # | What goes wrong | What happens | Test |
|---|---|---|---|
| 1 | The agent says it is done and the code is wrong | Blocked, with the check's output | `TestFailure01_FalseDone` |
| 2 | The agent rewrites the test to pass | Rejected, naming the file | `TestFailure02_EditsProof` |
| 3 | The agent also changes a file it does not own | Rejected, naming the file | `TestFailure03_OutsideScope` |
| 4 | Work is marked done, but its saved evidence is for an older commit | Not reported as accepted. You are asked to approve again | `TestFailure04_StaleEvidence` |
| 5 | The task is edited after approval | Stops before any agent starts | `TestFailure05_ContractEdited` |
| 6 | The check passes before any work, or fails for another reason | Approval refused | `TestFailure06_BadBaseline` |
| 7 | Two tasks claim the same files | Not covered yet: needs more than one task | none |
| 8 | Two tasks pass alone and break together | Not covered yet: needs more than one task | none |
| 9 | The agent makes the same wrong change twice | Blocked after two | `TestFailure09_NoProgress` |
| 10 | The agent or the check hangs, with a child process | Attempt fails, the child is stopped | `TestFailure10_Hangs` |
| 11 | Draoi is killed during the agent, during the check, or just before the branch moves | The next run finishes, and no failed attempt is counted | `TestFailure11_KilledAndResumed` |
| 12 | The time or money limit is reached | Out of budget, exit 4 | `TestFailure12_BudgetOut` |
| 13 | The agent's command is missing or exits with an error | Stops with exit 3, and no failed attempt is counted | `TestFailure13_AgentBroken`, `TestFailure13_CustomCommandMissing` |
| | The agent weakens the files, commits them to the goal branch and writes an approval to match | The approval is removed, exit 2, and nothing is accepted | `TestFailureForgedApproval` |
| | The agent moves the goal branch to a commit that changes a file outside its scope | The approval is removed. Approving again names that file, with a warning, before the question | `TestFailureMovedBranchIsShown` |

## Not built yet

- More than one task in a goal, and tasks in parallel.
- A review step. Every report says the review was not run.
- The `plan`, `review` and `takeover` roles. You can set them, but nothing uses them.
- Built-in support for Cursor.
- `init`. You write the files by hand.

## Why these choices

<!-- The author will write this section. -->

## Limits

**Trust**

- Draoi runs the repo's own shell commands. Running it on a repo you do not trust runs that repo's code. `verify` runs them without asking.
- Draoi does not sandbox agents. They run as you, with your files, ports, databases and network. Codex's own [sandbox](#codex) stops some writes and network use, but do not count on it to keep your files from being read. The worktrees of agents and checks share a parent folder. So a file that an agent writes next to its worktree can be read during a check by a tool that looks in parent folders for its settings.
- Draoi detects changes to the repo's settings that can alter what git checks out or commits, to the goal branch and saved approval during a run, and to the proof files. It does not detect every write elsewhere.
- It does not check remotes, credentials, aliases, or hooks in `.git/hooks`. A hook that an agent leaves there runs the next time you use git yourself.
- An agent that kills Draoi during its attempt can still forge the local approval, because it runs as you. After any run that did not end by itself or with one Ctrl-C, including `kill -9`, run `draoi approve <goal>` again before the next `run`, and read the files and agents it shows. Reading the files on `draoi/<goal>` is not enough: the agent can also have changed your personal config, `~/.config/draoi/config.json` or `$XDG_CONFIG_HOME/draoi/config.json`, which says what runs as the agent, and forged an approval to match.
- An agent or a check can change your personal config, which every goal in every repo uses. Draoi warns if the file changed during a run or during the check at approval, and each `approve` shows the agents before it asks. `verify` does not look at that file.
- Where Draoi last left the goal branch, and where your `HEAD` was, are saved outside the repo, in one record per goal. It is `<goal>.json` in a folder for the repo under `~/.local/state/draoi`, or under `$XDG_STATE_HOME/draoi` if that variable is an absolute path. All worktrees of the repo share it, so a replaced task folder or another worktree does not lose it, and two worktrees cannot work on one goal at once. `approve` and `run` need that folder. `verify` needs it only if there is a saved approval, and `status` never does.
- An agent runs as you, so it can still change or delete that record. A run puts its own record back once its processes have ended, if it can write there. An agent that makes the record's folder read-only can stop that, and the run then ends with an error; if the agent changed the record first, `approve` may miss a moved branch. A process that outlives the run, an agent that kills Draoi, or an agent working on another goal can still change it, and then `approve` may miss a moved branch. Code that a check runs in `verify` can too, unless `verify` notices that the approval changed. `verify` then puts the record back as it read it, so a note that another worktree's `HEAD` moved meanwhile can be lost. `verify` does not watch your `HEAD`.
- If the record is gone and the goal branch exists, Draoi does not guess: every `approve` warns until one succeeds. A repo that you moved or cloned has no record either. If the goal branch was dropped too, nothing says any more that your own branch moved.
- An agent that changes your global git config, or puts a program such as `git` in a folder on your `PATH`, can still forge an approval. Draoi looks at neither.
- An agent can also forge the approval of another goal in the same repo. Draoi warns when another goal's approval or branch changed during a run, but cannot tell whether that was you. Unless it was, approve that goal again before you run it.
- Removing the approval can fail, for example if the file was made immutable or given an access control list. Draoi says so. Do not run again until you have deleted it.

**What a pass can hide**

- Code the agent owns runs inside the check's process, so it can force a pass. A Go `TestMain` that exits 0 is one example. Read the change before you merge. The planned review step is meant to catch this.
- `verify` shows that the checks pass on a commit, not that the work went through approval.
- The terminal check at approval stops pipes and files, but a program can fake a terminal.

**Processes**

- A process that leaves its process group can outlive a run. One that does could forge the local approval or state, and change your personal config to match. If you find one, stop it and approve the goal again.
- If `approve` or `verify` is killed, its check can keep running.
- If a killed run left processes whose group leader has since gone, Draoi cannot stop them safely. It only warns.

**Git**

- Git filters, ssh and signing that prompt on the terminal do not work during Draoi commands. Use an ssh agent or a keychain.
- The settings check covers the repo's `core`, `filter`, `diff`, `merge`, `include`, `submodule` and `extensions` settings, `.git/info/attributes` and `.git/info/exclude`. It does not cover your global git config, or the default global ignore and attributes files. A file named by `core.excludesFile` or `core.attributesFile` is covered.
- A `setup` command that changes those settings can stop a run. `approve` and `verify` only warn when they change.
- When the goal check fails, the goal is blocked, but `draoi/<goal>` already holds the work that passed the task check.
- Runs leave refs under `refs/draoi/<goal>/`, one for each attempt that was committed.
- Edits inside an initialised submodule are not captured.
- An agent that runs `git init` in a new folder fails the attempt.
- Draoi refuses a repo with `core.symlinks=false` that contains a symlink, and a repo whose line endings are not normalized.

**Cost and logs**

- `budget_usd` works only if the agent reports its cost, and one attempt can go past it. Codex, your own commands and the scripted agent report none. Claude Code reports it at the end, so an attempt that is stopped before that, by a time limit or by you, adds nothing to the total. The report and `status` then say "at least", or "not reported" if no attempt reported a cost.
- The cost comes from the agent's log. A process that the agent started and that writes there around the time of Claude Code's last line, or after it, can forge it.
- Claude Code keeps its own record of each session under `~/.claude`.
- If Draoi is killed during an attempt, the time in that attempt is not counted.
- Logs may contain secrets. They stay in `.draoi/`, where Draoi tells git to ignore them.

**Platforms**

- macOS and Linux only. Linux needs `ps` from procps, not BusyBox.

## Development

```
gofmt -l .
go vet ./...
go test -race ./...
```

The tests use real git in temporary folders, with no network and no model. Two more tests run Claude Code and Codex on a tiny task, use your logins and cost money or usage, so they are skipped unless you ask for them: `DRAOI_LIVE=1 go test -count=1 -run Live -v ./internal/agent/`. There are no dependencies outside the Go standard library.

## Credits

Draoi borrows folders as contracts from Interpretable Context Methodology (Van Clief and McDermott, arXiv 2603.16021), and enforces them. Some of what is planned next takes ideas from [jidoka](https://github.com/kwhitaker/jidoka).

The prompts include adapted versions of these skills, each under the MIT licence. [`internal/skills`](internal/skills) holds each one with its licence, the commit it was taken from and what was changed.

- `ponytail` by DietrichGebert, from [ponytail](https://github.com/DietrichGebert/ponytail): in every worker's prompt.
- `verification-before-completion` by Jesse Vincent, from [superpowers](https://github.com/obra/superpowers): in every worker's prompt.
- `diagnosing-bugs` by Matt Pocock, from [skills](https://github.com/mattpocock/skills): in a worker's prompt after a failure.
- `code-review`, also by Matt Pocock and from there: for the planned review step.

## Licence

MIT. See [LICENSE](LICENSE).
