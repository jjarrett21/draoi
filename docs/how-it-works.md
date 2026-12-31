# How it works

## How a run works

1. You, or [`plan`](planning.md#plan), write a goal and a task: what to do, a check command, the files the agent may change, and the proof files (usually tests) it may not change.
2. `draoi approve <goal>` shows you those files, the agents and every command that will run, and asks. On a yes it commits those files, runs the check on that commit before any work, and only then points the branch `draoi/<goal>` at it. The check must fail, with the text you said to expect. If it passes, or fails for another reason, the approval is refused and the branch does not move. With `baseline: pass` the check must pass instead. When you approve again after a task was accepted, work that still passes stays accepted. Work that had passed its check when a limit was reached can be kept too: see [one task](limits.md#cost-and-logs) or [several](planning.md#when-it-does-not-get-done).
3. `draoi run <goal>` gives the agent a new git worktree and the task. Worktrees are in your user cache folder: `~/Library/Caches/draoi` on macOS, `~/.cache/draoi` on Linux unless `XDG_CACHE_HOME` says otherwise. Draoi deletes each one after use.
4. When the agent stops, Draoi commits what it left. A change to proof files, to `.draoi/`, or outside the files the task owns fails the attempt.
5. Draoi runs the task's check in another new worktree of that commit, then the [scripts](#review) of earlier findings, then the goal's check.
6. If all of them pass, the review agent looks at the commit. A blocking finding fails the attempt.
7. Only work that got through all of this moves `draoi/<goal>` to its commit.
8. A failure is given to the next attempt. That attempt starts from the failed work, or from the goal branch if the work broke a rule.
9. An agent is stuck when its attempts are used up, or when two in a row leave the same files, fail the same way, or get a blocking finding of the same kind in the same file. Then the takeover agent starts again from the approved work, with the last failure and every finding so far, and as many attempts. Time and money already spent still count. If it gets stuck too, the task is blocked.

With one agent, the same agent takes over from itself, without its earlier work. With several tasks, some of this is different: see [Large issues](planning.md#large-issues).

Draoi never merges or pushes. Your checkout is left as it was, apart from Draoi's files under `.draoi/`. Look over the branch and [merge it](#merging) yourself.

If the files or agents you approved change, or something else moves the goal branch, `run` stops until you approve again, and `approve` shows the files and agents and what changed on the branch. To start over from your `HEAD`, run `git branch -D draoi/<goal>`, which drops that branch, and approve again. [Limits](limits.md) says what Draoi notices and what it can miss, and why you should approve again after a `kill -9`.

## Demo

The demo needs no agent, no API key and no network. From a fresh clone:

```
sh demo/run.sh
```

It builds Draoi, makes a tiny project in a new temporary folder, and shows you what will run. You answer the approval question yourself. The builder and the reviewer are scripted. Its build cache and Draoi's [record](limits.md#trust) of the goal go in that folder too. Apart from what Go itself records, the only thing it changes outside the folder is Draoi's own cache folder.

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

## Review

The review agent is a new process in its own new worktree. Draoi gives it the goal, the task, the whole change since approval and the check's output. It does not give it the builder's prompt, log or explanation. Whatever the reviewer changes is thrown away. Only its findings count.

- A **blocking** finding is a concrete case where the change is wrong. It fails the attempt. An extreme input that nobody would plausibly send does not count, unless it loses data or is unsafe. A **note** goes into the report and blocks nothing.
- A blocking finding can come with a small shell script that fails while the bug is there. Draoi runs it on the commit. If it fails there, it joins the checks: every later attempt has to pass it, until you waive the finding or a new approval starts the task again. If it passes, times out or cannot run, it is not used, but the finding still blocks.
- A review can only block. Work that fails a check is never reviewed, and never accepted.
- If the reviewer fails, times out or leaves no valid findings, Draoi tries once more. Then it stops with exit code 3 and keeps the work. The next `run` reviews the same commit and starts no builder for that task.
- Work with the same files as some that a review refused is refused again without a new review. Once you have [waived](#when-a-finding-is-wrong) everything that blocked it, work with the same files needs no new review either.

`review: off` in `GOAL.md` turns the review off for that goal, and `approve` and the report say so. Nothing turns Draoi's own checks off.

### The findings file

The review prompt explains this format, so a [command of your own](agents.md#a-command-of-your-own) can review if it follows its prompt. The reviewer writes `.draoi-review/findings.json` in its worktree:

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

## Merging

The goal branch holds the files under `.draoi/` and the proof files as you approved them. Git refuses to merge a branch over files that you have not committed, and Draoi adds one itself, `.draoi/.gitignore`. So commit them first, at the top of your repo:

```
git diff HEAD...draoi/<goal>
git add -- .draoi/.gitignore .draoi/config.json .draoi/goals/<goal> <proof files>
git commit -m "Goal <goal>" -- .draoi/.gitignore .draoi/config.json .draoi/goals/<goal> <proof files>
git merge draoi/<goal>
```

If git finds nothing to commit, go on to the merge. Add `.draoi/DOGMA.md` to both lists if you have one. The names after `--` keep other goals and other staged work out of the commit. Git refuses to merge while anything is staged, so commit or stash that work before the last step. The report and `draoi status <goal>` give the last three commands with the names filled in.
