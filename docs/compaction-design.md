# Compaction design

How `pkg/compact` keeps a long session inside the model's context window: it
keeps the most recent steps verbatim and folds everything older into one
structured checkpoint recorded on a compaction entry and replayed on rebuild. It
builds on the agent loop (`pkg/agent`), the ledger (`pkg/tokens`) and the
transcript (`pkg/session`), and its summaries use the prompts in
`prompt-design.md`.

## What it is

```
the verbatim band   the newest steps, byte-exact, never reduced
the summary         everything before it, folded into a checkpoint
```

There is one path. A compaction always cuts and always summarises, and nothing else
reduces context. Free structural reduction still happens, but only to the
transcript the summariser reads. Superseded reads, repeated output and failed
results become self-describing markers so the checkpoint is built from what is
worth reading rather than from raw bytes. None of that reaches the rebuilt
context, because the cut already removed everything it touches.

Every before/after measure includes the fixed request overhead (system block +
AGENTS.md + tool schemas), supplied as `Options.Base`. A message-only measure
would under-report full usage, since the bar counts that overhead too.

The measure is also taken **after `llm.Prepare`** with the session's model and
retain policy, the same normalisation pass every wire request goes through.
Without it the measure counts thinking blocks that retention would drop from
completed turns (nor do they reach the wire on a non-`RetainAll` policy), so
every number came out high and a "successful" compaction could still leave the
estimate far above what the next request actually sends. What is measured is
what is sent.

## Where reductions live

A load-bearing invariant is
*everything the model sees is reconstructible from the transcript* (see
`session-design.md`). So a compaction cannot merely rewrite the in-memory
message list. That would vanish on resume. Instead the cut and summary are
recorded on the `compaction` entry and replayed on every context rebuild.

`pkg/session` owns the schema and the replay (it already owns assembly) while
`pkg/compact` computes the plan. No import cycle: `compact -> session -> agent`.

The reduction plan is a per-entry record of what a rebuild applies: for each
tool result to replace or elide by call id, a **stub** that either swaps the
content for a marker or elides it to a byte limit (exactly one of the two), plus
the message entry ids dropped outright, whether thinking is stripped from the
kept region, and the message count for the notice. New entries record none of
the first three, and replay still honours them for older transcripts. An elide
is recorded as a byte limit rather than an inlined replacement string, so the
JSONL stays small and assembly re-elides from the original bytes with
`tools.Elide`. The payload structs (`CompactionData`, `Reduce`, `Stub`) live in
`pkg/session`.

Only the **newest** compaction is applied. `pkg/compact` therefore recomputes
every stage over the whole branch on each run, so the newest plan is always
cumulative: each run seeds its result from the prior plan and recomputes over
the region actually in context. A summary-only prior is first resolved to an
explicit `FirstKeptEntryID`, because carrying it into a newer entry would re-cut
at the new entry's own position and drop everything between the two.
The summariser merges the newest checkpoint's summary, resolved to an explicit
id like a summary-only prior: if that checkpoint is damaged the whole
unreduced span is folded with nothing merged, and no older summary is
substituted, since it would describe a subset of that span.
Replaying those older plans is a session invariant, exercised through the one
assembly function below.

### The recorded plan is inert

Everything before the cut is replaced by the summary and everything after it is
verbatim, so no stub could apply to anything that survives. A compaction entry
therefore records an empty reduction carrying only the count of messages folded.
This makes replay trivially correct: there is no plan to re-derive, no marker
that can outlive the content it referred to, and nothing for a later rebuild to
reason about beyond the cut itself. Stale markers outliving their content is
exactly how the duplicate-stub bug happened.

## The one assembly function

One assembly function is shared by rebuild and measurement: given a branch and a
candidate compaction's data, it returns the messages that contribute to the next
request plus any warnings naming entries it could not use.

`session.State` calls it with the newest compaction, and `pkg/compact` calls it with
candidate `CompactionData` values to measure each stage. One implementation, so
a measured saving is by construction the saving the next request gets.

