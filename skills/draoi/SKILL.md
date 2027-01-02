---
name: draoi
description: Use when the user asks to fix or build something with Draoi, asks where a Draoi goal or a ticket handed to Draoi stands, says they approved a goal, or when a repo has a .draoi folder and the user mentions a goal, a blocked task or a finding.
---

# Draoi

Draoi is a program that has agents build what the user approved, runs the checks on a fresh checkout, and has a fresh agent review the work. You are the user's contact: you write the plan, hand over the approval, start the run and explain the result. **Draoi's builder writes the fix. You do not.**

| Yours | The user's, in a terminal of their own |
|---|---|
| `draoi status <goal>` | `draoi init`, once for each repo |
| `draoi run <goal>` | `draoi approve <goal>` |
| goal files and tests | `draoi waive <goal> <finding>` |
| | `draoi plan <text>`, for work that is large or risky |
| | the merge, unless they ask you to do it |

The user's commands need a real terminal because they record a person's decision. An "approved" in the chat is not one that Draoi can record. Give the command and wait. Do not run it through `script`, `expect` or another terminal that you open.

## 1. See where it stands

Name the goal after the ticket, in lower case: `ENG-123` is `eng-123`. Without a ticket, use two or three words, such as `total-units`.

If `.draoi/goals/<goal>/` exists, run `draoi status <goal>` and go on from what it says. Do not write the goal again.

If `draoi` is not installed, or there is no `.draoi/config.json`, say so, link https://github.com/jjarrett21/draoi#start, and stop.

## 2. Write the plan

Read the ticket and the code. Ask only what would change the result, and write down what you assume instead of asking the rest.

If the work needs several tasks, or touches a path under `risky` in `.draoi/config.json`, give the user `draoi plan "<text>"` to run instead: it has a second agent look for bugs that the tests would miss. Otherwise write a failing test and these two files.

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
- `expect_failure` is text that the check prints now.
- `proof` lists the tests, which the builder may not change. A new test file is best.
- `owns` lists all that the builder may change. A folder ends in `/`.

Run the check. It has to fail, with that text. Leave the code under `owns` as it is, and commit nothing.

## 3. Hand over the approval

Your message has these parts, in this order, in plain words:

1. **The problem**, and what will be different, with an example from the test.
2. **What stays the same**, and what you assumed.
3. **The command**, with the full path of the repo: `cd <repo> && draoi approve <goal>`
4. **What to do next**: "Tell me when you have approved it, and I will start the run."

If the user cannot get to a terminal, the goal waits. Say that it is ready and what it waits for. Write no fix of your own, on any branch, and do not suggest one. If the user asks by themselves to go without Draoi, that is their decision: do it.

## 4. Run it

When the user says it is approved, run `draoi run <goal>` in the background, as it can take hours. If it exits with 2 and says that the goal is not approved, go back to step 3.

If a run was cut off, `draoi run <goal>` again goes on from what is saved. After a `kill -9`, the user has to approve again first.

## 5. Explain the result

Read `.draoi/goals/<goal>/REPORT.md` and look at the change: `git diff HEAD...draoi/<goal>`. Claim only what the report says.

- **Accepted:** what is different now, which checks passed, what the reviewer found, and how many attempts it took. The work is on the branch `draoi/<goal>`, not merged. Give the merge commands from the report.
- **Blocked:** the reason in one sentence, and the one decision that the user has. If a finding looks wrong, say why, and give the `draoi waive` command. If the plan was wrong, change the files and go to step 3.
- **Out of budget:** which limit, and what was done. Raising a limit needs a new approval.
- **Anything else:** what the message says, and how to repair it.
