# Plan workflow design (`pkg/plan`)

`/plan` splits one conversation into two models and four phases: a **planner**
drafts, the **user approves**, an **implementor** builds against that plan
alone, and the planner **reviews** the result. It exists because deciding what
to build and doing it need different context, and sharing one ever-growing
message list serves neither.

The reference implementation spends most of its length compensating for a host
with no notion of phases: synthetic messages tagged with a magic string and
re-parsed out of the list, a hand-written context projector re-derived on every
request, and compaction intercepted so the cut point stays inside a phase.
**ajent needs none of that**, and that is the whole point of this design.

## Phases are branches, not projections

The transcript is already a tree. `session.Branch(entries, head)` walks
`ParentID` to the root and is the only read path.
`session.State(branch, resolve)` rebuilds `agent.State` from it. So a phase
switch is a **head switch**:

```
root ─ prior chat ─ /plan ─ planning turns ─ dev_implement ─ P
                                                             └─ review r1 ─ review r2   ← HEAD ends here
(new root) ─ impl r1 kickoff ─ implementation turns
(new root) ─ impl r2 kickoff ─ implementation turns
```

- **Planning** continues on the current branch, so it inherits every message
  that came before `/plan` by construction. `/plan` can be run at any point in a
  conversation.
- **Implementing** appends with `ParentID == ""`, a **new root**. `Branch` stops
  there, so the rebuilt state is that round's kickoff and its own work. Nothing
  else exists to leak.
- **Reviewing** forks from `P`, the hand-off tip, on round 1 and continues
  linearly from the previous review tip afterwards. The reviewer sees the goal,
  the planning conversation and its own earlier findings, never implementation
  chatter.
- **Completion** leaves HEAD at the review tip.

Because these are real branches, the token ledger, the context bar, `/compact`,
`/usage` and the rewind picker all measure what the model actually gets. A
projection transform would leave every one of them reporting the wrong list.
`agent.Transform` stays unused by this feature.

## Invariants

1. **A phase switch never mutates a prior branch.** Nothing is deleted, and every
   phase is reachable from the rewind picker afterwards.
2. **Only a successful control call ends a turn.** `dev_*` tools set
   `agent.ToolResult.EndTurn` on their success path only, and a rejected call is an
   `IsError` result the model corrects inside the same turn. The loop enforces
   this too, so a tool cannot silence a model by erroring.
3. **Every exit path restores scope.** All of them reach one `stopLocked`, which
   forks back to the live branch with the saved model, restores the saved tool
   set, unregisters the control tools and writes a terminal state entry.
4. **The reviewer reviews the plan the user approved**, not the one the planner
   drafted. The approved text is the submission that started implementation.
5. **Transition ordering is fixed**: capture the tip, `Fork`, apply the tool
   scope, persist, then return the kickoff. The `model_change` entry `Fork`
   writes is therefore the first entry of a new root, which is what lets
   `session.State` resolve that branch's model on resume. A failed `Fork` ends
   the transition there, before any of the rest changes.

## The `Host` seam

`pkg/plan` imports only `pkg/agent`, `pkg/llmtext`, `pkg/strutil` and
`llm`, never `session`, `tools`, `tui` or `command`. Everything else
arrives as func fields on `Host`, supplied
by `pkg/app` (`plan.go`), the same shape `pkg/subagent` uses. A nil field
disables that capability rather than panicking, and the whole workflow is
unit-testable against a fake `Host` with no UI, transcript or registry in scope.

`Fork` is the interesting one. `pkg/app` implements it as a branch-switch that
reuses rewind's state switch **without** its screen reset + replay: the screen is
never reset, because a phase switch changes what the *model* sees, not what the
user sees. An empty head starts a new root.

## Phases and transitions

