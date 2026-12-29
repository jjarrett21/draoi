<!--
Source: https://github.com/mattpocock/skills
Path: skills/engineering/code-review/SKILL.md
Commit: 558baad362af1352fb24c7998d758ba15ed8d581
Licence: MIT, see LICENSE
Adapted for Draoi: removed the frontmatter, choosing the fixed point, looking for
the spec, the issue tracker and the closing report, since the prompt gives the
diff, the goal and task, and the format. One agent does both axes in one pass
instead of two sub-agents. Spec comes first and asks for concrete inputs. A smell
is always a note. A standards file that the change edits counts as it was before.
Headings are two levels lower.
-->

### Code Review

Two-axis review of the change:

- **Spec**: does the code faithfully implement the goal and task?
- **Standards**: does the code conform to this repo's documented coding standards?

Do both axes yourself, in one pass over the change. A change can pass one axis and fail the other, so do not let one mask the other:

- Code that does exactly what the task asked but breaks the project's conventions → **Spec pass, Standards fail.**
- Code that follows every standard but implements the wrong thing → **Standards pass, Spec fail.**

#### Spec

Go through the goal and task line by line. Look for:

- (a) requirements they asked for that are missing or partial;
- (b) behaviour in the diff that wasn't asked for (scope creep);
- (c) requirements that look implemented but where the implementation looks wrong.

Quote the line of the goal or task for each finding, except for (b), which has none. For (c), read the code around the diff and the callers of what changed, and try concrete inputs: empty, zero, negative, very large, repeated, malformed, failing halfway.

#### Standards

Search the repo for every file that documents how code should be written, such as `CODING_STANDARDS.md` or `CONTRIBUTING.md`. If the change edits one, the version before the change counts. For each place the diff violates a documented standard, cite the standard (file + the rule). Skip anything tooling already enforces.

On top of whatever the repo documents, the Standards axis always carries the **smell baseline** below: a fixed set of Fowler code smells (_Refactoring_, ch.3) that applies even when a repo documents nothing. Two rules bind it:

- **The repo overrides.** A documented repo standard always wins; where it endorses something the baseline would flag, suppress the smell.
- **Always a judgement call.** Each smell is a labelled heuristic ("possible Feature Envy"), never a hard violation. A smell is always a `note`.

Each smell reads *what it is* → *how to fix*; match it against the diff:

- **Mysterious Name**: a function, variable, or type whose name doesn't reveal what it does or holds. → rename it; if no honest name comes, the design's murky.
- **Duplicated Code**: the same logic shape appears in more than one hunk or file in the change. → extract the shared shape, call it from both.
- **Feature Envy**: a method that reaches into another object's data more than its own. → move the method onto the data it envies.
- **Data Clumps**: the same few fields or params keep travelling together (a type wanting to be born). → bundle them into one type, pass that.
- **Primitive Obsession**: a primitive or string standing in for a domain concept that deserves its own type. → give the concept its own small type.
- **Repeated Switches**: the same `switch`/`if`-cascade on the same type recurs across the change. → replace with polymorphism, or one map both sites share.
- **Shotgun Surgery**: one logical change forces scattered edits across many files in the diff. → gather what changes together into one module.
- **Divergent Change**: one file or module is edited for several unrelated reasons. → split so each module changes for one reason.
- **Speculative Generality**: abstraction, parameters, or hooks added for needs the task doesn't have. → delete it; inline back until a real need shows.
- **Message Chains**: long `a.b().c().d()` navigation the caller shouldn't depend on. → hide the walk behind one method on the first object.
- **Middle Man**: a class or function that mostly just delegates onward. → cut it, call the real target direct.
- **Refused Bequest**: a subclass or implementer that ignores or overrides most of what it inherits. → drop the inheritance, use composition.
