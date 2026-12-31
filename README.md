# Draoi

Draoi runs a coding agent on a task you approved, again and again, until its work is accepted. The agent saying "done" counts for nothing. Draoi commits what the agent left, runs your checks on a fresh checkout of that exact commit, and then has a fresh agent [review](#review) it. The goal branch moves only if the checks pass and the review finds nothing that blocks.

You can write the task yourself, or have an agent [draft it from an issue](#plan). If it is too much for one task, a goal can have [several](#large-issues), built side by side. This is early work.

## Start

You need macOS or Linux, Git 2.36 or newer, Go 1.22 or newer to build Draoi, and Claude Code or Codex, installed and logged in. One [agent](#agents) is enough. To look around without one, run the [demo](#demo) first.

In a clone of this repo, run `go install ./cmd/draoi`. It puts `draoi` in the `bin` folder of `go env GOPATH`, which has to be on your `PATH`. Then set up your own repo, once, at its top:

```
draoi init
git add .draoi
git commit -m "Set up Draoi" -- .draoi
draoi doctor
```

After that, each piece of work goes like this:

```
draoi plan "The total is wrong for an order of more than one unit"
draoi approve total-units
draoi run total-units
```

This is trimmed output of those three commands. The agent was a script here, so no model wrote the plan:

```
Question 1 of 1:
  | Should an order of 0 units cost 0? I recommend yes: that is what the price times the units gives.
Answer in one line, or Enter to let the planner decide:
The planner writes the draft, for at most 30m0s
Draoi runs the check of the draft: go test -run TestTotal ./...
The check fails now, for the reason that the draft gives

Goal: total-units
Size: small
Why:
  | One function changes, and one test covers it.
What the planner assumed:
  | - Total stays in cents, as the price is.
  | - Left out: a negative number of units. The issue does not mention it.

Written:
  .draoi/goals/total-units/GOAL.md
  .draoi/goals/total-units/tasks/total/TASK.md
  total_units_test.go
Next: read these files and change what you like. Then run "draoi approve total-units"

Approve and run these commands? [y/N] y

Baseline output of go test -run TestTotal ./...:
  | --- FAIL: TestTotalOfSeveralUnits (0.00s)
  |     total_units_test.go:7: Total(250, 3) = 250, want 750

Approved. Branch draoi/total-units is at 9aac43857d155714fa6fd464a842c8cda6a70f5e.

Attempt 1
Review of attempt 1
Outcome: accepted
```

The work is now on the branch `draoi/total-units`. Look it over and [merge it](#merging) yourself.

## Init

`draoi init` asks for up to three things and writes `.draoi/config.json` and `.draoi/.gitignore`:

- **The check command**, which every goal's work has to pass. Enter takes the guess, if there is one: `go test ./...` for a `go.mod`, the `test` script of a `package.json`, `cargo test` for a `Cargo.toml`, `pytest` for a `pyproject.toml` or `pytest.ini`, or `make test` for a `Makefile` that has it.
- **The setup command**, which prepares a fresh checkout. For a Node repo with a lock file it guesses the install command. Type `none` if you want no setup.
- **The agent**, if both Claude Code and Codex are installed.

With Claude Code, `init` also writes a rule to [`allowed_tools`](#claude-code) that lets it run the check by itself. If the check holds quotes, a `*` or other shell syntax, there is no safe rule, and `init` says how to add your own.

`init` does not ask about money or models. Two settings are worth adding by hand: [`model`](#agents) in `.draoi/config.json`, because otherwise the agent picks one, and [`budget_usd`](#files) in each goal's `GOAL.md`, because otherwise there is no money limit.

`init` runs neither the check nor the setup. It needs a terminal. If the repo has a `.draoi/config.json` already, it changes nothing. If neither agent is installed, it stops: to use [a command of your own](#a-command-of-your-own), write the config by hand.

## Doctor

`draoi doctor` tells you whether the repo is ready, and changes nothing in it. It looks at git, the first commit, the config, and whether each agent is installed and logged in. Then it runs the setup and the default check in a new worktree of your `HEAD`, for at most 10 minutes each. It calls no model.

Each line starts with `ok`, `problem` or `unknown`. A problem comes with what to do about it, and makes the exit code 3. A check that runs and fails is `ok`, with the end of its output, because only you know whether it should pass now.

### What you agree to

`doctor` and `plan` run commands before there is a goal to approve. So the first of them shows you the setup, the default check, the agents and the names of the extra environment variables, and asks. It also says if Claude Code will load the repo's own `.claude` settings, hooks and `CLAUDE.md`, and if there is a `.draoi/DOGMA.md`, whose text goes into every prompt. A change to those does not make it ask again. `init` shows the same, and your answers there count as a yes. Draoi saves the yes for the repo, with all its worktrees, and asks again only when one of those things changes. It does not stand in for `approve`, which asks for every goal.

## Plan

`draoi plan <text>` turns an issue into a goal and failing tests. The planner decides whether that takes one task or [several](#large-issues), and is told to prefer one. `--small` or `--large`, before the text, decides it. `--goal <goal>` [adds to a goal](#when-it-does-not-get-done) that you approved before. Instead of text, name a file, or use `-` to read standard input, as in `gh issue view 12 | draoi plan -`. A single word is taken for the name of a file, and if there is none, `plan` stops with exit code 2. To plan a single word, send it with `-`. An issue can be up to 256 KiB. `plan` needs a terminal for your answers, also with `-`.

1. The `plan` agent reads your last commit in a worktree of its own. Uncommitted files are listed, because it does not see them.
2. It can ask you up to five questions. Press Enter to let it decide. You cannot go back to an answer: to correct one, press Ctrl-C and plan again. It is told to plan only what the issue asks, and to write down what it assumed.
3. It writes `GOAL.md`, and a `TASK.md` and tests for each task. Draoi runs each task's check on them. It has to fail, with the text that the draft says. That of a task that waits for others may fail for another reason. If the draft is not good, the agent is told why. After three bad drafts `plan` gives up.
4. If a task owns a [`risky`](#files) path, or if there are several, the review agent says which bugs the tests would miss, and the planner improves them once. `approve` shows you what is still missed.
5. Draoi copies the files into your checkout. It commits nothing and makes no branch. Read them, change what you like, and approve the goal.

Only the goal's own files and its proof files are copied. Anything else that the planner changed is left out, and named. A draft that changes the config or another goal does not count. If the draft would overwrite a file with uncommitted changes, or your `HEAD` (with `--goal`, the goal branch) moved meanwhile, nothing is written. The last draft is then [kept elsewhere](#files), and `plan` says where. The same goes for three bad drafts, and for Ctrl-C once there is a draft.

The files of one plan can be up to 100 MiB, all of them together.

`plan` can take long. Each start of an agent may take 30 minutes, and one that fails or leaves no valid file gets a second try. At worst that is 8 starts, or 4 hours: 2 for the questions and 6 for three drafts. With a risky path or several tasks it is 14 starts, or 7 hours. Setup and the checks come on top. Usually it is one start for the questions and one for the draft, and with a risky path or several tasks one more for the review.

## Demo

The demo needs no agent, no API key and no network. From a fresh clone:

```
sh demo/run.sh
```

It builds Draoi, makes a tiny project in a new temporary folder, and shows you what will run. You answer the approval question yourself. The builder and the reviewer are scripted. Its build cache and Draoi's [record](#limits) of the goal go in that folder too. Apart from what Go itself records, the only thing it changes outside the folder is Draoi's own cache folder.

The task is to make `add.sh` add two numbers. The first attempt hardcodes one answer and says it is done. The second hardcodes both answers that the test asks for, so the test passes, and the reviewer notices. This is trimmed output from a real run:

```
Approve and run these commands? [y/N] y

Baseline output of sh add_test.sh:
  | add 2 3: got '', want 5

Approved. Branch draoi/add is at fca13f8ca2f0d8af331e8bf6cdadb4852e039489.

Attempt 1
Attempt 1 failed
Attempt 2
Review of attempt 2
Attempt 2 failed
Attempt 3
Review of attempt 3
Outcome: accepted

What the scripted builder said after attempt 1:
  | Done. add.sh works and the task is complete.
What the check said about that work:
  | add 10 7: got '5', want 17

Attempt 2, commit da42061c958e92774cace33d3b50923a39b01d0d: reviewed by reviewer, findings: 1
- finding 2-1: blocking, wrong-result, fixed
  file: add.sh
  | sh add.sh 4 4 prints 17, and the sum is 8. The script only knows the answers that the test asks for.
  Its script showed the problem. You can keep it as a test:
  | test $(sh add.sh 4 4) = 8
```

What the check or the reviewer said goes into the next attempt's prompt. The third attempt adds the numbers. It has to pass the test and the reviewer's script, gets a review of its own, and is accepted.

The accepted work is on the branch `draoi/add`. To merge it, run this in the `project` folder inside the demo folder:

```
git add -- .draoi/.gitignore .draoi/config.json .draoi/goals/add 'add_test.sh'
git commit -m "Goal add" -- .draoi/.gitignore .draoi/config.json .draoi/goals/add 'add_test.sh'
git merge draoi/add
```

[Merging](#merging) says why there are three steps.

## How a run works

1. You, or [`plan`](#plan), write a goal and a task: what to do, a check command, the files the agent may change, and the proof files (usually tests) it may not change.
2. `draoi approve <goal>` shows you those files, the agents and every command that will run, and asks. On a yes it commits those files, runs the check on that commit before any work, and only then points the branch `draoi/<goal>` at it. The check must fail, with the text you said to expect. If it passes, or fails for another reason, the approval is refused and the branch does not move. With `baseline: pass` the check must pass instead. When you approve again after a task was accepted, work that still passes stays accepted. Work that had passed its check when a limit was reached can be kept too: see [one task](#limits) or [several](#when-it-does-not-get-done).
3. `draoi run <goal>` gives the agent a new git worktree and the task. Worktrees are in your user cache folder: `~/Library/Caches/draoi` on macOS, `~/.cache/draoi` on Linux unless `XDG_CACHE_HOME` says otherwise. Draoi deletes each one after use.
4. When the agent stops, Draoi commits what it left. A change to proof files, to `.draoi/`, or outside the files the task owns fails the attempt.
5. Draoi runs the task's check in another new worktree of that commit, then the [scripts](#review) of earlier findings, then the goal's check.
6. If all of them pass, the review agent looks at the commit. A blocking finding fails the attempt.
7. Only work that got through all of this moves `draoi/<goal>` to its commit.
8. A failure is given to the next attempt. That attempt starts from the failed work, or from the goal branch if the work broke a rule.
9. An agent is stuck when its attempts are used up, or when two in a row leave the same files, fail the same way, or get a blocking finding of the same kind in the same file. Then the takeover agent starts again from the approved work, with the last failure and every finding so far, and as many attempts. Time and money already spent still count. If it gets stuck too, the task is blocked.

With one agent, the same agent takes over from itself, without its earlier work. With several tasks, some of this is different: see [Large issues](#large-issues).

Draoi never merges or pushes. Your checkout is left as it was, apart from Draoi's files under `.draoi/`. Look over the branch and [merge it](#merging) yourself.

If the files or agents you approved change, or something else moves the goal branch, `run` stops until you approve again, and `approve` shows the files and agents and what changed on the branch. To start over from your `HEAD`, run `git branch -D draoi/<goal>`, which drops that branch, and approve again. [Limits](#limits) says what Draoi notices and what it can miss, and why you should approve again after a `kill -9`.

## Review

The review agent is a new process in its own new worktree. Draoi gives it the goal, the task, the whole change since approval and the check's output. It does not give it the builder's prompt, log or explanation. Whatever the reviewer changes is thrown away. Only its findings count.

- A **blocking** finding is a concrete case where the change is wrong. It fails the attempt. An extreme input that nobody would plausibly send does not count, unless it loses data or is unsafe. A **note** goes into the report and blocks nothing.
- A blocking finding can come with a small shell script that fails while the bug is there. Draoi runs it on the commit. If it fails there, it joins the checks: every later attempt has to pass it, until you waive the finding or a new approval starts the task again. If it passes, times out or cannot run, it is not used, but the finding still blocks.
- A review can only block. Work that fails a check is never reviewed, and never accepted.
- If the reviewer fails, times out or leaves no valid findings, Draoi tries once more. Then it stops with exit code 3 and keeps the work. The next `run` reviews the same commit and starts no builder for that task.
- Work with the same files as some that a review refused is refused again without a new review. Once you have [waived](#when-a-finding-is-wrong) everything that blocked it, work with the same files needs no new review either.

`review: off` in `GOAL.md` turns the review off for that goal, and `approve` and the report say so. Nothing turns Draoi's own checks off.

### The findings file

The review prompt explains this format, so a [command of your own](#a-command-of-your-own) can review if it follows its prompt. The reviewer writes `.draoi-review/findings.json` in its worktree:

```
{
  "findings": [
    {
      "severity": "blocking",
      "kind": "wrong-result",
      "file": "add.sh",
      "situation": "sh add.sh 4 4 prints 17, and the sum is 8.",
      "script": "test $(sh add.sh 4 4) = 8"
    }
  ]
}
```

`{"findings": []}` means that nothing was found. A missing file does not.

| Key | Meaning |
|---|---|
| `severity` | `blocking` or `note`. |
| `kind` | `wrong-result`, `crash`, `data-loss`, `security`, `missing-requirement`, `broken-caller`, `test-gap` or `standards`. |
| `file` | One path inside the repo, such as `src/total.sh`. |
| `situation` | What happens, and what should. At most 4 KiB. A finding that leaves it blank becomes a note. |
| `script` | Optional. At most 16 KiB. It has to exit with 0 once the bug is fixed. A note's script is dropped. |

Every value is a string. An unknown or repeated key, more than 50 findings or a file over 256 KiB makes the whole file invalid. Beside it the reviewer finds `changes.diff` and `check.log`.

### When a finding is wrong

`draoi waive <goal> <finding>` shows a blocking finding and asks why it is wrong. With several tasks, a finding is named `<task>/<id>`, or `final/<id>` if the last review made it. Like `approve`, it needs a real terminal. An empty answer changes nothing. With a reason, the finding stops blocking and its script is dropped, until a new approval starts the task again.

It accepts nothing by itself, and a waiver never passes a failed check. If nothing else speaks against the attempt, it no longer counts as failed. If it was the last one, or you stopped the same agent's next one with Ctrl-C, the next `run` puts its commit through the checks again. That commit, or a later one with the same files, needs no new review, unless a run was killed since. `waive` does not rewrite `REPORT.md`, but `draoi status <goal>` is current. The next report has the finding and your reason.

## Large issues

Use several tasks when the work has parts that can each be tested alone. Every task costs at least one agent start and one review, so leave together what fits in one. `draoi plan --large <text>` writes 2 to 8 tasks. By hand you can write up to 20. None may be named `final`. A task lists in `depends_on` the tasks whose work it needs. Two tasks that could run at the same time may not own the same path.

`draoi approve` shows every task, what it waits for and the order of the work, and asks once for all of them. While a task waits for others, its check may fail for any reason, but not pass, unless it says `baseline: pass`. When the task starts, its check has to do what `TASK.md` says, or the task is blocked. `draoi run` works on up to three tasks at once, or as many as [`parallel`](#files) says. This is trimmed output of `plan` and `run`. The agent was a script here too:

```
Tasks:
  shipping
  | shipping.sh is free from 10 units on.
  total
  | total.sh counts all units.
  invoice, waits for total, shipping
  | invoice.sh adds the two up.

[shipping] Attempt 1
[total] Attempt 1
[total] Review of attempt 1
[total] Done: its work is on branch draoi/invoice, commit 5f94f34c2bc2d4444677f76015fd58a8838195e0
[shipping] Review of attempt 1
[shipping] Joining attempt 1 on top of the work of total
[shipping] Done: its work is on branch draoi/invoice, commit b3c25ebbe1c97a9725c592d148116b29b6187d40
[invoice] Attempt 1
[invoice] Review of attempt 1
[invoice] Done: its work is on branch draoi/invoice, commit 72a078a984948ea9c7acf27abb1e5ca2a101ab19
[final] Checking all tasks together, on commit 72a078a984948ea9c7acf27abb1e5ca2a101ab19
[final] Review of the whole goal
Outcome: accepted
```

### How work joins

Each task has its own worktrees, and starts from the goal branch plus its own tests. Its work goes through its check and a review of its own. Then it joins:

1. Tasks join one at a time.
2. If others joined since the task started, Draoi puts its change on top of theirs and runs its check again. Its review is not repeated: only the last review sees the work together.
3. It also runs the check of every task that joined before.
4. If a check fails, or the changes conflict, that is a failed attempt, and the next one is told why.
5. If all pass, the goal branch moves to that commit, which has the task's tests too.

After the last task, Draoi adds the `proof` of `GOAL.md`, runs all checks and the goal check on that commit, and has the whole change reviewed. No agent repairs what fails there: the goal is blocked.

### When it does not get done

`REPORT.md` and `draoi status <goal>` say what is done, what waits for what, and what to do next.

- **A task is stuck.** Tasks that do not need it still go on. Change its `TASK.md` or tests, approve and run again. If a finding is wrong, [waive it](#when-a-finding-is-wrong) and run again.
- **The last checks or the last review fail.** Add a task that repairs it, with `draoi plan --goal <goal> "what is wrong"`, then approve and run. Or waive the finding. If your computer is the cause, repair that and run again.
- **A limit is reached.** If the report says to run again first, do that. It lets finished work join, which saves it another review. Then raise the limit, approve and run. Work that had passed its check is kept.

When you approve again, a task that is done stays done if its `TASK.md` and tests are unchanged. Its check has to pass still, or the approval is refused: repair the cause, or change the task, which opens it again. Time and money are counted from zero again.

The work of an open task is kept if it had passed its check when a limit ended the run. `approve` says so before it asks. The next run puts that work through its check and a new review before it starts a builder for the task. **All other open tasks start over**, without their earlier work. So does a task with such work if:

- its `TASK.md` (apart from `uses`), its tests or `DOGMA.md` changed, or more than limits, `parallel` and `review` in `GOAL.md`, or more than agents in `config.json`. You can add or change other tasks
- a finding speaks against the work
- a task in its `depends_on` is open again
- the approval is not in force any more, or the saved evidence does not show that the work passed
- an approval had kept the work before, and the last run could not finish judging it although no limit stopped it
- the work conflicts with what the goal branch has now. `approve` can only tell after your yes, and warns

`plan --goal` adds one task, or 2 to 8 with `--large`. It plans on top of the goal branch, and changes no task that is there. In `GOAL.md` it can only add to `requirements`. The goal's files in your checkout have to be as you last approved them.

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

The roles are `plan`, `build`, `review` and `takeover`. A role that you leave out gets the build agent. With one agent you need no `roles`. With more, `build` must be set.

An agent named `claude`, `codex` or `fake` must have that same name in `use`. [Files](#files) lists the other keys.

Before `approve` asks you anything, it checks that every agent it will use is installed: the builder, the takeover and, unless the review is off, the reviewer. `run` checks again before it starts one. If an agent is missing, Draoi stops and says so. It never picks another one for you.

### Your own agents

To use your own agents without changing the repo, put them in `~/.config/draoi/config.json`, or in `$XDG_CONFIG_HOME/draoi/config.json` if that variable is an absolute path. `{"agent": "codex"}` is enough to use Codex for every role. `agent` can be `claude`, `codex` or an agent that the repo's config defines.

With `agents` and `roles`, your file is added to the repo's. Your entry replaces a repo agent of the same name, and your `roles` change only the roles they name.

That file can hold `agent`, `agents` and `roles`, and nothing else. So it cannot change the checks, setup, protected or risky paths, limits or the repo's `env`. It is never committed. If a change to it changes the agent of any role but `plan`, `run` stops until you approve again. `verify` does not read it and needs no agent, so a repo's config can leave the agent out.

### A command of your own

```
{
  "agents": {
    "mine": {"command": ["my-agent", "--some-flag"]}
  }
}
```

- Draoi starts it in the worktree of the attempt, review or plan, without a shell, and gives it the prompt on standard input. Its output goes to a log.
- The program must be a name on your `PATH` or an absolute path. A relative path such as `./agent.sh` is refused, because an agent could rewrite that file.
- Exit code 0 means that it finished, and then Draoi checks the work, or reads the [findings](#the-findings-file) or the plan. Any other code stops Draoi with exit code 3, and no failed attempt is counted. A reviewer or planner gets a second try first.
- What it may do is up to its own flags. Draoi does not limit it.

There is no built-in support for Cursor. For working unattended, the help of the version that was tried lists only `--force`, which allows every command that is not denied. You can add it as a command and choose its flags yourself.

### Claude Code

Log in once with `claude`. Draoi was tried with Claude Code 2.1.358 on macOS.

- It uses your normal login, and what it does counts as your usage. An API key in your environment is passed on only if you name it in `env`.
- Your personal settings, hooks, plugins and MCP servers are not loaded. Neither are your personal instructions: Draoi excludes the `CLAUDE.md` and `rules/` of your Claude config folder, and any `CLAUDE.md`, `CLAUDE.local.md`, `AGENTS.md` or `.claude/rules/` in a folder above the worktree. Auto memory is off. Instructions that your organization manages still apply. The target repo's own `.claude` settings and hooks and its `CLAUDE.md` are loaded, and Claude Code does not ask first whether you trust the folder. The repo's MCP servers are not.
- A repo that has an `AGENTS.md` and no `CLAUDE.md` was not tried. A `CLAUDE.md` that contains `@AGENTS.md` avoids the question.
- It runs with `--permission-mode acceptEdits`, so it can edit files without asking. Nobody is there to answer other questions, so what would need one is refused. Claude Code lets some shell commands through by itself, such as ones that only read. List any others it needs in `allowed_tools`, one permission rule per entry. A reviewer or planner needs them too, to run your tests. The repo's own settings can allow more.
- `git push` is refused, whatever `allowed_tools` says. That rule matches the command's text, so it is not a sandbox.
- With `budget_usd`, each attempt and review is told what is left of it. Claude Code checks that while it works. Before each one Draoi checks the total of the costs that were reported. See [Limits](#limits) for what that misses.

### Codex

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

## Files

```
.draoi/config.json
.draoi/DOGMA.md                          optional, put at the top of every prompt
.draoi/goals/<goal>/GOAL.md
.draoi/goals/<goal>/tasks/<task>/TASK.md
```

`init` writes the first, and `plan` the last two. Goal and task names use `a-z`, `0-9` and `-`. `GOAL.md` and `TASK.md` start with a frontmatter block between `---` lines. Each line in it is `key: value`, or `key:` followed by `- item` lines. It is not full YAML. The text below the block is the description. A task must have one.

Draoi writes the rest under `.draoi/goals/<goal>/` and tells git to ignore it. Each attempt has a folder, `tasks/<task>/attempts/<number>/`, with `prompt.md`, `agent.log`, `check.log`, `goal.log`, `evidence.json` (the result of the task check) and `artifacts/`, and for its review `review.md` (the prompt), `review.log` and a `finding-<id>.log` for each script that ran. `tasks/<task>/review.json` holds the reviews and waivers. If Draoi refuses to read it, you can delete it, which drops them all. What belongs to the last checks of a goal with several tasks is in `tasks/.final/`. `misses.json` beside it holds the bugs that the tests of a [plan](#plan) would miss.

Some things are saved outside the repo, in `~/.local/state/draoi`, or in `$XDG_STATE_HOME/draoi` if that variable is an absolute path:

- A folder for each repo. In it, `<goal>.json` is Draoi's [record](#limits) of a goal, and each `consent_<hash>.json` is one [yes](#what-you-agree-to). Without that file Draoi asks again.
- `uses/`, a lock file for each name in [`uses`](#files). Do not delete one while Draoi runs.
- `drafts/draft-<number>/`, the files of the last draft of a `plan` that did not write it to your checkout, also after three bad drafts or Ctrl-C. `GOAL.md` and `TASK.md` are in a hidden folder there, `.draoi`. Draoi never deletes these. You can.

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
| `proof` | List of files the agent may not change, each at most 100 MiB. Without it, give `no_proof_reason`. |
| `no_proof_reason` | Why there are no proof files. |
| `expect_failure` | Text the check must print when it fails before any work. Required unless `baseline: pass`. |
| `baseline` | `fail` (default), or `pass` for work whose check passes already. |
| `reads` | List of files the agent is told to read. |
| `covers` | List of the `requirements` in `GOAL.md` that the task meets, such as `R1`. Together the tasks have to cover all of them. |
| `artifacts` | List of up to 20 files that the check leaves for you to look at, such as a screenshot. After the task check, Draoi copies each one of at most 10 MiB to the attempt's folder and names it in the report. They prove nothing. |
| `depends_on` | List of the tasks of this goal that have to be done before this one starts. |
| `uses` | List of up to 5 names, of `a-z`, `0-9` and `-`, for things that only one task on this computer can use at a time, such as `emulator`. The name is only a label: goals that share the thing have to use the same one, also in other repos. See [Limits](#limits). |

| `GOAL.md` key | Default | Meaning |
|---|---|---|
| `check` | `check` in `config.json` | Run on the same commit after the task's check has passed. With several tasks, run once all have joined. Required if the config has none. |
| `requirements` | none | List of what has to be true at the end, each as `R1: some text`. The builder and the reviewer are told them. The report shows each with the check and the accepted commit. |
| `proof` | none | List of more files the agent may not change. With several tasks, they are added only after the last task has joined. |
| `review` | `on` | `off` accepts work on its checks alone. It can be set only here. |
| `parallel` | 3 | How many tasks may be worked on at the same time, from 1 to 10. |
| `attempts` | 3 | For each task: failed attempts before the takeover, and again before the task is blocked. |
| `attempt_minutes` | 30 | Time limit for one attempt or one try at a review. |
| `check_minutes` | 10 | Time limit for setup, for each check and for each script of a finding. |
| `goal_minutes` | 180 | Time spent running since approval, waiting for `uses` included. It cuts an agent short, or such a wait. A check runs on, and with several tasks, work that has passed its check and review can still join. But no review can start: raise the limit and approve, which [keeps work](#when-it-does-not-get-done) that lacks only that. |
| `budget_usd` | 0 (no limit) | Money limit in dollars, over all attempts and reviews of all tasks since approval, as reported by the agents. |

| `config.json` key | Meaning |
|---|---|
| `agent` | One agent for every role: `claude`, `codex`, or `fake`, which runs `fake_script`. Not together with `agents` or `roles`. |
| `model` | With `agent` set to `claude` or `codex`: the model to use. |
| `allowed_tools` | With `agent` set to `claude`: list of permission rules for what it may do without asking, such as `Bash(go test:*)`. |
| `fake_script` | With `agent` set to `fake`: list of shell commands, one per attempt number, and the last one repeats. It also runs as the planner, and as the reviewer unless the goal says `review: off`. |
| `agents` | Named agents. The next table lists the keys of each. |
| `roles` | Which agent has each role: `plan`, `build`, `review`, `takeover`. |
| `setup` | Command run in a new worktree before each check, attempt and review. It must leave no changed or unignored files. |
| `check` | The goal check of every goal that sets none. `doctor` tries it. |
| `env` | Names of extra environment variables for setup, checks and agents. Otherwise they get only `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TMPDIR`, `LANG` and `TERM`. `approve` and `run` warn about a named variable that is not set, here or in the `env` of an agent that they will use. An empty one counts as set. |
| `protected` | Paths that owning a folder around them does not open up. A protected path may change only if an `owns` entry that covers it is itself inside a protected pattern. |
| `risky` | Paths where a mistake costs a lot, such as `src/payments/`. A task that owns one needs `proof` files: `no_proof_reason` is not enough. `approve` marks it `RISKY`, and warns if the review is off. `plan` has the review agent look at its tests. |

| Key of an entry in `agents` | Meaning |
|---|---|
| `use` | `claude`, `codex` or `fake`. Give this or `command`, not both. |
| `command` | List: the program, then its arguments. |
| `model` | As above. Not with `command`. |
| `allowed_tools`, `fake_script` | As above. Only for `claude`, and only for `fake`. |
| `env` | Names of extra environment variables for this agent only. Setup and checks do not get them. |

## Commands

Run them inside your repo.

| Command | What it does |
|---|---|
| `draoi init` | [Sets up the repo](#init). Needs a terminal. |
| `draoi doctor` | [Checks the setup](#doctor). Needs a terminal only when it has to ask. |
| `draoi version` | Prints the version and the system it was built for. Also `draoi --version`. |
| `draoi plan [--small\|--large] [--goal <goal>] <text>\|<file>\|-` | [Drafts a goal](#plan) from an issue, or adds to one. Needs a terminal. |
| `draoi approve <goal>` | Shows the goal and asks. Needs a terminal. |
| `draoi run <goal>` | Works on the approved goal until it is accepted, blocked, out of budget or stopped. |
| `draoi status <goal>` | Says where the goal stands, which findings are open or waived, and what to do next. Changes nothing. |
| `draoi waive <goal> <finding>` | [Dismisses a wrong finding](#when-a-finding-is-wrong), with several tasks `<task>/<id>` or `final/<id>`. Asks why. Needs a terminal. |
| `draoi verify <goal>` | Runs the check of every task and the goal check on `HEAD`. No agent, no approval, no question. The contract files and proof must be committed. If the goal is approved, `run`, `approve` and `waive` say "already running" while `verify` runs, and `verify` says so while one of them does (exit 3). If an approval changes or appears meanwhile, it is removed and the exit code is 2, so do not approve a goal for the first time while you verify it. On macOS it still needs `HOME`, for the cache folder. |

`run` writes `.draoi/goals/<goal>/REPORT.md`. It says what happened, which checks ran on which commit, what the reviewers found, where the logs are, and what to do next.

| Exit code | Meaning |
|---|---|
| 0 | Success. For `run`, only an accepted goal. |
| 1 | Blocked, `verify` failed, you said no, or you gave no reason to `waive`. For `plan`: no draft was good enough, or the draft does not fit your checkout. |
| 2 | Wrong usage, no terminal, a mistake in the files or in a config, the goal needs approving again, or there is nothing to waive. Also `init` in a repo that has a config, and `plan` in one that has none. |
| 3 | `doctor` found a problem. For the rest: a problem with the environment, git, the lock or the agent, such as one that is not installed or a review that failed twice, or anything else. |
| 4 | Out of budget. |
| 130 | Stopped by a signal. A run that also removed the approval exits with 2. |

### After an upgrade

Approve each of your goals again, once. Until you do, `run` exits with 2 and says so. `approve` also adds the new file names to an older `.draoi/.gitignore`. Goals now get a review unless `GOAL.md` says `review: off`. If accepted work has no review on record, `approve` warns you before the question. A yes then accepts that work without a review, if its check still passes.

## Failures it is tested against

The tests are in [`internal/engine`](internal/engine), but for `TestLoad_Overlap`, which is in [`internal/contract`](internal/contract).

| # | What goes wrong | What happens | Test |
|---|---|---|---|
| 1 | The agent says it is done and the code is wrong | Blocked, with the check's output | `TestFailure01_FalseDone` |
| 2 | The agent rewrites the test to pass | Rejected, naming the file | `TestFailure02_EditsProof` |
| 3 | The agent also changes a file it does not own | Rejected, naming the file | `TestFailure03_OutsideScope` |
| 4 | Work is marked done, but its saved evidence is for an older commit | Not reported as accepted. You are asked to approve again | `TestFailure04_StaleEvidence` |
| 5 | The task is edited after approval | Stops before any agent starts | `TestFailure05_ContractEdited` |
| 6 | The check passes before any work, or fails for another reason | Approval refused | `TestFailure06_BadBaseline` |
| 7 | Two tasks that could run at the same time claim the same files | The goal does not load, and the message names the files | `TestLoad_Overlap` |
| 8 | Two tasks pass alone and break together | The second is sent back, with the check of the first and its output. The branch never holds the two broken together | `TestLarge_BreakTogether` |
| 9 | The agent makes the same wrong change twice | The takeover agent starts again after two. Blocked after two of its own | `TestFailure09_NoProgress` |
| 10 | The agent or the check hangs, with a child process | Attempt fails, the child is stopped | `TestFailure10_Hangs` |
| 11 | Draoi is killed during the agent, during the check, or just before the branch moves | The next run finishes, and no failed attempt is counted | `TestFailure11_KilledAndResumed` |
| 12 | The time or money limit is reached | Out of budget, exit 4 | `TestFailure12_BudgetOut` |
| 13 | The agent's command is missing or exits with an error | Stops with exit 3, and no failed attempt is counted | `TestFailure13_AgentBroken`, `TestFailure13_CustomCommandMissing` |
| | The agent weakens the files, commits them to the goal branch and writes an approval to match | The approval is removed, exit 2, and nothing is accepted | `TestFailureForgedApproval` |
| | The agent moves the goal branch to a commit that changes a file outside its scope | The approval is removed. Approving again names that file, with a warning, before the question | `TestFailureMovedBranchIsShown` |
| | The work passes the check and is still wrong | The review fails the attempt. The next one gets the finding and has to pass its script | `TestReview_BlocksThenFixed`, `TestReview_ScriptStillFails` |
| | A reviewer would pass work that fails a check or breaks the scope | It is never asked. Blocked | `TestReview_CannotPassAFailedCheck` |
| | The builder commits a findings file that says "nothing found" | It is removed before the reviewer starts | `TestReview_PlantedFindingsFile` |
| | The reviewer is logged out, or leaves no valid findings file | A second try, then exit 3. The next run reviews the same commit, with no builder | `TestReview_MissingOrInvalid` |
| | The reviewer moves the goal branch or changes the approval | The approval is removed, exit 2, and nothing is accepted | `TestReview_MovesTheBranch` |
| | A finding's script can never pass, such as one that needs a missing tool | It does not join the checks | `TestReview_ScriptProvesNothing` |
| | An agent hands in refused work again | Refused without another review | `TestReview_RefusedWorkIsNotReviewedAgain` |
| | Draoi is killed during a review | The next run reviews the same commit, with no builder | `TestReview_KilledDuringReview` |
| | The builder gets stuck | The takeover agent starts from the approved work. If it gets stuck too, blocked | `TestTakeover_SameFailureTwice`, `TestTakeover_AlsoStuck` |
| | A finding is waived and the work fails a check | Blocked | `TestWaive_CheckStillDecides` |
| | Refused work, run by `verify`, writes a waiver for itself | `verify` puts the saved reviews back | `TestVerify_ForgedWaiver` |
| | You say no to what `doctor` or `plan` would run | Nothing runs, exit 1 | `TestDoctor_Consent`, `TestPlan_NothingRunsBeforeConsent` |
| | `init` runs in a repo that has a config | Nothing is changed, exit 2 | `TestInit_NeverOverwrites` |
| | The check of a draft passes already, or fails for another reason | The planner is told why and tries again | `TestPlan_BadDraft` |
| | The planner writes no good draft in three tries | Your checkout stays as it was, exit 1 | `TestPlan_NeverFixed` |
| | The planner leaves no valid file, fails or takes too long | A second try, then exit 3 | `TestPlan_SecondTry` |
| | The planner changes files outside its goal | They are left out, and named | `TestPlan_StaysInItsFiles` |
| | A draft would overwrite a file with uncommitted changes | Nothing is written, and the draft is kept elsewhere | `TestPlan_UncommittedChanges` |
| | A file of the draft cannot be written | The files before it are taken back | `TestPlan_HalfWritten` |
| | Your `HEAD` moves while `plan` works | Nothing is written, and the draft is kept elsewhere | `TestPlan_HeadMoved` |
| | The tests of a risky draft miss a bug | The planner improves them once. `approve` shows what is still missed | `TestPlan_Risky` |
| | A limit is reached when only the review is missing | Approving with a higher limit keeps the work | `TestApprove_AfterLimit`, `TestKeepLarge_LimitBeforeReview` |
| | The check leaves a link to a file elsewhere as an artifact | It is not followed. The report says so | `TestRun_KeepsArtifacts` |
| | One of several tasks gets stuck | Those that do not need it are finished | `TestLarge_StuckTaskLeavesOthers` |
| | Draoi is killed while three agents work, or in the middle of a join | The next run stops what is left of them and goes on. Joined work stays | `TestLarge_KilledWithThreeRunning`, `TestLarge_KilledInJoin` |
| | An agent writes to the saved state of another task | It is not believed, and is put back | `TestLarge_SavedStateIsNotBelieved` |
| | Every task passes, but the whole is wrong | The last review blocks the goal | `TestFinal_ReviewBlocks` |
| | Two tasks need the same thing on the computer | One waits, and says so. No order of waiting locks up | `TestUses_OneAtATime`, `TestUses_NoDeadlock` |
| | A planner that adds to a goal changes a task that is there | The draft does not count | `TestPlanGoal_CannotTouchAccepted` |

## Not built yet

Built-in support for Cursor.

## Why these choices

**Proof over promises.** It's easy to get agents to write a lot of code. The hard part is knowing it works. An agent once told me an issue was fixed, so I let it push a new build to TestFlight. The issue was worse, and it took 3 to 5 more rounds to sort out. So in Draoi, an agent saying "done" counts for nothing. The checks have to pass.

**A human in the loop.** I didn't want to lose the person along the way. You approve the work before it starts, and only you can dismiss a reviewer's finding.

**Time over tokens.** Tokens are a negligible cost at this point. Time is the big one. A second agent reviewing the work costs a little more up front, but a false "fixed" costs me far more.

**Any agent.** Claude is good, but it's not everyone's go-to. People use Codex, Grok and many more, so Draoi should work with whichever you have, even if that's only one.

**Go.** I compared it with TypeScript and Rust. Draoi mostly starts programs, waits for them and stops them cleanly, which Go does well with only its standard library. TypeScript would need the right Node version installed. Rust's speed would hardly show, because Draoi spends its time waiting on agents and tests.

**Strict on purpose.** Draoi is slower than letting an agent run free. Verification and proof outweigh speed and AI slop.

## Limits

**Trust**

- Draoi runs the repo's own shell commands. Running it on a repo you do not trust runs that repo's code. `verify` runs them without asking. At your `HEAD` that code can be an agent's earlier work. `doctor` does not watch saved approvals, so it would not notice if that code forged one. `plan` only warns if the approval or branch of another goal changed. It also runs the checks and tests that the planner wrote before you have read them.
- A saved [yes](#what-you-agree-to) is a file that any program running as you can write, so an agent could change a command in `config.json` and forge the yes for it.
- The reviewer's scripts run on your computer with your rights, as the checks do. `approve` says that they can come, but nobody is asked about each one.
- Draoi does not sandbox agents. They run as you, with your files, ports, databases and network. Codex's own [sandbox](#codex) stops some writes and network use, but do not count on it to keep your files from being read. The worktrees of agents and checks share a parent folder. So a file that an agent writes next to its worktree can be read during a check by a tool that looks in parent folders for its settings.
- Draoi detects changes to the repo's settings that can alter what git checks out or commits, to the goal branch and saved approval during a run, and to the proof files. It does not detect every write elsewhere.
- It does not check remotes, credentials, aliases, or hooks in `.git/hooks`. A hook that an agent leaves there runs the next time you use git yourself.
- An agent that kills Draoi during its attempt can still forge the local approval, because it runs as you. After a `run` or `verify` that did not end by itself or with one Ctrl-C, such as after `kill -9`, run `draoi approve <goal>` again before the next `run`, and read the files and agents it shows. Reading the files on `draoi/<goal>` is not enough: the agent can also have changed your personal config, `~/.config/draoi/config.json` or `$XDG_CONFIG_HOME/draoi/config.json`, which says what runs as the agent, and forged an approval to match.
- With several tasks, approving again also starts the open ones over. A plain `run` after a kill goes on where it was, but trusts the local approval and the saved state. If an agent forged those, forged reviews can count, the last one included. If you are not sure, approve again.
- Whoever can write to `.draoi/` between runs can forge what is saved there, a review or a waiver included.
- An agent or a check can change your personal config, which every goal in every repo uses. Draoi warns if the file changed during a run or during the check at approval, and each `approve` shows the agents before it asks. `verify` does not look at that file.
- Where Draoi last left the goal branch, and where your `HEAD` was, are saved [outside the repo](#files), in one record per goal. All worktrees of the repo share it, so a replaced task folder or another worktree does not lose it, and two worktrees cannot work on one goal at once. `init`, `doctor`, `plan`, `approve`, `run` and `waive` need that folder. `verify` needs it only if there is a saved approval, and `status` never does.
- An agent runs as you, so it can still change or delete that record. A run puts its own record back once its processes have ended, if it can write there. An agent that makes the record's folder read-only can stop that, and the run then ends with an error; if the agent changed the record first, `approve` may miss a moved branch. A process that outlives the run, an agent that kills Draoi, or an agent working on another goal can still change it, and then `approve` may miss a moved branch. Code that a check runs in `verify` can too if the goal is not approved. If it is, `verify` puts the record back. `verify` does not watch your `HEAD`.
- If the record is gone and the goal branch exists, Draoi does not guess: every `approve` warns until one succeeds. A repo that you moved or cloned has no record either. If the goal branch was dropped too, nothing says any more that your own branch moved.
- An agent that changes your global git config, or puts a program such as `git` in a folder on your `PATH`, can still forge an approval. Draoi looks at neither.
- An agent can also forge the approval of another goal in the same repo. Draoi warns when another goal's approval or branch changed during a run, but cannot tell whether that was you. Unless it was, approve that goal again before you run it. Removing an approval can fail, for example if the file was made immutable or given an access control list. Draoi says so. Do not run again until you have deleted it.

**What a pass can hide**

- `init` and `doctor` guess and try commands. They do not know whether a check is a good one. A check that tests nothing passes too.
- Code the agent owns runs inside the check's process, so it can force a pass. A Go `TestMain` that exits 0 is one example. Read the change before you merge.
- The reviewer is told to look for code written just to pass the check. But a review is a second look, not proof. Draoi does not show the reviewer what the builder said, but the reviewer runs as you and could open the builder's log itself.
- `verify` shows that the checks pass on a commit, not that the work went through approval.
- The terminal check at approval stops pipes and files, but a program can fake a terminal.

**Planning**

- Keys that you type while the planner works can answer its next question. An answer is one line.
- `plan` stops an agent only after 30 minutes per try. It has no dollar limit yet. It prints the cost of each try and the total, if the agent reports one.
- A `kill -9` of Draoi can leave the planning agent running, or part of a draft in your checkout as uncommitted files. Look at `git status` before you plan again. If it was adding to a goal, that goal may not load until you have cleaned up by hand, and the message says how. If the planner still ran, what it changed in the saved state of the goal is not put back.

**Several tasks**

- A task's check runs on the work of the tasks that joined before, so their work can make it fail.
- A test that you committed as approved comes off the goal branch until its task is done. Other tests that need it fail until then. If no task lists it any more, approve again before you merge, which puts it back, unless a git filter such as git-lfs changes a file of the goal. If it then fails because the work it tests is gone, delete it on your branch and approve once more.
- With `budget_usd`, each agent may spend an equal share of what is left: a third, if three tasks are open and `parallel` is 3, even if two of them only wait for the first. One that uses up its share has failed an attempt, and the next goes on from its work with a new share. So a task can run out of attempts while the goal has money.
- A name in `uses` is held for one agent start or one check, not for the whole task, and not during setup. Another task can come in between, so a check has to bring the shared thing into a known state itself. There is no queue: whoever tries first when the name is free gets it. After a `kill -9` it is free at once, though the old agent may still run.
- An agent can write into the worktree of another task or of a running check, and so make a check pass that should fail. It can also take or delete the lock of a name.

**Processes**

- A process that leaves its process group can outlive a run. One that does could forge the local approval or other saved files, change your personal config to match, or overwrite a later reviewer's findings file. If you find one, stop it and approve the goal again.
- If `approve` or `verify` is killed, its check can keep running. If a killed run left processes whose group leader has since gone, Draoi cannot stop them safely. It only warns.

**Git**

- Git filters, ssh and signing that prompt on the terminal do not work during Draoi commands. Use an ssh agent or a keychain.
- The settings check covers the repo's `core`, `filter`, `diff`, `merge`, `include`, `submodule` and `extensions` settings, `.git/info/attributes` and `.git/info/exclude`. It does not cover your global git config, or the default global ignore and attributes files. A file named by `core.excludesFile` or `core.attributesFile` is covered. A `setup` command that changes those settings can stop a run. `approve` and `verify` only warn.
- `run` on an accepted goal runs all its checks again. If the goal check then fails, the goal is blocked, but `draoi/<goal>` still holds the work. With several tasks, every run first checks the tasks that are done, and ends with exit code 3 if one fails. Runs leave refs under `refs/draoi/<goal>/`, one for each attempt that was committed.
- Edits inside an initialised submodule are not captured. An agent that runs `git init` in a new folder fails the attempt.
- Draoi refuses a repo with `core.symlinks=false` that contains a symlink, and a repo whose line endings are not normalized.

**Cost and logs**

- Reviews cost money too. Every attempt that passes the checks gets one, unless it has the same files as work that a review refused, or whose findings you waived.
- In a goal with one task, if a limit is reached when only the review is missing, raise it in `GOAL.md` and approve again. If you changed nothing but limits, agents and `review`, the approval keeps the finished work, and `approve` says so before it asks. The next run puts that work through the checks and a review again before any builder starts. Scripts of findings from before the approval are not run.
- `budget_usd` works only if the agent reports its cost, and one attempt or review can go past it. Codex, your own commands and the scripted agent report none. Claude Code reports it at the end, so an attempt that is stopped before that, by a time limit or by you, adds nothing to the total. The report and `status` then say "at least", or "not reported" if no attempt reported a cost.
- The cost comes from the agent's log. A process that the agent started and that writes there around the time of Claude Code's last line, or after it, can forge it.
- If Draoi is killed, the time since it last saved its state is not counted, such as that of the running attempt.
- Logs may contain secrets. They stay in `.draoi/`, where Draoi tells git to ignore them. Claude Code also keeps its own record of each session under `~/.claude`.

**Platforms**

- macOS and Linux only. Linux needs `ps` from procps, not BusyBox.

## Development

```
gofmt -l .
go vet ./...
go test -race -timeout 90m ./...
```

The tests use real git in temporary folders, with no network and no model. They take 15 to 20 minutes on a Mac with 18 cores, nearly all of it in `internal/engine`. Seven more run Claude Code and Codex on tiny tasks: each alone, each building with the other reviewing, each planning from an issue, and Claude Code planning and building a goal with several tasks. They use your logins and your real home folder: Draoi's cache folder and the agents' own session records. They cost money or usage, so they are skipped unless you ask for them: `DRAOI_LIVE=1 go test -count=1 -timeout 120m -run Live -v ./internal/agent/ ./cmd/draoi/`. There are no dependencies outside the Go standard library.

## Credits

Draoi borrows folders as contracts from Interpretable Context Methodology (Van Clief and McDermott, arXiv 2603.16021), and enforces them. Some of what is planned next takes ideas from [jidoka](https://github.com/kwhitaker/jidoka).

The prompts include adapted versions of these skills, each under the MIT licence. [`internal/skills`](internal/skills) holds each one with its licence, the commit it was taken from and what was changed.

- `ponytail` by DietrichGebert, from [ponytail](https://github.com/DietrichGebert/ponytail): in every worker's prompt.
- `verification-before-completion` by Jesse Vincent, from [superpowers](https://github.com/obra/superpowers): in every worker's prompt.
- `diagnosing-bugs` by Matt Pocock, from [skills](https://github.com/mattpocock/skills): in a worker's prompt after a failure.
- `code-review`, also by Matt Pocock and from there: in the reviewer's prompt.
- `grilling`, `to-spec` and `tdd`, also by Matt Pocock and from there: in the planner's prompts.

## Licence

MIT. See [LICENSE](LICENSE).
