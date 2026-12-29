<!--
Source: https://github.com/mattpocock/skills
Path: skills/engineering/tdd/SKILL.md, with parts of tests.md and mocking.md beside it
Commit: 558baad362af1352fb24c7998d758ba15ed8d581
Licence: MIT, see LICENSE
Adapted for Draoi: removed the frontmatter, confirming the seams with a person, the
call to another skill, horizontal slicing and the rest of the red-green loop, since
one agent writes the tests and another the code. Red before green is only its first
half. From tests.md came the red flags, and from mocking.md where to mock, both
without their code examples. Headings are two levels lower.
-->

### Test-Driven Development

This is the reference for tests worth keeping: what a good test is, where tests go, and the anti-patterns.

When exploring the codebase, read `GLOSSARY.md` (if it exists) so test names and interface vocabulary match the project's domain language, and respect ADRs in the area you're touching.

#### What a good test is

Tests verify behavior through public interfaces, not implementation details. Code can change entirely; tests shouldn't. A good test reads like a specification: "user can checkout with valid cart" tells you exactly what capability exists, and it survives refactors because it doesn't care about internal structure. One logical assertion per test.

#### Seams: where tests go

A **seam** is the public boundary you test at: the interface where you observe behavior without reaching inside. Tests live at seams, never against internals.

Before writing any test, write down the seams under test. You can't test everything, so settling the seams up front is how testing effort lands on the critical paths and complex logic instead of every edge case. Ask yourself: "What's the public interface, and which seams should we test?" Give each seam a one-line note on what it catches and what it misses.

#### Anti-patterns

- **Implementation-coupled**: mocks internal collaborators, tests private methods, or verifies through a side channel (querying the database instead of using the interface). The tell: the test breaks when you refactor but behavior hasn't changed. Other red flags: asserting on call counts or order, and a test name that describes HOW, not WHAT.
- **Tautological**: the assertion recomputes the expected value the way the code does (`expect(add(a, b)).toBe(a + b)`, a snapshot derived by hand the same way, a constant asserted equal to itself), so it passes by construction and can never disagree with the code. Expected values must come from an independent source of truth: a known-good literal, a worked example, the spec.
- **Mock drift**: a boundary mock returns, raises or writes something the real dependency never would, so the test passes against behaviour that doesn't exist. Take the mock's behaviour from an independent source of truth too: a recorded response, the dependency's docs or types, a contract test.

#### When to mock

Mock at **system boundaries** only: external APIs, time and randomness, sometimes databases (prefer a test DB) and the file system. Don't mock your own classes and modules, internal collaborators, or anything you control.

#### Red first

Write the test and see it fail, for the reason you expect. Don't anticipate future tests or add speculative features.
