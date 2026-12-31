# Planning

## Example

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

The work is now on the branch `draoi/total-units`. Look it over and [merge it](how-it-works.md#merging) yourself.

## Plan

`draoi plan <text>` turns an issue into a goal and failing tests. The planner decides whether that takes one task or [several](#large-issues), and is told to prefer one. `--small` or `--large`, before the text, decides it. `--goal <goal>` [adds to a goal](#when-it-does-not-get-done) that you approved before. Instead of text, name a file, or use `-` to read standard input, as in `gh issue view 12 | draoi plan -`. A single word is taken for the name of a file, and if there is none, `plan` stops with exit code 2. To plan a single word, send it with `-`. An issue can be up to 256 KiB. `plan` needs a terminal for your answers, also with `-`.

1. The `plan` agent reads your last commit in a worktree of its own. Uncommitted files are listed, because it does not see them.
2. It can ask you up to five questions. Press Enter to let it decide. You cannot go back to an answer: to correct one, press Ctrl-C and plan again. It is told to plan only what the issue asks, and to write down what it assumed.
3. It writes `GOAL.md`, and a `TASK.md` and tests for each task. Draoi runs each task's check on them. It has to fail, with the text that the draft says. That of a task that waits for others may fail for another reason. If the draft is not good, the agent is told why. After three bad drafts `plan` gives up.
4. If a task owns a [`risky`](reference.md#files) path, or if there are several, the review agent says which bugs the tests would miss, and the planner improves them once. `approve` shows you what is still missed.
5. Draoi copies the files into your checkout. It commits nothing and makes no branch. Read them, change what you like, and approve the goal.

Only the goal's own files and its proof files are copied. Anything else that the planner changed is left out, and named. A draft that changes the config or another goal does not count. If the draft would overwrite a file with uncommitted changes, or your `HEAD` (with `--goal`, the goal branch) moved meanwhile, nothing is written. The last draft is then [kept elsewhere](reference.md#files), and `plan` says where. The same goes for three bad drafts, and for Ctrl-C once there is a draft.

The files of one plan can be up to 100 MiB, all of them together.

`plan` can take long. Each start of an agent may take 30 minutes, and one that fails or leaves no valid file gets a second try. At worst that is 8 starts, or 4 hours: 2 for the questions and 6 for three drafts. With a risky path or several tasks it is 14 starts, or 7 hours. Setup and the checks come on top. Usually it is one start for the questions and one for the draft, and with a risky path or several tasks one more for the review.

## Large issues

Use several tasks when the work has parts that can each be tested alone. Every task costs at least one agent start and one review, so leave together what fits in one. `draoi plan --large <text>` writes 2 to 8 tasks. By hand you can write up to 20. None may be named `final`. A task lists in `depends_on` the tasks whose work it needs. Two tasks that could run at the same time may not own the same path.

`draoi approve` shows every task, what it waits for and the order of the work, and asks once for all of them. While a task waits for others, its check may fail for any reason, but not pass, unless it says `baseline: pass`. When the task starts, its check has to do what `TASK.md` says, or the task is blocked. `draoi run` works on up to three tasks at once, or as many as [`parallel`](reference.md#files) says. This is trimmed output of `plan` and `run`. The agent was a script here too:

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

- **A task is stuck.** Tasks that do not need it still go on. Change its `TASK.md` or tests, approve and run again. If a finding is wrong, [waive it](how-it-works.md#when-a-finding-is-wrong) and run again.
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
