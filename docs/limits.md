# Limits

## Trust

- Draoi runs the repo's own shell commands. Running it on a repo you do not trust runs that repo's code. `verify` runs them without asking. At your `HEAD` that code can be an agent's earlier work. `doctor` does not watch saved approvals, so it would not notice if that code forged one. `plan` only warns if the approval or branch of another goal changed. It also runs the checks and tests that the planner wrote before you have read them.
- A saved [yes](setup.md#what-you-agree-to) is a file that any program running as you can write, so an agent could change a command in `config.json` and forge the yes for it.
- The reviewer's scripts run on your computer with your rights, as the checks do. `approve` says that they can come, but nobody is asked about each one.
- Draoi does not sandbox agents. They run as you, with your files, ports, databases and network. Codex's own [sandbox](agents.md#codex) stops some writes and network use, but do not count on it to keep your files from being read. The worktrees of agents and checks share a parent folder. So a file that an agent writes next to its worktree can be read during a check by a tool that looks in parent folders for its settings.
- Draoi detects changes to the repo's settings that can alter what git checks out or commits, to the goal branch and saved approval during a run, and to the proof files. It does not detect every write elsewhere.
- It does not check remotes, credentials, aliases, or hooks in `.git/hooks`. A hook that an agent leaves there runs the next time you use git yourself.
- An agent that kills Draoi during its attempt can still forge the local approval, because it runs as you. After a `run` or `verify` that did not end by itself or with one Ctrl-C, such as after `kill -9`, run `draoi approve <goal>` again before the next `run`, and read the files and agents it shows. Reading the files on `draoi/<goal>` is not enough: the agent can also have changed your personal config, `~/.config/draoi/config.json` or `$XDG_CONFIG_HOME/draoi/config.json`, which says what runs as the agent, and forged an approval to match.
- With several tasks, approving again also starts the open ones over. A plain `run` after a kill goes on where it was, but trusts the local approval and the saved state. If an agent forged those, forged reviews can count, the last one included. If you are not sure, approve again.
- Whoever can write to `.draoi/` between runs can forge what is saved there, a review or a waiver included.
- An agent or a check can change your personal config, which every goal in every repo uses. Draoi warns if the file changed during a run or during the check at approval, and each `approve` shows the agents before it asks. `verify` does not look at that file.
- Where Draoi last left the goal branch, and where your `HEAD` was, are saved [outside the repo](reference.md#files), in one record per goal. All worktrees of the repo share it, so a replaced task folder or another worktree does not lose it, and two worktrees cannot work on one goal at once. `init`, `doctor`, `plan`, `approve`, `run` and `waive` need that folder. `verify` needs it only if there is a saved approval, and `status` never does.
- An agent runs as you, so it can still change or delete that record. A run puts its own record back once its processes have ended, if it can write there. An agent that makes the record's folder read-only can stop that, and the run then ends with an error; if the agent changed the record first, `approve` may miss a moved branch. A process that outlives the run, an agent that kills Draoi, or an agent working on another goal can still change it, and then `approve` may miss a moved branch. Code that a check runs in `verify` can too if the goal is not approved. If it is, `verify` puts the record back. `verify` does not watch your `HEAD`.
- If the record is gone and the goal branch exists, Draoi does not guess: every `approve` warns until one succeeds. A repo that you moved or cloned has no record either. If the goal branch was dropped too, nothing says any more that your own branch moved.
- An agent that changes your global git config, or puts a program such as `git` in a folder on your `PATH`, can still forge an approval. Draoi looks at neither.
- An agent can also forge the approval of another goal in the same repo. Draoi warns when another goal's approval or branch changed during a run, but cannot tell whether that was you. Unless it was, approve that goal again before you run it. Removing an approval can fail, for example if the file was made immutable or given an access control list. Draoi says so. Do not run again until you have deleted it.

## What a pass can hide

- `init` and `doctor` guess and try commands. They do not know whether a check is a good one. A check that tests nothing passes too.
- Code the agent owns runs inside the check's process, so it can force a pass. A Go `TestMain` that exits 0 is one example. Read the change before you merge.
- The reviewer is told to look for code written just to pass the check. But a review is a second look, not proof. Draoi does not show the reviewer what the builder said, but the reviewer runs as you and could open the builder's log itself.
- `verify` shows that the checks pass on a commit, not that the work went through approval.
- The terminal check at approval stops pipes and files, but a program can fake a terminal.

## Planning

- Keys that you type while the planner works can answer its next question. An answer is one line.
- `plan` stops an agent only after 30 minutes per try. It has no dollar limit yet. It prints the cost of each try and the total, if the agent reports one.
- A `kill -9` of Draoi can leave the planning agent running, or part of a draft in your checkout as uncommitted files. Look at `git status` before you plan again. If it was adding to a goal, that goal may not load until you have cleaned up by hand, and the message says how. If the planner still ran, what it changed in the saved state of the goal is not put back.

## Several tasks

- A task's check runs on the work of the tasks that joined before, so their work can make it fail.
- A test that you committed as approved comes off the goal branch until its task is done. Other tests that need it fail until then. If no task lists it any more, approve again before you merge, which puts it back, unless a git filter such as git-lfs changes a file of the goal. If it then fails because the work it tests is gone, delete it on your branch and approve once more.
- With `budget_usd`, each agent may spend an equal share of what is left: a third, if three tasks are open and `parallel` is 3, even if two of them only wait for the first. One that uses up its share has failed an attempt, and the next goes on from its work with a new share. So a task can run out of attempts while the goal has money.
- A name in `uses` is held for one agent start or one check, not for the whole task, and not during setup. Another task can come in between, so a check has to bring the shared thing into a known state itself. There is no queue: whoever tries first when the name is free gets it. After a `kill -9` it is free at once, though the old agent may still run.
- An agent can write into the worktree of another task or of a running check, and so make a check pass that should fail. It can also take or delete the lock of a name.

## Processes

- A process that leaves its process group can outlive a run. One that does could forge the local approval or other saved files, change your personal config to match, or overwrite a later reviewer's findings file. If you find one, stop it and approve the goal again.
- If `approve` or `verify` is killed, its check can keep running. If a killed run left processes whose group leader has since gone, Draoi cannot stop them safely. It only warns.
- If whatever reads the output of `run` goes away, as with `| head`, Draoi stops its agents, but it notices only when it writes the next line. With one task that can be at the end of the attempt.

## Git

- Git filters, ssh and signing that prompt on the terminal do not work during Draoi commands. Use an ssh agent or a keychain.
- The settings check covers the repo's `core`, `filter`, `diff`, `merge`, `include`, `submodule` and `extensions` settings, `.git/info/attributes` and `.git/info/exclude`. It does not cover your global git config, or the default global ignore and attributes files. A file named by `core.excludesFile` or `core.attributesFile` is covered. A `setup` command that changes those settings can stop a run. `approve` and `verify` only warn.
- `run` on an accepted goal runs all its checks again. If the goal check then fails, the goal is blocked, but `draoi/<goal>` still holds the work. With several tasks, every run first checks the tasks that are done, and ends with exit code 3 if one fails. Runs leave refs under `refs/draoi/<goal>/`, one for each attempt that was committed.
- Edits inside an initialised submodule are not captured. An agent that runs `git init` in a new folder fails the attempt.
- Draoi refuses a repo with `core.symlinks=false` that contains a symlink, and a repo whose line endings are not normalized.

## Cost and logs

- Reviews cost money too. Every attempt that passes the checks gets one, unless it has the same files as work that a review refused, or whose findings you waived.
- In a goal with one task, if a limit is reached when only the review is missing, raise it in `GOAL.md` and approve again. If you changed nothing but limits, agents and `review`, the approval keeps the finished work, and `approve` says so before it asks. The next run puts that work through the checks and a review again before any builder starts. Scripts of findings from before the approval are not run.
- `budget_usd` works only if the agent reports its cost, and one attempt or review can go past it. Codex, your own commands and the scripted agent report none. Claude Code reports it at the end, so an attempt that is stopped before that, by a time limit or by you, adds nothing to the total. The report and `status` then say "at least", or "not reported" if no attempt reported a cost.
- The cost comes from the agent's log. A process that the agent started and that writes there around the time of Claude Code's last line, or after it, can forge it.
- If Draoi is killed, the time since it last saved its state is not counted, such as that of the running attempt.
- Logs may contain secrets. They stay in `.draoi/`, where Draoi tells git to ignore them. Claude Code also keeps its own record of each session under `~/.claude`.

## Platforms

- macOS and Linux only. Linux needs `ps` from procps, not BusyBox.

## Not built yet

Built-in support for Cursor.
