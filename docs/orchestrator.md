# Orchestrator

How a card run works: the FSM in `internal/orchestrator`, its git workflow,
the review loop, resource bounds, verify resolution, the plan-time deliverable
split, and the run-start grounding scan. `internal/worker` wires the
orchestrator's dependencies (`Ops`, `GitOps`, `PRCreator`) and owns the
clone/claim/finalize lifecycle around it.

## Phases

`plan → execute → document → review → integrate → pr_gates → done`, in
`phaseOrder`. `pr_gates` holds a gated card in review until the PR's
Copilot review is addressed and/or CI is green - full behavior in
[`pr-gates.md`](pr-gates.md).

The current phase is persisted to the card via MCP before each phase,
orthogonal to board state. Persisted phase plus an incrementally pushed branch
give crash-resume: a fresh container re-clones and re-enters at the stored
phase. CM launches a card only from `todo`, so a run that re-enters
at `integrate` or `pr_gates` with the card outside `review` first moves it back
there with `start_review`; on the default board only `review` may move to
`done`.

A fresh run (no persisted phase, as on a card reopened from `done`) keeps the
finished run's recorded sections on the card body as history but does not
build on them: the planner gets no prior `## Plan`, review starts without
prior findings, and the authoritative pass reads only the review rounds this
run recorded. A resumed run gets all of them back.

A subtask whose coder leaves nothing to commit and does not move HEAD parks
the card as empty. A park mid-subtask, though, pushes the unfinished tree as
WIP, so a resumed coder can rightly find nothing left to change. A subtask
that ends unfinished therefore records, once, the HEAD its run started from
(a `start` key in its card's sizing marker); a resumed run completes it
instead of parking when HEAD has moved past that start and the pre-commit
verify passes. The same marker holds the subtask's coder-row position (a
`coder` key), and the parent card's marker holds the card's fix position (a
`fix` key); see [Coder row position](#coder-row-position).

The planner is told that every subtask commits only once the pre-commit verify
passes, so it cuts subtasks that each leave the verify command green. In an
empty repository the first subtask sets the project up far enough for the
verify command to pass, and work the card wants "first" rides in that subtask
rather than in one the verify command cannot pass.

A bug-like card gets a read-only diagnosis pass before planning, capped at
40 turns (`diagnoseMaxTurns`). The planner's first attempt is capped at 40
(`planMaxTurns`) and its repair turn at 12. A diagnosis that stops at its
cap hands the planner the text it wrote so far, marked incomplete, and
records it as `## Diagnosis`, so planning builds on it rather than starting
over.

Documentation the card's acceptance criteria require (named files under
`docs/`, a README, specific claims that must change) is planned as a
deliverable in the plan phase - either alongside the code subtask that changes
what it describes, or as a docs-only subtask when no code changes accompany
it. The best-effort document phase runs after execution and decides only
whether unrequested documentation is warranted; it never rewrites or restates
documentation the branch already changed for the card's own criteria.

## Coder row position

Each subtask's coder walks the coder row (see
[model-selection.md](model-selection.md)) from the subtask's position: the
`coder` key in its sizing marker, the 0-based index of the entry to start from.
A missing key, garbage or a negative value reads as the first entry, and a
position past the end of a shortened row runs the row's last entry. A fresh
plan, and so a re-plan, starts every subtask it creates at the first entry. A
resumed run reads the key and writes nothing on load. The pre-commit verify fix
and the mob checkpoint's revise pass walk from the same position. The card log
names the entry that ran, numbered from 1 as ContextMatrix shows the row.

A quality failure moves the position once, when it is recorded: a pre-commit
verify still red after its fix pass, or a turn cap whose verify then failed on
the model's work. The new position is one past the entry that ran, never
behind the saved position (a position never moves back within its subtask),
clamped to the row's last entry; it lands in the same body write that raises
the subtask's `bar`, which still sizes the verify fix's turns and gates mob
checkpoints. A quality failure that may move the position also rewrites a
saved value past the end of the row, clamped.
Nothing else moves it: a turn cap with nothing committed or no
verify to confirm the work, an environmental verify failure, an empty subtask,
a HITL round, an incapable model (the walk skips it for the rest of the run
instead), a row of fewer than two entries, a channel default that ran because
no entry was usable, or a `model_coder` pin that applies, which beats the row.
On the last entry a rerun runs the same model; its coder gets more turns only
when it spent its turn window, its verify fix only when the bar rose. When a
failure moves nothing - every axis it raises at its ceiling and the next
attempt on the entry that ran - the card log says so.

The card's fix seats - the review fix (autonomous and HITL rounds), the
authoritative pass's fix, the CI and Copilot gate fixes and the post-approval
cleanup pass - share a second position, the card's fix position: the `fix` key
in the parent card's sizing marker, read at the start of every run. A missing
key, garbage or a negative value reads as the first entry, a position past the
end of a shortened row runs the row's last entry, and loading it writes
nothing. A re-plan starts it again at the first entry and writes the parent's
marker without it. Each card fix round walks the coder row from it, and the
card log names the entry that ran. A failed fix round moves it once, when the
failure is recorded, one past the entry that ran (after any incapable
re-selection), never behind the current position, clamped to the row's last
entry, and saves it on the parent's marker; such a round also rewrites a saved
value past the end of the row, clamped. A rerun reads it and does not move it
again. A failed round is a committed fix whose next verify is red (it left the
verify red, or regressed it and was discarded), a capped fix whose next verify
is red, a review fix round that finished without landing a commit, and a gate
fix round that produced no change and earns the gate's one retry, which then
runs the next entry, or the same model on the last entry. The authoritative
pass's gate judges the fix of the round before the cliff as the loop's gate
would, and charges a red verify before its own fix is selected (it discards
nothing there, and charges nothing when a coder pin applies). Nothing else
moves it: a turn cap with a green or skipped verify behind it, a gate fix that
pushed while CI stayed red, a HITL round, an incapable model, a row of fewer
than two entries, a channel default that ran, or a `model_coder` pin that
applies. The authoritative pass's fix runs the current position, and only its
turn budget is sized one tier above the card's (at least complex); the cleanup
pass reads the position and never moves it. On the last entry, a one-entry row
or the channel default, a failed fix round is retried on the same model. The
review loop bounds those retries with its attempts cap, after which the
authoritative pass runs at most one more fix before it approves or parks, and
with the board's `review_attempts` ceiling; each `pr_gates` gate bounds them
with its round cap, and a second no-change round parks the gate. A
`model_coder` pin that applies parks the review or gate after one failed fix
round in the run instead; the cleanup pass is exempt and runs anyway.

