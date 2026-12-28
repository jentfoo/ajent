# Agent loop design

How `pkg/agent` turns a model provider into an interactive coding agent: the
prompt -> stream -> tool-call -> repeat loop, the event sink any front end can
adapt onto, and interruption as a first-class operation. It is the reference for
the turn loop that tools, sessions and compaction all build on.

## Shape

`Agent` owns one `State`, which is the in-memory projection of the session: it
holds the transcript messages, the model requests default to (and `/model`
switches), the reasoning configuration and the active tool names in declaration
order. The provider interface, message model and stream come from `llm`,
and the loop over them is ajent's.

`State` is owned by whatever goroutine runs a turn. The only fields guarded by
the agent's mutex are the queue and the running flag, never `Messages`, so the
loop can append without contending with steering. Everything else on the agent,
including the pending steer/follow queues and the interrupt cancel func, sits
under that same lock.

The turn itself runs on the reusable step kernel, one `llm/loop.Run` call over
a `Transcript` adapter: the kernel owns step sequencing, streaming, dispatch
scheduling and retry, while ajent keeps its queue driver, input framing,
permission barrier, output rendering, ledger and transcript-tree compactor and
supplies them as hooks.

`Prompt(ctx, input)` runs `input` to completion including any follow-up queued
while it ran, and returns when both queues are empty or the context ends.
Draining is single-owner: one `runTurns` loop claims exclusive popping for its
lifetime (the interactive message loop drives it). A concurrent or re-entrant
call (a second goroutine mid-turn, an input callback submitting from inside the
running turn) seeds behind that driver instead and returns at once. It queues
as `follow` while a turn runs and ahead of existing steering between turns,
and the driver delivers everything seeded. Waiting to drive would deadlock
callbacks on the loop goroutine.

## The sink, not the UI

The agent emits events on a `Sink`. It never imports the TUI, and the TUI never
imports it. That is what makes headless mode, a sub-agent and tests all possible
with one loop.

A sink receives one callback per thing the user might want to watch: turn start,
a submitted prompt's text, streaming thinking and reply deltas (each with an end
marker), tool starts plus their incremental output and progress while a call is
still being composed, rendered diffs, usage and context-state reports, notices,
and the final `TurnEnd` outcome.

The reasoning block gates on the session's hide preference, carried as
`State.HideThinking`: when true, the loop drops thinking deltas before they
reach any sink. The flag is harness UI policy (seeded from `reasoning.hide`,
`features/config.md`) and deliberately lives outside `ReasoningConfig`, which
rides the request to providers. Shown is the default, so hiding must be
explicit. This gating is display-only, and it never changes what a retry keeps
for retention or what gets assembled into the next request.

`pkg/tui/sink` maps these almost 1:1 onto `tui.UI`. `NopSink` discards
everything. A headless child agent uses it as an embedded base and overrides
only the events that feed its activity row.

### The one-shot drain

`-p` proves the seam: `oneshot_sink.go` is a second front end over the same
loop, chosen instead of `tuisink` before `tui.New` is ever called. Prose goes
to stdout, tool progress plus notices to stderr, and JSON output writes one
object per line. Both drains hold a mutex around their writer, because sink
callbacks can also fire from parallel tool goroutines.

Two constraints a non-TUI drain has to respect:

- **`Prompt` returning nil does not mean success.** An aborted turn sets
  `TurnResult.Stop = llm.StopAborted` and returns nil, so the outcome must be read
  from `TurnResult`, never inferred from the return value alone.
- **The final answer is not a sink event.** The sink sees text deltas per block,
  not which block was last. The answer comes off `State.Messages` once the loop
  settles. The front end therefore prints prose from the sink and reads state only
to decide it has finished.

### Tool-call progress

`ToolProgress` reports a call the model is still *composing*, before it can run.
Without it a large `write` is silent for as long as its content streams, since
`ToolStart` fires only once the arguments are complete. Constraints that keep it
honest:

- Arguments stream as **partial JSON**, so a newline inside an argument is an
  escape, not a byte, and line counting tracks escapes mid-escape.
- Events resolve to their call by id when carried and by block index otherwise,
  never by arrival order, so concurrent calls cannot swap progress rows.