Two things it fixes by construction:

- **The summary is a user message.** It wraps the summary in provenance framing
  (see `prompt-design.md`) inside `<summary>` tags, and emits it as `RoleUser`.
  The adapters skip `RoleSystem` messages outright (system is a top-level
  field), so a system-role summary would never reach the model. A user message
  also makes the cut legal. The band opens on an assistant message, and
  Anthropic requires the first non-system message to be user, so the summary is
  load-bearing rather than decorative. When the folded range holds exactly one
  real prompt (injected context excluded), that prompt's text leads the message
  ahead of the header and summary, so a single-task session keeps its original
  ask verbatim. The composed head is recorded on the `compaction` entry and
  replays on every rebuild; transcripts predating it fall back to the inline
  header-plus-summary shape, so old sessions replay unchanged.
- **An empty `FirstKeptEntryID` means "reductions only, no cut"**, unless a
  `Summary` is set. That is a summary-only compaction, where the compaction
  entry's own position is the boundary and every message before it folds into
  the summary. That is how a manual compact can shrink a session with no older
  turn to keep. A non-empty id missing from the branch warns and degrades to no
  checkpoint at all, keeping every recorded message: damage must leave the
  session holding what it would hold without that entry, never less, exactly as
  an undecodable payload already does.

## The reduction pass (free)

The pass runs over the region still in context and returns replacements for the
summariser to read. Detection is wide and emission is narrow: rules look at the
whole region, including the verbatim band, but a replacement is only emitted
for a result *before* the band. Narrowing detection would blind the best rules,
since a read superseded by a later read inside the band would look like the
newest copy of that file. Narrowing emission is what keeps the band exact.

- **Failed results** become a one-line stub naming the tool and keeping the
  first line of the result, so a barrier denial reason survives there. No age
  qualifier: the band already protects recent work.
- **Superseded reads** keep the newest *successful* one and mark the rest when
  the same canonical path has more than one successful read. Only a successful
  result proves file state, so a failed or denied access counts as absent.
  Detected from the transcript, not the read tracker.
- **Superseded edits**, position-aware: only an edit whose call precedes a
  *later successful* wholesale `write` to that path is marked. An edit that
  lands after the rewrite is kept. Ordering matters, not just the presence of a
  write.
- **Repeated output** keeps the first copy and marks the rest, keyed by the
  producing call's name and canonical path as well as its text, so two
  distinct results that happen to share bytes are not collapsed.

The markers are worded to explain themselves, naming what the elided result
was, so the summariser needs no instruction about what it is looking at.
Thinking is not stubbed: it is simply left out of the transcript, which removes
any confusion about whose reasoning is being read.

## The cut and the summary

### The verbatim band

The unit is a **step**: an assistant message through to just before the next
one, carrying its tool calls and their results. Steps are stable whether a
session has fifty user prompts or one. This matters because an agentic session
routinely has one prompt and hundreds of steps, and any rule keyed to turns is
keyed to nothing there.

The band is the newest `compaction.minSteps` steps, kept whole however large,
extended backwards with older steps while it stays within
`compaction.verbatimFraction` of the compaction point in message tokens. The
floor outranks the ceiling: a band that shrank below the live work would leave
the agent re-reading what it just did, and every turn would compact again
immediately. The ceiling counts only the kept steps' own messages, not the
system block, tool schemas or the summary, because the cut is chosen before
anything that depends on it. Those messages are sized through the session's
retain policy, the same rule every other measure applies, so thinking retention
would drop never stops the band from extending.

When the entry immediately before the band is a real user prompt (typed, not
system-injected), the band extends to include it. Otherwise a mid-turn
compaction folds the question the user just asked into prose while keeping the
answer to it verbatim. The prompt rides along whatever it weighs, because it is half of
the live exchange, so the ceiling bounds the steps, not the prompt in front of
them.

