# Failures it is tested against

The tests are in [`internal/engine`](../internal/engine), but for `TestLoad_Overlap`, which is in [`internal/contract`](../internal/contract).

| # | What goes wrong | What happens | Test |
|---|---|---|---|
| 1 | The agent says it is done and the code is wrong | Blocked, with the check's output | `TestFailure01_FalseDone` |
| 2 | The agent rewrites the test to pass | Rejected, naming the file | `TestFailure02_EditsProof` |
| 3 | The agent also changes a file it does not own | Rejected, naming the file | `TestFailure03_OutsideScope` |
| 4 | Work is marked done, but its saved evidence is for an older commit | Not reported as accepted. You are asked to approve again | `TestFailure04_StaleEvidence` |
| 5 | The task is edited after approval | Stops before any agent starts | `TestFailure05_ContractEdited` |
| 6 | The check passes before any work, or fails for another reason | Approval refused | `TestFailure06_BadBaseline` |
| 7 | Two tasks that could run at the same time claim the same files | The goal does not load, and the message names the files | `TestLoad_Overlap` |
| 8 | Two tasks pass alone and break together | The second is sent back, with the check of the first and its output. The branch never holds the two broken together | `TestLarge_BreakTogether` |
| 9 | The agent makes the same wrong change twice | The takeover agent starts again after two. Blocked after two of its own | `TestFailure09_NoProgress` |
| 10 | The agent or the check hangs, with a child process | Attempt fails, the child is stopped | `TestFailure10_Hangs` |
| 11 | Draoi is killed during the agent, during the check, or just before the branch moves | The next run finishes, and no failed attempt is counted | `TestFailure11_KilledAndResumed` |
| 12 | The time or money limit is reached | Out of budget, exit 4 | `TestFailure12_BudgetOut` |
| 13 | The agent's command is missing or exits with an error | Stops with exit 3, and no failed attempt is counted | `TestFailure13_AgentBroken`, `TestFailure13_CustomCommandMissing` |
| | The agent weakens the files, commits them to the goal branch and writes an approval to match | The approval is removed, exit 2, and nothing is accepted | `TestFailureForgedApproval` |
| | The agent moves the goal branch to a commit that changes a file outside its scope | The approval is removed. Approving again names that file, with a warning, before the question | `TestFailureMovedBranchIsShown` |
| | The work passes the check and is still wrong | The review fails the attempt. The next one gets the finding and has to pass its script | `TestReview_BlocksThenFixed`, `TestReview_ScriptStillFails` |
| | A reviewer would pass work that fails a check or breaks the scope | It is never asked. Blocked | `TestReview_CannotPassAFailedCheck` |
| | The builder commits a findings file that says "nothing found" | It is removed before the reviewer starts | `TestReview_PlantedFindingsFile` |
| | The reviewer is logged out, or leaves no valid findings file | A second try, then exit 3. The next run reviews the same commit, with no builder | `TestReview_MissingOrInvalid` |
| | The reviewer moves the goal branch or changes the approval | The approval is removed, exit 2, and nothing is accepted | `TestReview_MovesTheBranch` |
| | A finding's script can never pass, such as one that needs a missing tool | It does not join the checks | `TestReview_ScriptProvesNothing` |
| | An agent hands in refused work again | Refused without another review | `TestReview_RefusedWorkIsNotReviewedAgain` |
| | Draoi is killed during a review | The next run reviews the same commit, with no builder | `TestReview_KilledDuringReview` |
| | The builder gets stuck | The takeover agent starts from the approved work. If it gets stuck too, blocked | `TestTakeover_SameFailureTwice`, `TestTakeover_AlsoStuck` |
| | A finding is waived and the work fails a check | Blocked | `TestWaive_CheckStillDecides` |
| | Refused work, run by `verify`, writes a waiver for itself | `verify` puts the saved reviews back | `TestVerify_ForgedWaiver` |
| | You say no to what `doctor` or `plan` would run | Nothing runs, exit 1 | `TestDoctor_Consent`, `TestPlan_NothingRunsBeforeConsent` |
| | `init` runs in a repo that has a config | Nothing is changed, exit 2 | `TestInit_NeverOverwrites` |
| | The check of a draft passes already, or fails for another reason | The planner is told why and tries again | `TestPlan_BadDraft` |
| | The planner writes no good draft in three tries | Your checkout stays as it was, exit 1 | `TestPlan_NeverFixed` |
| | The planner leaves no valid file, fails or takes too long | A second try, then exit 3 | `TestPlan_SecondTry` |
| | The planner changes files outside its goal | They are left out, and named | `TestPlan_StaysInItsFiles` |
| | A draft would overwrite a file with uncommitted changes | Nothing is written, and the draft is kept elsewhere | `TestPlan_UncommittedChanges` |
| | A file of the draft cannot be written | The files before it are taken back | `TestPlan_HalfWritten` |
| | Your `HEAD` moves while `plan` works | Nothing is written, and the draft is kept elsewhere | `TestPlan_HeadMoved` |
| | The tests of a risky draft miss a bug | The planner improves them once. `approve` shows what is still missed | `TestPlan_Risky` |
| | A limit is reached when only the review is missing | Approving with a higher limit keeps the work | `TestApprove_AfterLimit`, `TestKeepLarge_LimitBeforeReview` |
| | The check leaves a link to a file elsewhere as an artifact | It is not followed. The report says so | `TestRun_KeepsArtifacts` |
| | One of several tasks gets stuck | Those that do not need it are finished | `TestLarge_StuckTaskLeavesOthers` |
| | Draoi is killed while three agents work, or in the middle of a join | The next run stops what is left of them and goes on. Joined work stays | `TestLarge_KilledWithThreeRunning`, `TestLarge_KilledInJoin` |
| | An agent writes to the saved state of another task | It is not believed, and is put back | `TestLarge_SavedStateIsNotBelieved` |
| | Every task passes, but the whole is wrong | The last review blocks the goal | `TestFinal_ReviewBlocks` |
| | Two tasks need the same thing on the computer | One waits, and says so. No order of waiting locks up | `TestUses_OneAtATime`, `TestUses_NoDeadlock` |
| | A planner that adds to a goal changes a task that is there | The draft does not count | `TestPlanGoal_CannotTouchAccepted` |
