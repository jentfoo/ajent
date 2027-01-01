# TUI Design

How `pkg/tui` works, why it is shaped this way, and the rules you must not break
when changing it.

## What it is

A terminal front end for a coding agent: a scrolling transcript of agent output
with a live input field and status line beneath it. No external TUI framework.
Dependencies are `x/term` (raw mode, size), `rivo/uniseg` (grapheme clusters and
widths), `goldmark` (markdown parsing, with GFM tables hand-laid by
`layoutTable`), `go-udiff` (diffs) and `chroma` (syntax highlighting).

Goals, in priority order:

1. The whole session stays in scrollback and survives a terminal resize.
2. Minimal chrome. Output gets the screen, and the prompt area (divider + input +
   status) costs 3 rows.

Goal 1 is the one that drove every hard decision below.

## Requirements

The originating brief, and what satisfies each item.

| Requirement | Where |
|---|---|
| Thinking output, shaded so it clearly reads as thinking. The pending line streams live like reply text | `UI.Thinking`, `Theme.Thinking` (dim + italic) |
| Markdown output | `UI.Text` -> `renderMarkdown` |
| Status line under the text field, reporting context usage | `status.go`, composed by `UI.repaint` |
| Text field accepting further user replies | `editor.go` + `input.go`, submitted over `UI.Messages()` |
| Edit actions show the whole file and highlight the changes | `UI.Diff` -> `RenderDiff`, shaded per line and intraline |
| Thinking visually distinct from reply output | semantic styles in `style.go` |
| As minimal as possible, maximum room for output | 2 reserved rows plus the divider rule, no borders |
| Let the CLI wrap the text where possible | text lines are emitted unwrapped in inline mode |

The last one is a preference rather than an absolute, and inline honours it for
every text line. See "Wrapping policy" for the exceptions and why.

## Layout and chrome

Deliberately bare. No box, no borders anywhere except inside tables, with one
deliberate exception: a single narrow `─` divider rule sits atop the prompt
area, separating it from committed output above (see "Prompt divider" below).

```
<committed transcript>

❯ your message
  second line of a multi line message
<status line>
```

- The prompt is a leading marker on the first row, with continuation rows
  indented.
- An empty buffer shows a dim hint.
- The status block sits on one dim row by default (see Status line).
- A running tool adds one transient spinner row directly above the input. It is
  never committed to history. Only its header and result are.
- Activity rows (`SetActivity`) put keyed, single-line status for in-flight work
  between any overlays and the input. Two producers: live sub-agent jobs (one
  row per running investigation) and **tool-call progress** for a call the model
  is still composing. Sub-agent jobs publish through `SetActivityRanked` with
  their job number, so they render oldest first regardless of publish order and
  hold that place even if a row is cleared and republished. Everything else uses
  `SetActivity`, which ranks `unranked`: those rows tie, so they sort after every
  job and keep insertion order among themselves. Each row is elided to width,
  never wrapped, so a row always occupies exactly one terminal line. Activity is
  live-block only: it yields first on a short terminal and never reaches
  committed history. Row contents, shading and the cap are in `features/tui.md`.
- The input block grows with the buffer, capped at a fraction of the screen,
  after which it scrolls internally around the caret.

### Prompt divider

The prompt area is set apart from output by one dim full-width `─` rule rendered
directly above the interactive zone. It lives in the live block (`UI.repaint`)
rather than history, so row accounting stays exact (invariant 2) and it rides
with the input under every renderer: alt keeps a persistent frame, inline
redraws it as part of the moving block.

The rule is composed after streamed output but before overlays, activity and
interaction, so in-progress replies read as output above the bar while
search, completion, activity and the editor sit below. It costs one real row per
repaint. It doubles as the only keypress acknowledgement: a path Tab that can
complete nothing accents it briefly (`flashRule`) instead of changing the buffer.

Unlike activity rows the rule keeps the **full** composed width (one column short
of the terminal) with no extra slack column: it is a fixed glyph we chose, not
caller text, so there is nothing to sanitize or absorb, and a visible gap in a
rule reads as a defect.

## Status line

The status block (`status.go`) is the fixed chrome beneath the input, in a fixed
order that does not depend on which publisher spoke first: spinner, context bar
with used/total tokens, model, then keyed `Segment`s. A running tool keeps the
status-bar glyph animated and colored (`SpinnerTool`), and it adds no label to the
bar. The bar fills against the compaction budget (`window - reserve`) so a full
bar means "compaction fires now" rather than at raw capacity. Segment contents
and looks are in `features/tui.md` ("Status line").

**Order comes from data, not arrival.** Every piece carries an `Order` and the sort is
stable, so clearing a segment cannot move its neighbours when it returns. Placement
is declared once per key in `pkg/app/status.go`, publishers pass a key rather
than picking numbers, and position is independent
of how long a piece keeps its full text.

**Collapse before dropping.** A narrow row walks each piece's `Priority` ascending,
unset (0) first then 1, 2…, taking that `Short` at every step until the row fits, and a
negative `Priority`, or no short form, never collapses. Only a fully collapsed single
row that still overflows splits in two: row one keeps the fixed part and the model,
collapsed else clipped and never dropped, row two packs the segments and drops them by
the same order, negatives last. Capped at two rows, and overflow clips rather than wraps.
Safety state (`permissions`) is numbered to collapse after the informational segments,
so nobody forgets the gate is open.

`SetStatusSegment(seg Segment)` is the single setter: add a key, replace by key,
remove with an empty `Text`. The live block is recomposed on every repaint, so a second
row appearing costs nothing structurally.

### One hint line

The transient notices from the typing hold (`agent-loop-design.md`) and the control loop
(quit arming, cancelled survey or staged command) share one `hint` segment rather than
owning keys. They arrive from two goroutines, so a shared key written directly would be
last-writer-wins: an unwinding hold could erase a quit message, or its per-second repaint
overwrite it. `hintBoard` (`pkg/app/hints.go`) arbitrates that, which is why there is no
separate typing segment. A source takes its own slot and the board shows only the most
recently requested live one, and freeing hands the line back to the next holder, whose text
is still current because a masked slot keeps whatever its owner last set.

## Layers

The package separates the public API, state machine and key handling (`ui.go`)
from two renderers behind one interface: inline (the terminal owns wrapping,
reflow and scrollback) and alt (we own them). Everything above that layer is
shared by all modes, so a new kind of output is almost always work in `ui.go`
plus one renderer-agnostic file and touches no renderer. The rest, which covers
markdown and diff rendering, width-aware text/wrap/ansi primitives, the editor
buffer, key decoding, palettes, status and activity rows, and dialogs, is
behaviour this document specifies rather than a layout to memorise.

## Render modes

The central design tension: native scrollback is owned by the terminal, which
reflows it on resize using its own rules. Anything we pin to the bottom lives in
that same buffer and gets reflowed too. You cannot both re-wrap history yourself
and keep the terminal's scrollback coherent.