Opening the band on an assistant message keeps it well formed by construction.
The one shape a provider rejects is a `tool_result` with no matching `tool_use`,
and that cannot occur at a step boundary. The opposite direction, a `tool_use`
whose results were cut away, is repaired by `repairTurns`, which fills each
unanswered call with a placeholder result. Fuzz-tested over random tool
interleavings.

Where a previous compaction exists, the band never reaches earlier than *its*
cut, and the summarised span starts there rather than at the root, so messages
that survived last time are re-summarised and merged rather than nested, and
folded-away messages never re-enter a later plan. When the band already reaches
the prior cut there is nothing new to fold and the compaction declines.

Every trigger produces the same band. A manual `/compact` is a request to reduce
*now*, not a request to keep less recent work, so it does not reduce further
than an automatic run would, and the plan is identical whether a compaction was
asked for, crossed the threshold, or followed an overflow. The only thing a
trigger decides is whether compaction runs at all.

### Summarisation

One call on the **active session model** at reasoning `off`. A model or
endpoint that cannot disable reasoning is raised to its lowest depth by the
provider (`providers-design.md`), so no endpoint knowledge lives here. The
request carries the dedicated summariser system prompt, then one user message:
the serialised span, an optional prior summary when merging, the six-section
format spec, and an optional focus line. The focus is the user's `/compact
<instructions>`, else a caller-supplied default on an automatic run. An
explicit `/compact <instructions>` always wins. The exact wording lives in
`prompt-design.md`.

- **Serialising flattens history to text**, one labelled line per message.
  This is what makes "do NOT continue the conversation" hold and sidesteps
  tool-pairing validation on the summarisation request entirely.
- **Everything flattened is untrusted text inside a trusted frame.** Every
  render escapes the three close-tag literals in `<conversation>`,
  `<previous-summary>` and replay's `<summary>`, while summaries are stored
  raw: record-time canonicalisation undoes any escapes a model copied out of an
  earlier render, so merging never double-escapes and pre-existing summaries
  need no migration. See "Framing integrity" in `prompt-design.md`.
- **`MaxTokens` is bounded** so a merged checkpoint is never amputated and,
  past a small floor, never exceeds what it replaces (the prior summary plus
  the new span). A blank
  response is a failure, not a legitimate no-op, and so is a truncated one: the
  drain rejects a `max_tokens` stop reason before any text escapes, so an
  incomplete checkpoint can never be recorded or replayed.
- **A reply missing any of the six section headers** gets one bounded retry.
  Still missing them, it records anyway with a warning riding
  `Result.Warnings`, the same surface as replay warnings.
- **A single merged call covers the span from the prior cut to the band.** One
  call degrades better on the small local models ajent supports than any
  split-turn scheme would. When even the tightest clip leaves the prompt over
  the model window, the oldest entries are dropped from the prompt and folded
  in first by a chained call, so no message is cut from context without
  reaching the summary. A span that cannot be covered even that way fails the
  run.

The summariser's own usage folds into the session ledger so `/usage` counts it.

Nothing else is needed to make compaction phase-aware. It already plans against
the live head's branch, and under the plan workflow that branch *is* the phase
(see `plan-design.md`), so the cut point cannot wander outside it. There is no
minimum cut, no segment-aware entries, and no summary that has to masquerade
as a phase seed.

## Triggers

- **Manual.** `/compact` or `/compact <instructions>`, refused while a turn
  streams (press Esc first). A session with nothing older than the band to fold,
  or one whose summary cannot shrink the context, reports that there is nothing
  to compact.
- **Automatic.** When `Used` crosses the compaction point reported by the
  ledger (`Context().Compact`, resolved through `tokens.CompactAt`): the
  `compactThreshold` a model declares in `models.json`, else
  `compaction.threshold`, as a fraction of the window or an absolute token
  count. The point is harness policy, so it never rides `llm.Model`: every
  rebase of state onto a model (`tokens.New`, `SetWindow`, `SetModel`) resolves
  the point from those thresholds, which keeps the trigger, the context bar and
  the band ceiling reading one number. The hook runs at the next **turn or step**
  boundary, never mid-stream and never between a tool call and its result. A
  turn is unbounded, so the step boundary catches large tool results before they
  ship an oversized prefix on every remaining step. It cuts only on an assistant
  message whose `tool_use`s are all answered, takes the same mid-turn paths as
  an overflow run, and needs no state resumed (assembly is pure). The hook
  decides whether the threshold is crossed, so the agent stays dumb.
  `compaction.auto: false` gates this trigger and only this one.
- **Emergency.** `llm.ErrContextOverflow` from a request compacts aggressively
  and retries the same step once, without consuming it. Nothing was appended for
  the failed call, so state and transcript stay in agreement. Without this, one
  oversized tool result bricks the session.

Recovery from overflow relies on tool-layer output limits keeping any single
result far below the window. When the bloat sits inside the verbatim band,
compaction declines by design (the newest steps are never reduced) and the turn
fails. A rewind or a model switch recovers.

Two guards keep the per-step trigger affordable:

- **A fold attempt that reduces nothing latches automatic triggers off for the
  session**, cleared by `/compact`, a successful run, a compaction-threshold
  change, a model switch or a context-tree jump: each may reduce where the last
  attempt could not. An interrupt never sets it. It is session state, not a
  write to `compaction.auto`. Only a summariser call that bought nothing or a
  hard failure latches it, and "nothing worth folding yet" alone does not.
- **A compaction that succeeds without clearing the point holds the step trigger
  until the turn boundary.**
  It cut as far as the band allows, so the next step would fold one more step
  for another summariser call, and a run that clears the point holds nothing. The
  reset is unconditional at every real turn end, including an errored turn.

A third guard serialises runs. `Running()` is advisory and reads false in the
gap between a turn's end and its threshold hook, so a `/compact` dispatched
there would race the automatic fold into a double summariser spend. An
in-flight flag refuses the second run without queueing or waiting. A manual run
reports the refusal, an automatic trigger retries at its next boundary.

A transcript the run cannot read fails the run with a warning, never a
silent no-op. Otherwise a transient I/O error masquerades as a thin session
and defeats the overflow retry's recovery. An empty read is the legitimate
"nothing to compact" decline and latches nothing.

The agent cannot import `session` or `compact` (session already imports agent),
so the trigger is a func field on `agent.Options`, matching `Provider` and
`OnMessage`: it receives a small reason enum (manual, threshold-crossed or
overflow) and reports whether a compaction ran.

The context bar and `/usage` fill against `CompactAt`, so the bar reads full
exactly when an automatic compact would fire.

## Honesty

Every compaction reports real numbers and is persisted as a `notice` entry so it
replays on resume and marks the boundary in the transcript view: the before and
after context sizes and how many messages were folded into the summary.

A compaction announces itself as progress on the front end when the summariser
call starts, not as history. Persisting it would replay a "compacting…" line
beside the result it produced.

The notice names only what changed in context. The reduction pass also replaces
superseded and repeated results, but only in the transcript the summariser
reads, so reporting it would describe work the next request never sees. Silent
compaction leaves users convinced the agent "forgot" for no reason.

## Recovery

Nothing is deleted, so undo is a rewind: rewinding onto the compaction row moves
`HEAD` to its parent and restores the full pre-compaction context
(`session.RewindTarget` maps a compaction row onto its parent). There is no
`/compact undo` command. That would duplicate the rewind path. See "Branches,
tips and rewinding" in `session-design.md`.

## Invariants

Load bearing: each exists because breaking it produced a real bug.

**0. A compaction is recorded only when it measurably shrinks the next request.**
`finish` compares the measured after/before and refuses anything else. A cut
that keeps almost everything and adds a summary on top can otherwise *grow* the
context while reporting success.

**1. Reductions are replayed, not rewritten.** The plan lives on the compaction
entry and `ContextMessages` applies it on every rebuild.

**2. A measured saving is the saving the next request gets, before and after
alike.** Every stage measures through the same assembly the rebuild uses with
the newest checkpoint applied and the same `Prepare` pass the wire uses, never
against an independent estimate. A damaged checkpoint makes that assembly fall
back to the unreduced branch, so every measure falls back with it. Measuring
anything else made invariant 0 unenforceable, since a plan that reopened folded
history still compared favourably to a context the session had not sent in a
long time. The degradation is reported, and because
a decline records nothing that could carry the warning, a damaged pass left with
nothing to record fails instead of hiding behind "nothing to compact".

**3. A cut never orphans a `tool_result`.**

**4. The summary reaches the model as a user message**, because adapters drop
`RoleSystem` messages outright.

**4a. The verbatim band is never reduced.** Nothing inside it is stubbed,
elided, dropped or thinning-stripped, in any path. It is what the agent
continues from, so a marker there would point at content it can no longer read.

**4b. A recorded plan is inert.**

**5. Only the newest compaction applies, so each run carries the prior one
forward.**

**6. On rebuild, context and spend come from different places.** A compaction
rewrites what the branch sends, so the prompt sizes recorded against its
surviving messages describe a request that no longer exists. Replaying them
reported the *pre*-compaction size, and reported it as exact, so the next turn
compacted again immediately. Whether the plan rewrites history (a cut, a drop,
a stub or a thinking strip, while a plan carrying only `Stats` changed nothing)
decides between two paths in `State` (ledger mechanics live in
`agent-loop-design.md`):

- **rewritten**: context is measured fresh from the assembled messages, which
  also accounts the synthetic summary message that is not an entry of its own.
  Recorded usage still counts toward spend for every entry, including ones the
  cut removed: those tokens were billed whether or not they still occupy
  context. A corrupt newest payload takes this path too even though it applies
  no plan: its whole-branch rebuild can hold messages whose recorded prompt
  sizes describe compacted requests, so replaying them would under-report until
  the next response.
- **untouched**: nothing rewrote the branch, so the recorded prompt plus output
  is still exactly what the next request carries and it is replayed as before.

The same applies to a live compaction, which reseeds from the reduced
**messages** only. The summariser call itself is recorded spend-only, so a
failed compaction cannot leave the bar at the summariser's much larger prompt
size.

The swap goes through `Agent.WithState` and honours its refusal, except from
the kernel's own compaction hook, which already runs on the turn goroutine
that owns `State` and writes it directly. A turn that
started since the guard leaves the entry recorded (it applies on the next
rebuild) but skips the reseed and the report, so the bar never describes a
reduction that never landed.

**7. A reduced context is reported to the host.** Reducing takes file content
out of context, because a cut drops reads outright. Meanwhile `tools.Tracker`
still records the process's reads. The compactor therefore calls the same
rebuild hook a session switch uses, which resets read tracking so a later
`@file` re-injects rather than deduping against content the model no longer has
(see `session-design.md`). Any future path that replaces `State.Messages` owes
the same call.

**8. A model switch remeasures, never reads empty.** Switching models reseeds
the ledger from the actual in-memory messages (mechanics in
`agent-loop-design.md`), so a smaller window reflects real occupancy and lets
threshold auto-compaction fire on it instead of waiting for an overflow.

**9. At most one overflow retry per turn.** A second overflow fails the turn
rather than compacting in a loop.

**10. A truncated summary is never recorded.**

**11. Data never closes its own frame.**

## Conventions

The house style in `AGENTS.md` applies (see also the package-specific notes
under `session-design.md` "Conventions"). The distinctive test here is the
frozen-corpus case that proves a plan replayed through the same
`ContextMessages` measures to its recorded size (the frozen corpus in
`session-design.md`).

## Extending

- **New reduction rule**: add it to `spanStubs`. Detect over the whole region
  and emit only before the band, or the band stops being verbatim.
- **A different summariser**: supply another `RunPrompt` (a cheaper model, a
  local one), and nothing else changes.