| From | Trigger | To | Action |
|---|---|---|---|
| Idle | `/plan` | Planning | save model + tool set, register `dev_*`, fork in place onto the planner |
| Planning | `dev_implement(plan)` | AwaitingPlan | record the plan tip, put the plan in the editor, **start no turn** |
| AwaitingPlan | the user submits | Implementing | the submitted text is the plan of record. New root, implementor scope |
| Implementing | the turn ends, `dev_review` or not | Reviewing | fork the review tip (else the plan tip), planner scope, git state |
| Implementing | the turn errored or hit a token/step limit | Implementing | retry, pause in place |
| Reviewing | `dev_revise(instructions)` | Implementing | record the review tip, new root seeded with plan + instructions |
| Reviewing | `dev_complete()` | Done | restore scope |
| Reviewing | stopped with no verdict | Reviewing, paused | ask the user: revise / accept / keep reviewing |
| any | `Esc`, `/plan-stop`, revision cap | Done | restore scope and report |

The user gate at **AwaitingPlan** is the point of the workflow: `dev_implement`
hands off to nobody. The plan lands in the editor to read, edit, rewrite or
abandon, and the next submitted prompt is what the implementor receives. Only a
non-injected (typed) submission clears the gate, and injected context is never
captured as approval, whether a staged `!` flush, a permission-barrier note or
a sub-agent completion steer. This mirrors the Planning phase guard. While
parked, queued and injected inputs hold rather than run on: they join the queue
until a typed submission starts the implementor's turn behind its kickoff
(injection rules: `prompt-design.md`). Without this bound a queued prompt would
start an ungated planner turn at the gate, and an approval submitted during it
would surface as ordinary steering instead of being captured. A gate approval
whose branch switch fails is the one submission that never joins the queue: the
workflow puts its text back in the editor itself and reports the input as
recovered, so the pump drops it rather than holding a second copy that the
resubmit's kickoff would deliver behind itself as a duplicate.

The captured submission is stripped to its text: staged `!shell` results never
reach a gated submit, pasted images are dropped rather than pinned ahead of a
kickoff whose root starts from nothing else, and the reads its `@` references
planned are dropped rather than landing behind it.

Workflow-authored kickoffs never expand `@` references. The plan, summary or
instruction text they carry may quote a path as `@src/foo.go`, and that is a
pointer for the receiving model to read, not a user-typed reference. Kickoff
inputs are therefore already prepared for the host's user-input seam
(`agent-loop-design.md`, steering and follow-up), which would otherwise rewrite
that text and pin reads into a fresh root.

**The implementor's report always reaches the reviewer**, so `dev_review`'s
`summary` is required. An empty
one is rejected like any other bad control call, in-turn. A round that ends
*without* calling `dev_review` at all still has to be reported, so the
implementor's closing assistant message stands in as the summary
(`Host.Messages`, read before the fork replaces the context). Without that
fallback a stopped implementor reaches review as silence, and the reviewer has
only `git status` to go on.

An implementation turn that ends in a provider error **or** in `StopMaxTokens`
(the step limit, or an output cut short) has stopped before the work was done,
so it is retried rather than reviewed. Reviewing it would judge an
implementation that never finished. Only a clean stop advances to review.
Both the revision and the retry counts are bounded by small constants. The
retry budget belongs to one implementation attempt: a typed submission
while Implementing restarts it, so pausing and resuming by hand gives fresh
attempts instead of re-pausing on the first error. Auto-retries are injected
continuations that bypass that reset and only spend the budget.

A failed `Fork` **aborts the transition** it opens (invariant 5). The notice
carries the error and the workflow pauses in its previous phase, with scope,
approval, draft and record untouched: fork first, commit only on success, so
there is nothing to roll back. The user continues by hand or with
`/plan-stop`, and the next clean boundary retries the switch. Only the two
phase entries work this way. The forks no phase is built on (`Start`'s fork in
place and the restore on exit) are only reported, and the workflow continues
on the live branch. A failed `Persist` is reported rather than fatal: the
branch already holds the model entry `Fork` wrote, and the warning says a
resume will not pick the new state up.

The stalled-reviewer dialog is the one host callback that blocks on the user, so
`Advance` releases the controller lock across it, as `Start` does for the model
picker. `Parked`, `Status` and `Stop` answer while it is open: a stop restores
scope at once, or at the dialog's return when the host reported a turn in flight
and the stop deferred its restore to that boundary. The answer is revalidated
against the workflow still reviewing, so a late pick applies to nothing.

## Per-phase scope