A cell or frame-buffer renderer (bubbletea v2's ultraviolet) was evaluated on
the abandoned `refactor/bubbletea-tui` branch and rejected: it models cells, not
reflow, so when the emulator re-wraps a row into two every cell is still
"correct" while the buffer's origin on screen has moved, and nothing in the cell
model can detect that. The relative erase from a cursor parked by the terminal
itself wins because only the terminal tracks that cursor through a reflow, so
this renderer keeps its one-terminal-row invariant enforced at the boundary.

So there are two modes, chosen by `ResolveMode`:

| | Inline | Alt |
|---|---|---|
| Screen | main | alternate (`?1049h`) |
| Who wraps prose | terminal | us |
| Who scrolls | terminal | us |
| Scrollback | native, whole session | ours, replayed on exit |
| Reflow on resize | emulator reflows every text line (prose and code alike). Only tables and rules keep their committed width (see Known limits), and the live block is redrawn at the new size | always correct (whole session, re-laid from retained lines) |
| Selection / scrollbar | native | on-screen only |

```
ModeInline                          ModeAlt
+--------------------------+        +--------------------------+
| committed output         |        | viewport over our buffer |
| more output              |        | (bottom aligned)         |
|                          |        |                          |
| > input          <- block|        | > input                  |
| bar/used tokens   follows|        | bar/used tokens    pinned|
|                          |        +--------------------------+
| (blank until output      |
|  fills the screen)       |
+--------------------------+
```

Selection rules:

- `$TMUX`, `$STY`, or `TERM` starting `screen`/`tmux` selects **alt**.
  Multiplexers do not reflow their buffers, so inline would degrade there.
- Not a TTY, or `TERM` empty or `dumb`, selects **plain** (no escapes at all).
- Everything else selects **inline**.
- `--render=auto|inline|alt|plain` overrides.

We can detect multiplexers with certainty. We cannot detect "does this emulator
reflow" in general, which is why the flag exists.

Alt paints absolute rows, so its geometry has two rules inline gets for free
from the relative park. History is bottom aligned into `viewHeight` = height −
live rows, which is **zero** when the block fills the screen (`repaint`'s final
clamp produces exactly that): a live row addressed past the last screen row is
clamped onto it by the terminal and silently overwrites its neighbour, so the
block takes every row and history simply yields. `clearHistory` repaints
immediately rather than leaving the dropped rows on screen until the next commit.

## Invariants

These are load bearing. Each one exists because breaking it produced a real bug.

**1. Inline never addresses a row it did not write.** No scroll region and no
`cursorTo` anywhere: every cursor move in `render_inline.go` is relative
(`cursorUp`, `\r`, `eraseLine`, `eraseBelow`) from the parked cursor, which the
terminal tracks for us through reflow and scroll. This is what makes the
terminal's own reflow and scrollback work exactly as they do for `cat`. In
particular inline mode does **not** re-render committed history on resize: after
an emulator reflow we cannot know how many physical rows our content occupies
(widening pulls scrolled-off rows back onto screen while tables and rules stay
put, and narrowing re-wraps every text line), so rewriting it (absolutely or by a
relative climb) lands on rows that are not where we expect. The live block,
whose top is the parked cursor, is
always redrawn at the current width instead.

**2. Row accounting is exact, never predicted.** We emit N rows and the cursor
advances N rows. We do not compute "how many rows will the terminal wrap this
into" for anything already on screen. Predicting requires agreeing with the
terminal about width and about reflow, and any disagreement (a resize mid-write,
an emoji the emulator measures differently, an emulator that reflows unlike
ours) desyncs permanently, and the damage accumulates one row at a time because
by then it is committed content. This is why the erase carries no arithmetic at
all and the cursor is parked where the next erase must begin.

**3. Committed output is re-rendered only in alt mode, and inline never rewrites a committed line after it lands.**
Streaming markdown commits at block boundaries only (`splitCompleteBlocks`), and an
open block stays buffered until it closes on a real closer (`fenceCloses`), never
on an info string such as ```` ```go ```` inside the fence. Re-rendering committed
*scrollback* is what destroys history in tmux and VS Code, so inline never rewrites
rows outside the viewport, even on resize, and every committed row keeps whatever
layout it was given
(and, for prose, whatever the emulator's own reflow makes of it), which is
exactly how `cat` output behaves. The live block is redrawn at the current width
on every repaint and on a settled size change (`resize()` just picks up the new
size, with the next ordinary frame erasing from the parked cursor). Every text line
goes out unwrapped (`flowReflow` and `flowWrap` alike) so the terminal owns its
wrapping, which is why `UserEcho` commits the submitted message as `flowReflow`
rather than pre-wrapping it. The prompt is echoed at **submission time** (the
driver's select loop, before any session-store write), not when a turn starts,
so the typed line lands above the input instantly instead of waiting on MCP
loading, ref expansion or turn admission. Only prompts echo, while `/commands` and
`!shell` lines do not.

The live preview must be refreshed **before** those blocks are committed: a
completed block still sitting in `r.live` would otherwise be redrawn by
`renderer.commit`'s stale-block pass as a ghost *below* the new history. When
the screen is full that oversized ghost overflows and prematurely scrolls the
just-committed lines into terminal scrollback before they are read: output
visibly jumps during streaming. So `Text`/`EndText` call `repaint()` (dropping
the completed content from the preview) ahead of `writeMarkdown`, never only
after, and `Thinking`/`EndThinking` do the same ahead of `commit`: both previews
must drop the content they are about to commit before `commit`/`writeMarkdown`
runs, or the inline renderer redraws it as a stale ghost.

**4. All public `UI` methods take `u.mu`.** Renderers are not independently
thread safe. Input runs on its own goroutine, as does the spinner ticker, and
both mutate through the same lock. This includes the tail of `New`: startup
type-ahead can be decoded before the first frame composes, so the key-loop
repaints serialize against it instead of composing concurrently.

**5. Closed UIs write nothing.** The commit funnel (`commitHist`) and the
spinner sync drop everything once `Close` restored the terminal, because every
sink entry point funnels through them. A late event from a drain still landing
otherwise paints escape sequences into the user's shell and re-arms a spinner
that nothing stops.

**6. Teardown runs on every exit path.** `Close` is idempotent and must run on
normal exit, Ctrl+C, Ctrl+D, SIGTERM and panic. It restores raw mode, disables
bracketed paste, and leaves the alternate screen. Alt mode also replays the
transcript onto the main screen so the session is not lost. Every long lived
goroutine starts through `UI.safeGo`, which closes the UI before a panic
unwinds, so a failure off the main goroutine cannot leave the terminal raw. The
same protection wraps every timer callback armed through `afterSafe` (the resize
probe/grace, rewind window and rule-flash timers all go through it). Both are
only deadlock free because those callbacks release `u.mu` with `defer`.

**7. Tabs are expanded before any measuring** (`tabSpaces`). `uniseg` measures a
tab as zero columns while terminals advance to the next eight-column stop, so an
unexpanded tab breaks every width calculation downstream. Text lines expand at
commit (`commitHist`). Table cells expand where they are built (`buildTable`),
since a structured line commits with empty text.

**8. Taking the terminal is reversible.** Raw mode clears `ISIG`, so Ctrl+Z will
not suspend us on its own. `keySuspend` calls `renderer.suspend` to hand the
terminal back, then re-raises `SIGTSTP`, and the `SIGCONT` handler in `watchSignals`
calls `renderer.resume` and repaints. Anything new that takes the terminal needs
both halves.

**9. A notice collapses only while it is still live.** Invariant 3 forbids
rewriting a committed line, so `NotifyKeyed` keeps its notice in the
*live block*, not in history. Repeating the same key rewrites that row, which is
free because the live block is redrawn every repaint anyway. The moment anything
else commits, `commitHist` flushes the notice into history first and it stops
being collapsible. This is the only form of collapse that is safe here, and it
is enough for a progress notice that updates in place.

Because flushing moves content out of the live block into history,
`flushNotice` drops the notice row from `r.live` (`repaint()`) ahead of the
`commit` that lands it in history (invariant 3).

## Interactions

Anything above the TUI can ask the user a question: `Select`, `Confirm`,
`Input`, `Pick` and grouped `MultiPick`, each with a `Context` variant, plus an
approval `OpenDecision` dialog, all blocking and all callable from a goroutine
that is not the input goroutine. A pick filter lists the items carrying it
verbatim and falls back to the fuzzy subsequence match only when none do: a
subsequence hit is scored but never thresholded, so mixing the two buries what
was typed under rows that merely lend their letters in order. A `MultiPick`
may pin indexes (`MultiPickOptions.Pinned`): they lead the list in index
order, never filter out and stay out of the match count, so a command can
offer a toggle row beside the items without widening the `PickItem` shape.

A secret input (`InputSecretContext`) masks every echo of its value: one bullet
per grapheme cluster stands in on screen and the summary line committed to
history carries the same mask, so a pasted credential never lands in scrollback.
The mask counts clusters (backspace's granularity) so deletion stays aligned,
and only the masked length is ever visible.

An interaction **grows the live block** rather than overlaying history, because
invariant 1 forbids inline mode from addressing committed lines. It takes the
input field's place while active, so the editor keeps whatever was typed and
shows it again once the prompt resolves. That works identically under every
renderer, which is the whole reason for the constraint: the interaction layer
only composes rows for `setLive` and touches no renderer at all.

An interaction's height cap is a larger fraction of the screen than the input's,
because an interaction is transient and modal and the input's smaller cap leaves
too little room on a short terminal for a usable picker. It claims about two
thirds of the rows left after the rule, activity and queued-prompt rows have
drawn, never fewer than one row, and the row naming prompts queued behind the
active interaction is reserved *inside* that cap rather than added beneath it,
dropped when fixed chrome leaves no room for it.

Lists scroll internally, keeping the cursor row in view, and an interactor never
emits more rows than its cap: `listSection` takes an overflow footer's row out
of the same budget it fills with items, the accounting `fitRows` already used,
so a window plus its footer stays exact per invariant 2. Two deliberate
exceptions: at a one-row budget the cursor row wins and no footer is drawn,
since a list you cannot see a single row of is useless, and each interactor's
chrome is fixed (prompt line, pick header plus filter row, always at least one
option in a decision dialog), so a cap smaller than that renders the minimum
viable block. Because the cap is measured against rows actually left to it, an
interaction is never what tips the live block past the screen and makes
`repaint`'s final clamp drop a header.

**Pick rows reserve a kind column.** A `PickItem` may carry a `Tag` (a short
kind word) and a `Mark` (the hue it takes). Every row of a list pads its tag to
the widest one present plus a space, blank tags included, so a label that draws
a tree (the rewind picker's branch guides) starts at one column whatever the
row's kind.

**A disabled row stays dim.** A `PickItem` with `Disabled` cannot be chosen
now: the whole row keeps its dim shade even under the cursor, so no accent
ever suggests the locked option is selectable (`/settings` grays out choices
the current model cannot make this way).

Queued pending-prompt rows (`SetQueued`) sit above an active interaction like
any other live-block content: they yield first on a short terminal
(activity-style) and are driver-owned, so `Reset()` does not clear them: the
steer queue re-renders.

Concurrency follows invariant 4: a blocking `Select` cannot hold the lock, so
the caller registers its intent under the lock, requests a repaint, releases,
then waits on a result channel, and the input goroutine checks for an active
interaction before the editor sees a key. `Select` and `Pick` commit a one-line
summary of the chosen row, while approval dialogs (`OpenDecision`) and answered
questions (`Ask`) echo nothing: the caller (`permit.Barrier`) commits the
descriptive outcome notice instead, naming the scope of the grant (this call,
this session, or auto), so one source of truth records what happened and echoing
the prompt plus label would only duplicate it.
The same rule lets a `Pick` opt out via `Silent`, which `/model` sets so the
picker does not commit its own summary. Interactions **queue in arrival order**
rather than being refused, because parallel tool calls will each want to ask
something and denying them for being simultaneous is the wrong default.
Resolution is race-safe: a cancellation racing a keystroke settles on whichever
arrived first (only the winner commits its summary or dequeues), and `Close`
resolves everything outstanding with `ErrCancelled`. A caller must trust that
settle rather than assume its own branch won, because when ctx and answer are
both ready Go selects at random. An answer given in the same instant survives.
Only a resolution **with nil error** commits. A cancelled interaction records
nothing, because the row under the cursor is not a choice the user made. An
agent-initiated question is the deliberate exception: Esc is
*declined to answer*, resolved normally, so the decline is recorded.

An **approval dialog** (`OpenDecision`) is an interaction with a caller-held
handle: `Wait` blocks for the answer, `Resolve(index)` settles it from the
caller, and `Close` abandons it. The first to resolve wins (whether that is a
keystroke or an external resolver such as the permission classifier or a mode
cycle), and the loser reads nothing. The subject sits above numbered options: it
**wraps** rather than clips, is **never** passed through `renderMarkdown` (tool
output belongs in the trap-free `Output` path, see Traps), and whatever does not
fit is reported by a dim overflow marker, since an incomplete subject must never
look complete. Number keys select directly up to the last option, `Esc` cancels,
returned as `ErrCancelled` so the caller decides what it means (for approval,
deny). Where no live block exists (plain mode) the handle's `Wait` reports
`ErrNoUI`, and a caller can still resolve or close it harmlessly.

An approval dialog never steals focus from an editor draft: the prompter's
`Hold` runs before `Open`, so while a message is being composed the dialog
waits behind its own `approval Ns` countdown segment and raises only once the
user pauses, clears or submits. What the hold gates (the human prompt only,
never an AI decision), when it releases and why classification still runs
during it are specified in `agent-loop-design.md`. Here it is one deferred
interaction raise plus that countdown segment.

Plain mode has no live block and `readLines` already owns stdin, so a prompt is
written to history and the answer is taken from the message queue. Reading the
same queue the caller reads is what makes it race free: a plain mode prompt is
only ever opened from the message loop, so nothing else is reading while it
waits. Registering a side channel instead loses the race whenever input is piped
rather than typed.

An **agent-initiated question** (`Ask`) reuses the same interaction layer with a
different payload: multi-line prompt text and either free-text entry or a small
set of offered options. It queues behind other interactions in arrival order
rather than pre-empting them. `Esc` is *declined to answer*: reported as an
ordinary result (`Answer{Declined: true}`), never an error that would abort a
turn. Against a closed UI (no one can be asked) `Ask` returns `ErrNoUI`
immediately so a non-interactive run is never blocked.

Options are never the only way out. `Ask` appends a **chat row** ("Chat about
this") below them, and taking it returns `Answer{Chat: true}` with the reply in
`Text`, kept distinct from a choice because a user who liked none of the options
must not have their reply read as picking one. In plain mode any line that is
not an option number is the chat reply.

Prompt text, options and the typed reply all **wrap** to the width instead of
being clipped, and all three stay inside the interaction height budget.

The free-text modes take an optional `Completer`. Settlement is the prompt row's
machinery, not a copy of it: both settle a Tab through one shared `applyTab`
(fill, listing, spend), so fill-or-list behavior cannot drift.

Key decoding rules that must hold:

- A lone `Esc` is indistinguishable from the start of a longer escape sequence,
  so it is held for a short timeout before being reported. Without that there is
  no cancel key at all. A head that could still grow into a bracketed-paste start
  (`ESC[200~`) waits for input instead, because dropping a split header would
  decode the paste body as ordinary keys and a `\r` inside it submits mid-paste.
  The hold bounds itself: any further byte completes, extends or breaks the match.
  When the timer fires on a truncated sequence the whole remaining buffer is
  dropped, so only a genuine lone `Esc` is reported.
- `ESC <byte>` with an unrecognized second byte consumes the `Esc` alone so the
  second byte decodes on its own. The string sequences (DCS, SOS, PM, APC), like
  OSC, are consumed whole: a reply payload is never editor input.
- A closed input stream emits no editing keystroke, and only the literal EOF byte
  decodes to an end-of-file key, so an external EOF never races with typed text.

## Wrapping policy

Every committed line carries a `lineFlow`, set by whoever produced it rather
than inferred from its text:

- **`flowReflow`**: prose. Emitted as one long logical line. In inline mode the
  terminal wraps and reflows it, while in alt mode `wrapLine` handles it with a zero
  hang. Headings, paragraphs and thinking output.
- **`flowWrap`**: carries alignment (leading spaces, list markers). In inline
  mode it is emitted as one logical line exactly like prose: the terminal wraps
  it flush-left, reflows it on resize in both directions, and selections carry
  no fake continuation indents. In alt mode `wrapLine` breaks it on word
  boundaries and indents continuations to align under the text, since alt owns
  the re-layout on every resize. Code blocks, diffs, list items, blockquotes and
  raw tool output.
- **Tables, thematic breaks and dividers travel as intent, not text**
  (`histLine.table`, `histLine.rule`, `histLine.divider`) and are laid out at
  the width in force every time they are drawn, so alt mode re-lays them on
  resize. A table or break nested inside a list or quote cannot carry intent
  through the enclosing block's text, so it is laid out once at commit width and
  merged into the block's `flowWrap` lines.

The trade: inline gives every text line to the emulator, so it reflows in full
form and copies cleanly, but an overflowing continuation wraps flush-left: an
indent on the continuation would require us to choose the break point, which
would freeze the line at commit width and fragment copies. Tables and rules are
the exception: wrapping a table garbles it outright, so they keep the width they
were laid out at until they scroll away (drawn one column short of the edge, the
same deferred-wrap precaution as live rows). A layout that cannot fit its width,
be it more columns than the border overhead allows or a glyph wider than its
column, clips to that width instead: an overflowing row would wrap and garble.

A streaming preview must be wrapped by us, since a live row is exactly one
terminal row, so it wraps by the rule its commit will use or the block visibly
re-flows as it lands: hard-wrap under inline (matching the terminal's break at
the column with no word preference and no hanging indent) and `wrapLine` under
alt. It also reserves the blank separator the commit opens with, which is
consumed into the committed chunk. Two differences survive: the block is
composed a column short (rule 3), so a continuation may gain the character that
column held back, and an open fence stays unhighlighted until it commits.

The flow travels with the line because guessing it from the text was wrong:
prose legitimately starting with `-`, `+`, `@` or a box drawing rune was
misclassified and silently stopped reflowing.

Every `histLine` is a single logical line: each renderer writes one row per
line, so an embedded newline would silently corrupt the layout (displayWidth
measures `\n` as zero columns). Producers split already, and `commitHist` enforces
the invariant by construction (`splitHistLines`) so a future producer cannot
break it.

Wrapping operates on cells (grapheme cluster + active SGR state), so it never
splits a cluster, never miscounts an escape sequence as width, and reopens the
active style on each continuation row. Table cells reuse the same machinery so
wrapped cell text keeps its styling. Column widths come from content and are
shrunk (widest first) when they would overflow, never dropping data.

### The output head (`output.go`)

Tool output reaches history through one mechanism shared by streamed `bash`
output and a finished tool's `Display`, so both render identically instead of
one flooding scrollback while the other shows nothing. An `outputHead` commits
only the first few whole lines (the head), and everything past it is counted, not
shown, and collapses into one dim indented summary row naming the elided line
count and byte size at call end. Sizes go through `strutil.HumanSize`. The head uses a `lineBuffer`, so
an escape sequence or partial line is never split across the boundary.

- **Streaming** (`UI.Output`) feeds the head incrementally, and while more than the
  head is pending it also refreshes a transient keyed activity row (keyed by the
  call, naming the call's own tool and its accumulated size), so long output
  still shows movement.
- **A finished tool** sets `ToolResult.Display`, which the `ToolStart` done hook
  runs through a throwaway `outputHead` for the identical head-plus-summary
  treatment. A tool must therefore either stream or set `Display`, never both.
- **The head belongs to one call, keyed by its id** (`UI.runs`, a `toolRun` per
  in-flight call), not to the UI and not to a turn. Every entry point carries
  the call id: `ToolStart(id, name, label)`, `Output(id, delta)`,
  `SetOutputFull(id)`, and the done hook closes (flush + summary) only its own
  call before committing its result. Overlapping calls are normal: a staged
  `!`/`!!` shell streams from the `Stager`'s goroutine while an agent turn runs,
  so one shared head would let each `ToolStart` reset the other's stream.
- `EndOutput` at turn end is the safety flush for the calls a turn owns, and it
  **skips full-mode runs**. `Flush` never waits for an excluded `!!` run, so one
  can still be streaming at `TurnEnd`, and closing it there would commit a collapse
  row mid-stream and reopen the tail as a second, nameless, capped head. A full
  run has no collapse row or activity row to clean up, its own done hook flushes
  it, and leaving it open is what keeps its glyph animated while it runs.
- The newest **named** running call (`UI.toolLabel`) drives the spinner colour
  (`SpinnerTool`), and a run created by output arriving ahead of its header does not
  alter it.
- **Full mode**: user-initiated `!`/`!!` shells are the one exception to the
  head-plus-summary rule. The stager opens them through `Sink.ToolStart` with
  `full` set before the header is drawn, so output racing the header is never
  capped, and the head is created on demand by whichever arrives first. With
  `outputHead.full` set, every line is committed to history and no summary or
  activity row appears: the human sees everything they ran. The flag lives for
  one call: ending it retires the run, so an agent bash call alongside it
  truncates normally.

The model still receives the full unmodified `Content`, and only history is elided.

## Content rendering

### Markdown

`goldmark` parses (with the GFM extension), and we walk the AST ourselves in
`markdown.go` rather than registering a `NodeRenderer`, which gives control over
indentation and lets table nodes be collected into `mdTable` for `layoutTable`.

Glamour was rejected deliberately: it pulls goldmark + chroma + lipgloss for
about 20-30 modules, and it hard wraps to a fixed width, which fights the
requirement that the terminal reflow prose.

The supported block and inline elements and how each renders are listed in
`features/tui.md` ("Markdown rendering").

Nested inline styles are handled with a style stack: closing an inner span emits
a reset then reopens the ancestors, so bold containing a code span does not lose
its bold on exit.

Fenced code is syntax highlighted. See "Syntax highlighting".

### Syntax highlighting

`highlight.go` lexes a fenced block with `chroma` and formats it with chroma's
TTY formatter, so the colours arrive as SGR inside `histLine.text` exactly like
every other role. No renderer knows this happened: highlighted code follows the
same "history keeps the bytes it was written with" rule as the rest.

Which style is used is the palette's choice (`Theme.CodeStyle`), so highlighting
tracks the theme rather than fighting it. The rules that must hold:

- **`Theme.Code` is the fallback, and it must stay reachable.** Highlighting is
  skipped for an empty `CodeStyle` (below `Color256` chroma snaps every token onto
  the 8 ANSI hues), an unlabelled or indented block, a language chroma does not
  know, a lexer that colours nothing (`text`, `plain`), and a block whose
  highlighted row count does not match its source line count. Each renders exactly
  as unhighlighted code, which keeps the `ColorNone` goldens honest.
- **One row in, one row out.** Row accounting is exact (invariant 2), so the active
  SGR is closed and reopened at every line break and closed again on the last row,
  since chroma does not promise a trailing reset and an open SGR would bleed color
  into whatever follows the block.
- **Token backgrounds and the style's base foreground are stripped.** A block
  carries no shade of its own, and dropping the base foreground keeps code at
  prose weight.
- **The live preview is not highlighted** (`renderPreview`). An open fence is
  re-rendered on *every* delta and chroma's lexer costs far more than goldmark's
  parse, and colours would churn as truncated strings resolve. Highlighting runs
  once, at commit, when the fence closes and the content is final.

### Diffs

`go-udiff` computes the change, and `diff.go` renders it **git shaped**. A file
header (`path +N -M`), then one `@@ -a,b +c,d @@` hunk per changed region with
three lines of surrounding code, matching git's default. Whole-file rendering
is rejected: reprinting a large file around a two-line edit buries the change
it is meant to show.

Every row carries a right-aligned line number and a gutter marker (` ` for
context, `-` for deletions, `+` for additions). Changed lines are marked by
**foreground colour and the marker only**, with `DiffHunk` as its own hue so a
hunk boundary reads as a separator rather than more content. No background
shading: it reads as noise and forces padding every line in a run to a common
width. Paired deletion/addition runs additionally get **intraline** emphasis in
reverse video, applied only when the two lines are similar enough that unrelated
rewrites are not turned into confetti. The on-screen shape is in
`features/tui.md` ("Markdown rendering").

**A diff is committed before its call is vetted, not after it applies.**
`guardedTool.Execute` (`pkg/tools/registry.go`) renders any `Previewer`'s
`Change` through `Output.Diff` ahead of the guard chain, so the record shows
what was requested and an approval dialog opens *below* the full diff instead of
repeating a truncated copy inside itself. `DiffSummary` gives the dialog its
one-line subject (`path +N -M (shown above)`).

Consequences that must hold: it renders once per call (before the guard loop,
not inside it). It renders in every permission mode, including the ones that
never prompt, and a denied or failed call still leaves its proposed diff in the
record, followed by the denial summary or error notice.

### Semantic styling

Meaning is carried by style, not by prefix characters, so it survives wrapping.
`style.go` defines the roles. A `Theme` crosses two choices: the colour profile
(truecolor / 256 / 16 / none) and a **palette**: a named hue table built for a
light or a dark terminal background. `NewTheme(profile, palette)` is the only
constructor, and `ColorNone` returns the zero theme whatever the palette: a
palette only ever changes *which* SGR bytes are produced, never *whether* any
are.

**Choosing a profile.** `DetectColorProfile(want, env, isTTY)` mirrors
`ResolveMode`, and resolves in that order:

1. Not a TTY, or `TERM` empty or `dumb`, gives `ColorNone`. A terminal that
   cannot render escapes outranks whatever the user asked for, exactly as it
   does for the paint mode.
2. `want` when it is not `ColorAuto`. This is `ui.color`, so a user on a
   terminal we classify badly can name the depth outright: `256` to get
   highlighting on an unrecognised `TERM`, or `none` to turn colour off
   entirely. `ColorAuto` is the zero value, so an unset `Options.Color` detects.
3. A non-empty `NO_COLOR` gives `ColorNone`.
4. Otherwise env: `COLORTERM` of `truecolor`, `24bit` or `direct`, or a `TERM`
   ending `-truecolor`/`-direct`, gives truecolor. A `TERM` containing `256` or
   `direct` gives 256, and anything else gives 16.

Unknown terminals stay at 16 deliberately: we never emit a depth the terminal
has not claimed, and `ui.color` is the escape hatch for anyone that costs.

**`NO_COLOR` is honoured but not documented**, and the ordering is the whole
point. It is a community convention (no-color.org) rather than a standard, so it
is not a surface worth committing to in the README, but it is widely enough
honoured that dropping it would silently re-colour the terminal of anyone who
exports it globally, and `pkg/tools` relies on the same convention outbound
(`NO_COLOR=1` on every child tool process). Sitting it *below* `ui.color` lets a
user with `NO_COLOR` exported still turn colour back on for ajent alone. Do not
"clean up" the read as unexplained, and do not promote it to documented.

Eight palettes ship: `dark`, `dark-cool`, `dark-warm`, `dark-muted` and the four
`light` equivalents. `dark` is pinned byte-for-byte by a golden test, so an
existing user never sees their default palette change. Each role resolves a
`hue`: a 256 index with its 16-colour fallback, so both depths move together and
light palettes can drop basic cyan, which is unreadable on white. Attributes
(bold, dim, italic, reverse) are identical in every palette and live in
`NewTheme`. A palette also names the chroma style its fenced code is highlighted
with (`Theme.CodeStyle`), resolved by `highlight.go` and empty below
`Color256`.

Adding a role means a field on the hue table, a value in each palette and a
line in `NewTheme`. An invariant test walks that table by reflection and fails
on any hue outside the valid range, so new roles are covered automatically. Do
not replace it with a hand-listed set.

**Choosing a palette.** `ui.theme` holds the name. Background detection
(`COLORFGBG`, else an OSC 11 query with a short timeout) feeds only the first-run
picker: after the first answer the palette is a plain name in user config and the
terminal is never queried again. Detection failure offers every palette rather
than guessing. The role table lives in `style.go`.

Terminal replies such as the OSC-11 answer are decoded into their own channel,
like the DSR resize barrier, so an unsolicited reply never reaches the editor.

**Restyling is forward-only.** `UI.SetTheme` recolours the live block and
everything committed after it, but `renderMarkdown` bakes SGR into a
`histLine`'s text bytes, so history already on screen keeps the colours it was
written with until the next start. Storing roles instead of bytes would fix
that, a renderer-wide change for content the user has already read, so the
`/settings → Theme` row states the limit instead. A resumed session applies its
palette *before* `session.Replay`, so restored history is baked with the palette
that session chose.

## Unicode

Widths and cursor movement stay `uniseg`-correct throughout: non-ASCII text
goes through grapheme clusters, so wide scripts, combining marks, emoji with
skin tone modifiers and ZWJ sequences are each treated as one unit of the
correct width. Printable-ASCII runs skip that pass with an equivalent
byte-per-column shortcut, which is exactly what uniseg returns for them.
A family emoji is one cluster of width 2, and both the precomposed and
combining forms of `é` are width 1.
Wrapping never splits a cluster, and `truncateDisplay` never cuts one in half.

Every glyph we choose ourselves is pinned to the width its layout budgets for,
because a per-glyph miss on a glyph repeated to fill a row becomes a whole row
of disagreement that the one-column slack (rule 3) cannot absorb. The rule char,
the markdown markers and table borders, the context bar cells, the history
markers and every spinner frame have a width assertion in the test file beside
their constant. Loops that advance by measured width (`wrapLine`,
`wrapCellLine`, `truncateDisplay`, `paintCaret`, `editor.layout`) advance on
cell count as well, so a cluster measuring zero columns cannot stall them.

Two width exposures are known and deliberately **not** handled.
`RUNEWIDTH_EASTASIAN` is a user setting rather than a property of the text, and
nearly every glyph here (`─ ▏ ▓ ░ • · … ┌┬┐│` and the braille spinner) is East
Asian Ambiguous, so honouring it would have to come with an ASCII fallback set:
measuring correctly on its own only converts a mismeasured rule into one that
genuinely wraps. The same fallback set is what a non-UTF-8 locale would need, so
both are deferred together.

## Life of a message

```
agent (or demo) -> UI.Text("...delta")
  -> buffer until a markdown block closes      splitCompleteBlocks
  -> renderMarkdown: goldmark AST -> []histLine  markdown.go
  -> UI.commitHist: expand tabs, sanitize rows, track section gaps
  -> renderer.commit([]histLine)
       inline: erase live block, write lines, redraw block below
       alt:    append to buffer, re-render the frame
```

The live block is rebuilt separately by repaint, which composes `notice? +
thinking* + streaming* + search? + completion? + activity* + queued*
+ (input | interaction) + status rows`. Anything that changes the input, status,
tool or activity state calls repaint.

The ordering constraint worth recording: **repaint before commit** (invariant
3). A tail still buffered
repaints again afterwards so its preview reserves the separator the commit made
necessary.

Thinking follows the same shape: completed logical lines commit to history while
the pending partial line renders live above the reply preview (raw text, not
markdown-rendered), bounded by a preview cap and yielding by the room rule that
keeps only tail rows. `TurnEnd` flushes unterminated thinking and reply text: an
interrupt delivers no block-end events, and an unflushed tail would linger in
the preview and merge into the next turn's first delta.

Activity renders into whatever height remains after the status block and one
line of editor, so on a short terminal it yields first. Status is computed
before those budgets so row accounting stays exact.

### Finding the live block again after a resize

Inline mode redraws by erasing the live block and writing it again. Committed rows
belong to the terminal and are never re-rendered (invariant 1), so the only
question is where the block starts. **The cursor is already there**: every draw
parks the cursor on the block's first row, so `eraseLive` is `\r` + `eraseBelow`
with no row arithmetic, immune to emulator reflow, width disagreement and a resize
landing mid-frame. A reflow keeps the cursor on the first cell of its logical line.

The rules that keep that true:

1. **The caret is painted, not parked on.** The terminal cursor is hidden for the
   whole session and `paintCaret` reverses the cell under it, in both renderers,
   which frees the cursor to sit where the erase needs it.
2. **Every live row is exactly one terminal row.** Caller text is sanitized at
   every boundary: line breaks and tabs fold to spaces, remaining controls drop,
   only complete non-private SGR survives. A motion sequence would move the park
   inside the block.
3. **The live block never fills the last column.** Repaint composes every row one
   column short, with extra slack on activity rows, because a row ending in the
   last column leaves the cursor in deferred-wrap state and emulators disagree on
   where the next byte lands.
4. **The park counts only what it is writing, at the width in force now.** It
   never counts rows the emulator may have reflowed and re-reads size after
   composing. The write is gated on an atomic resize flag plus a generation
   counter raised without the lock: streaming holds the UI lock across parse and
   highlight, so a gate taken under the lock would not gate, and a baseline
   captured per frame would turn a signal landing mid-compose into its own
   frame's settled generation. A frame is therefore judged against the
   generation the last settled redraw caught up with. One window is accepted:
   a frame between the emulator's reflow
   and our SIGWINCH erases from wherever reflow moved the park, and nothing
   closes it without predicting signal delivery.
5. **The live block never exceeds the screen.** A taller block scrolls as it
   draws and strands its top rows in scrollback where no erase reaches. Every
   producer budgets itself against remaining rows, the streaming preview yields
   hardest (keeping its tail and marking the dropped head), and `repaint` clamps
   last.
6. **The settled redraw waits on a terminal barrier.** After a burst it holds
   drawing until a DSR status reply proves the reflow finished (with a grace for
   terminals that never answer) and one more quiet grace passes, both
   generation-checked so an older burst cannot release a draw. `Close` flushes
   whatever is still deferred.
7. **The live block diffs against its previous frame.** Unchanged rows are
   skipped, with a full redraw on a width change, a row-count change, an
   invalidation (commit, suspend/resume, `clearHistory`) or periodically. A stale
   row inside the live block heals on the next redraw, whereas a stranded row
   above it is committed content nothing can reach.
8. **The park is ground truth until a shrink retires it.** Narrowing or a shorter
   screen can retire the park into scrollback, so the settled redraw queries a
   cursor-position report and, when the block would end above the last screen row,
   re-anchors by padding with newlines, never a write to an address (invariant 1).
   Both dimensions count as a shrink, an equal-size settle re-anchors too, the
   reply must belong to this settle, and a pad lives exactly one draw. The probe
   is additive: a terminal answering DSR but not CPR degrades to the pre-CPR
   behaviour. This fixes the on-screen anchor only. Rows retired into scrollback
   stay unreachable, the accepted price of native scrollback.

### Why inline does not re-render committed history on resize

**We cannot know where committed rows sit after an emulator reflow.** Widening
pulls scrolled-off rows back on screen while hard-laid tables and rules stay put,
so a row count computed from the new layout never equals physical separation. A
full viewport redraw destroyed whatever was above the session, an absolute
repaint of visible rows corrupted scrollback once scrolled up, and a relative
climb bounded by emitted rows broke on widening. Only the live block's top (the
parked cursor) is ground truth, so inline leaves every committed line exactly as
it landed and never rewrites one. Structural content keeps full-form fidelity by
handing wrapping to the emulator: every text line goes out as a single logical
line, while genuinely two-dimensional content (tables, rules) keeps its hard
layout and committed width until it scrolls away.

### Rewind and resume replay the branch, not erase scrollback

The other place committed rows look like they move is a **rewind** (double-Esc
onto an earlier context-tree point) or a **resume** (`--continue` / `--resume`).
Both route through the same manoeuvre in the front end: rebuild agent state from
a branch head, then call `ui.Reset()` and drive
`session.Replay(branch, tuisink.New(ui))`. Two distinct things happen, and they
must not be conflated:

1. **Nothing above is erased.** Inline's `clearHistory` emits only `\r` +
   `eraseBelow` from the parked cursor (near the bottom of the viewport when
   content fills it), so it clears the live block, never committed history or
   native terminal scrollback. Rows that have scrolled off remain untouched and
   fully intact: scrolling up still shows them.
2. **The restored branch is re-submitted as fresh committed lines.**
   `session.Replay` walks
every entry in the branch and emits sink events (`TurnStart`, `UserPrompt`,
`Text`, `ToolStart`, ...) which render *again* below whatever survived. So a
rewind does not replace scrollback, and it appends a second, condensed rendering of
the restored context.

The front end commits a **divider** (one solid full-width band, `ui.Divider()`,
in the theme's `Divider` style, reverse video) *before* replaying, so where
restored history begins is obvious when scrolling up past it. It is committed on
a **rewind**, not at startup: a resumed session opens onto a fresh screen whose
only content is that same restored branch, so there is nothing above the replay
to mark off, since a rewind lands below already-committed rows, where the boundary
must be visible. The divider is a `histLine.divider`, drawn to the width in
force like a thematic break, and with color disabled it falls back to a thin rule.

For a **large session** (`rewindDeferThreshold` tree rows) the rewind picker
opens alt mode with history repainting deferred: while the cursor moves, only
the live block is redrawn and committed rows stay exactly as they were. This
keeps arrow-key navigation over many messages from re-emitting every retained
line per keystroke, and the restored context still replays once on selection (the
full `Reset` + `Replay` below). Any change to history itself, whether a commit,
a resize or a live-row count shift that would move it, falls back to a full
paint, so deferral only ever skips frames where committed content is genuinely
unchanged.

The result is that scrolling up reads continuously (because nothing was deleted)
while the live area shows a fresh copy of the branch. This is why a restore can
look both "unchanged above" (native scrollback) and "rebuilt below" (the
replay). The two layers are independent.

Replay rendering differs from live output in ways that matter for fidelity:

- **User prompts render their words.** `session.Replay` emits each prompt's text
  through `TurnStart(Input.Text)` *and* `UserPrompt(text)`, and
  `tuisink.UserPrompt` routes it to `ui.UserEcho`, the same path a live session
  uses at submission time, so restored context shows user prompts above their
  replies. The `TurnStart` itself only lights the working spinner, and its text is
  carried by the separate `UserPrompt` call.
- **Thinking is dropped.** Replay opens with `ReplayOptions{}`, so
  `opts.Thinking` is false and the `llm.ThinkingBlock` branch never fires. This
  is deliberate: thinking reads as noise on a restore.
- **Tool calls render headers plus their result bodies.** Each `ToolCallBlock`
  becomes `sink.ToolStart(...)` (a header via `ui.ToolStart`) and its matching
  tool-result message is handed to that call's completion hook with the full
  body as its display text (`foldResults` → `toolBody`). The commit path runs
  through the same output-head / collapse rules live streaming uses, so only the
  first few lines reach history and the rest fold into a count summary: bodies
  replay without unbounded scrollback.
- **Assistant text replays verbatim** through `Text`/`EndText`, so replies
  survive intact.
- **Injected context renders as its own block.** A message marked `replayed`
  (staged `!` output, a plan kickoff, a barrier note) redraws with the label as
  its first line and the body beneath it, collapsed through the normal
  output-head rule, without opening a turn. Live steering echoes (`InjectContext`)
  paint that same shape where the note lands, so host, replay, resume and every
  attached surface render one entry identically.

The design intent: a restore reproduces the committed history (user prompts,
tool headers with their bodies, injected blocks, and assistant content) minus
thinking only. Dropping thinking is accepted as noise on a restore.

## Input

`input.go` turns bytes into `key` values: printable runes, control keys, arrows,
Home/End/Delete, PgUp/PgDn, Ctrl+Z and bracketed paste. The editor change
callback fires with the current text on every edit, and pkg/app feeds it to token
accounting and as the typing signal for the boundary hold, so an unfinished
draft keeps that boundary open. Escape-sequence decoding is a pure function over
a byte slice plus a goroutine feeding a channel, so it is testable without a
terminal.

Teardown never waits on the input source. The loops that feed the UI (`readKeys`,
plain mode's `readLines`) select on `done` and own the `Messages` close, while
every blocking read lives in a disposable pump (`inputReader.pump`, plain mode's
`pumpLines`). `Close` expires the source's read deadline to free a parked pump;
a source without deadline support (an unpollable file, an `io.Pipe`) leaves that
pump parked until the source ends. Either way `Messages` closes.

SS3 (`ESC O <x>`) maps only a safe subset: the four arrows plus Home, End and
keypad Enter, and `p`-`y` are deliberately absent because tcell reads them as
PC-keypad navigation rather than digits. A bare `CSI R` is a cursor report here
while it is F3 elsewhere. There is no F-key type, so the parameterless branch
stays ignored.

Mouse reporting is deliberately not enabled: it would buy wheel events at the
cost of the terminal's own text selection for the whole session.

`editor.go` is the buffer. Positions are grapheme-cluster indexes, not bytes or
runes. Text enters cells only through normalization (`normalizeInput`): CRLF and
lone CR fold to one LF, tabs expand so cell width matches the painted columns,
invalid UTF-8 re-encodes and remaining control bytes drop, because a terminal
acts on those and one surviving in a cell would desync caret math from what
paints. `sanitizeRow` at the render boundary stays as the backstop for text that
reaches rows without passing through the editor. The editor owns its own layout
(display rows plus the caret's row/column), and painting and caret movement
derive from that one layout. Wrapping is purely visual and leaves `Value()`
untouched, so submitted input never gains newlines. Only the prompt editor swaps
its marker for a leading `!`, so a question reply beginning with `!` keeps the
marker and wraps identically for painter and arrows.

Clear and the kills keep a one-level snapshot that Ctrl+Y restores. Any other
buffer change drops the snapshot rather than letting a later restore clobber
newer text, and a kill that removes nothing leaves an older snapshot alone.

The key table is in `features/tui.md` ("Keys at the prompt").

The submit and newline keys are configurable via `ui.keymap` (see
`features/config.md`, "UI"). The decoder tags each line-ending key with a canonical
physical name (`enter`, `ctrl+j`, `alt+enter`), and the editor resolves that name
against the keymap to decide whether it submits or inserts a newline. The same
resolution drives the prompt field and the free-text answer editor of a
question, so a remapped `enter` is a newline in both. A confirm or option-select
surface (an option list, the permission barrier, a search or completion overlay)
still takes the decoded `enter` to accept, so remapping `enter` to a newline
cannot strand a confirmation dialog.

An **open completion menu** (`/` commands and command arguments) holds the
keyboard until resolved. The top candidate is highlighted from the moment it
opens, `↑`/`↓` cycle the highlight and mark the selection *moved*, and `Tab`
accepts the highlighted candidate (it is Tab's target, not Enter's). `Enter`
on a moved selection accepts-and-submits in one press, otherwise it submits
the line as typed, so an open menu never swallows a send. Any key that
reaches the editor (a character, Backspace, or a caret move) drops the
*moved* state, so Enter then sends what was typed rather than re-applying.
`Esc` dismisses without inserting.

A paste over a size threshold does not land in the editor: its content is stored
on the UI and a marker naming the paste is inserted instead, expanded back to the
full text at submit. The same path covers terminals that never bracket, such as
selection pastes through tmux or screen: bulk unbracketed keystrokes coalesce
into one paste event in the reader, while typing replays untouched. The marker
carries a per-session counter, entries are kept for the whole session and
expanded oldest first, so a recalled prompt still resolves and nesting is
deterministic. When a capped paste delivers its body (`key.partial`), the reader
stays inside the paste and drops the tail up to and including the terminator,
keeping only the bytes that could still begin one. The bulk-run cap does the
same without a marker: unbracketed input promises no terminator, so the tail, a
raw Ctrl+C included, drops whole until the run goes quiet for the stall window,
and only then does normal decoding resume. That is the trade: an interrupt typed
into a still-streaming capped run lands only after the run goes quiet. Decoding
that tail as ordinary keys is what let a `\r` in a pasted file submit the prompt
mid-paste.

Keys that resolve to nothing are emitted as control events so the host decides
their meaning. Shift+Tab and Shift+←/→ are special: they reach the control
channel even while an interaction or overlay owns the keyboard, because changing
a permission mode with a prompt already on screen must work. The front end
maps them onto cycling the barrier forward or back, which re-evaluates any open
approval dialog under the new mode and cancels any classification the old mode
still had racing it, so the user answers by hand. Ctrl+X is out-of-band the same
way while an interaction owns the keyboard (`ControlCopySelection`). When idle it is
swallowed.

The clipboard split follows Ctrl+V's image read: `pkg/tui` reports the gesture
and exposes the highlighted row's payload, never spawning a backend, and the write
runs in `pkg/app` through `pkg/clipboard` (`features/tui.md`, "Scrollback and copying"). An
OSC 52 write bypasses every renderer, so `pkg/app` routes it through
`UI.TerminalWriter()`: a sink whose writes take `u.mu` and emit via the renderer,
the same lock every frame write holds, so the escape can never interleave with a
frame (invariant 4). It refuses with `ErrTerminalClosed` after `Close` (invariant 5).

**Ctrl+R opens a reverse history search** over one merged recall source, drawn as
an in-place live-block overlay above the editor rather than an interaction or a
modal picker, so a slow scan never blocks input and its pure logic lives separate
from the UI. The keys are in `features/tui.md` ("History recall and search").
Accepting places the caret on the match, not at the end of the recalled line,
falling back to the end of the text when it cannot be located.

Plain ↑/↓ are **cursor-first** for multi-line prompts: they move the caret across
visual rows and touch history only at the buffer's edges. The recall source is
two-scoped: Ctrl+R searches the workspace-wide set (typed lines plus recorded
prompts across sessions), while plain ↑/↓ walk the open session's own prompts when
the host installs that list, falling back to the search set when it is absent or
empty. The editor's in-memory history applies only when no recall source is
installed. Browsing is fragile by design: every buffer replacement that is not
itself a recall step (a sent line, an accepted search match, a clear, a Ctrl+Y
restore, a host-driven fill) disarms it, so an arrow at a buffer edge can never
restore held state over fresh content. The first edge arrow **loads the recall
list off the key loop**, since the source may scan transcripts: the press arms an
async load, arrows fall back to editor history until it lands, a generation guard
drops a delivery that raced a reset or source swap, and the list caches for one
navigation episode only, retired when a prompt paints.

## The demo

The TUI is exercised by a real agent loop against a scripted model server.
`ajent-demo` (root module, `demo` build tag) points its own `AJENT_HOME` at a
temp dir and spawns the sibling `bin/ajent-demosrv`, which speaks
chat-completions SSE and plays a script of real tool calls. Nothing
is simulated below the wire, so every renderer path runs on genuine turns.

## Testing

The two distinctive harnesses are what make the renderer and resize paths
assertable without a real terminal or `time.Sleep`.

**The VT emulator.** There is no real terminal in CI, so it implements a rune
grid, cursor and scroll region with correct **deferred wrap** semantics (a rune
at the right margin does not wrap until the next printable byte) and
**soft-wrap reflow**: resize joins continuation rows into logical lines and
re-wraps them at the new width, the way a real emulator does. Renderer tests
assert on the rendered screen rather than raw escape bytes, which is what makes
layout bugs visible. It models every sequence this package emits *and* caller
text may carry, because a sequence silently ignored cannot be told apart from one
stripped. The corruption regressions pin that inline never emits an absolute
cursor address.

The pty harness is for end-to-end checks: Linux opens `/dev/ptmx`, runs the UI
against the slave and drives a real emulator from the master, with only the
origin of SIGWINCH synthetic (the slave is not a controlling terminal, so the
test raises it on itself). The resize path needs no sleep: the test answers the
emulator's DSR probe, then waits for the settled redraw.

**No pty test may call `t.Parallel()`**: signal delivery is process wide, so two
live UIs would answer each other's SIGWINCH.

## Traps

Things that look fine and are not:

- **Do not use a DECSTBM scroll region.** It suppresses reflow on resize in at
  least some emulators, and under tmux a margined region may not feed scrollback
  at all. This was the original design and the source of the worst bugs.
- **Do not measure with `len()`.** Use `displayWidth` (ANSI aware) or
  `uniseg.StringWidth`. Use `graphemesOf` for cursor movement.
- **Do not send tool output through the markdown renderer.** `--- PASS` parses
  as a thematic break and `=== RUN` as a setext heading. Use
  `Output`/`EndOutput`.
- **Do not emit `ESC[2J` or `ESC[3J` in the main screen.** That is what destroys
  scrollback in tmux and VS Code.
- **Do not put caller text in a live row without `sanitizeRow`.** A newline or
  tab makes the terminal use columns and rows nothing counted, so the cursor
  parks inside the block instead of on top of it, and an escape sequence moves the
  cursor outright. `composeRows` sanitizes every row for you, so do not add a draw
  path that skips it.
- **Do not pad to a width measured on a different string than the one drawn.**
  Sanitize, then truncate, then pad: folding changes a string's width, so padding
  computed over the raw text is arithmetic on a string that no longer exists by
  draw time.
- **Do not send caller text to history unsanitized.** Tool output streams raw
  bytes, and `cat` of a file containing `ESC[2J` would fire the no-full-erase trap
  through caller data. Sanitize at commit (`commitHist`) keeping SGR, so colored
  tools still read and motion/screen escapes never reach the terminal. A table
  commits as a structured line with empty text and its cells bypass that funnel:
  they are sanitized where they are built (`buildTable`), which covers every
  renderer that lays them out later. Plain mode is the exception downstream: it
  strips even the kept SGR at its own renderer (`plainRow`), because a pipe
  interprets no escapes at all.
- **Do not add an unbudgeted row to the live block.** Anything that grows with
  content rather than with the terminal must yield to the rows below it.
- **Do not leave the terminal cursor on the caret.** It is parked on the live
  block's first row so the erase needs no arithmetic, and the caret is drawn with
  `paintCaret`. Re-showing the cursor mid-session, or moving it to the caret,
  reintroduces the whole class of stranding bugs.
- **A gutter prefix does not survive terminal wrapping.** Prose is marked by SGR
  styling only (thinking is dim + italic), never by a per-line prefix, because
  continuation rows would lose it. `flowWrap` lines may still *lead* with a
  marker (it sits at the start of the logical line), but in inline mode their
  continuations wrap flush-left: only alt mode, which owns the breaks, repeats
  the indent.
- **Inline never re-renders committed history.** The whole
  erase path drives exactly one way of redrawing, the relative live-block
  redraw, and keep it that way.

## Extending

- **New output kind**: add a method on `UI` that formats, then calls `commit`
  with the `lineFlow` its layout needs. No renderer change needed.
- **New markdown element** or **new key binding**: a case in `markdown.go`, or a
  `keyType` plus a decode case in `input.go` and a case in `UI.applyKey`. An open
  overlay consumes keys before the editor.
- **A new highlighted language**: nothing to do, `chroma` resolves the fence's
  info string through its own lexer registry and aliases.
- **Third render mode**: implement `renderer` and add it to `newRenderer` and
  `ResolveMode`. The interface is deliberately small: `start`, `commit`,
  `setLive`, `resize`, `scroll`, `suspend`, `resume`, `close`, `size`.