- The target is looked up **by argument name** (`path`, `file_path`, …), never by
  position: a marshalled Go map sorts its keys.
- Progress must not repaint per token, so rendering stays deterministic under test,
  and an aborted turn never strands a row.

### Sink fan-out

`Options.Sinks` is a slice, so more than one consumer can watch turns without
displacing the recorder. The loop resolves it once and always emits on a single
field: no sinks mean nothing, one sink is used as-is, two or more are forwarded to
each member in registration order. Fan-out costs nothing at the hot path.

## The loop

```
seed the queues by appending, never wiping -> pop one turn's inputs
for each turn:
    sink.TurnStart
    the step kernel runs every step; ajent supplies behavior through hooks:
        await and drain input: push-steers first, then boundary inputs,
          with a cancel recheck before anything appends       (every step)
        compact if due                                        (hook decides)
        assemble the request from state                       pure function of state
        stream to the model, forwarding deltas to the sink, retrying recoverable
          failures without consuming a step
        append the assistant reply
        no calls -> done; step limit -> fill remaining calls and stop
        dispatch tools, append one results message in call order
    sink.TurnEnd
```

### Queue discipline

Seeding appends. A `Prompt`/`PromptBatch` handed in while idle joins the steer
queue ahead of whatever is already there, so a fresh prompt leads the next turn
and accepted input is never wiped. The drain claim is handed back in the same
critical section that re-reads both queues, so a batch seeding exactly as one
driver finishes either lands behind the still-claimed drain or starts its own,
never stranded between the two.

Only an input carrying the message (text, blocks, or `After`) can start a turn.
Framing-only inputs (only `Before` and delivery callbacks) pop as leads that
fold into the turn the next message-carrying input starts, and framing with nothing
behind it lands through the same append path without a turn, so `Delivered` and
`Settled` still fire. Nothing popped is ever dropped for emptiness. Only an
input with nothing at all to deliver skips the append (and its callbacks with
it). Steer/FollowUp entries that cannot start a turn are no exception.

### Assembly is pure

`assemble(state, transforms)` returns the message list for one request as a pure
function of `State`: each transform in the ordered chain rewrites the list and
hands it to the next. It never mutates `State`. The chain is an extension seam that
no built-in feature registers on: compaction records a `Reduce` plan replayed on
rebuild, and the plan workflow switches branches rather than projecting, so what
the model sees is always what the transcript holds.

### System prompt stays cache-stable

`buildSystem(state, env, proj, snippets)` builds one cache-stable system block.
It contains a domain-neutral opening sentence (no tool or domain claims),
guidelines some of which are derived from the enabled tools, environment facts,
project instructions and caller snippets. Only a day-granular date changes
between requests (plus instruction reloads and tool-set changes), so the
provider's prompt cache survives. Composition and wording are specified in
`prompt-design.md`.

Instruction reloads are the one deliberate exception, gated:
`SetProjectInstructions` replaces the AGENTS.md content and **reports false while
a turn runs**, so the block can never change mid-turn. The refusal also gives the
loop's unlocked read its happens-before edge. `/reload` (`command-design.md`) is the
only caller.

`Options.SystemSnippets` are extra system blocks appended after project
instructions, an explicit input to `buildSystem` so sub-agents can inject
their contract without touching cache-stable composition. Empty keeps the
block byte-identical.

### Fixed-overhead accounting (`base`) is replaced, not accumulated

The system block plus tool schemas ride with every request but carry no provider
report of their own. The ledger holds that as a single **replaced** bucket:
`SetBase(est)` overwrites it (never adds), and `Context()` folds it in only
while there is no exact prompt report. Replacing rather than accumulating keeps
a fresh epoch from double-counting across steps. The estimator and calibrator
behind those numbers are the llm module's (`llm/tokens`). The ledger holding the
buckets is ajent's (`pkg/tokens`).

Who sets it: `Agent` seeds a base so the front end can paint an honest bar
before the first turn, the stream overwrites it with the real built request,
and every context-tree jump (rewind, fork) re-seeds it, because the ledger
`session.State` builds carries none of its own. Tool schemas join the base only
once the tool block is **committed**, since `/tools` may still reshape the set
until the run dispatches its first prompt (afterwards it only widens).

