# Session design

How `pkg/session` persists an agent turn stream as an append-only JSONL
transcript, resume and retirement: `--resume`, `--resume <id|name>`,
`--session <name>` and `--continue`, and how it retires one with `--delete` and
`--delete-old`. The transcript is the source of truth: every state rebuild,
replay and rewind reads it back through a branch rooted at a head id. It builds
on the agent loop (`pkg/agent`) and feeds the TUI.

## What it is

A session is one conversation, persisted as an append-only JSONL file: one
`Entry` per line, nothing ever deleted. The file lives in a per-workspace
directory.

A session belongs to one agent, and nothing requires every agent to have one. A
sub-agent runs on an **in-memory session** (no transcript file, recorder, or
resume/rewind), so its only lasting trace is child spend rolled into the parent
ledger.

Goals, in priority order:

1. The transcript is the source of truth and survives any crash.
2. A session can fork: rewinding onto an earlier message starts a new branch
   while keeping every prior one reachable.

Goal 2 is what drove most of the shape below: branches, head cursors, and
the rewind picker all exist for it.

## The transcript format

One line per entry. An entry names its own id and its parent's id (except on the
root), a type tag drawn from a small set (session | message | compaction |
model_change | setting_change | notice | custom), a unix-millisecond timestamp,
and an opaque payload whose shape follows from the type.

`ParentID` is what makes forking possible: every entry names the one it extends,
so a transcript is not a linear log but a tree of branches.
`Branch(entries, id)` walks that chain back to its root and returns it in
order, stopping at the first missing parent id. It is the *only* read path
anything else uses, never raw file order. A dropped line ends a chain exactly
like a root does, so `BranchInfo` reports that id beside the chain and
`Branch` is the wrapper for callers that do not care.

The first line of every file is always a `session` entry carrying `SessionData`:
format version, cwd/workspace, the starting model key, and git branch/commit.
The version gate (`Read`) refuses a transcript newer than this build understands
with a classifiable error (`ErrNewerFormat`). Older or equal files are fine. The
refusal still returns the parsed entries, so identity survives: selection
classifies such a file as `Info.Blocked` and fills only the fields that identify
the file (id, name, timestamps), never branch-derived ones. Blocked rows stay
visible to every selection surface (`List`, `Find`, `FindNamed`, `NameConflict`)
so they can be named, deleted or explained, but no path may hand one to `Open`:
appending must never happen at all. `Open` enforces the refusal itself, so
even a direct open attempt leaves a blocked file byte-identical. Selection returns
the fact (`Info.Blocked`), and each entry point owns its own surfacing policy
(detailed in the resume table below).

### Entry types

| Type | Payload | Meaning |
|---|---|---|
| `session` | `SessionData` | first line of the file: version, workspace, starting model, git state, optional name |
| `session_name` | `NameData` | a name set or changed after creation (`/session <name>`). The newest one wins |
| `message` | `MessageData` | one appended message plus its stop reason and usage (assistant only). An `injected` flag marks system-provided user text that must not surface as a recallable prompt, and an `origin` string names a non-typed submitter (`controller`, see `control-design.md`) without changing how the message behaves |
| `compaction` | `CompactionData` | a context reduction recorded without deleting anything (see `compaction-design.md`). `Head` holds the composed checkpoint when one was recorded and replays as-is, absent on older transcripts |
| `model_change` | `ModelData` | a `/model` switch, by canonical key and reason |
| `setting_change` | `SettingData` | one setting change. The key is a config dotted path (e.g. `reasoning`, `tools.enabled`) and the value its JSON. A JSON null marks a reset: the override was cleared, so replay returns that domain to its unrecorded state instead of applying it |
| `notice` | `NoticeData` | a user-visible notice worth replaying on resume |
| `custom` | `CustomData` | opaque extension state that must survive a resume. `LatestCustom(branch, type, v)` reads the newest one back and `CustomLanded(branch, type)` reports whether a message follows it, so a feature stores latest-wins state rather than writing its own reverse scan |

