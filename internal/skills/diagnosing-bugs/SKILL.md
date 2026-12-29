<!--
Source: https://github.com/mattpocock/skills
Path: skills/engineering/diagnosing-bugs/SKILL.md
Commit: 558baad362af1352fb24c7998d758ba15ed8d581
Licence: MIT, see LICENSE
Adapted for Draoi: removed the frontmatter, every step that asks or shows a person
something, the loops that need a person, a browser or git bisect, the reading of
glossaries and decision records, and the performance branch. The symptom comes
from the failure or finding in the prompt. Without a loop, the agent goes on from
that evidence, since nobody can supply more. Regression tests go only in paths the
task owns, throwaway files are always deleted, and the cause is stated in the
final reply instead of a commit. Shortened. Headings are two levels lower.
-->

### Diagnosing Bugs

A discipline for hard bugs. Skip phases only when explicitly justified.

**Redact every secret** in commands and output you show: write `<REDACTED>` in its place.

#### Phase 1: Build a feedback loop

**This is the skill.** Everything else is mechanical. If you have a **tight** pass/fail signal for the bug (one that goes red on _this_ bug), you will find the cause; hypothesis-testing and instrumentation just consume it. If you don't have one, no amount of staring at code will save you.

Ways to construct one, in roughly this order:

1. **The check, or a finding's script**, if it goes red on this bug.
2. **Failing test** at whatever seam reaches the bug: unit, integration, e2e.
3. **CLI invocation or HTTP script** with a fixture input, diffing the output against a known-good snapshot.
4. **Throwaway harness.** Spin up a minimal subset of the system (one service, mocked deps) that exercises the bug code path with a single function call.
5. **Property / fuzz loop.** If the bug is "sometimes wrong output", run 1000 random inputs and look for the failure mode.
6. **Differential loop.** Run the same input through old-version vs new-version (or two configs) and diff outputs.

Then **tighten** it: faster (narrow the test scope), sharper (assert on the specific symptom, not "didn't crash"), more deterministic (pin time, seed RNG, isolate filesystem). For a flaky bug, loop the trigger and add stress until it fails often enough to debug.

Phase 1 is done when you can name **one command** that you have **already run at least once**, that drives the actual bug code path and asserts the **exact symptom** in the failure or finding, so it can go red on this bug and green once fixed.

If you catch yourself reading code to build a theory before this command exists, **stop: jumping straight to a hypothesis is the exact failure this skill prevents.**

If you genuinely cannot build a loop, say so explicitly, list what you tried, and go on from the evidence you were given.

#### Phase 2: Reproduce + minimise

Run the loop. Confirm that it produces the failure mode that was **reported**, not a different failure that happens to be nearby. Wrong bug = wrong fix.

Shrink the repro to the **smallest scenario that still goes red**. Cut inputs, callers, config, data, and steps **one at a time**, re-running the loop after each cut, and keep only what's load-bearing for the failure.

#### Phase 3: Hypothesise

Generate **3–5 ranked hypotheses** before testing any of them. Single-hypothesis generation anchors on the first plausible idea.

Each hypothesis must be **falsifiable**: "If <X> is the cause, then <changing Y> will make the bug disappear / <changing Z> will make it worse." If you cannot state the prediction, the hypothesis is a vibe: discard or sharpen it.

#### Phase 4: Instrument

Each probe must map to a specific prediction from Phase 3. **Change one variable at a time.** Put targeted logs at the boundaries that distinguish hypotheses. Never "log everything and grep".

**Tag every debug log** with a unique prefix, e.g. `[DEBUG-a4f2]`. Cleanup at the end becomes a single grep.

#### Phase 5: Fix + regression test

Write the regression test **before the fix**, but only if there is a **correct seam** for it in a path you own: one where the test exercises the **real bug pattern** as it occurs at the call site. A test at a seam that is too shallow gives false confidence. If no correct seam exists, note it.

1. Turn the minimised repro into a failing test at that seam.
2. Watch it fail.
3. Apply the fix.
4. Watch it pass.
5. Re-run the Phase 1 feedback loop against the original (un-minimised) scenario.

#### Phase 6: Cleanup

Required before declaring done:

- [ ] Original repro no longer reproduces (re-run the Phase 1 loop)
- [ ] Regression test passes (or absence of seam is documented)
- [ ] All `[DEBUG-...]` instrumentation removed (`grep` the prefix)
- [ ] Throwaway harnesses and files deleted
- [ ] The hypothesis that turned out correct is stated in your final reply
