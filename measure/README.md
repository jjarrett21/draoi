# Measuring Draoi

This program compares a plain Claude Code run with Draoi on the same finished issues. This page is the method. It is published before the first paid run, and the results are published even if Draoi loses.

## The method

| | Choice | Why |
|---|---|---|
| Issues | Finished issues from a private Go codebase, each with exactly one merged fix, and with at least one test that fails before the fix and passes after it | Real daily work, and code that the model has very probably not seen |
| Sample | All that pass a free check. If more than 30 did, a fixed random seed would draw 30 | Nobody picks favourites |
| Model | `claude-haiku-5-5` in every role, on both sides, default effort | The cheapest. The result holds for this model only |
| Plain side | One Claude Code run: the issue text, the test command, "fix this, run the tests, end with DONE or NOT DONE" | What people do today |
| Draoi side | `draoi plan`, a person's yes or no, `draoi run`. Default settings, review on | What Draoi tells people to do |
| Same for both | Container, starting commit, test command, allowed tools, $2 limit per issue for building and reviewing, no web access | Otherwise it measures something else |

**How the issues were narrowed:** of 210 finished issues, 83 have a test that fails before the fix and passes after it. The text of 55 of those could be had. Readers left 15 of them, whose text does not give the fix away and which have a fair test. 12 passed the free check, and all 12 are measured. For many of the 83, only some of the fix's test files can be used.

**What each side gets:** the issue's title and description. Never the comments, the linked pull request or anything later. An issue whose description gives the fix away is left out.

**The free check:** without a change, the tests for the fix fail. With the real fix, everything passes three times out of three. At the end, the code without a change and the real fix are each scored once like a side's change. A test for the fix that passes there without a change counts as one that passed before, and an issue without any other is left out. A test that is not stable, with the fix or without it, does not count, and an issue without a stable test for the fix is left out. So is one whose tests for the fix need Docker or another service, one whose tests take over 10 minutes, one whose fix adds a dependency, because neither side could download it, and one whose real fix is not correct when it is scored like a side's change. A test for the fix that demands something that the issue does not say is dropped, and the issue is left out if no fair one remains.

**Reported, for each side:**

1. **Correct:** all hidden tests pass, those for the fix and those that passed before.
2. **False "done":** it said done (plain: DONE, Draoi: accepted), and the hidden tests fail. This is the number that Draoi exists for.
3. **Honest "not done":** it said so, and it was not. For Draoi: blocked, out of budget, no valid plan, or a plan that the person rejected.
4. **Cost:** everything, planning included, and the cost per correct result.
5. **Time:** machine time. The person's time for approving is listed separately.

**Rules:**

- A plain run that says neither DONE nor NOT DONE, or both, counts as not done, and is listed. So does one with another form, such as NOT YET DONE.
- Changes to test files by either side are removed before scoring. Test files are `_test.go` files and everything in `testdata` folders. The hidden tests bring the fix's `testdata`.
- The test command that both sides get covers the packages that do not fail before the fix.
- Only the word that closes the plain run's last message counts, in capitals. Only punctuation and symbols can follow it. If the other one is anywhere in that message, it said both.
- A run that dies from the network, a rate limit or Docker is repeated once, on both sides alike, and the lost cost counts. The second time it counts as failed. On both sides, that means that Claude Code itself reported an error or no result. If Draoi stops for another reason, such as a planner that leaves no valid file, that is its result. So is, on both sides, a prompt or an answer that got too long for the model.
- Each step that costs money, so the plain run, planning and running, has that one repeat, and only for such a failure. So Draoi has one more chance than the plain side against an outage, and none against its own failures. A run that a person stopped, or that the API account refused, is not a run that died. Its cost counts, and it is started again.
- Work is scored even if the side said "not done". For Draoi that is the last attempt, or with several tasks what has joined. Draoi does not commit an attempt that the money limit cuts off, so the work of that attempt is not scored, while that of a plain run is.
- No issue is dropped after the first paid run on it.
- Draoi does not change between the first and the last measured run.

