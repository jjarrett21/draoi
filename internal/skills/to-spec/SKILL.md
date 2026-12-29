<!--
Source: https://github.com/mattpocock/skills
Path: skills/engineering/to-spec/SKILL.md
Commit: 558baad362af1352fb24c7998d758ba15ed8d581
Licence: MIT, see LICENSE
Adapted for Draoi: removed the frontmatter, the issue tracker and its labels,
checking the seams with a person, and the exception for prototypes. The spec is the
body of GOAL.md. The long list of user stories is gone: the requirements in the
frontmatter take its place. Further Notes became Assumptions. A section with nothing
to say is left out. Headings are lower, and the template is a list.
-->

### To Spec

Take the issue, the answers and your understanding of the codebase and produce a spec, the body of `GOAL.md`. Do NOT interview anyone; just synthesize what you already know.

#### Process

1. Explore the repo to understand the current state of the codebase, if you haven't already. Use the project's domain glossary vocabulary throughout the spec, and respect any ADRs in the area you're touching.
2. Sketch out the seams at which you're going to test the feature. Existing seams should be preferred to new ones. Use the highest seam possible. If new seams are needed, propose them at the highest point you can. The fewer seams across the codebase, the better - the ideal number is one.
3. Write the spec with the sections below. Leave out one that would have nothing in it.

#### Sections

- **Problem Statement**: the problem that is faced, from the perspective of whoever has it.
- **Solution**: the solution to the problem, from the same perspective.
- **Implementation Decisions**: a list of implementation decisions that were made. This can include the modules that will be built or modified and their interfaces, architectural decisions, schema changes, API contracts, technical clarifications from the answers, and specific interactions. Do NOT include specific file paths or code snippets. They may end up being outdated very quickly.
- **Testing Decisions**: a list of testing decisions that were made. Include a description of what makes a good test (only test external behavior, not implementation details), which modules will be tested, and prior art for the tests (i.e. similar types of tests in the codebase).
- **Out of Scope**: a description of the things that are out of scope for this spec.
- **Assumptions**: everything you decided that neither the issue nor an answer settles.
