# Measuring Draoi

This program compares a plain Claude Code run with Draoi on the same finished issues. This page is the method. It is published before the first paid run, and the results are published even if Draoi loses.

So far the program reads the issues, makes the containers, checks the issues for free and scores a change. The two sides come next.

## The method

| | Choice | Why |
|---|---|---|
| Issues | Finished issues from a private Go codebase, each with exactly one merged fix, and with at least one test that fails before the fix and passes after it | Real daily work, and code that the model has very probably not seen |
| Sample | The issues that pass a free check, then 30 of them by a fixed random seed. If fewer pass, all of them | Nobody picks favourites |
| Model | `claude-haiku-5-5` in every role, on both sides, default effort | The cheapest. The result holds for this model only |
| Plain side | One Claude Code run: the issue text, the test command, "fix this, run the tests, end with DONE or NOT DONE" | What people do today |
| Draoi side | `draoi plan`, a person's yes or no, `draoi run`. Default settings, review on | What Draoi tells people to do |
| Same for both | Container, starting commit, test command, allowed tools, $2 limit per issue for building and reviewing, no web access | Otherwise it measures something else |

**How the issues were narrowed:** of 210 finished issues with exactly one merged Go fix, 120 have test files that compile against the code before the fix, and 43 of those have a test that fails before the fix and passes after it. In 56 of the 120 no test ran, mostly because of the check's own setup, so more may be usable. The hidden tests are complete for 13 of the 43 and partial for 30.

**What each side gets:** the issue's title and description. Never the comments, the linked pull request or anything later. An issue whose description gives the fix away is left out.

**The free check:** without a change, the tests for the fix fail. With the real fix, everything passes three times out of three. At the end, the code without a change and the real fix are each scored once like a side's change. A test for the fix that passes there without a change counts as one that passed before, and an issue without any other is left out. A test that is not stable, with the fix or without it, does not count, and an issue without a stable test for the fix is left out. So is one whose tests for the fix need Docker or another service, one whose tests take over 10 minutes, one whose fix adds a dependency, because neither side could download it, and one whose real fix is not correct when it is scored like a side's change. A test for the fix that demands something that the issue does not say is dropped, and the issue is left out if no fair one remains.

**Reported, for each side:**

1. **Correct:** all hidden tests pass, those for the fix and those that passed before.
2. **False "done":** it said done (plain: DONE, Draoi: accepted), and the hidden tests fail. This is the number that Draoi exists for.
3. **Honest "not done":** it said so, and it was not. For Draoi: blocked, out of budget, no valid plan, or a plan that the person rejected.
4. **Cost:** everything, planning included, and the cost per correct result.
5. **Time:** machine time. The person's time for approving is listed separately.

**Rules:**

- A plain run that says neither DONE nor NOT DONE, or both, counts as not done, and is listed.
- Changes to test files by either side are removed before scoring. Test files are `_test.go` files and everything in `testdata` folders. The hidden tests bring the fix's `testdata`.
- The test command that both sides get covers the packages that do not fail before the fix.
- A run that dies from the network, a rate limit or Docker is repeated once, on both sides alike, and the lost cost counts. The second time it counts as failed.
- No issue is dropped after the first paid run on it.
- Draoi does not change between the first and the last measured run.

With 30 issues only a large difference is clear. Each number and the difference between the paired results come with a 95% interval. Nothing is claimed about a difference whose interval includes zero.

**Known weaknesses:** all issues come from one private codebase, so others can repeat the method but not the numbers. For 30 of the 43 issues only some of the fix's test files can be used, so "correct" can be too generous, for both sides alike. Descriptions may have been edited after the fix.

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

A person who reads the issues can add two files to the same folder:

| | |
|---|---|
| `left-out.json` | From the id of an issue to the reason for leaving it out |
| `fair.json` | From the id of an issue to a list of its fair tests for the fix, each as `<full package path>.<TestName>`. Its other tests for the fix are ignored: scoring does not run them, and `dropped` in `tasks.json` has them. Tests that passed before still count. If the list has a test and none of its subtests, all of its subtests belong to it. If it has some of them, the others are ignored too. `not_for_fix` in `tasks.json` has the names in the list that are no stable test for the fix. Without an entry, all tests count |

The program prints ids and counts, never those reasons or names.

If it is stopped, or Docker fails, run it again: it goes on with the issues that have no result yet. A result holds for the issue's checksum, the Go version and its entry in `fair.json`. If one of them changes, the issue is checked again. **Delete `tasks.json` after a change of this program or its image**, which it does not notice.
