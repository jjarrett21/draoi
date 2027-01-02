---
name: draoi
description: Use when a user in a chat asks to fix or build something with Draoi, asks where a Draoi goal or a ticket handed to Draoi stands, says they approved a goal, or mentions a blocked task or a finding of Draoi. Not for an agent that Draoi itself started.
---

# Draoi

**If Draoi started you, stop reading and do the job in your prompt.** That is so if your prompt has the heading "The check", or asks you to plan or review work for Draoi, or if your folder is in Draoi's cache (`Caches/draoi/` or `.cache/draoi/`).

Draoi is a program that has agents build what the user approved, runs the checks on a fresh checkout, and has a fresh agent review the work. You are the user's contact: you write the plan, hand over the approval, start the run and explain the result. **Draoi's builder writes the fix. You do not.**

| Yours | The user's, in a terminal of their own |
|---|---|
| `draoi status <goal>` | `draoi init`, once for each repo |
| `draoi run <goal>` | `draoi approve <goal>` |
| goal files and tests | `draoi waive <goal> <finding>` |
| | `draoi plan <text>`, for work that is large or risky |
| | the merge, unless they ask you to do it |

The user's commands need a real terminal because they record a person's decision. An "approved" in the chat is not one that Draoi can record. Give the command and wait. Do not run it or type an answer to it yourself, in a terminal that is open, in one that you open, or through `script` or `expect`. `review: off` in `GOAL.md` is the user's decision too: do not write or suggest it. Of what is under `.draoi/`, change only `GOAL.md` and `TASK.md`: Draoi saves approvals, reviews and waivers there too.

## 1. See where it stands

Name the goal after the ticket, in lower case: `ENG-123` is `eng-123`. Without a ticket, use two or three words, such as `total-units`.

If `.draoi/goals/<goal>/` exists, run `draoi status <goal>`. Its `Status` and `Next` are right when your memory or an older report is not. Do not write the goal again.

If the user only asks where the work stands, tell them that and what comes next. If there is no such goal, search `.draoi/goals/` for the ticket, here and in the other folders of `git worktree list`, and go on in the folder that has it. If there is none, say what you found, and stop. Start a run only if they ask for it, or say that they have approved.

If `draoi` is not installed, or there is no `.draoi/config.json`, or the repo has no commit yet, say so, link https://github.com/jjarrett21/draoi#start, and stop.

## 2. Write the plan

Read the ticket and the code. Ask only what would change the result, and write down what you assume instead of asking the rest.

If the work needs several tasks, or touches a path under `risky` in `.draoi/config.json`, save the ticket's text in a file outside the repo and give the user `draoi plan <file>` to run instead, with `--large` before the file if it needs several tasks. Put the ticket's name in the text. A second agent then looks for bugs that the tests would miss, if the draft has several tasks or its `owns` covers the risky path: check that it does. `plan` picks the goal's name and prints it: use that name from then on, and tell the user which ticket it is for. Otherwise write a failing test and these two files.

`.draoi/goals/total-units/GOAL.md`:

```
---
requirements:
  - R1: The total counts every unit of the order
---
The total is wrong for an order of more than one unit.
```

`.draoi/goals/total-units/tasks/total/TASK.md`:

```
---
check: go test -run TestTotal ./...
expect_failure: want 750
proof:
  - total_units_test.go
owns:
  - total.go
covers:
  - R1
---
Total multiplies the price by the number of units. Prices stay in cents.
```

- `check` must pass at the end. `GOAL.md` needs a `check` too if the config has none.
- This is not YAML: write values without quotes, which would count as part of the text.
- `expect_failure` is text that the check prints now because of this problem, such as the wrong value. An error that any broken test prints proves nothing.
- `proof` lists the tests, which the builder may not change, and every other new or changed file that they need. A new test file is best. Draoi checks a fresh checkout, which has only what is committed, these files, and what `setup` in the config makes.
- `owns` lists all that the builder may change. A folder ends in `/`. A path under `protected` in the config has to be named itself.

Run the check. It has to fail, with that text. Leave the code under `owns` as it is, and commit nothing.

## 3. Hand over the approval

Your message has these parts, in this order, in plain words:

1. **The problem**, and what will be different, with an example from the test.
2. **What stays the same**, and what you assumed.
3. **The command**, with the full path of the repo: `cd '<repo>' && draoi approve <goal>`
4. **What to do next**: "Tell me when you have approved it, and I will start the run."

If the user cannot get to a terminal, the goal waits. Say that it is ready and what it waits for. Write no fix of your own, on any branch, and do not suggest one. If the user asks by themselves to go without Draoi, that is their decision: do it.

## 4. Run it

When the user says it is approved, check that `draoi status <goal>` no longer says `not approved`. Then run `draoi run <goal>` as a background command of your own tools, one that keeps the output and the exit code. Do not use `&`, and do not pipe it into `head`. It can take hours.

**In a sandbox, such as Codex's, `draoi run` cannot start**: it needs to start agents and write outside the repo. Ask for permission to run this one command outside the sandbox, or give it to the user to run. That permission is not the approval of the goal.

If it stops, go by its message and by `Next` in `draoi status <goal>`:

- **It needs approving again** (exit code 2): say what changed, repair the files if they are wrong, and go to step 3.
- **Its message says that another draoi is already running:** leave that one alone and look again later. Exit code 3 alone does not mean this.
- **You or the user stopped it with Ctrl-C:** the same command goes on from what is saved.
- **It was killed, or you cannot tell how it ended:** the user has to approve again before the next run, and look over the files and agents that `draoi approve` shows, because an agent that was left running could have changed what Draoi saved. Tasks that are not done can start over.

## 5. Explain the result

Run `draoi status <goal>` first. Then read `.draoi/goals/<goal>/REPORT.md` for the details: it tells of the last run, so where the two differ, `status` is right. Claim only what they say.

- **Accepted**, in `status` too: look at `git diff HEAD...draoi/<goal>`. Say what is different now, which checks passed, what the reviewer found, and how many attempts it took. Unless `git branch --merged` lists `draoi/<goal>`, it is not merged: give the merge commands from `status`. If `status` does not say accepted, do not offer a merge.
- **Blocked:** the reason in one sentence, and the one decision that the user has.
  - A finding looks wrong: say why, and give `draoi waive <goal> <finding>` with the finding's full name from `status`. A waiver accepts nothing by itself. Look at `status` again after it, and run if `Next` says so.
  - The plan was wrong: change the files and go to step 3.
  - All tasks are done and the last check or review failed: approving the same tasks again repairs nothing. Give the user `draoi plan --goal <goal> <file>`, with what is wrong in the file.
- **Out of budget:** which limit, and what was done. Do what `Next` says first: a plain run can still join finished work. To raise a limit is the user's decision, and needs a new approval. `budget_usd` does not count what Codex costs.
- **Anything else:** what the message says, and how to repair it.