A **submitted** bucket (`SetSubmit`) carries a sent prompt across the gap
between the editor clearing and its message landing in state, released at
`Input.Settled`, not `Delivered`: `Delivered` fires ahead of `After`, so
releasing there would drop a queued batch's reads from the repaint between the
two. A **staged** bucket (`SetStaged`) is its counterpart for `!` shell output
waiting on a prompt not yet typed. Like `composing` (the editor draft's own
estimate), they survive `Rebase`, `Reseed` and `SetModel`: nothing they count
has ridden any request, so no provider report has anything to say about it.
`Reseed` replaces every context term with one estimate taken from a real
message list, so a reseeded figure stays an estimate (`~` on the bar), while
`Rebase` is reserved for exact tokenizer counts. Usage recorded against
transcript entries is spend, never context: replay counts it toward totals for
every entry including ones the cut removed, while the rebuilt context is
measured fresh from the assembled messages. Retried-away attempts, and the
usage of a step whose reply never landed, fold into spend through `Wasted`:
billed tokens whose output never entered the context.

### Step limit

A runaway tool loop is bounded by the context window and compaction, not an
arbitrary cap: the default is **unlimited** (`Options.MaxSteps <= 0`, the zero
value), and a positive `MaxSteps`, when set, ends the turn cleanly with a notice
once hit, not as an error. The cap is the `agent.maxSteps` config key, read once
at startup (`features/config.md`).

A step counts one model reply: `MaxSteps` and `TurnResult.Steps` count
replies, not attempts. When the cap fires with calls still unanswered, it fills
one in with its own marker, `not run: the turn hit its step limit`, not
`interrupted before completion`: the turn was capped, not cancelled, and the
transcript says which one happened.

### Turn exits

A turn ends one of five ways: a model stop (no tool calls), a result carrying
`EndTurn`, the step limit above, an interrupt (`StopAborted`, see Interrupt), or
an error. Errors are provider failure after retries, failed compaction, or a
reply the provider blocked. A block keeps the partial reply, answers its calls
with the reason without running them, and ends the turn as `TurnResult.Err`
behind a notice carrying the provider's own wording for the stop.

## Streaming and cancellation

The send path drives `llm.Stream.Next()`, folding each event into an
`llm.Accumulator` and forwarding deltas through one event hook, so rendering and
assembly share a single pass over the events; ajent maps that stream onto the sink:

| Event | Sink call |
|---|---|
| `ThinkingDelta` | `Thinking(delta)` |
| `TextDelta` | `Text(delta)` |
| `ThinkingEnd` | `EndThinking()` |
| `TextEnd` | `EndText()` |

Block boundaries come from the end events, and deltas stream through. This keeps
`EndThinking` before the first `Text`, which is what lets the TUI render a clean
thinking block.

### Stream recovery

A recoverable model call failure (dropped connection, truncated stream,
overloaded provider) is re-requested within the step a bounded number of times
with transport-shaped backoff honouring `Retry-After`. Recovery never consumes a
step, and neither the re-request nor the overflow compact-retry advances it. An
interrupt releases the backoff wait. A failed attempt appended nothing to state,
so the retry sends the identical request, and any block it left open is closed
first so the replacement renders into a fresh region; a terminal failure leaves
closing to `TurnEnd`'s flush, the same contract an interrupt uses. Permanent failures are
never retried. Each retry re-enters the transport's own ladder deliberately:
that ladder covers sub-second blips, and the kernel adds recovery for outages
that outlast it, under a notice that names the wait.

### Interrupt

Interruption is cancellation, not draining:

- `Prompt` derives a cancellable context and stores its cancel func under the
  agent mutex, and `Agent.Interrupt()` calls it. Key handling never touches the
  agent's internals.
- A turn's input exists outside both queues between `drive` popping it and
  `runTurn` registering the cancel. An interrupt landing in that claim window
  pends under the agent mutex and is consumed by the claim: the freshly derived
  context cancels before anything appends or streams, so those inputs resolve
  through the same abort path as any other interrupt. With nothing claimed and
  both queues empty an interrupt is a no-op, so an idle agent ignores it.
