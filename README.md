# Draoi

[![test](https://github.com/jjarrett21/draoi/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/jjarrett21/draoi/actions/workflows/test.yml)

Draoi runs a coding agent, such as Claude Code or Codex, on a task you approved, again and again, until its work is accepted. The agent saying "done" counts for nothing: Draoi commits what the agent left, runs your checks on a fresh checkout of that exact commit, and then has a fresh agent review it. Only work that gets through both reaches the goal branch, and you merge that branch yourself.

This is early work.

```mermaid
flowchart TD
    issue["An issue"] --> plan["An agent drafts<br/>tasks and failing tests"]
    plan --> approve(["You read them<br/>and approve"])
    approve --> build["Agents build the tasks,<br/>side by side"]
    build --> check["Your checks run<br/>on a fresh<br/>checkout"]
    check -->|pass| review["A fresh agent<br/>reviews it"]
    review -->|nothing blocks| goal["The work joins<br/>the goal branch"]
    goal --> merge(["You look it over<br/>and merge"])
    check -->|fail| build
    review -->|a bug| build
```

You decide at the two boxes with round ends. Work that fails goes back to the builder with the reason. If the builder gets stuck, a takeover agent starts again from the approved work. If that one gets stuck too, the task is blocked, and the report says why.

You can also write the tasks yourself. Small work is one task. With several, a task that joins has to pass the checks of those that joined before it, and at the end all checks and a review run on the whole.

## Try it in a minute

The demo needs Git and Go 1.22 or newer, but no agent, no API key and no network once you have the clone:

```
git clone https://github.com/jjarrett21/draoi
cd draoi
sh demo/run.sh large
```

It works in a new temporary folder and in Draoi's own cache folder, and asks you to approve the goal. The agents are scripted. Two tasks of a shop's checkout, a discount and shipping costs, are built side by side. Each passes its own test, and together they break. This is trimmed output from a real run:

```
[discount] Starting
[shipping] Starting
[receipt] Waiting for discount, shipping
[discount] Review of attempt 1
[discount] Done: its work is on branch draoi/checkout, commit 88875e8592fef30251d24c32b42114905a7a4076
[shipping] Review of attempt 1
[shipping] Joining attempt 1 on top of the work of discount
[shipping] Attempt 1 cannot join: with it, the check of task discount does not pass
[shipping] Attempt 1 failed
[shipping] Attempt 2
[shipping] Review of attempt 2
[shipping] Done: its work is on branch draoi/checkout, commit 64431af3a2ff75bda9bc295ef05bf9efa42262f9
[receipt] Starting
[receipt] Attempt 1
[receipt] Review of attempt 1
[receipt] Done: its work is on branch draoi/checkout, commit 4ed4fdbd724c28e0f35d701b618c8abe6e0994e2
[final] Checking all tasks together, on commit 4ed4fdbd724c28e0f35d701b618c8abe6e0994e2
[final] Review of the whole goal
Outcome: accepted

Shipping passed its own test, and then broke the discount. What the check said:
  | an order of 100 costs 95, want 90
That went to the next attempt. What the scripted builder said after it:
  | Shipping now looks at the price before the discount.
```

`sh demo/run.sh`, without `large`, shows [one task](docs/how-it-works.md#demo) whose work passes its test and is still wrong. The reviewer notices.

## Start

You need macOS or Linux, Git 2.36 or newer, and Claude Code or Codex, installed and logged in. One [agent](docs/agents.md) is enough.

This installs a release in `~/.local/bin`, after checking its sum:

```
(
  set -e
  version=v0.1.0
  file=draoi_${version}_$(uname -s | tr A-Z a-z)_$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/').tar.gz
  cd "$(mktemp -d)"
  curl -fsSLO "https://github.com/jjarrett21/draoi/releases/download/$version/$file"
  curl -fsSLO "https://github.com/jjarrett21/draoi/releases/download/$version/SHA256SUMS"
  grep " $file\$" SHA256SUMS > sum
  sha256sum -c sum 2>/dev/null || shasum -a 256 -c sum
  tar -xzf "$file" draoi
  mkdir -p ~/.local/bin
  mv -f draoi ~/.local/bin/
)
export PATH="$HOME/.local/bin:$PATH"
draoi version
```

Put the `export` line in your `~/.zshrc` or `~/.bashrc` too, unless that folder is on your `PATH` already. If you download the archive with a browser instead, macOS can block the program, because it is not signed with an Apple certificate. These commands avoid that.

With Go 1.22 or newer, this works too. It puts `draoi` in the `bin` folder of `go env GOPATH`, which has to be on your `PATH`:

```
go install github.com/jjarrett21/draoi/cmd/draoi@latest
```

Then set up your own repo, once, at its top:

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

`plan` picks the name of the goal, here `total-units`, and prints it. [An example](docs/planning.md#example) shows what the three commands print. The work is then on the branch `draoi/total-units`. Look it over and [merge it](docs/how-it-works.md#merging) yourself.

## Why these choices

**Proof over promises.** It's easy to get agents to write a lot of code. The hard part is knowing it works. An agent once told me an issue was fixed, so I let it push a new build to TestFlight. The issue was worse, and it took 3 to 5 more rounds to sort out. So in Draoi, an agent saying "done" counts for nothing. The checks have to pass.

**A human in the loop.** I didn't want to lose the person along the way. You approve the work before it starts, and only you can dismiss a reviewer's finding.

**Time over tokens.** Tokens are a negligible cost at this point. Time is the big one. A second agent reviewing the work costs a little more up front, but a false "fixed" costs me far more.

**Any agent.** Claude is good, but it's not everyone's go-to. People use Codex, Grok and many more, so Draoi should work with whichever you have, even if that's only one.

**Go.** I compared it with TypeScript and Rust. Draoi mostly starts programs, waits for them and stops them cleanly, which Go does well with only its standard library. TypeScript would need the right Node version installed. Rust's speed would hardly show, because Draoi spends its time waiting on agents and tests.

**Strict on purpose.** Draoi is slower than letting an agent run free. Verification and proof outweigh speed and AI slop.

## What it does not protect you from

- **Agents run as you, with no sandbox from Draoi.** They can reach your files, ports, databases and network.
- **It runs the repo's own commands.** Do not use it on a repo you do not trust. `plan` also runs tests that the planner wrote before you have read them.
- **An approval can be forged.** An agent runs as you, so it can change what Draoi saves. Draoi notices many such changes, not all. After a run that was killed, such as with `kill -9`, approve again before you run.
- **A pass is not proof that the code is right.** It is as good as your checks, code can force a check to pass, and a review can miss things. Read the change before you merge.
- **There is no money limit unless you set `budget_usd`.** It counts only what the agent reports, Codex reports nothing, and one attempt or review can go past it. `plan` has no money limit at all.

[Limits](docs/limits.md) has all of them.

## More

- [Setup](docs/setup.md): what `init` asks, and what `doctor` looks at.
- [Planning](docs/planning.md): from an issue to a goal, and goals with several tasks.
- [How it works](docs/how-it-works.md): a run step by step, the review, and merging.
- [Agents](docs/agents.md): Claude Code, Codex, or a command of your own.
- [Reference](docs/reference.md): files, settings, commands and exit codes.
- [Failures it is tested against](docs/failures.md): what goes wrong, what happens then, and the test for it.
- [Limits](docs/limits.md): what Draoi can miss.
- [Development](docs/development.md): how to build and test it.

## Credits

Draoi borrows folders as contracts from Interpretable Context Methodology (Van Clief and McDermott, arXiv 2603.16021), and enforces them. Issue intake, `doctor`, evidence for each requirement and the fresh review take ideas from [jidoka](https://github.com/kwhitaker/jidoka).

The prompts include adapted versions of these skills, each under the MIT licence. [`internal/skills`](internal/skills) holds each one with its licence, the commit it was taken from and what was changed.

- `ponytail` by DietrichGebert, from [ponytail](https://github.com/DietrichGebert/ponytail): in every worker's prompt.
- `verification-before-completion` by Jesse Vincent, from [superpowers](https://github.com/obra/superpowers): in every worker's prompt.
- `diagnosing-bugs` by Matt Pocock, from [skills](https://github.com/mattpocock/skills): in a worker's prompt after a failure.
- `code-review`, also by Matt Pocock and from there: in the reviewer's prompt.
- `grilling`, `to-spec` and `tdd`, also by Matt Pocock and from there: in the planner's prompts.

## Licence

MIT. See [LICENSE](LICENSE).