| Phase | Model | Tools |
|---|---|---|
| Planning | planner | `read grep find ls bash git_status git_log git_show git_diff` + `agent_*` when registered + `ask_user` + `dev_implement` |
| Implementing | implementor (the model in use at `/plan`) | the tool set saved at `/plan`, minus anything the workflow owns, + `dev_review` |
| Reviewing | planner | as planning, minus `dev_implement`, plus `dev_revise` + `dev_complete` |

The implementor gets the user's own working set plus exactly one tool to signal
completion, all present from the first message of its context. An empty captured
set falls back to the core read/write tools rather than handing it `dev_review`
alone.

The reviewer has **no `write` or `edit`**, which is structural rather than
instructed. It does keep `bash`, so "read-only" is a property of the tool set,
not a guarantee: a shell command that writes is possible and is gated by the
permission barrier exactly as it is anywhere else. The review kickoff also tells
it not to edit.

The control tools are registered lazily on `/plan` under source `"plan"` as one
`/tools` group and unregistered on every exit, so they never exist outside a
workflow. They and `ask_user` are marked read-only, so the permission barrier
runs them free without being widened for anything else. The barrier itself is
unchanged, and `block-all` still prompts for them, which is what `block-all`
means.

A phase scope narrows the enabled set, which `/tools` refuses to do once the
run has dispatched a prompt. That rule is a command-layer policy protecting the
user from a model-visible tool set shrinking under them. A plan scope is
explicit, user-initiated and restored on every exit path, so it calls
`Registry.SetEnabled` directly.

## Display

Phase transitions surface phase, model and round to the user (divider, keyed
notice, `plan` status segment), but they never redraw or replay the screen.
The kickoff message itself is **not** echoed live: kickoffs are injected
messages carrying the replay mark, so each one replays as its own block above
the turn it fed rather than as a typed prompt (replay and provenance rules:
`prompt-design.md`).

Prompts the user types while a workflow turn runs still steer that turn. User
steering can therefore enter the implementor's otherwise-pristine context, by
design: it is the user's agent.

## Persistence and resume

One latest-wins `custom` entry, `customType: "plan"`, written at every
transition on the branch that transition creates. `session.LatestCustom`
reverse-scans the resumed branch for it, and `session.CustomLanded` tells
whether a message follows the entry it found. `PhaseDone`/`PhaseIdle` is
terminal, so a later resume never resurrects a finished run, and a model that
no longer resolves abandons the restore with a notice. Tool sets are
runtime-only, so a resume re-applies the phase scope rather than reconstructing
it from `setting_change` entries, and that re-application happens before the
resume's free `/tools` window opens. The saved set carries a captured flag
alongside it, so a workflow started with every tool disabled restores that
empty set on every exit path, including a resume. Entries predating the flag
infer a capture from a non-empty set.

The entry also persists the awaiting draft (`draftPlan`) at the gate and the
implementation summary (`execSummary`) a reviewing resume's repair kickoff
quotes, and resume puts the draft back into the editor: a crash or exit while
parked must not silently turn the next arbitrary prompt into the plan of
record. The draft is cleared once the gate passes.

A restore validates the restored phase against the branch. Transition ordering
makes the phase's first message follow the entry that recorded it, so an entry
alone at the tail means a crash landed between persisting and delivering. The
missing kickoff is re-delivered ahead of the next prompt, and a missing goal
lets the next prompt become the goal, the re-arm recorded so a later resume
warns once. The verdict is taken before the restore persists anything, since
its own append lands a custom entry at the tail and would fire the repair on
every resume. Rewinding to a point before a delivery legitimately re-arms it
there. The check reads the transcript rather than the rebuilt context, so
compaction cannot make a delivered kickoff read as missing.

Ending a workflow leaves HEAD at the review tip while the file tail is an
implementation entry. Resume follows the live head over the tail, the same
divergence a rewind already produces (`session-design.md`, head cursors).

## Compaction

Compaction already runs over the live head's branch, which *is* the phase. There
is no minimum cut, no segment-aware entries, no summary masquerading as a phase
seed. The only addition is a per-phase focus (`Controller.Focus`) fed to
`compact.Options.Instructions` for automatic runs. An explicit
`/compact <instructions>` still wins.