- An interrupt discarding queued steer or follow-up inputs fires each one's
  `Dropped` callback once, after the cancel and without the agent lock, so host
  state held for an input that never lands releases. A dropped input gets no
  `Delivered` or `Settled`.
- The stream starts one watcher goroutine that closes it on cancellation, via
  the shared `llm.CloseOnDone` helper. Close abandons buffered
  events rather than draining them, so in-flight tokens are dropped at the
  boundary instead of being flushed out, keeping zero incoming tokens after an
  interrupt.
- Tools receive the cancelled turn context. A tool that observes cancellation
  (e.g. `bash`) records its partial output as an **error result**, and a tool
  that only propagates it gets the same treatment: when the turn context is
  cancelled and the tool's error is `context.Canceled`, the loop fills the
  empty error content with the kernel's neutral interruption marker instead of
  the raw transport text; ajent's visible interrupt notice keeps its own wording.
- **Abort stops the batch.** Both dispatch paths check the turn context before
  each launch, so a cancelled batch never starts new calls, whether parallel or
  serial. The batch waits for every launched call to finish: one that ignores
  its context holds the abort open until it returns, and a host that cannot
  trust its tools adds a per-call timeout. Results that did not land become
  gaps the paired results message fills.
- Step- and overflow-boundary compaction runs under the turn's own context, so
  an interrupt aborts it. Turn-boundary compaction keeps the outer context.
  A cancel that lands during the step compaction aborts before the stream, so
  no partial assistant message is appended for a boundary that never ran.
  Both compaction paths reduce context through `State` itself, never through
  the kernel: `loop.Fold` is not used, so the transcript adapter ajent hands
  the kernel carries no replace capability (see `compaction-design.md`).
