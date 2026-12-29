<!--
Source: https://github.com/mattpocock/skills
Path: skills/productivity/grilling/SKILL.md
Commit: 558baad362af1352fb24c7998d758ba15ed8d581
Licence: MIT, see LICENSE
Adapted for Draoi: removed the frontmatter, the numbered layout of a round, waiting
for answers and later rounds, the final confirmation, and the sub-agent that looks
up facts. There is one round, written to a file, so what depends on an open question
is decided afterwards. The rule for too many questions is new. A heading is added.
-->

### Grilling

Map the issue as a **design tree**: every decision branches into the decisions that hang off it.

There is one **round**. The **frontier** is every decision whose prerequisites are already settled: the questions you can ask _now_ without guessing at answers you haven't heard yet. Ask from the frontier only. A question whose answer depends on another question still open does not belong in the round: it is decided later, from the answers.

Give your recommended answer with each question. Word each question so "yes" accepts your recommended answer.

Finding _facts_ is your job, never the person's. When a frontier question needs a fact from the environment (filesystem, tools, etc.), look it up; don't ask for anything you could look up yourself. The _decisions_ are the person's: put each to them.

The round is ready when every branch of the design tree is visited, every fact looked up, nothing left silently assumed. If the frontier holds more questions than you may ask, ask those where a wrong guess would cost the most.
