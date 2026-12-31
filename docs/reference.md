# Reference

## Files

```
.draoi/config.json
.draoi/DOGMA.md                          optional, put at the top of every prompt
.draoi/goals/<goal>/GOAL.md
.draoi/goals/<goal>/tasks/<task>/TASK.md
```

`init` writes the first, and `plan` the last two. Goal and task names use `a-z`, `0-9` and `-`. `GOAL.md` and `TASK.md` start with a frontmatter block between `---` lines. Each line in it is `key: value`, or `key:` followed by `- item` lines. It is not full YAML. The text below the block is the description. A task must have one.

Draoi writes the rest under `.draoi/goals/<goal>/` and tells git to ignore it. Each attempt has a folder, `tasks/<task>/attempts/<number>/`, with `prompt.md`, `agent.log`, `check.log`, `goal.log`, `evidence.json` (the result of the task check) and `artifacts/`, and for its review `review.md` (the prompt), `review.log` and a `finding-<id>.log` for each script that ran. `tasks/<task>/review.json` holds the reviews and waivers. If Draoi refuses to read it, you can delete it, which drops them all. What belongs to the last checks of a goal with several tasks is in `tasks/.final/`. `misses.json` beside it holds the bugs that the tests of a [plan](planning.md#plan) would miss.

Some things are saved outside the repo, in `~/.local/state/draoi`, or in `$XDG_STATE_HOME/draoi` if that variable is an absolute path:

- A folder for each repo. In it, `<goal>.json` is Draoi's [record](limits.md#trust) of a goal, and each `consent_<hash>.json` is one [yes](setup.md#what-you-agree-to). Without that file Draoi asks again.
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
| `uses` | List of up to 5 names, of `a-z`, `0-9` and `-`, for things that only one task on this computer can use at a time, such as `emulator`. The name is only a label: goals that share the thing have to use the same one, also in other repos. See [Limits](limits.md#several-tasks). |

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
| `goal_minutes` | 180 | Time spent running since approval, waiting for `uses` included. It cuts an agent short, or such a wait. A check runs on, and with several tasks, work that has passed its check and review can still join. But no review can start: raise the limit and approve, which [keeps work](planning.md#when-it-does-not-get-done) that lacks only that. |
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
| `draoi init` | [Sets up the repo](setup.md#init). Needs a terminal. |
| `draoi doctor` | [Checks the setup](setup.md#doctor). Needs a terminal only when it has to ask. |
| `draoi version` | Prints the version and the system it was built for. Also `draoi --version`. |
| `draoi plan [--small\|--large] [--goal <goal>] <text>\|<file>\|-` | [Drafts a goal](planning.md#plan) from an issue, or adds to one. Needs a terminal. |
| `draoi approve <goal>` | Shows the goal and asks. Needs a terminal. |
| `draoi run <goal>` | Works on the approved goal until it is accepted, blocked, out of budget or stopped. |
| `draoi status <goal>` | Says where the goal stands, which findings are open or waived, and what to do next. Changes nothing. |
| `draoi waive <goal> <finding>` | [Dismisses a wrong finding](how-it-works.md#when-a-finding-is-wrong), with several tasks `<task>/<id>` or `final/<id>`. Asks why. Needs a terminal. |
| `draoi verify <goal>` | Runs the check of every task and the goal check on `HEAD`. No agent, no approval, no question. The contract files and proof must be committed. If the goal is approved, `run`, `approve` and `waive` say "already running" while `verify` runs, and `verify` says so while one of them does (exit 3). If an approval changes or appears meanwhile, it is removed and the exit code is 2, so do not approve a goal for the first time while you verify it. On macOS it still needs `HOME`, for the cache folder. |

`run` writes `.draoi/goals/<goal>/REPORT.md`. It says what happened, which checks ran on which commit, what the reviewers found, where the logs are, and what to do next.

| Exit code | Meaning |
|---|---|
| 0 | Success. For `run`, only an accepted goal. |
| 1 | Blocked, `verify` failed, you said no, or you gave no reason to `waive`. For `plan`: no draft was good enough, or the draft does not fit your checkout. |
| 2 | Wrong usage, no terminal, a mistake in the files or in a config, the goal needs approving again, or there is nothing to waive. Also `init` in a repo that has a config, and `plan` in one that has none. |
| 3 | `doctor` found a problem. For the rest: a problem with the environment, git, the lock or the agent, such as one that is not installed or a review that failed twice, or anything else. |
| 4 | Out of budget. |
| 130 | Stopped by a signal, or because nothing reads the output any more, as after `\| head`. A run that also removed the approval exits with 2. |

### After an upgrade

Approve each of your goals again, once. Until you do, `run` exits with 2 and says so. `approve` also adds the new file names to an older `.draoi/.gitignore`. Goals now get a review unless `GOAL.md` says `review: off`. If accepted work has no review on record, `approve` warns you before the question. A yes then accepts that work without a review, if its check still passes.