Unknown types and unknown payload fields round-trip untouched, so older binaries
can read files written by newer ones.

The `message` payload embeds `llm.Message` verbatim, so its JSON shape is the
llm module's persistence contract (`llm/README.md`). Harness marks such as
`injected` stay on the entry's `MessageData`, never on `Meta`.

### IDs

IDs are 12 Crockford characters packing 60 bits: 32-bit unix seconds plus a
28-bit random tail. They sort lexically by creation time to the second, so
`Store.List` can order sessions newest first. Two rules sit behind that split:

- **Second granularity is exact within a process.** The clock only moves
  forward: on an advancing second it is adopted fresh, otherwise the current
  second is held and the tail incremented, so IDs stay strictly increasing even
  when the wall clock ticks backward.
- **Cross-process same-second ties resolve by random tail.** Two processes
  minting in one second order by tail: a deterministic total order every racer
  agrees on (what the name-race settlement needs), not a chronological one.
  Uniqueness leans on that tail.

Sub-second ordering across processes is the deliberate loss.

## The writer

The writer owns the transcript file, its path and the current head id, under a
mutex so concurrent appends form one linear chain.

`Append(typ, data)` stamps `ParentID` from the current head and writes exactly
one line under the mutex. That write is fenced by an exclusive lock on the
transcript. The entry timestamp and each new id come from one
held-forward clock (a millisecond stamp, the id's second derived from it):
ts-derived ordering (`Store.List`, `Stale`) always agrees with append
order even when the wall clock steps back. The new id becomes the head only
*after* a successful write, so an append that fails to hit disk never advances it.

- **Create** makes a fresh file and writes its `session` entry first.
- **Open** reopens an existing file for append and resolves the head from the
  file itself (see head cursors below). **OpenEntries** additionally returns what it
  parsed, so a resume can rebuild state without reading the file a second time.
- **Sync** fsyncs at a turn boundary and is never called by `Append`.
- **SetHead(id)** rewinds to an earlier id so later appends fork from it,
  recording one cursor entry (see below). The transcript keeps both histories
  and the new tip becomes this writer's head. An empty id
  starts a new root, which names no branch at all until its first entry.
- **Close** releases the file. Appends error afterwards.

## Durability

Two boundaries matter, and they are deliberately different:

1. **Per message.** The recorder wires `agent.Options.OnMessage` to append one
   `message` entry as soon as the loop produces it (`Recorder.Message`), so every
   completed step is already on disk before the next begins. Durability here is
   crash-consistent, not fsync-strong: the writes land in the file, and reopen
   recovers them from the file tail.
2. **Per turn.** Each `TurnEnd` fsyncs, so resume continues from exactly where
   work left off.

Write failures never end a conversation: persistence errors surface as an
error-level notice through the sink rather than failing the turn. A broken disk
should degrade to "not recorded", not kill the agent.

## Head cursors

The one mutable piece of an otherwise append-only design is the branch head: the
entry id where work continues after a fork, which is what a rewind updates. It is
persisted as **head cursor entries** in the transcript itself, one per `SetHead`.

A cursor is an ordinary entry of type `head` with no payload: its `ParentID` names
the entry the head moved to, empty for a new root. Because it is an entry, the
append path's fencing and durability carry it, nothing writes beside the file, and
a cursor never changes what any branch means: later entries chain through it,
replay and the rewind picker skip it, and older binaries round-trip it as an
unknown type.

**Resolution on open** is one rule: the file tail is the tip, unless the last
entry is a cursor, whose parent names the branch to continue. A rewind that
landed entries before quitting has already moved the tail, so its cursor rides
mid-chain and the tail wins, which is exactly right. A missing cursor (a file
written before cursors existed, or a cursor write that failed) defaults to the
tail: the abandoned-branch intent is lost, never the data, and every fork stays
reachable from the rewind picker.

**Byte-level safety stays inside the append.** Readers neither lock nor truncate:
they tolerate a partial last line the way they always have. The design assumes a
local filesystem, which is also what the control surface assumes.

**Deletion meets serving.** `--delete` and `--delete-old` consult control discovery
records first: a session a serving instance holds refuses deletion, `--force` overrides
that for one named target but never for the sweep, and the sweep lists served sessions
as skipped. An interactive session with no socket is not guarded, so deleting under one
degrades honestly: the writer notices at its next append and stops recording with a
persistence error rather than writing where nothing could read it back.

## Concurrent access

Nothing in the design locks a transcript to one process. Two ajent instances
may share a workspace directory or even one session, kept safe without
coordination by four rules:

1. **Appends interleave whole lines, never bytes.** Each append is one fenced write
   of a complete line, so concurrent writers land interleaved entries in one tree and
   nothing is lost or corrupt.
2. **Heads are per writer.** Each instance appends from its own in-memory head, so
   neither can steer the other. The peer's entries stay intact in the tree, one
   rewind away, whichever branch a resume picks.
3. **Reads are uncoordinated and tolerant.** A scan racing an append sees a consistent
   prefix or freshly landed lines, exactly as a serial scan would, and a torn tail
   quarantines itself on the next open.
4. **A parsed snapshot is trusted only while the file is unchanged.** A process holding
   one (an open's parse, a cached prompt scan) re-reads before building on it whenever
   the file has grown, so a concurrent writer's entries never land unseen.

**Name races** between two `--session <name>` creators settle
deterministically: the smaller session id keeps the name and the other takes a numeric
suffix through a recorded `session_name` entry before its first prompt.

## The store

The store maps workspaces to directories under `<config dir>/sessions`: a
workspace is one `<root>/<slug>-<hash>` directory, so renaming a project does
not orphan its sessions. The slug flattens the whole workspace path so a
directory is recognisable at a glance, and it is lossy, so the hash pins identity.
Names are never parsed back into a workspace. The root itself is created and pinned to
owner-only permissions by the shared home-directory helper (see `config-design.md`), so
a mode that slipped wider is tightened with a startup warning rather than silently kept.
The store:

- **Create** starts a new session file named by UTC timestamp + id.
- Timestamps are stored in UTC and rendered with `.Local()`.
- **List** returns every session for a workspace, most recently used first
  (start time only breaks ties), and each row carries the summary a picker shows:
  model, message count and started time. Newest-first is what lands on the work
  actually left in progress rather than an abandoned fork. A newer-format
  transcript appears too, marked `Blocked`, so it never reads as absent. A
  transcript that holds no session entry is not a session and never lists, so
  an id-less file can never surface as a resumable row. Nor does one whose
  every `session` line fails to decode: that marks the file `Damaged`, and
  listing drops the row. Nor does one recorded for another workspace, even
  when copied into this directory: the recording, not the location, is the
  identity.
- **Find** resolves `--resume`/`--delete` targets: exact name first (case
  insensitive), then full id, then a unique id prefix. Ambiguity at either step
  fails with a clear error naming the target (see "Resume modes"). A target matching
  no row falls back to resolving it as a file path inside the workspace's
  session directory, which is how a damaged transcript stays reachable:
  deletion needs no decode, and a miss names any damaged files present so
  hidden never reads as absent.
- **FindGlobal** is `--resume <id>`'s one cross-workspace fallback: an id or
  unique prefix (never a name) matched against every workspace directory the
  store holds, with the same ambiguity rule. Callers reach it only after the
  local scan misses and keep Find's miss wording on a double miss, so its
  damaged-transcript hints survive.
- **NameConflict** is naming's one rule: a name is usable iff `Find` reaches
  nothing, or reaches the session being named. Names are kept narrower than the
  printable set so the exit hint's resume command is never refused at the door.
- **NameOf** resolves the current name: the newest `session_name` entry, else
  `SessionData.Name`. A name identifies the transcript *file* that `--resume`
  opens, not a branch inside it, so it reads raw file order: branch-scoped
  resolution would let a rewind past a rename silently un-name the session while
  its entry stays on disk, freeing the old name to create a duplicate.
  `Info.ID/Started/Model` share that rationale (they identify the file's session
  entry, not a branch).
- **Stale** judges by `Info.Updated`: the newest entry's timestamp, or the file
  mtime when that is later. Taking the later of the two is conservative, like
  `NameOf`: work on an abandoned fork was still work. A newer-format session is
  never swept: this build cannot read what it would be deleting.
- **DeleteOld** sweeps unnamed sessions before a caller-supplied cutoff (default
  28 days), most recently used first. Its order and selection key are `List`'s
  already. Sessions a serving instance holds list as skipped and are re-checked at
  removal time. Removing a session drops its sidecars too (any `.torn` quarantine),
  leaving siblings and editor history alone.

**Scans are concurrent and deterministic.** Each transcript parses
independently, so `List` and `Prompts` walk files through a bounded worker
pool while results keep the serial walk's order and a per-file failure still
degrades to a skipped row. `Prompts` scans newest files first and stops at its
quota, so files beyond the quota are never parsed.

Sessions are scoped to the workspace they started in, so resuming from
elsewhere sees nothing and starts fresh; `--resume <id>` is the single
exception, falling back to a store-wide search (see "Resume modes").

## Editor history

The store also owns each workspace's message record,
`<slug>-<hash>/editor-history.lines`: JSONL, one submitted editor *message* per
row, oldest first, each on a single physical line so a multi-line paste
round-trips as one recall entry. It records *messages typed*, distinct from the
transcripts that record *turns*. `/cmd` and `!!` lines land only here, an
included `!` run lands in the transcript as one **injected** user-message entry,
and prompts land in both.

The store is append-only at submit time, from every surface that submits a line.
The pasted-secret invariant is decided **once, on the form that reaches the
transcript**: the driver tests the classified prompt line before appending, and
`EditorHistory.Append` re-tests every raw line after stripping its editor escape,
then drops blank and secret-bearing messages. Each append is one atomic
`O_APPEND` write, so concurrent agents on one workspace cannot corrupt it. A
failed persist is held in a bounded queue and retried by the next compaction.
Only slash commands ride `AppendHidden`, durable yet never recalled, and a text
is excluded from recall only when **every** occurrence was hidden.

Recall reads the file plus this process's unflushed appends, dedups to each
text's most recent occurrence and caps at a bounded line count, newest kept.
Raw growth well past the cap kicks a background compaction: an atomic rewrite
(`config.WriteFileAtomic`) that takes **no lock**, so last writer wins. Losing at
most a few messages in the read-rename window is accepted over flocking the
every-message append path. Invalid rows decode literally, so the file stays
human-edit friendly.

`RecallIndex` unifies recall onto one source: every typed message first, then any
recorded prompt not already present. The pasted-secret invariant spans both
sources: editor history drops secret-bearing input at append time and both prompt
indexes drop it at read time, so one surface cannot resurface what the other
hides. Ctrl+R searches transcripts in raw append order across a bounded number of
files (`PromptIndex`, short TTL cache, best effort). Plain ↑/↓ recall serves only
the open session's own prompts (`TranscriptIndex`, all branches of its tree), and
a fresh session falls back to the Ctrl+R scope until it has some. The keys live in
`features/tui.md`, the user-facing scope in `features/sessions.md`.

## Reading and rebuilding

`Read(path)` parses every complete line tolerantly: a trailing partial write is
skipped silently, an unparseable middle line becomes a warning that never makes
the session unopenable, and a read error mid-file becomes a warning while the
entries parsed before it are still returned, since that prefix is the best
available state. Only a newer major format version is a hard error,
and a torn tail that already carries one refuses too, so no repair can damage a
blocked file into looking openable.

Two consumers read the transcript back:

- **State** (`session.State`) rebuilds `agent.State` from a branch: messages in
  order, model switches resolved through a resolver (a failure to resolve is
  a setting change left unapplied), and setting overrides applied per key
  (`applySetting` accepts both `tools.enabled`, the dotted form of any config
  key). The last value per setting_change comes from
  `session.SettingOverrides(branch)`, where a reset surfaces as null and the
  resume seed treats that as removal. Reads go through a branch, never
  raw file order: a transcript with forks restores only that branch's chain,
  not a sibling's.
- **Replay** re-submits a restored branch to a sink (`session.Replay`), so a
  rewound or resumed session shows its history as fresh committed lines rather
  than erasing scrollback. User prompts open their own turn through `UserPrompt`
  and assistant content carries stop reason and usage, with injected messages marked
  `replayed` redraw as their own block (first line the label) without opening a
  turn. Thinking is off by default because it reads as noise on resume (see
  `tui-design.md`, "Rewind and resume" for the full rendering rules).

Both share one invariant carried over from the agent loop: the rebuilt context
must stay well formed (every `ToolCallBlock` matched by a `ToolResultBlock`) or
the next request would be invalid. Rebuild checks this and warns if not.

**A resume reads its transcript once.** The open's parse feeds the startup
rebuild, so head recovery, hint and state rebuild share one read. The parse is
a snapshot under the concurrent-access rules: trusted only while the file is
unchanged, and every later path (rewind, compaction, exit) re-reads live
state.

**A resume restores the recorded tool set.** The branch's last `tools.enabled`
lands in `State.Tools`, and every later registration replays it: the driver
re-applies after its own registrations, and the MCP manager receives the same
set as its connect-time restore (see `mcp-design.md`), so any registration
order ends at the resumed frame. A recorded empty set means everything off,
while a branch that never recorded one falls back to the resolved config like
every other unrecorded setting. Until this run dispatches its first prompt
`/tools` may reshape what was restored (see `command-design.md`).

An explicit target (`--resume <id|name>`, `--session <name>`) resolves once,
before the TUI opens, so the run never scans the workspace twice. The
resolution is a locator for the open, which still parses the transcript it
names. One deleted in between surfaces as that open's failure rather than a
silent fresh start.

## The recorder

The `Recorder` bridges an agent turn stream onto a writer without coupling the
agent to sessions: it records model changes by canonical key, setting changes
against a dotted config key, and opaque extension state. The wrapped sink
forwards every event to the real one while persisting what must survive. Tool
results are folded into their message entries (the loop appends a user `message`
carrying them), so replay can collapse each call to its result.

## Branches, tips and rewinding

Abandoned forks stay reachable, and the rewind picker exposes them through one
tree view:

- **TreeRows** walks the whole transcript as a tree for the rewind picker, newest
  work near the bottom where it opens, the live chain shaded apart from abandoned
  forks. Each row carries a kind for the reserved tag column (`tui-design.md`)
  plus the clipboard payload `ctrl+x` copies (`features/tui.md`), rendered from
  the entry's structured blocks rather than its display label.
**Multiple roots.** A tree normally has one root, the `session` entry. Appending
after `SetHead("")` stamps an empty `ParentID` and starts a second, which
`Branch` stops at: state rebuilt from that head contains only that root's own
chain. The plan workflow uses this to give an implementation round a genuinely
empty context (see `plan-design.md`), and `TreeRows` already renders every root,
so an extra one stays visible in the rewind picker. A new root must lead with a
`model_change` entry, or `State` has no model to resolve for that branch. The
same rule covers resume: the writer's resolved head wins over the file tail
(`resumeHead`), so an empty one restores the empty root the fork moved to, and
the resumed run records the model it starts that root with as its lead
`model_change`.

**Rewinding** is how you start a new branch: picking an earlier message moves
the writer's `SetHead` to that message's *parent* (so the picked text becomes
the start of the new branch), rebuilds agent state from that head, redraws the
UI, replays the restored context, and pre-fills the editor with the full original
prompt, ready to edit or re-send. The writer's cursor names the fork's tip, and both
it and every earlier branch remain in the file.

Every branch switch, rewind and the plan workflow's forks alike, goes through
one guarded state swap (`WithState`). The swap is refused while a turn owns the
loop, and a refusal is detected before the writer head moves or any switch
callback fires, so a refused switch leaves the run on the branch it already had.

For a **large session**, navigating the picker does not repaint committed history
until a message is chosen, when the restored context replays once
(`tui-design.md`, "Rewind and resume").

Rewinding to the parent is why an `@` reference's injected read is appended
*behind* its message rather than ahead of it (`agent-loop-design.md`,
`Input.After`): the read is dropped along with the message that asked for it, so
re-sending the refilled prompt re-reads the file instead of leaving a stale
inclusion in context. The rebuild also tells the host its context changed, which
is what resets read tracking and reseeds `@` call ids.

## Resume modes

How a run decides which transcript to write is one of five modes: always a
brand-new transcript, auto-resume the most recent one (`--continue`), pick from
the session roots then resume its leaf (bare `--resume`), reopen an exact saved
transcript by name or id (`--resume <id|name>`), or create-or-resume by name
(`--session <name>`).

| Invocation | Behaviour |
|---|---|
| *(no flag)* | always a brand-new transcript. The previous one is untouched and stays resumable by id or picker |
| `--continue` | auto-resumes the most recent session this build can open, no prompt, and starts fresh if none exists. A newer-format session is skipped with a loud notice naming it, never silently traded for an older conversation. The "just get back to work" path |
| `--resume` | lists saved sessions (newest first) in a picker showing the first user prompt, last-used time, model and message count, then resumes the chosen root's leaf. Newer-format rows render disabled as "newer session format". Cancelling or an empty list falls back to fresh |
| `--resume <id\|name>` | reopens that exact saved transcript directly. Fails fast with a clear error if nothing matches, and with the version hint when the match is blocked behind a newer format. An id that misses this workspace falls back to FindGlobal across every workspace directory (names never leave theirs), naming the recorded workspace in a startup note |
| `--session <name>` | resumes the session with that name, or creates one carrying it when the name is new. The repeatable path: the same command starts the work and returns to it. A held name on a newer-format transcript refuses instead of re-minting it, which would make a future upgrade's `--resume` ambiguous |

`--resume` overrides `--continue`, and combining `--session` with either is a
usage error. A requested id or name resolves *before* the TUI opens, so a bad one
fails with a clear message instead of silently starting fresh; an id miss falls
back to FindGlobal, and the open adopts a check-time resolution from any
workspace directory inside the live store. For `--session`
that check also rejects a name reaching a session by *id*, which would resume one
the user never named. Flag parsing follows `features/cli.md`.

Every resume path reopens the file with `session.Open` (head recovery as above),
rebuilds state and replays history. `(*sessRec).restoreState` is the UI-free
half of that (rebuilt state and setting overrides, no replay), so a headless run
resumes the same way without a front end. A failed transcript read during that
rebuild surfaces as a resume warning in every front end instead of resuming
silently empty. A chain that stops before its root is reported the same way,
on resume, rewind, fork and compaction alike: every state build that becomes
the user's context goes through `BranchInfo`, so a truncated history never
reads as the whole one. Later turns still fork from the writer's intact head.
The rebuilt model is pushed back out to the registry and the status line, so
both name the model the session runs rather than the config default.

A one-shot run (`-p`) records its turn like any other, which is what makes
`ajent -p "…"` and a follow-up `ajent -p "…" --continue` share one transcript.
`--continue` and `--resume <id>` compose with `-p`, but a bare `--resume` does not:
its picker needs a terminal, so headless it refuses with a usage error rather than
silently opening a fresh transcript beside the one it meant to resume. Prompt
source precedence and the remaining flag combinations follow `features/cli.md`. On exit the
matching resume command (`--resume` plus the session's name, or its id when
unnamed) is printed, so a conversation is never more than one command away.

An **empty session** (abandoned before its first prompt) is deleted on exit: it
has nothing to resume and would only be a dead picker row. A **named** session
is exempt, since `--session` resumes by name. Deleting it would make the same
command start over instead of returning to the work, and the picker labels it
rather than showing an empty row. A session a live process serves is exempt as
well, so a concurrent agent never loses its transcript. Siblings are left
untouched.

## Deleting sessions

Two terminal actions retire a saved session before the TUI opens and exit, like
`--version` and `--update` (`features/cli.md`, `features/sessions.md`). `--delete <id|name>` removes
one transcript through the same `Find` as `--resume`, so a newer-format transcript
resolves and a `Damaged` one resolves by path inside the session directory though
it never lists. `--delete-old [days]` sweeps unnamed sessions unused for 28 days
(or the given window) in `List`'s order. Only the sweep confirms: it prints the
list first and reads a `y/N` answer, and an unreadable answer declines rather than
deleting blind.

A name is the signal that a session is worth keeping, so `--delete-old` never
sweeps one.

## Invariants

These are load bearing. Each exists because breaking it produced a real bug.

**1. The transcript is append-only: nothing is ever deleted.** Forks, rewinds
and compaction only add entries and move the head. Deleting would orphan
branches that other tips still point at.

**2. Reads go through the branch, never raw file order.** Every consumer (state
rebuild, replay, info counts) walks from a head id along `ParentID`.
Raw-file-order reads break the moment two forks coexist in one file.

**3. The cursor wins over the file tail when nothing followed it.**

**4. The head advances only on success.** A cursor write that fails degrades to
losing the move across a restart, never the live branch, since every fork stays
in the file.

**5. Rebuilt context stays well formed.**

**6. Persistence failures never end the conversation.**

**7. Every rebuild applies the newest compaction plan.** Context is assembled
through one function for state rebuild, replay and measurement, so a recorded
reduction replays identically no matter which path runs.

## Conventions

Package-specific rules beyond the house style in `AGENTS.md`:

- No em dashes and no non-ASCII in comments. ASCII-only throughout identifiers.
- Tests use a deterministic clock (`var clock = func() time.Time ...`) so IDs
  and timestamps are stable, plus an end-to-end fork test that rewinds onto an
  earlier message.

## The frozen corpus

`testdata/branches/` holds three transcripts: a long tool-heavy branch, a fork
with two tips, and one carrying a compaction entry with a full `Reduce` plan.
They were written by an earlier build and are never regenerated.

That is the whole point. Every other test in this package writes a transcript to
a `t.TempDir()` and reads it back in the same run, so renaming a persisted JSON
field moves both sides together and the suite stays green while every session
already on disk stops loading.

So: **a change to any `json:` tag under `pkg/session` is a migration, not a
rename.** If the corpus fails, the question is what happens to users' saved
sessions, not how to update the fixture. Regenerating it to make a test pass
throws away the only thing that was guarding the format.

Assembled-context assertions compare a per-message `digest` (role, block kinds,
text prefix) against an inline `[]string`, so the whole shape is checked while
the expectation stays reviewable in the test. Deliberately not golden files: a
rendered blob makes `-update` a rubber stamp. `pkg/compact` reads the same corpus
across the directory boundary, and its replay case proves a plan recorded
differently from how it was measured fails.

## Extending

- **New entry type**: add a `Type` constant, its payload struct in `entry.go`,
  handle it where the transcript is consumed (state rebuild, replay, resume) and
  wire its read path into `openSession`. Reflect the schema in the entry-type
  table above.
- **Persist more of a session**: add a method on `Recorder` that appends an
  entry, keeping writes best-effort so recording failure cannot break a turn.