## Git workflow

The worker commits incrementally (one commit per subtask) and pushes after
every subtask and every review round - `git commit` alone does not survive an
ephemeral container. Review fixes land as `git commit --fixup=<sha>` targeting
the commit that last touched the changed files. Integrate runs
`RebaseAutosquash` with `GIT_SEQUENCE_EDITOR=true`, then `--force-with-lease`
guarded by the remote tip recorded before the rebase. Uncommitted changes to
tracked files, such as a verify run rebuilding a committed `.pyc`, are stashed
first and left in the stash, so they neither block the rebase nor reach a
commit. A rebase conflict falls back to soft-reset-to-merge-base plus a single
squashed recommit. A `pr_gates` fix round runs after that autosquash, and
`merge_pr` merges with a merge commit, so it commits normally, with the fix
coder's `finish` message or, when it gives none, one naming the gate.

The work branch is `cm/<card-id>` (card ID lowercased); the ID is validated
against `^[A-Za-z][A-Za-z0-9-]*-[0-9]+$` (PREFIX-NNN) before it reaches any
refspec. A card imported from Jira (`source.system` is `jira`) whose
`source.external_id` matches `^[A-Z][A-Z0-9_]+-[1-9][0-9]*$` and is at most 64
bytes runs on `cm/<card-id>-<KEY>` instead, for example
`cm/cmx-002-PROJ-123`. The key stays uppercase because GitHub for Jira links
a branch to an issue only on an uppercase key; any other source or key keeps the
plain name. The name derives only from the immutable card ID and source, so
every run of a card, resumed or not, uses the same branch. The worker cuts it
after reading the card context, and the FSM never re-derives it.

A playbook run arrives with `CM_CREATE_BASE_BRANCH=true`. When its base branch
is missing on the remote, the worker clones `CM_BASE_BRANCH_FROM` (or the
default branch), publishes the base with a create-only push
(`--force-with-lease=<ref>:`), fetches it, and only then cuts the card branch.
Only `playbook/` names can be created this way; every other push still goes
through the card-branch guard, and a base that already exists is cloned as
before and never moved.

## One container per top-level card

All subagents - subtask workers and reviewers - run inside that one container on
one shared workspace (in-process in endpoint mode, each as a `claude` process in
claude_code mode). The main solver writes sequentially, and review panels and
mob seats are read-only fan-outs.

The container's output is the serve-side idle watchdog's proof of life. While
a model turn streams text or reasoning, the run emits a `model_progress` event
at most every 30 seconds, so a long reasoning turn is not reaped as idle. On
the harness, a turn that streams only tool-call arguments emits none: it
reports just text and reasoning fragments. Under Claude Code, tool-input
fragments count too. The event carries no model text - streamed
fragments are unredacted - and the log bridge keeps it off the live stream;
the durable run log records it. On the harness the review panel's fan-out takes
no progress callback, so the specialists get the same marker through their
model client; under Claude Code the fan-out takes it as a callback.

## Review

