<!--
Source: https://github.com/obra/superpowers
Path: skills/verification-before-completion/SKILL.md
Commit: 522986dabe61efd8bee711a6ffe30df679cf6195
Licence: MIT, see LICENSE
Adapted for Draoi: removed the frontmatter, what is about commits, pull requests
and handing work to other agents, and the lists that repeat the gate. "In this
message" became "since your last change", since an attempt has no messages. A claim
that does not hold means more work, and a command that cannot run here is said
to be so. Headings are two levels lower.
-->

### Verification Before Completion

**Core principle:** Evidence before claims, always.

**Violating the letter of this rule is violating the spirit of this rule.**

#### The Iron Law

NO COMPLETION CLAIMS WITHOUT FRESH VERIFICATION EVIDENCE

If you haven't run the verification command since your last change, you cannot claim it passes.

#### The Gate Function

BEFORE claiming any status:

1. IDENTIFY: What command proves this claim?
2. RUN: Execute the FULL command (fresh, complete)
3. READ: Full output, check exit code, count failures
4. VERIFY: Does output confirm the claim?
   - If NO: Keep working, or state actual status with evidence
   - If YES: State claim WITH evidence
5. ONLY THEN: Make the claim

If the command cannot run here, say that and claim nothing.

#### Common Failures

| Claim | Requires | Not Sufficient |
|-------|----------|----------------|
| Tests pass | Test command output: 0 failures | Previous run, "should pass" |
| Linter clean | Linter output: 0 errors | Partial check, extrapolation |
| Build succeeds | Build command: exit 0 | Linter passing, logs look good |
| Bug fixed | Test original symptom: passes | Code changed, assumed fixed |
| Regression test works | Red-green cycle verified | Test passes once |
| Requirements met | Line-by-line checklist | Tests passing |

**Regression tests:** Write → Run (pass) → Revert fix → Run (MUST FAIL) → Restore → Run (pass)

**Requirements:** Re-read the task → Create checklist → Verify each → Report gaps or completion