- A cancel recheck after every blocking boundary wait (the `AwaitInput` hold,
  the step compaction) ends the turn before the next append. A released hold
  therefore never records user messages against an aborted turn and never
  fires `Delivered`/`Settled` for a boundary that never streamed. The price is
  that a dropped input's submit reserve is released by the host's interrupt
  path (the steer queue's abort) rather than by `Settled`.
- On abort the partial assistant message from the Accumulator is still appended,
  then every unanswered `ToolCallBlock` gets a synthetic error result carrying
  the kernel's `InterruptedText` marker, appended in call order. Real results keep
  their place over the synthetic fills. Without this, a cancelled turn leaves a
  dangling `tool_use` and the next Anthropic request 400s. That is the single
  most common way an agent ends up permanently broken.
- The interrupted turn reports `TurnResult{Stop: StopAborted}` plus a visible
  notice. No adapter ever emits `StopAborted` and only the agent sets it.

The invariant behind the synthetic results: every cancelled or completed turn
leaves `State.Messages` with each `ToolCallBlock` matched by a
`ToolResultBlock`, which is what keeps the next request valid.

## Tool dispatch

The tool surface is an interface, keeping the loop decoupled from any concrete
tool implementation and fully testable. A `Tool` declares its schema (what the
model may call), whether it may run in parallel with siblings, and executes a
call against an output writer that streams incremental tool output, and the loop
forwards those bytes to the sink. The agent reads tools
through a narrow view that resolves one by name and returns the full schema set,
so the registry stays behind one seam. Each step takes one `Snapshot()` of that
view and builds its handlers from it, so the kernel advertises exactly what it
resolved and a reshape landing mid-turn can never offer a name the step cannot
answer. A tool registered mid-turn is offered on the next step, and one that
leaves after the read still executes through its captured handler, since the
model was shown it when it called.

Dispatch rules:

- **Serial by default; parallel is all-or-nothing.** A batch runs at once only
  when the model supports parallel tools, every call resolves to a `Parallel()`
  tool and no dialog forces serial. Otherwise it runs serially on the loop
  goroutine.
- **Prompts force serial.** A `ToolSet` may implement the optional `Serializer`
  interface (`MustSerialize(calls)`). When it reports true, the batch
  runs serially even though every tool is parallel. block-all asks read-only
  tools too, and their dialogs must open in submission order. Racing them across
  goroutines would scramble prompt order against the calls' message
  order.
- **Bounded parallelism.** In-flight calls are capped at the host's CPU count.
- **Headers commit before launch.** Every tool-call header the parallel batch
  will show paints on the loop goroutine in message order before any call
  launches, so scrollback reads submission order however the launches race for
  the sink. A call answered without a header (malformed args, unknown tool)
  paints none, and a synthetic interrupt result closes any committed row it
  answers instead of leaving it open.
- **Results appended in call order** regardless of completion order. Reordering
  changes the prompt and breaks caching.
- **Tool errors are results, not failures.** An erroring tool produces a
  `ToolResultBlock{IsError: true}` and the loop continues. Only transport or
  context errors abort, and they surface as a notice plus `TurnEnd{Err}`.
- **Malformed arguments never reach the tool.** The kernel answers a call whose
  arguments are not valid JSON with an error result before `Execute`, keeping
  the failure on the call (invariant 7 in providers-design.md). The clipped raw
  bytes ride that result as evidence, since they cannot marshal and would
  otherwise vanish. The stored call carries `{}` instead (repaired by
  `llm.RepairToolInputs` before append), so the transcript entry persists and its
  tool result never orphans.
- **Degenerate call ids are repaired at the stream boundary.** A misbehaving
  server can emit two calls sharing one id, a call whose id never arrives, or a
  call reusing an id an earlier turn already spent. The kernel rewrites those ids
  (`llm.RepairToolCallIDs`, unique against every id the session already holds)
  when the message assembles, before append, dispatch or the abort fill see it,
  with a note the turn surfaces as a notice. Matching by id everywhere
  downstream means the transcript, request building and replay never have to
  tolerate the degenerate shape. Synthesized ids derive deterministically from
  what the transcript stores, so a replayed transcript rebuilds identically.
- **A tool may end the turn** by returning `ToolResult{EndTurn: true}`: results
  are appended as usual and the loop stops instead of streaming another reply. It is how a control tool
  hands a phase to another model (see `plan-design.md`). Two rules make it safe.
  The signal rides on the **result**, so a tool that was never reached, whether
  denied by a guard or given bad arguments, cannot silence the model. And the
  kernel only honors `EndTurn` on a non-error result, so a *rejected* control
  call always leaves the model free to correct itself in the same turn.

### Host-run tool calls

Not every tool call comes from the model. An `@` reference and `/init`'s project
survey both run a real tool and place the result in context as though the model
had called it. `InjectPair(ctx, tool, sink, call, label)` is that one path: output
streams and renders exactly as an agent-run tool does, a Go error becomes an
error `ToolResult`, and the assistant call plus user result messages are
returned for `Input.Before` or `Input.After` alongside the raw result. One
implementation is what keeps truncation markers, read tracking and display order
identical across all callers.

The **call id is the caller's** and must be unique for the life of the session:
the pair is appended to `State` and persisted, and once `tool_use` ids repeat
Anthropic rejects every later request, permanently. A caller that can run twice in
one session numbers its runs through `RunSequencer`, built on a per-producer
package-local prefix so the persisted format (`ref-N`, `init-N`) stays untouched.
Producers re-seed it from history whenever the context is rebuilt (resume,
rewind, fork). Seeding only ever raises the counter, so a seed racing an
expansion can never drag freshly minted ids back into reuse.

A staged `!` line is **not** an `InjectPair` caller: it stages a user-authored
text message (the command and its output, see `prompt-design.md`) via
`Input.Before`, not a synthetic tool-call pair, so no unique-id contract applies
to it.

## Steering and follow-up

Two kinds of mid-turn input:

- **`Steer`** is injected into the running turn's context at the next step
  boundary (a message submitted mid-turn does not cancel the in-flight model
  call). It returns false when idle, so the caller knows to start a new turn.
- An `Input.Delivered` hook fires once its steer actually lands in `State`, so a
  sender that must confirm delivery (the sub-agent notifier) can clear pending
  ids only on real arrival, and one dropped by an interrupt is re-offered. Nil is
  the normal case. It fires **before** `Input.After` resolves so a queued
  batch's reads render under its echo. The submitted-token reserve releases at
  `Settled`, not here (see Fixed-overhead accounting).
- The `Options.NormalizeInput` seam runs once per input on the append path, so a
  steered, follow-up or host-supplied input gets the same handling a freshly
  submitted prompt gets (the pump's `refs.Expander` pass). It runs at the dequeue
  points, so every route into a turn is covered by construction: anything not
  dequeued from the steer/follow queues must arrive through `OnBoundary`, which
  `drainSteer` covers. Inputs the host already expanded, or authored outright
  (plan kickoffs, `plan-design.md`), set `Input.Prepared` and skip the hook, so an
  expanded prompt is never re-read and authored text is never rewritten.
- An `Input.Injected` flag marks system-provided context (sub-agent completion
  steers, permission-barrier notes) rather than a typed prompt. It rides onto
  the appended `MessageInfo` and into the transcript so prompt recall (Ctrl+R /
  up arrow) can exclude it, while injected messages still appear in assembled context.
  Every injected text message is stamped `Replayed` at the single append site,
  so it survives resume and rewind repaints without each producer remembering
  to opt in. The live side is the reverse: an injected input is silent at
  delivery unless its producer sets `Input.Echo`, keeping the one-echo rule
  between hosts that echo at submit and steers that land mid-turn. Tool-result
  folds render through their own path.
- An `Input.Origin` string names a non-typed **submitter** (the control socket's
  `"controller"`) without any of `Injected`'s behavior changes: the input still
  groups, echoes and recalls like the user line it emulates. The string is recorded
  on the message and its transcript entry purely as provenance, and the model never
  sees it (`control-design.md`).
- **`Input.Before` and `Input.After`** frame one input. Before is context that
  predates the message, such as staged `!` output or `/init`'s survey: a
  `[]MessageInfo` appended ahead of it, each entry keeping its own marks
  (`Injected` stamped, `Replayed` preserved). After is context the message *asked
  for*: a `func(ctx) []llm.Message` resolved once the user message has landed,
  appended behind it. The asymmetry is deliberate. `session.RewindTarget` rewinds
  a user prompt to its parent, so anything ahead of the prompt survives a rewind
  onto it and anything behind it does not. An `@` reference must therefore be
  dropped and re-read when its message is re-sent, never left stale in context.
  Both are appended with the **injected** flag set: by definition they carry
  system-staged context, never a typed prompt, so recall excludes all of it.
- **`Options.Compact`** is polled at every step boundary as well as on turn end,
  so one large tool result cannot push the rest of the turn past the compaction
  point. See `compaction-design.md` "Triggers".
- **`FollowUp`** queues input as a separate turn once the current one settles.
- **`Options.OnBoundary`**, when set, is called on the loop goroutine at each
  step boundary just before the next model call, after push-steers have been
  drained. Returned inputs are appended as user messages at this same boundary,
  so a host can hand over queued prompts with zero extra step of latency and no
  drop window (append follows synchronously), and nil disables it.
  `Input.Delivered` still fires per returned input, exactly as for push-steers.
- **`Options.AwaitInput`**, when set, runs on the loop goroutine at the top of
  each step before any input drains and may block while the user finishes a
  message. It takes the turn's context, so `Interrupt` releases it. Draining
  happens after it returns, so anything arriving during the hold lands in this
  same boundary. Input accepted before the interrupt stays dropped (see
  Interrupt). Input accepted after it, while the turn is still unwinding, stays
  queued and is delivered by the next turn. The interactive driver's typing hold
  supplies it. nil disables.

  The same editor draft also delays raising approval dialogs: a barrier holds its
  dialog until the user pauses their message, clears, or submits, so an
  approve/deny prompt never steals focus from a draft mid-keystroke. An open
  Ctrl+R search holds the same way: its keystrokes never reach the editor, so the
  TUI exposes the overlay's open state and last activity (`UI.Searching`) and the
  gate anchors its countdown there, outranking the draft whose own anchor has gone
  stale while the overlay owns the keys. The delay gates only the human prompt, never
  AI decisions: the auto modes classify concurrently with the hold, and an allow
  verdict ends the hold at once. The hold takes the turn's context, so an
  interrupt still cancels the wait and denies the call (`features/tui.md`,
  `features/permissions.md`).
- **`Options.OnToolBatch`**, when set, runs on the loop goroutine before any call
  runs, with one step's calls in message order and
  the turn's context (cancelled on abort). The parallel path races the calls
  against each other, so this is a host's only ordered view of a batch: it
  reserves ordered identity (`sub-N` numbering) and starts ahead-of-dialog work
  such as permission classification (`permit.Prefetch`, `prompt-design.md`). A
  prefetched classification also stops when the dialog it fronts is answered,
  so its request is never paid for twice. Nil disables.

Both wait for the loop boundary and neither interrupts the stream. `Interrupt`
drops everything queued (including any host inputs already handed over at a
boundary) and cancels the running turn.

### Message observers and settled notifications

`Options.OnMessage` is a slice of callbacks, each invoked on the loop goroutine
per appended message in registration order, so more than one feature can watch
the transcript without displacing the session recorder (which keeps its own
slot). The turn boundary needs no new hook: `Sink.TurnEnd` already marks it, and
sink fan-out makes that event available to a second consumer. The exception is
the compaction per-turn re-arm (`Options.TurnBoundary`), which fires even on an
errored turn where the threshold fold never runs.

A front end that also needs the boundary reached on **errored** turns, as the
plan workflow's implementor-retry rule does, hooks the driver's own drain loop
rather than the agent: the driver consults its `planHooks.advance` after every
`ag.Prompt` return, reading the last `TurnResult` from a `turnRecorder` sink (an
`agent.NopSink` embed overriding `TurnEnd`). The agent is idle at that point, so
`WithState` is legal and a returned input continues the same drain loop with no
extra latency.

The drain goroutine's exit is observable (`drainWaiter` in `pkg/app/pump.go`),
so exit honors the abort fill: teardown interrupts, cancels the app root (no
new turns), then waits a bounded slice for the drain to land its results before
anything reads or removes the transcript. Signals quit through the driver loop
rather than closing the UI, so the same ordered teardown runs for
SIGINT/SIGTERM/SIGHUP, with a second signal during the wait as force exit.
The same exit fires the waiter's wake callback onto the pump, which is what
lands console state writes queued behind the turn (see `command-design.md`).

`Options.OnSettled` is a slice of callbacks invoked on the loop goroutine once
the queues are drained, nothing is running, and the last turn did not error.
They run after the compaction hook at each real boundary. A nested
`PromptBatch` from an observer folds behind steering a sibling observer queued,
and the leftovers of an errored turn (which returns without draining) fold
behind the next prompt. An observer that queues work (such as another `Prompt`)
keeps the same outer `Prompt` alive because `runTurns` re-reads the queues
before returning. An observer that always queues loops forever, exactly like a
self-queueing follow-up.

## Concurrency rules

- `State` is owned by the loop goroutine, and the queue and `running` flag live
  under the agent mutex.
- All control methods (`Steer`, `FollowUp`, `Interrupt`, `Running`) take the
  agent mutex. They never block on a stream and only mutate the queue or cancel.
- At a boundary only `Options.Compact` (its summariser call) and
  `Options.AwaitInput` may block the loop goroutine. Every other hook must be
  cheap and non-blocking.

## Child agents

The main agent can fan read-only investigation out to throwaway children whose
only return value is a final summary paragraph, so findings enter context as one
message instead of fifty tool results. A child is just another `Agent` with its
own single-owner loop: one goroutine per job owning a fresh `State`, an
in-memory session, structurally filtered read-only tools and an activity-row
sink. The parent and its children never share an `Agent`, so there is no
cross-loop ownership to reason about, and the only shared surface is the child's
ledger rolling into the parent's via `Accounting.Child()`. The full contract
lives in `subagents-design.md`.

## Testing

The suite runs against `llm.ScriptedProvider` (see `providers-design.md`), so no
network and no `time.Sleep`. It asserts the loop's load-bearing invariants
directly: results append in call order, on any abort every `ToolCallBlock` gets a
matching `ToolResultBlock` with `TurnResult.Stop == StopAborted`, the exact sink
event sequence (`EndThinking` precedes the first `Text`), purity (`assemble`)
and cache stability across days (`buildSystem`).