Three specialists - Correctness, Design & Maintainability, Security &
Performance - run in parallel, read-only, behind a spec/test gate that
short-circuits to the fix loop before spending reviewer tokens; the
orchestrator synthesizes the report. Their seats are filled from the reviewer
row, the same way on every round and on the authoritative pass, preferring
models that did not write the run's code (see
[model-selection.md](model-selection.md#review-panels)).
A POC card without mob review runs one generic reviewer instead - see [POC
projects](#poc-projects).

The mob discussion briefing always diffs the full branch against the base
branch; the solo panel does too on round 1 and the authoritative pass, but on
later cheap rounds it narrows to the delta since the last review round's
snapshot, re-widening to the full branch whenever a fix round lands no
commit (an unchanged HEAD would otherwise leave the next round diffing
nothing). Either way, alongside that diff sits a second, separately labeled
block showing what the previous round's fix actually changed
(`fixDeltaBlock`, capped at 32 KiB) - context, not a narrower review scope.
It lets a reviewer tell fix-introduced code from the rest of the delivered
work; the block is empty on round 1, before any fix has committed. A finding
about fix-introduced code needs concrete evidence - a demonstrated
correctness bug, a real vulnerability, a broken or vacuous test, or a missed
acceptance criterion - to earn an Important or Critical severity; without
that evidence it is Minor at most. This evidence bar, and the convergence
rule described below, are worded identically in the solo synthesis prompt
and the mob moderator prompt, so the two review paths cannot drift.

Every finding also states the basis it blocks on, from a closed seven-word
vocabulary (`normalizeBasis` drops anything else to empty):

- `criterion` - the change fails a stated acceptance criterion; the issue quotes the criterion.
- `defect` - a demonstrated correctness bug in delivered code; the issue gives the input or state and the wrong outcome.
- `test` - a broken or vacuous test.
- `vulnerability` - exploitable by a party the project's documented trust model does not trust; the issue names that party and the path. Input from a caller the trust model already lets write the same data is `hardening`, not `vulnerability`.
- `unscoped` - the diff added a feature or behaviour the task did not ask for; the fix is to remove it.
- `hardening` - validation, limits, headers, defensive checks, or stricter tests the task did not ask for. Unrequested hardening is always `hardening`, never `unscoped`, whether the diff added it or a reviewer asks for it.
- `polish` - style, naming, or comment/doc wording that does not change meaning.

`criterion`, `defect`, `test`, `vulnerability`, and `unscoped` block;
`hardening` and `polish` are advisory and never block. The solo synthesis
prompts and the mob moderator prompt share one decision-rule constant
(`verdictDecisionRule`) carrying the blocking rule, the vocabulary and its
evidence requirements, worded without naming either review path, so the paths
cannot drift, and each specialist states the basis of every concern.
`formatFixes` renders a populated basis after the severity as
`[important, criterion]`; an empty basis renders the severity alone.

The loop runs to the `review_attempts` cap - default 3, set per deployment via
`review_attempts_cap` in `serve.yaml` or `CMX_REVIEW_ATTEMPTS_CAP`. Valid
range 1-6; 6 is the ceiling because the loop leaves the server's
`review_attempts` counter at cap+1 and CM caps it at 7. Independent of the
cap, the loop also parks when less than 20 minutes of container time remain
before a round would start, since a verify run, a panel, and a fix round need
that much to finish without being killed mid-work; a re-trigger resumes at the
same round.

Round numbering follows the card's `review_attempts` counter, so an
interrupted review resumes at its round. Only a finished loop restarts at
round 1 once the counter is at or past the cap: a loop that parks at the
attempts cap or at the server's cap records a `## Review Parked` section on the
card, which the next run to enter review clears, and a fresh run of a reopened
card counts as finished too. CM launches every run from `todo`, so the card's
state cannot tell the two apart. The restart is local to the run - the
server's counter keeps counting - and nothing records it: when a restarted run
stops before its loop ends, by a crash or by any park other than at a cap, the
next run finds the counter at or past the cap and no `## Review Parked` section, and
numbers on from it - on an autonomous card, straight into the authoritative
pass.

A verify-red round - the gate fails before any specialist runs - produces no
verdict, so charging it against the attempts cap would spend review budget on
a build failure rather than a critique. Each verify-red round instead extends
the cliff that triggers the authoritative pass by one round, up to
`maxVerifyRedCredit` (3): the cliff sits at `attemptsCap + verifyRedCredit`
rounds, not the bare cap. The server-side `review_attempts` counter still
increments on every round, verify-red rounds included - it is the
resume-stable round numbering and the lifetime ceiling, and both keep
counting regardless of what a round produced.

The credit is itself clamped to `min(maxVerifyRedCredit,
config.MaxReviewAttemptsCap - attemptsCap)` before the loop starts, so it can
never push the authoritative pass's final increments past CM's server-side
ceiling of 7: at the default cap of 3 the clamp is a no-op (`min(3, 6-3) ==
3`), and at the maximum cap of 6 it computes to zero, reproducing the
uncredited cliff exactly.

Synthesis - the model call that reads the specialist findings and emits the
verdict - runs under its own turn cap (`synthesisMaxTurns`, 12, min'd with
the configured base) rather than inheriting the flat per-phase budget, with a
wrap-up nudge at 3 turns remaining (`synthesisWrapUpTurns`) that injects an
emit-now instruction instead of letting the model keep investigating into
the cap. An attempt that still hits the cap is retried once with an explicit
emit-now repair block; a second cap, or a retry that lands but returns
unparseable output, both park the round - the specialist findings that round
already paid for are recorded on the card body under the round's own
`## Review Findings` heading (so a resumed run replaces rather than
duplicates them) before the park. Only a parse failure with no cap anywhere
in the call is fatal to the run.

A specialist or synthesis model that proves harness-incapable is blacklisted
and excluded for the rest of the run, as a coder's is. The specialist's
section stays flagged as truncated for that round; synthesis reruns the
attempt once on the orchestrator model resolved past it (the next usable
orchestrator-row entry, else the channel default), and fails the run when that
resolution lands on the same model.

Cross-round context is bounded, not unbounded. A non-authoritative round
carries forward only the most recently synthesized panel verdict
(`lastPanelFindings`); when no panel verdict has synthesized yet in this run
- round 1, or a run made up so far entirely of verify-red rounds - it falls
back to the most recent round's raw output (`lastFindings`) instead. The
authoritative pass, and the value a resumed run seeds at start (`newRun`
reading the card body before any round runs), both use the
`reviewHistoryWindow` (3) most recently recorded `## Review Findings`
sections concatenated (`recentReviewFindingsHistory`; on a fresh run the
authoritative pass windows only the rounds this run recorded) instead of the
full history - rounds older than the window are redundant, since each recorded
verdict already carries every surviving finding forward, and an unbounded
history is what pushes synthesis past its own turn budget over a
long-running review.

A fix round's own account travels with its findings. The fixup commit carries
no message (integrate's autosquash would drop it anyway), so the fix coder's
`finish` message - which the fix prompt asks to name every finding it did not
fix, and why - is redacted with the run's redactor, then escaped: a backslash
goes in front of every line whose first non-whitespace characters are `#`,
three backticks or three tildes (whitespace as `strings.TrimSpace` counts it,
the same rule the section readers use). The response therefore can neither
start nor end a card section for those readers, nor leave a code fence open for
a fence-aware reader such as ContextMatrix's, on the card or in a prompt. The
escaped text is then bounded to 4 KiB (`fixResponseMaxBytes`) as stored, ending
in a truncation marker when cut, and appended to the round's recorded section
as a `### Fix response` subsection, since a `## ` heading would end the section
for every reader. The next round's specialists and synthesis, and the mob
briefing the moderator reads, receive it as a labelled block beside the prior
findings it answered, so a pushed-back or deferred finding is judged on the
fixer's stated reason rather than re-raised blind. The response to the last
panel verdict stays beside that verdict across verify-red rounds, the same way
`lastPanelFindings` does. The authoritative pass and a resumed run read the
recorded history instead, where each response already sits inside its own
round's section, so no separate block repeats it. An empty message records
nothing and adds no block. The review loop, the HITL rounds and the
authoritative pass record a response; the post-approval cleanup pass, the
`pr_gates` fix rounds and the pre-commit verify fix drop it, since no review
round reads what they answer.

The synthesis verdict is severity-gated. First `capAdvisorySeverity` rewrites
any finding whose basis is `hardening` or `polish` and whose severity is
`critical` or `important` to `minor`, logging the demotion per finding (file,
basis, original severity) on the card, because an advisory finding can never
block a verdict. The cap fails open deliberately: an empty basis is never
capped - a model that omits the field must not have its finding waved through -
and every demotion is logged. An approved
verdict cannot carry a critical- or important-severity finding: when one
parses out, `demoteContradictoryApproval` forces `Approved = false` (logged
on the card as an override) so the round routes through the not-approved fix
+ re-review loop instead of the unreviewed post-approval cleanup pass.
Approval carrying only `minor` (cleanup fix pass) or `nit` (report-only)
findings keeps the normal behavior (a POC review reports both and fixes
neither - see [POC projects](#poc-projects)). Its mirror, `promoteConsistentRevise`,
runs the other direction: a revise verdict whose every fix is minor or nit is
forced to `Approved = true`, since minors and nits never block by the
verdict's own rules and looping the review on findings it already calls
non-blocking would never converge; a revise with no fixes at all, or with an
unlabelled severity, is left alone rather than promoted. All three gates run
at `settleVerdict`, the single choke point the solo synthesis path and the
mob moderator path both return through, so neither can drift from the other.

The verdict also carries `prior_findings_resolved`, the synthesizer's own
report of whether every finding under PRIOR FINDINGS is resolved or
withdrawn - false on round 1 and whenever any prior remains open. It never
changes the verdict; it makes a non-converging review legible. A revise
verdict that reports every prior finding resolved logs a convergence line on
the card naming the round; when the authoritative pass parks after such a
round, its park note says the outstanding items are new observations rather
than unaddressed carryover. The signal resets to false before every round's
verify gate runs, so a round that short-circuits on verify-red - producing no
verdict - can never leave a stale true in place from an earlier round.

An approved verdict is durable across parks. On approval - from the cheap
loop or the gated authoritative pass - the orchestrator records a
`## Review Approval` section on the card body before any post-approval cleanup
pass runs. The section binds the verdict to the commit it approved: the branch
HEAD SHA at the moment of approval, the approval summary, and the surviving
fixes. Recording is best-effort and skips when HEAD is unreadable or empty -
the Review Approval section is a fail-open, SHA-bound adoption gate on resume,
distinct from the card body's human-facing record role: a missing or
unparseable section is treated as "no record" and the normal review loop runs,
so the card body is the adoption gate's source of truth for control flow on
resume.

A resume entering the autonomous review path consults the record first. It
adopts the approval only when the current branch HEAD equals the recorded SHA
and the resolved verify gate still passes - a red or erroring verify refuses
adoption, so an approval never bypasses a red gate. Adoption skips the
specialist panel and synthesis, runs the recorded surviving fixes as the usual
non-escalating cleanup pass, which runs the card's fix position and never moves
it (skipped when the list is empty or nit-only, or on a POC review, and gated
by the same verify-or-discard of the fixup as a live approval), logs
`adopted recorded approval` on the card, then clears the record
before the FSM proceeds to the next phase. Any mismatch - no record, a different
HEAD, a red verify, a POC review's approval on a run that reviews at the full
bar - falls through to the normal review loop unchanged, and only approvals are
persisted: a rejected verdict never produces a record.

In a mob review discussion, the correctness seat's lens is a briefing that
judges the change - and the plan decisions behind it - against the card's
stated requirements, challenging choices the plan made rather than treating
the plan as the spec.

## POC projects

ContextMatrix flags a project with `poc` on its project config and sets `poc`
on every trigger payload it launches for that project
(`protocol.TriggerPayload.POC`, contextmatrix-protocol v0.33.0); the agent
never reads the project config itself. `serve` relays the flag as
`CM_POC=true`, which the worker reads into `RunSpec.POC` and `Config.POC`. It
is read once, at container start: a run in flight finishes with the setting
it started with, and the next run of any card picks up a change.

A card in a project flagged as a proof of concept runs with `Config.POC` set.
The flag lowers the review and test bar and nothing else: models and tiers,
the budget, turn limits, the review attempts cap, the verify gates, the
document phase, mob checkpoints and `pr_gates` run as on any card.
A POC card still has to work: the verify gate still gates every round.

A POC card without mob review (`pocReview`: `Config.POC` set and
`Mob.reviews()` false) runs one generic reviewer per review round instead of
the three specialists, and so does the authoritative pass at the cliff
(`panelLenses`). The seat is filled like a specialist seat, from the reviewer
row on every round and on the authoritative pass alike, and on the pinned
model when the card pins a reviewer. Its bar is whether the change
does what the card asks and works. A real bug, an exploitable vulnerability
(a committed secret included), a broken or vacuous test, a missed acceptance
criterion and unscoped work block. Missing edge-case tests, coverage,
maintainability and design taste, and security hardening never block. The
reviewer and synthesis prompts file those under the advisory `hardening` and
`polish` bases, so `capAdvisorySeverity` caps them as on any card; the
verdict code has no POC branch. The synthesis call still runs, on a
single-reviewer prompt (`genericSynthesisPrompt`) that shares the verdict
rules and JSON contract with the specialist one. That keeps the parse repair,
the turn-cap park, and an independent severity judgement over the one
reviewer's labels.

A POC card with mob review reviews exactly as a production card: the mob
discussion, the three-specialist authoritative pass and solo fallback, the
cleanup pass and unfiltered fix requests. The card's explicit mob setting
wins over the project flag.

On a POC review a revise verdict reaches the fix round with its blockers
only: critical, important and unlabelled findings (`withholdNonBlockingFixes`,
right after `settleVerdict`). The minor and nit findings it withholds go to
one card-log line instead, so neither the fixer, the next round's prior
findings nor a park note carries them. An approval's surviving findings
reach the PR body as open and are never fixed: the post-approval cleanup
pass does not run, live or on an adopted approval.

A POC review's approval record carries `"poc": true`. A run that enters
review at the full bar never adopts it: after the flag is switched off, a
card that reaches review again is re-reviewed rather than adopting the POC
verdict. A card already past review resumes where it stopped.

Every POC card, mob review or not, narrows what tests are asked for
(`pocTestScope`): the planner, the plan moderator and the subtask coder are
told to test the main behaviour the card names and add no edge-case,
error-path or coverage tests an acceptance criterion does not require,
overriding any task skill's push for more. Fix rounds address their findings
as written.

## Context bounds

Subagent isolation, `--max-turns` caps, and window-aware selection bound
context growth. By default there is no compactor: a reply that reaches the
hard stop (85% of the window; with compaction on, the effective compaction
threshold when that is higher) mid-run emits a `context_limit` event and
returns incomplete - the orchestrator treats it as a failed subtask, never a
silent truncation. With compaction on, that holds only when compaction cannot
shrink the history: a reply whose history it shrinks skips the stop, and the
run carries on. A final reply (text with no tool calls) ends the run at any
size, unless it reached the hard stop and the provider cut it at the token
limit (`finish_reason` `length`): a phase run then returns incomplete the same
way, though no `context_limit` event is emitted. A reply cut below the stop hit
the output cap, not the window: a phase that expects JSON treats it as any
unparseable reply (the planner and the review synthesis take their repair
turn), and any other phase proceeds. Review specialists, mob seats and the mob
moderator keep a cut reply as their output. An opt-in in-window compactor
exists behind `CMX_COMPACTION_ENABLED` (default off;
`CMX_COMPACTION_THRESHOLD` 0.85, `CMX_COMPACTION_KEEP_RECENT_TURNS` 6).

Reasoning replay (`replay_reasoning`, on by default; `false` turns it off;
`CMX_REPLAY_REASONING`)
sends each reply's reasoning back with every later request of its harness run,
so a model continues from its own thinking. Each run decides once, from its
model: replay applies unless the model's window in the run's model list
(`selection.models`) is under 400,000 tokens (an unlisted model, or one listed
without a window, counts as under). The context stop reads the
provider's prompt tokens, which include the
replayed reasoning, so the floor keeps a small-window model parking where it
parks without replay. A review panel decides per specialist. Reasoning never
crosses runs: phases start without history and crash resume restores no
conversation. A mob seat's history carries reasoning into its next round only
on the model that wrote it, and over the 384 KiB seat budget its reasoning is
dropped oldest-first before any tool output. The harness pins a replaying run's
later requests to the provider that served its reasoning, and retries a
rejected request once without it (a `replay_dropped` state change). With replay
on, each model the floor excludes, or whose window is unknown, is reported once
per run as a `replay_excluded` state change naming the model and the reason.

## Per-card budget

On an endpoint, one cumulative USD ceiling (`CMX_MAX_CARD_COST`, default 5.0)
spans the orchestrator and every subagent. A breach parks the card - WIP pushed, card
released, failed callback - it does not kill mid-turn. The ledger's floor is
CM's server-priced card totals, synced from every `report_usage` response, so
the ceiling holds when the gateway reports no per-call cost but CM knows the
model's price. Usage priced neither way adds nothing, and the ceiling cannot
bind on it. Subtask runs report against the subtask cards, and CM does not
roll that spend into the parent's total, so a resumed run also floors the
ledger on the parent's and every subtask's reported total, finished subtasks
included, before the first phase runs. Claude Code mode enforces no ceiling
(see [Budget](#budget)).

## How a run ends

Every park and failure names a stop cause, one of the values in
`contextmatrix-protocol` `stopcause.go`. `mapFSMResult` sets it on
`worker.Result.Cause`, and so does every setup failure before the FSM starts
(cause `error`). The `work` command writes it as the last stdout line, a
`run_outcome` event, after `worker.Run` returns and every subprocess has ended;
a run that fails before its event emitter exists (while reading its
environment or secrets file) writes no line, and `serve` then reports no cause. The three
model-selection review parks (no reviewer model, no fix model, no fix model
other than the ones that already failed) report `no_model`, not `review_parked`.
The cause never changes the exit code or `worker_status`.

`serve` keeps each run's last `run_outcome` line from its masked stdout and puts
the cause on the terminal status, with the run id (every status carries it). The
host's own values win over the worker's: `killed`, `timeout` and
`infrastructure` (also an admission failure) replace whatever the worker wrote.
`shutdown` replaces only a reported `ended` or a sweep kill; a run that reports
another cause (for example `done`) during shutdown keeps it.
A worker line naming a host value, or a value `serve` does not know, gives no
cause.

## Claude Code subscription mode

The mode is on when the trigger's endpoint type is `claude_code`. Every phase
run, mob seat, backstop, moderator and review specialist then goes through
vendorkit's `claudecode.Run`: one `claude -p` process each. The worker checks
for a runnable `claude` before it clones or claims the card, and a missing
binary or token fails the run there. So does a capable default (the trigger's
`default_model`, else `CMX_DEFAULT_MODEL`, else the compiled-in
`deepseek/deepseek-v4-flash`) that has no Claude Code id, since every
fallback run would fail on it. The worker logs the found `claude` version at
start and warns when it is not the tested 2.1.322. All runs share the worker
user's HOME, so Bash commands see the same git, gh and toolchain config as on
the harness.
`CMX_BASH_TIMEOUT_MAX_SECONDS` becomes Claude Code's Bash ceiling
(`BASH_MAX_TIMEOUT_MS`), and below 2 minutes also its default timeout.
Claude Code's `--effort` is carried per run. A run takes the effort its seat
sets, else the endpoint's `effort` (CM's `claude_code.effort`, staged as
`LLM_EFFORT`); a seat's level that Claude Code does not accept falls back to
the endpoint's with a warning. A role's row `effort` applies to the seats that
read its row, whichever model runs there (a row entry, the role's pin or the
channel default): the orchestrator seats and the run kinds (see
[run-kinds.md](run-kinds.md)) take the orchestrator row's, every coder-role
run (the subtask coder, the pre-commit verify fix and the card's fix rounds)
the coder row's, and every review panel seat, mob discussion seat (its
backstop call too) and verify proposal the reviewer row's.
`CMX_REASONING_EFFORT` does not apply, and no effort leaves Claude Code at its
default.
The phase registry splits into Claude Code built-ins (Read, Write, Edit, Bash)
and Go tools served over a loopback bridge (grep, glob, git, finish, verify,
record_finding, skill); `finish` stays terminal. `MaxTurns` becomes
`--max-turns`, and streamed fragments feed the `model_progress` liveness
marker. Repo grounding reaches the model inside the phase prompts, while
Claude Code's own CLAUDE.md loading, the repo's settings hooks and its
`.mcp.json` servers are off (vendorkit passes `--setting-sources user
--strict-mcp-config`).

Lost in this mode:

- the wrap-up and batch nudges and the grace turn
- the 0.85 context stop and opt-in compaction (Claude Code compacts itself)
- incapable-model detection
- reasoning replay
- redaction of the built-in tools' output before the model sees it (events and
  transcripts are still redacted; bridged Go tools are redacted as on the
  harness)
- keeping the credential out of the worker (see [secrets](secrets.md))
- the tool-output byte cap for the built-ins (Claude Code's own limits apply;
  bridged Go tools are capped as on the harness: `tool_output_max_bytes`, 16 KiB
  for mob seats)
- the workspace jail and read-only roots for the built-ins (the container is
  the boundary; bridged tools keep their jail)

### Budget

Claude Code mode enforces no card budget, since the subscription is not billed
per token. `CMX_MAX_CARD_COST` sets no ceiling: no run gets a
`--max-budget-usd` cap, and mob discussions and the review specialists draw on
no budget share. The usage limit (below), each phase's turn cap and the
container timeout bound a run instead.

### Mob sessions

A mob seat keeps its conversation across rounds by resuming its own Claude Code
session: the first run of a seat starts one, later runs resume it. A failed
first run leaves nothing to resume, so the next round starts fresh. The
seat's final-answer backstop never resumes that session: it is a fresh,
toolless one-shot call given the seat's transcript from every round as a text
primer. The moderator is a one-shot call.

### Card pins

The card's `model_orchestrator`, `model_coder` and `model_reviewer` pins map an
`anthropic/claude-*` slug, a `claude-*` id or an alias (`opus`, `sonnet`,
`haiku`, `fable`) to its Claude Code id and use it, with no membership check.
Any other pin is ignored for the run, with one card note at run start, and the
seat falls back as it does without a pin.

### Usage reports

Usage is reported with `cost_basis: subscription`, the last-seen limit windows
(`subscription_usage`) and, as `actual_cost_usd`, Claude Code's own
API-equivalent figure for each `claude` process (omitted when it is 0). The
figure is not billed money. CM's card total includes it, and no card ceiling
applies to it (see [Budget](#budget)).

### Usage limit

Once any run reports the subscription's usage limit, every later model run of
the card run is refused without starting, no further subtask is claimed, no
further phase is entered, and the run ends parked on the limit. The verify
proposal, the bug diagnosis and the PR body return a refusal as that park
instead of degrading past it as their own failure. The worker pushes the WIP
and reports the park with the limit window (`window`) and the reset time
(`resets_at`); each is omitted when unknown.
The card stays in its lane, keeps its persisted phase, and resumes by a human
trigger after the reset.

## Verify resolution

The verify-resolution ladder (declared command, then repo-convention
detection, then a model proposal, then skip -
`internal/orchestrator/verify.go`) gives every tier a chance before giving up.

Resolution runs at plan-phase entry, before any planning model call, so a
toolchain or budget park lands before planning spends. Execute entry and the
gates reuse a resolved command and re-resolve a cached skip; the proposal
fires at most once per run. A run resumed past plan never enters the plan
phase and resolves where it first reaches execute entry or a gate.

Detection reads the workspace root. When the root resolves no test wrapper
(make/just/task) and declares no marker at all, a one-level nested scan takes
over (`internal/orchestrator/verify_nested.go`) and emits workspace-rooted
scoped commands for first-level modules (`mvn -q -f backend/pom.xml test`,
`npm --prefix frontend test`, `go test -C svc ./...`), composing up to four of
them with `&&`.

If nothing resolves and a declared command failed its probe, or a detected
toolchain marker never resolved to a runnable command at any tier, resolution
returns `ToolchainMissingError` instead of the silent skip. The marker names
where it was found: `maven project` at the root (matching a `pom.xml` or an
`mvnw`-only workspace), `maven project (in backend/)` one level down (where
the nested row needs the pom itself - the emitted command references it), or
`nested modules` when more than four marker-bearing subdirectories make a
composed command a guess rather than a convention.

The silent skip survives when neither walk implicates a toolchain: no root
marker, and nothing the nested table recognizes. That table is deliberately
narrower than the root's - it carries no pytest row, and it skips
dependency/output directories - so a nested Python module falls through to
the model proposal rather than to a park. A pure docs repo still resolves to
skip, unverified.

`execute()` logs the tier, the command or marker, and the probe failure, then
stops the run like the other park sentinels (Budget/Context/MaxTurns). Unlike
those, `mapFSMResult` also transitions the card to the board's `blocked` state
before releasing the claim, so the park is visible on the board, not just in
the log; a project whose `.board.yaml` lacks `in_progress -> blocked` degrades
to the same WIP-push-and-release park as the others. Either way the card log
gets one line saying where the park left the card: parked as blocked, or, when
the move failed, the state the card stayed in. A review round can park this way
after the card entered review, which the default board refuses to move straight
to `blocked`, so a card in review goes by way of `in_progress`; when the board
refuses `blocked` from there too, the card returns to `review`. This is an
environmental park, not a model failure - no blacklist reporting.

Every code-resolved outcome - a command, the unverified skip, or the park - is
also upserted as a `## Verify Command` section on the card body, so the card
and the activity log carry the same truth.

The check run kind ([run-kinds.md](run-kinds.md)) reuses this ladder's detection: it lists every runnable detection row rather than the first, applies the same accept rule to a changed command, and trial-runs one command once with the gate's run protections (cancel handling, one exhaustion retry, redaction, the container-runtime park). The gate's own behaviour is unchanged.

## HITL gates and promote

HITL cards run the same FSM as autonomous, mode-gated on `Config.Interactive`:
a brainstorming dialogue for creative cards plus plan-approval and
review-decision gates that wait on the inbox. A card whose body already
carries a non-empty `## Design` or `## Solution` section (a recorded design or
a decided approach) skips the brainstorm and goes straight to planning.
Autonomous is the same FSM with the gates auto-passed and brainstorming
skipped. A `promote` frame closes the inbox, so every later gate passes through
and the run finishes autonomously at the persisted phase. Awaiting-human is
live, not stalled - the idle watchdog suspends for a parked gate so a
human-blocked container is not reaped.

## Task skills

Coder, fix-coder, the review panel, and the document phase can engage
ContextMatrix task-skills (`go-development`, `code-review`, ...) via the
model-driven `skill` tool (in the external harness module, constructed as
`tools.NewSkillTool`): it lists the available skills by description and loads
a chosen `SKILL.md` on demand, filtered to the per-card `task_skills` subset.

Delivery is config-free on the agent: `serve` fetches a
`{git_remote_url, ref}` pointer from CM (`GET /api/agent/task-skills-source`),
shallow-clones it once via the backendkit `taskskills.Resolver`, and
read-only-mounts it at `/run/cm-skills`. Engagement is reported over MCP
(`cmclient.RecordSkillEngaged` → `add_log action=skill_engaged`). Distinct
from `workflow-skills` and the MCP `get_skill` tool.

## Plan-time deliverable split and unreachable criteria

The planner's JSON contract adds two optional arrays alongside `card_tier` and
`subtasks`: `followup_cards` and `unreachable_criteria`, and an optional
`design_choice` string. All three are omitted from the response when empty; the
arrays are validated in `parsePlan` (non-empty
title/description, `depends_on` referencing only earlier entries in their own
array) without a size check - the cap is enforced where the plan is consumed,
not there.

### Split trigger

The split trigger is independent deliverables ONLY - the planner recognizes
the card is really MULTIPLE INDEPENDENT deliverables, not slices of one. There
is no subtask-count trigger: a card that decomposes into many subtasks for a
single deliverable stays one plan. When the trigger fires, the planner plans
only the first deliverable as subtasks and emits each extra deliverable as a
`followup_cards` entry: a title plus a SELF-CONTAINED description, since its
future executor runs later in a fresh container holding only the repo, without
this card or this plan. A split never moves the outcome the card exists for
into a follow-up card.

### Design choice

When the card offers alternatives or its fix needs a design choice the card
does not settle, the planner picks one option and plans it. `design_choice` names
the chosen option and each rejected one, each with one line of why. It is
recorded as the opening `### Design choice` block of `## Plan` (also shown at
the HITL plan gate). The integrate phase reads it back from the card body and
appends it to the PR body by code as `## Design choice`, so a resume keeps it.

The planner never stops for a design choice: the PR review is the decision
point. When every option breaks something the card or the project explicitly
forbids, it plans the least-breaking one and names the conflict in
`design_choice`. Review holds to the same point: the specialists, the mob
review seats and every synthesizer judge whether the chosen option is built
well, and never treat a design choice made without a maintainer as a finding
(`designChoiceReviewRule`, `designChoiceVerdictRule`).

### Follow-up creation

`createFollowups` creates one TOP-LEVEL card per entry (`CreateTopLevelCard`,
never a subtask), copies the original card's `autonomous` flag onto it
(`SetAutonomous`, re-asserted unconditionally on every resume so a crash
mid-loop still converges), and wires `depends_on`: `depends_on_original`
chains to the card being planned, `depends_on` indices chain to earlier
followup entries, both resolved to real card IDs.

It is resume-safe: a followup whose title already appears (trimmed,
case-insensitive) in a `## Split` section written by an earlier interrupted
run is not recreated - its recorded card ID is reused for the wiring. The
`## Split` section is upserted after each followup resolves (created or
reused), so a mid-loop failure still leaves every card created so far on
record instead of orphaned.

More than `maxFollowupCards` (4) proposed followups parks the run instead of
mutating the board at scale: `SplitOverflowError` joins the other park
sentinels (Budget/Context/MaxTurns/Toolchain/NoModel/VerifyParked/
EmptySubtask) that stop execute rather than advance to the next phase, logging
the count, the cap, and the proposed titles so a human can re-cut the card
without re-running the planner. This is an overflow guard on the split path,
not a trigger of its own - a card with many subtasks and no independent
deliverable never reaches it.

### Unreachable criteria

`unreachable_criteria` names acceptance criteria the planner judged
unreachable from inside the container - reading an input that does not exist
in the repo, or writing outside it. A criterion whose artifact does not exist
yet but is created inside the repo by the work itself is NOT unreachable.

`recordUnreachable` writes a `## Unreachable Criteria` section on the card
body naming every claim - the section, reaching prompts via the refreshed
description, is what review actually keys its exemption on - plus an
`UNREACHABLE-AC: "<criterion>" - <reason>` add_log line per entry as the human
audit trail, capped at `maxUnreachableLogLines` (10): past the cap only the
first 9 entries get their own line and one summary line covers the rest,
though the section itself always lists every entry regardless.

The coder/fix prompts treat both this section and `## Split` as out of scope
to implement; `verifyFixPrompt` carries neither note - it shows the coder only
the parent card's title, never its description, so a note pointing at sections
it cannot show would be untethered.

Each review specialist verifies every `## Unreachable Criteria` claim against
the repo as part of its normal pass and reports VERIFIED or REFUTED with one
line of evidence (`unreachableVerifyInstruction`, shared by the solo
specialist prompt and the mob `reviewBriefing` so neither review path can
drift). Synthesis - solo and the mob moderator alike, sharing
`unreachableVerdictRule` - excludes VERIFIED entries from the approve/revise
decision (they stay visible to the human but never fail the work), treats a
REFUTED entry as an ordinary unmet criterion that can still block, and
excludes `## Split` scope from the verdict as work that moved to other cards.

The HITL plan-approval gate (`formatPlannedPlan`) renders unreachable
criteria - alongside any follow-up cards - before a human approves the plan,
so approval never hides which criteria review will later exempt.

### Downstream visibility

Both sections land on `o.body` before `createSubtasks` re-derives
`o.taskDescription` at its end (`stripAgentSections(stripMeta(o.body))`, after
`## Plan` and the sizing marker are recorded). `## Split` and
`## Unreachable Criteria` are deliberately absent from `stripAgentSections`'s
stripped headings, so they reach every downstream phase in the SAME run
(execute's coder prompts, the review specialists, both synthesizers), not just
a later resumed one.

## Repo grounding

At run start (`newRun`) the orchestrator discovers the repo's instruction
files (`discoverGrounding`), formats a `REPO GROUNDING` block once
(`groundingBlock`), and caches it on `run.grounding`. The
model-driven phases - plan, diagnose, brainstorm, coder, fix, specialist,
synthesis, document, the checkpoint discussions, Copilot triage and
verify-propose - inject the cached block; there is no per-phase re-scan. The
integrate PR-body call does not.

Two tiers, so a committed third-party tree can never masquerade as the repo's
own rules:

- **Root doc - injected in full.** The workspace root's `AGENTS.md`
  (preferred) or `CLAUDE.md` (fallback) is read and embedded verbatim, capped
  at `groundingByteCap` (64 KB, excess replaced with a truncation marker),
  with symlinks resolved and confined to the workspace - an out-of-tree or
  non-regular target is dropped, so a poisoned repo cannot smuggle secrets
  into the prompt.
- **Nested docs - enumerated, never injected.** Nested `AGENTS.md`/`CLAUDE.md`
  files are listed as PATHS only, for the model to read on demand; their
  content is never embedded, so a vendored `vendor/.../CLAUDE.md` cannot pose
  as the repo's own instructions. In a git workspace the listing comes from
  one `git ls-files` (tracked files only, so gitignored and untracked trees
  are structurally excluded); a non-git workspace falls back to a filesystem
  walk that skips dot-directories. Both apply the same post-filters:
  `AGENTS.md` preferred per directory, depth ≤ `groundingMaxDepth` (4), total
  ≤ `groundingMaxDocs` (24, `slog.Warn` on overflow), sorted shallow → deep.

Best-effort: a missing, empty, or non-directory workspace yields an empty
block and phases run without it - grounding never fails a run.