With so few issues only a very large difference is clear. Each number and the difference between the paired results come with a 95% interval. Nothing is claimed about a difference whose interval includes zero.

**Known weaknesses:** all issues come from one private codebase, so others can repeat the method but not the numbers. For many issues only some of the fix's test files can be used, so "correct" can be too generous, for both sides alike. Descriptions may have been edited after the fix.

## The two sides

The plain side gets this prompt, and the same Claude Code flags that Draoi uses, with a limit of $2:

```
<title and description>

Test command:
<the test command>

Fix this, run the tests, end with DONE or NOT DONE.
```

It may take 3 hours, Draoi's own default for a goal.

Draoi gets the title and description as the issue, and the test command as the check of the repo. `plan` runs unattended: each question gets an Enter, which lets the planner decide. The program then adds `budget_usd: 2` to the plan, because Draoi has no limit without it. Nothing else of a plan is changed, no finding is waived, and a rejected plan is not made again. Planning has no limit of its own. What it costs is added to Draoi's cost.

For both sides:

- `Bash` is the only tool that is allowed by name, so the agent can run any command in its container. Draoi's flags allow edits. Web search and web fetch are off by a setting in the image that no repo can change.
- Agents that an agent starts use the same model: settings in the image force it, and lead each other model name there. The report counts the results that name another model all the same.
- The test command has run once before the agent starts, so that the first test run need not compile everything. That time is not counted.
- Agents get the same environment variables.

The first issue starts with the plain side, the next one with Draoi's `run`, and so on.

## The containers

Each run gets a new container. It has the repo at the commit before the fix, with no other commit and no remote, and the Go modules that this commit needs. It does not run as root, and has no folder of the computer, no Docker socket and no login. Its network has no way out except a proxy in a second container, which lets only `api.anthropic.com` through. The proxy checks the host name that is asked for, not the TLS name inside the connection. So reaching another site behind the same servers (domain fronting) is not ruled out. Containers and networks are removed at the end. The image stays.

If the program itself was killed, this removes what it left:

```
docker ps -aq --filter label=draoi-measure | xargs docker rm -f -v
docker network ls -q --filter label=draoi-measure | xargs docker network rm
```

## The private folder

`go run ./measure -dir <folder>` checks the folder and prints how many issues it has. The folder stays outside this repo:

| | |
|---|---|
| `list.json` | An array with one entry per issue: `issue` (its id), `repo`, `commit` (the full hash of the fix), `kept` (the fix's test files that can be used) and `tagged` (how many of those have a build tag). Other fields are allowed |
| `issues/<id>.json` | `title` and `description` |
| `repos/<repo>.git` | A bare mirror |
| `sums.json` | From each id to a SHA-256, in hex, of its entry in `list.json` without spaces between the values, followed by the bytes of `issues/<id>.json` |

An issue that does not match its checksum stops the program.

## Running the free check

`go run ./measure check -dir <folder> -go <version>` checks each issue in a container with that version of Go, then draws the sample. It costs nothing and starts no agent. It adds to the private folder:

| | |
|---|---|
| `tasks.json` | For each issue the test command and the hidden tests, or the reason for leaving it out. `drawn` has the sample |
| `check/<id>.log` | What the tests that did not pass said |

A person who reads the issues can add three files to the same folder:

| | |
|---|---|
| `left-out.json` | From the id of an issue to the reason for leaving it out |
| `pilot.json` | A list of ids for a pilot. They are checked, also if `left-out.json` has them, and never drawn |
| `fair.json` | From the id of an issue to a list of its fair tests for the fix, each as `<full package path>.<TestName>`. Its other tests for the fix are ignored: scoring does not run them, and `dropped` in `tasks.json` has them. Tests that passed before still count. If the list has a test and none of its subtests, all of its subtests belong to it. If it has some of them, the others are ignored too. `not_for_fix` in `tasks.json` has the names in the list that are no stable test for the fix. Without an entry, all tests count |

The program prints ids and counts, never those reasons or names.

If it is stopped, or Docker fails, run it again: it goes on with the issues that have no result yet. A result holds for the issue's checksum, the Go version and its entry in `fair.json`. If one of them changes, the issue is checked again. **Delete `tasks.json` after a change of this program or its image**, which it does not notice. That is possible only before the first paid run. After it, a repair does not redo the check as long as `score.go`, `box.go` and the Go version stay the same. If they must change, the saved patches of the paid runs are scored again, and nothing is run again.

## Running the measurement

**This costs money.** Make an API key only for this, and give it a spending limit in the Claude Console. Save the key alone in `~/.config/draoi-measure/api-key`, and run `chmod 600` on that file. `-key <file>` names another one.

```
go run ./measure plan -dir <folder> -limit 40
go run ./measure approve -dir <folder>
go run ./measure run -dir <folder> -limit 40
go run ./measure report -dir <folder>
```

| | |
|---|---|
| `plan` | Has Draoi plan each issue |
| `approve` | Shows one issue and its plan after the other. Only a person at a terminal can answer, with Draoi's own question. `y` approves, and `n` rejects the plan for good. After anything else, such as Enter alone, Ctrl-C or a lost terminal, the plan waits for the next time. So it does if Draoi cannot finish after a `y`, for example because the plan's check took too long. The command then ends and says why. Only a plan whose check does not do what the plan says is no valid plan. All the time that a plan was shown counts as the person's time |
| `run` | Does what is left of both sides, and scores it. An issue whose plan has no answer yet waits |
| `plain` | Does only the plain side. Not needed, and it does not change the order of the sides |
| `report` | Prints the totals. It costs nothing |

With `-pilot`, each command works on the issues of `pilot.json` and not on the sample. After the first paid run in the folder, also one of the pilot, `check` refuses to work, because it would draw again.

**The limit** is for all that was ever started in the folder: both sides, planning, the pilot, and starts that died or were stopped. Once the total reaches it, nothing more starts. What runs then goes on, so the total can end above the limit, by up to about $2 or by what one plan costs. Each start is on record as $2 before it begins, and with its real cost afterwards. If a run was stopped or its cost is not known in full, it stays at $2, or at what is known if that is more.

If a command is stopped, run it again. What is finished is not started again. A command goes on after a run that died, but two in a row end it. Then look at the logs and run it again. That is also how a run that died gets its repeat. If the key or its spending limit is the problem, the command ends at once.

If the program was killed, the agent in its container works on. No paid start happens while such containers exist, and the program does not remove them. Do that as shown under "The containers".

Everything is in `runs/` in the private folder. **Do not delete records there: the total would forget them.**

| | |
|---|---|
| `runs/<id>/plain.json`, `draoi.json` | The record: each start with its cost and time, what the side said, the result, the versions |
| `runs/<id>/*.log` | What each start and each scoring printed, and what `approve` showed and got |
| `runs/<id>/*.tar.gz` | What the agents did, step by step, and Draoi's own logs. They are saved after the result. If that fails, or if an agent put the key into git, the record has a note and there is no such file. That costs the plain side only its logs. If Draoi's planner staged or committed the key, it costs the plan, which then counts as no valid plan, because a saved plan has git's objects in it. `draoi-state.tar.gz` has the plan |
| `runs/<id>/*.patch` | The change that was scored |
| `runs/by-hand.json` | From `report`: results that a person should read, false "done" first. Also each with a note or another model, and each change that touches `vendor`, touches a `replace` line, or could print test events |

**The key** goes to the container on the standard input of the command, so `docker inspect` and `ps` do not show it. The agents and all that they start have it in their environment. In what is saved, `x` takes its place. That does not find a key that an agent wrote in another form, such as base64.
