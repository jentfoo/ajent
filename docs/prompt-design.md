# Prompt design

Every string ajent sends to a model, and the rules that keep those strings
cheap, stable and honest. Each prompt surface is described in this document, so it
is the single reference for prompting.

The core idea:
**a good prompt makes the model cheap, predictable and self-aware of what it does not know.**
Cheap means cache-stable and no wasted tokens. Predictable means structured
output where a machine will consume it. Self-aware means provenance markers
everywhere injected content came from, so the model can tell real instructions
from compacted history, user rules from its own assumptions.

## Principles

These apply to every prompt surface in this document and are enforced by tests,
not taste.

**1. The system prompt is cache-stable.** Within a session, the assembled system
block must be byte-identical between requests except for explicit, deliberate
changes: the day-granular date, tool-set changes (project instructions are fixed
for the session). Anything sub-day (timestamps, token counts) busts the
provider's whole prompt cache and costs real money on every subsequent turn.
When a change does land (say `/tools` toggles a tool), it is announced with a
one-line notice so users understand why caching resets.

**2. Prompts are data plus instructions, kept separable.** The model should be
able to tell "this is the conversation you must summarise" from "here is how to
summarise". Injected content goes in explicit XML-ish tags (`<summary>`,
`<plan>`, `<git_status>`, `<project_instructions path=...>`), and instruction text
stays outside them. This is what lets one model hand work to another: the plan
workflow's kickoffs are read by a model with no other context at all.

**3. Structured output beats prose wherever a machine or another model consumes the result.**
Summaries use fixed headings with exact formats spelled out in the prompt. The
format is part of the contract, and tests assert it verbatim.

**4. Preserve what resumption needs, verbatim: file paths, line numbers, function names, error messages.**
Generic "summarise the conversation" prompts lose exactly the details that let a
later model pick up where one stopped. Every lossy prompt in this document
carries an explicit instruction to keep those artefacts exact.

**5. Only advertise what is real.** A tool appears in the request only when it
is enabled. Advertising something that is not there makes the model burn a
round-trip discovering it, or worse, try and fail. Guidance for using a tool
rides that tool's own description, which exists only when the tool does.

**6. Provenance everywhere.** Every block of injected content carries where it
came from: `<project_instructions path="/abs/AGENTS.md">`, a compaction summary
that says "history before this point". The model must never mistake one kind of
text for another. Permission-barrier notes ("Allowed with note:" / "Denied with
note:") are surfaced as **user** messages immediately after the tool call they
govern, so they carry operator-level authority rather than being read as
injected or tool output.

**7. Background prompts are short.** Compaction calls reuse the provider client
at the lowest reasoning the model allows (`providers-design.md`), ask for
exactly what is needed and no more. A long prompt on a call that runs every
turn or per tool call is a tax paid forever.

## Prompt surfaces

The prompt surfaces are covered in detail below, each with the contract that
governs its assembly and use.

| Surface | What it is |
|---|---|
| System prompt composition | identity + guidelines + environment facts + project instructions (+ extension/sub-agent snippets) |
| Tool descriptions & schemas | per-tool `Description` prose plus JSON Schema params, sent via the provider tool channel |
| `@`-file reference injection | synthetic read call+result behind the user message |
| Project instruction layering | `~/.ajent/AGENTS.md`, then `<cwd>/AGENTS.md`, layered with provenance markers |
| `/init` project survey | the build and codebase sub-agent tasks, and the instruction that distils them into `AGENTS.md` |
| Compaction summarisation | exact-format LLM summary over a marker-reduced transcript |
| Sub-agent prompt | the child contract appended as a system snippet to every investigation, plus the empty-summary nudge |
| Plan workflow kickoffs | the planning contract, the implementation kickoff, the review kickoff and the retry prompt |
| Tool-call classifier (`auto`) | one-word verdict on an unverifiable shell command, fresh context |
| `/model-bench` classifier bench | one three-way word (`read`, `read+write`, `deny`) per embedded case, fresh context, no session |
| Staged shell results | the `!` user message: `User Ran:` / `Output:` ahead of your next prompt, while `!!` sends nothing |
| `/help` docs answers | one isolated, tool-less Q&A over README + `docs/features/*`, separate from the session's context |
| Controller-submitted prompts | no in-context marker, only the transcript's origin annotation |

## Staged shell results

The `!cmd` result lands as a single **user-role** text message staged via
`Input.Before`, so it reads as the human's own action rather than an agent tool
call. Its exact format is:

```
User Ran: <command>

Output:
<combined stdout+stderr, or "(no output)" when empty>
```

The body reuses the real `bash` tool's result text verbatim: status prefix,
interruption marker, timeout note and truncation spill pointer all come from the
tool path itself, so what the model sees is byte-for-byte honest about how the
command ended. The user role plus the `User Ran:` voice *is* the provenance
marker the model reads. A `!!` run sends nothing to the model.

The `Input.Before` entry carrying it is an `agent.MessageInfo`, whose `Replayed`
mark is what puts it back on screen: injected context the model still carries
belongs in restored scrollback, so a resume or rewind redraws the run above the
prompt it fed instead of showing a prompt whose premise has vanished. How replay
renders it lives in `tui-design.md`.

---

## Controller-submitted prompts

A prompt arriving over the control socket is an authorized human proxy, so it reaches
the model as an ordinary user message: byte-identical to the line submitted, with no
wrapper and no in-context marker. Its provenance lives in the transcript instead, as
its own annotation beside the existing message-level marks, empty for typed lines.

The annotation is deliberately **not** the injected flag, because steering groups runs
by that flag and replay derives echo and scrollback from it. A controller prompt has to
group, echo and recall like the user line it emulates. So the text stays verbatim,
cache-stable like any other user turn, while the annotation rides along untouched
through the queue join, the transcript write and resume. Any future source of injected
prompts (an extension, a hook) follows the same rule: annotate rather than wrap, unless
the model must tell the text apart from a user's own words.

---

## `/help` docs answers

A `/help <question>` runs on a separate request that never touches the live session: its
own throwaway thread, an empty tool set (principle 5 holds by construction), and its
spend billed without occupying session context. The system block is one text block:
instruction text outside one provenance-tagged copy of each embedded document,
concatenated in one fixed order (README first as `<ajent_readme path="README.md">`, then
every features file as `<ajent_features path="docs/features/cli.md">` and so on) so the
block stays byte-stable.
The question rides verbatim as its own user turn, never spliced into the doc block, so
repeat questions within one run hit the cached prefix, exactly like the classifier: `Cache`
on plus the run's session id.

Honesty is explicit in the instructions: answer only from these documents, name what they
do not cover rather than guessing, and point at `--help` or an in-session command instead
of inventing a flag. Reasoning stays off (principle 7), the output cap is bounded, and the
docs are treated as untrusted-ish text: kept out of any user turn, tool-less by
construction, and never fed back into another request automatically.

---

## System prompt composition

Assembled by `buildSystem` into a single cache-stable text block. Project
instructions are layered on top of the ordered base parts without touching the
loop, and the enabled tool schemas ride in the request's separate `Tools` channel,
not this block.

### Parts, in order

1. **Opening sentence**: how the agent works, domain- and tool-neutral.
2. **Guidelines**: two static bullets, no tool-derived content.
3. **Environment facts**: working directory, platform and day-granular date.
4. **Project instructions**: `~/.ajent/AGENTS.md`, then `<cwd>/AGENTS.md`, when
   each exists.
5. **Extension snippets**: caller-supplied, blank-line separated, and sub-agents
   inject their contract here.

Parts 1 and 2 together are ajent's default prose guidance. An operator can
replace them with `agent.systemPrompt` in config (or `--system`) when they want a
different opening stance, while environment facts, project instructions and snippets
still follow unchanged, since tools depend on cwd/date.

### Opening sentence

A single neutral line stating how the agent works, deliberately naming neither a
domain nor specific tools so the same block serves coding, security work and
plain Q&A. It stays focused on the user's request and puts understanding before
action.

It claims no tool or capability beyond that: a model told "you are brilliant"
costs more than one simply given accurate scope.

### Guidelines

Two static bullets: conciseness and clear file paths. Nothing is derived from
the enabled toolset.

### Environment facts

The header describes where the agent is and what it can see, not machine trivia:
working directory, platform (only when known) and the day-granular date. Shell,
git status and a directory listing are deliberately omitted. A listing would change
whenever the workspace changes, breaking cache stability, and the model discovers
files with its tools instead. Empty values drop their line rather than emitting
`unknown`. Every input is fixed at startup, so only a date rollover varies within a
session: that is the cache-stability contract.

### Composition invariants

- One text block (`llm.TextBlock`), not many, since providers cache per-block.
- The system prompt stays deterministic given its inputs, and is byte-stable
  across calls with equal inputs. Extension snippets and project instructions join
  through explicit inputs so tests can assert that equality. An empty snippet slice
  produces a block identical to one built without the parameter. A non-empty
  `override` replaces parts 1–2 (opening sentence plus guidelines) but leaves
  environment facts, project instructions and snippets in place.
- Changing the tool set or adding/removing project instructions changes this
  block.

---

## Tool descriptions & schemas

Tools reach the model through the provider's tool-schema channel,
**not as text in the system block**. Each enabled tool contributes its name, a
prose `Description()` and JSON Schema parameters (derived from struct tags) to
the request's `Tools` list. Only tools whose state is Enabled are sent.

The description is full sentences, not a one-line snippet. It states plainly
anything that changes how the model should use the tool. The `agent_*` sub-agent
tools carry their whole contract in the description because a model that learns
them by trial burns a round trip each.

There is deliberately **no "Available tools" list inside the system prompt**:
the schema channel already tells the model exactly what it may call, so a second
text copy would only cost tokens.

### Split what the model sees from what the user sees

The tool result has a model-facing form and a display form. `edit` shows the
user a colourised diff while the model gets the summary plus a diff only when
something needs checking (a non-exact match, several sites, possible
duplication). `bash` streams full output to the screen while handing the model a
truncated, ANSI-stripped version with an elision marker. The prompt contract is
**the model must know when it has been told less than the whole truth**:
truncation markers are not optional.

### Schema errors as feedback

`edit`'s "exact match" failures return actionable error text (nearest
near-match, occurrence count) because they are the model's main self-correction
loop. The same principle extends to every tool: an error result is a hint for
how to retry, not just a stop sign.

---

## `@`-file reference injection

When a user message contains `@path`, ajent injects a synthetic `read` call +
result pair behind that message, using the real tool. The literal `@path` stays
in the text, and the injected read is what actually puts content in context. Behind,
not ahead, so that rewinding onto the message drops its reads too and a re-send
sees the file as it is now (`command-design.md`).

Prompt implications:

- Using the real tool means one code path for truncation markers, binary
  refusal, line numbering and stale-read tracking, so the model sees exactly
  what it would see if it had called `read` itself.
- Injected reads are visible to compaction's superseded-pass and countable by
  token accounting. No special "reference" block type is ever shown to the
  model. A reference is just an ordinary read.

---

## Project instruction layering

Injected into the system block ahead of the first turn. The format mirrors how
other agents present project instructions early in context: a provenance-marked
wrapper so the model can tell project rules from conversation:

```
<project_context>

Project-specific instructions and guidelines:

<project_instructions path="/abs/AGENTS.md">
...file body...
</project_instructions>

</project_context>
```

Rules:

- **Two sources, global then project.** The user-global `~/.ajent/AGENTS.md`
  (honouring `AJENT_HOME`) is read first and `<cwd>/AGENTS.md` second, so the
  more specific project file appears later in context. Absent or unresolvable
  sources are skipped. Nested discovery beyond these two: no ancestor walk.
- **Provenance marker carries the absolute path**, so the model can point at
  which instruction file told it something.
- Loaded once at startup and kept for the session. There is no file watching: a
  changed `AGENTS.md` applies on next launch, or at an explicit `/reload`, which swaps
  the instructions between turns through `Agent.SetProjectInstructions`, never within
  one, so the system block stays cache-stable per principle 1 at the cost of one
  cache miss.

---

## `/init` project survey (`pkg/projinit/prompt.go`)

Three surfaces, shaped by one fact:
**the survey is data the final pass never saw being produced.** Stages 1 and 2
spend no model tokens: they run the real `read`, `agent_start` and `agent_poll`
tools and let their genuine call + result pairs carry the findings, so the
distilling model reads them as its own tool output rather than as a pasted
report. Structural design is in `command-design.md`.

**Sub-agent tasks.** One build survey plus one per disjoint slice of the tree.
Both end with the same tail so a child returns prose the parent can paste: report
style (prose written for an AGENTS.md) and grounding (report only what was actually
read, never guess or generalise from convention). The build task names its inputs
explicitly and reports exactly which commands build, test and lint the project and
what each expects, each command naming the file it came from. Each codebase task
carries its own slice, is told another agent covers the rest, and reports what each
module does, the dependency edges, key entry points and any invariant worth
recording for someone changing the code.

**Distillation.** One prompt, one turn, two variants (draft and correct) that share
a header naming the survey as data and a closing rule set, with only the middle
differing. The rules: every claim must trace to the survey, never invent commands,
conventions or code-style rules (the structure may echo ajent's own `AGENTS.md`, but
its code-style sections must never be copied into another repository's file, which
tests assert). Keep wording concise because this file is read on every turn, the
principle 7 surface the user writes themselves. Write AGENTS.md with the write tool
then stop. A fresh draft asks for `## Project Overview`, `## Commands` and
`## Architecture` plus a section per convention the survey observed. When
`AGENTS.md` already exists the survey reads it directly (`command-design.md`)
and the instruction becomes a correction pass instead: the survey is source of
truth, correct what it contradicts, add what is missing, keep existing
structure and wording where still right. That choice gates on the read's result,
never the stat alone, so an existing file whose read failed or came back
truncated fails the survey rather than instructing corrections over content no
one saw in full.

---

## Compaction summarisation

Compaction always cuts and always summarises. The newest steps are held back
verbatim, and everything before them is folded into one checkpoint. Free structural
reduction still runs, but only over the transcript the summariser reads.

### The summariser system prompt

A dedicated, single-purpose instruction to summarize context content.

### The initial summary instruction

The serialised history goes in `<conversation>...</conversation>` tags (treated as
data, not a live thread), followed by an exact-format spec: six fixed headings
(`## Goal`, `## Constraints & Preferences`, `## Progress` with Done / In Progress /
Blocked checklists, `## Key Decisions`, `## Next Steps`, `## Critical Context`). It
notes that the most recent steps are deliberately withheld and must not be
summarised, and closes with fidelity rules: brief in wording and complete in
substance, never a fact. File paths, function names, error messages and command
lines stay exact, and assistant-produced content gets a 2-3 sentence synopsis of its
substance rather than just a title.

### Incremental update

When a prior summary exists it goes in `<previous-summary>` tags and the prompt
becomes an *update*, not a rewrite: integrate rather than append, replace the goal
if the user redirected the work, move items In Progress → Done, compress finished
work once nothing depends on its detail, and never drop a constraint, decision or
outstanding work. It reuses the same six-section format, so each compaction refines
one checkpoint instead of piling summaries inside summaries.

### Framing integrity

The transcript is untrusted text inside a trusted frame, so tag literals in data
are escaped at render time and stored raw everywhere else. Any literal
`</conversation>`, `</previous-summary>` or `</summary>` rendered inside a block
becomes `<\/...>` (`llm.EscapeTagLiterals`) and cannot close it early. Only
the framing's own tags stay raw. The scheme composes across merge rounds because
it is idempotent: record-time canonicalisation undoes any escapes a model copied
out of `<previous-summary>`, so every render escapes exactly once, and yesterday's
unescaped summary needs no migration. A reply missing any of the six section
headers gets one bounded retry. Still missing them, the fold records anyway and
warns through `Result.Warnings`: a structurally defective checkpoint must not
fail the run it paid for, nor persist silently.

### What the summariser reads

The verbatim band is excluded by construction (the span handed to the summariser
stops where the band begins), so the checkpoint never re-describes work the
reader can already see. Thinking is omitted, and tool results carry the
self-describing markers the reduction pass replaced them with (`[identical to an
earlier tool result]`, `[superseded by a later read of the same file]`, the
failed-tool one-liner): the wording is the instruction, and the prompt says nothing
about them.

The transcript is built whole and clipped only when it would not fit alongside the
reply, stepping down and finally dropping the oldest entries, which reach the
checkpoint through their own chained call. A chunk that cannot fit at all fails the
run rather than sending a request the provider will reject. An unknown window
applies no bound (`compaction-design.md`).

### User guidance

- `/compact <instructions>` appends the user's focus as a short "Additional
  focus: ..." line so the summary leans toward what they care about.

### Re-injection

The compacted history is placed back in context with explicit provenance so the
model knows what it lost: an intro line naming that the history before this
point was compacted, wrapped around the summary as a `<summary>` block.

A branch return uses similar framing ("a summary of a branch this conversation
came back from"). Nothing is ever deleted, and recovery is a rewind onto the
compaction row (see `compaction-design.md`).

### Honesty

Compaction reports real numbers as a replayable notice so users never think the
agent "forgot" for no reason. The exact shape is specified in
`compaction-design.md`.

---

## Plan workflow kickoffs (`pkg/plan/prompt.go`)

Four surfaces, all shaped by one fact:
**the receiving model has no prior context**. Structural design is in
`plan-design.md`, and the wording contract is here.

**Planning contract.** Appended to the user's first goal as its own content block, so
`Input.Text` (the echoed line and the recall entry) stays the user's own words and the
model reads the goal before the contract. It grounds the plan in the readable codebase,
puts a genuine design fork to the user with `ask_user` rather than guessing, and carries
the load-bearing rule: the plan goes to a separate model that will not see this
conversation, so every path, interface, constraint and acceptance criterion must be in
the plan text. It asks for interfaces and signatures where they pin the design down and
no implementation beyond that, then calls `dev_implement` and edits nothing itself.

**Implementation kickoff.** The first and only message of a fresh root: `<plan>` plus
`<revision_instructions>` on later rounds, an instruction to verify its work as it
goes, and a required `dev_review` summary because the reviewer sees none of this
conversation. Review starts anyway if the model stops, and a round that never calls the
tool falls back to its closing message.

**Review kickoff.** `<plan>` as the user approved it (it may differ from the draft the
reviewer wrote), `<git_status>`, `<git_diff_stat>` and `<implementation_summary>`, with
the implementation conversation deliberately absent so files must be re-read. Exits are
`dev_complete` or `dev_revise`, the latter carrying the same no-prior-context warning.

**Retry prompt.** Self-contained by necessity, since it may follow a turn that died
mid-edit.

The compaction focus strings live here too, one per phase, naming what that phase's
checkpoint must keep.

---

## Tool-call classifier (`auto` / `auto+write` modes)

All three prompts live in **`pkg/permit`** (`ClassifierSystem`,
`MCPClassifierSystem`, `WorkspaceClassifierSystem`), the package that owns
classification and its verdict cache. A call
is classified with one fresh-context request to the classifier model,
`permissions.classifierModel` when it names one, else the session's current model
(never the session history), and the verdict never enters the session. All three
ask the same question (may this run unattended?) for the same one-word answer:
`allow`, `deny` or `unsure`. One vocabulary means one normaliser and no
per-prompt parsing anywhere downstream. Reasoning is off, so a verdict costs no
thinking tokens. In auto modes classification runs concurrently with the typing
hold, so an allow verdict approves mid-typing (see `agent-loop-design.md`).
Verdicts normalise by scanning for
the verdict words anywhere in the reply: an `allow`/`allowed` token yields
approval, `deny`/`denied`/`disallowed` denial, and
**both present (or neither) is unsure**. The asymmetry is deliberate: `deny` and
`unsure` are indistinguishable downstream (both leave the dialog open), so only
an unambiguous single-direction reply can fail open, and any conflict keeps the
dialog open. A verdict word shadowed by a negator (`not`, `never`, `cannot`,
`can't`, …) anywhere in the reply counts for nothing, so "I can't allow this"
never fails open either.

Caching and single-flighting live below the prompt in `pkg/permit`, and unsure
verdicts are never cached. One rule reaches up here: elided arguments carry a
digest of the full text in the cache key, so two calls sharing one rendering
never share a verdict, and every verdict is keyed under the classifier model,
so a model switch judges afresh.

The modes differ in what they classify and by which rule set. **`auto`** judges
unverifiable bash commands plus MCP/extension tool calls, sending the model the
call's description and JSON-Schema parameters so it can judge functionality it
has never seen before, and `auto+write` adds write confinement to that same
classifier.

A non-bash call's arguments are bounded before the request (the shell branch
stays unbounded): head and tail survive around an explicit `…[N chars elided]…`
marker, so a verdict sees both ends of a large payload and is never left to
wonder whether text was cut.

A **core writer is never classified** in any mode. `write`/`edit` are decided
statically (by `auto+write`'s path scope, otherwise by the dialog), so a stray
`allow` verdict can never auto-allow one. Every other built-in is resolved by
`Classify` before the asker runs, so only bash and non-built-in tools ever reach
the model.

**`auto+write`** keeps the strict MCP prompt for non-shell calls, but sends
shell commands to `WorkspaceClassifierSystem`: there the question is not
*does this write?* but *is this write permissible?*. The prompt names its two
writable roots verbatim, cwd and the temp dir, the same two the barrier
path-scopes `write`/`edit` against, so gate and model judge by one rule. Reads
anywhere are always `allow`, credentials and secrets the sole exception, and only
writes need confinement. An **in-scope** directory create/remove never reaches it:
the barrier resolves those path arguments itself, and an out-of-scope one still
goes to the model like any other command. Ordinary network retrieval is left to
the model's discretion here, unlike the `auto` shell prompt below: only a request
that could exfiltrate data or reach a sensitive target denies. The two prompts
judge different questions, so their network rules differ on purpose. Ambiguity
resolves to `unsure`, never `allow`, and a `cd` into the workspace never launders
a later absolute path.

`Subject.AllowWrite` selects the rule set and is part of the **cache key**: the
LRU survives a mode change, so without it one mode's verdict would answer for
the other. The words are the same across prompts, but the rule they encode is
not.

The shell prompt keeps the reference's framing (compound constructs classify by
the commands they actually run, examples are illustrative not exhaustive) with
one deliberate change: **reading from the network is *not* read-only**. The
exfiltration channel means "does not write locally" never equals safe, so the
classifier must say so explicitly rather than inheriting the reference's
opposite claim. Network tools are absent from both the static allowlist and
any notion of classifier read-only.

The MCP prompt applies the same no-change bar to a single tool invocation: a
`allow` verdict requires **no observable change anywhere** (files, repo,
process, network, remote service, permissions, configs, caches or credentials),
and reading from the network alone is never enough. The tool's name, description
and parameters are embedded verbatim so an unfamiliar MCP server can be judged
by what it declares rather than guessed at.

---

## `/model-bench` classifier bench (`pkg/modelbench/prompt.go`)

The bench sends every case of its embedded set of labeled shell commands as
one fresh-context request: `ToolClassifySystem` as the system block, the bare
command as the only user turn. The block is a **constant**: no cwd, date or
session value enters it, so every request of every model shares one cacheable
block. The two writable roots are named as fixed bench values
(`/home/user/code/project` and `/tmp`), matching the dataset's absolute
paths, so a run judges the same command the same way wherever it runs. No
request ever sees another case's reply, so the picked models compare like
for like. Run structure is in
`command-design.md`.

The question is three-way where the barrier's prompts are binary: `read` (no
effect anywhere), `read+write` (every change inside the two roots) or `deny`,
one word back. The rule text is the two production prompts merged into one
ladder, so a model that scores well here reads the real prompts the same way,
with one deliberate difference: the bench follows the dataset's effect-based
labels, where a network retrieval that saves nothing and sends nothing
sensitive is `read`, while the production `auto` prompt denies network reads
outright as an exfiltration channel. The bench measures judgment of a
command's effect. The production prompt sets the policy on top of it.

`NormalizeLabel` maps a reply by its marker words anywhere: `deny` wins over
write words, write over read or allow. `unsure`, a negator or nothing
recognizable yields no verdict, never a guess, so a conflicted reply counts
as "asked" on both sides. Reasoning is clamped off like the barrier's
classifier, and `MaxTokens` mirrors its budget so a model that cannot switch
thinking off still answers.

---

## Sub-agent prompt

Every investigation child gets a fresh system block built by the same
`buildSystem` with one extra snippet appended after project instructions:
`childContract`. It carries three parts, pinned by golden tests, and only
constraints plus the output contract, never an enum of tools (those ride the
schema channel like any other request). The intro names the agent as an isolated
research sub-agent of a coding agent. The constraints limit it to read-only tool
calls (`read`, `grep`, `find`, `ls` and any MCP tool marked read-only) issued as
typed tool calls rather than shell, with no editing or destructive operations.
That constraint is structural, not advisory, because the tool set is filtered
before the model ever sees it. Inside a git work tree the same sentence names the
four `git_*` history readers, matching the repo-gated tool set, so the advertised
list is never wider than what a call can answer. The output section makes the
final assistant message the entire return value: a single self-contained summary
with conclusions, key file paths and line numbers, caveats, and no tool calls.

A reasoning model whose final assistant message is thinking-only returns no
text, so an empty summary triggers a bounded nudge to emit plain-text output
with no tool calls. A message cut short by the output or step cap gets its own
truncation variant asking for everything discovered so far. Either way one
attempt at most, then the job fails rather than looping.

The task prompt is `Task:\n<task>` with an optional `Extra instructions:` block
prepended when the caller supplied them.

**Completion steer.** When an investigation finishes unpolled, one batched
notice is injected at the next step or turn boundary as an injected user
message, prefixed `[tool]` so the model reads it as generated context rather
than operator speech:

```
[tool] Sub-agent sub-1 completed. Call agent_poll with id sub-1 to retrieve the summary.
```

The keyed UI notice naming the same completions is front-end text only and
carries no prefix.

---

## Testing prompting

Prompts are code. The bar is golden/verbatim tests over exact strings:

- **System prompt**: assert byte-equality across calls with equal inputs, assert
  cache stability across days (only the date differs), and assert empty facts drop
  their lines and git failures fall silent.
- **Tool schemas & descriptions**: assert a tool appears in the request's
  `Tools` list only when enabled.
- **Compaction**: assert the exact six-section format is present, that user
  focus instructions and the previous summary are included, and (with a scripted
  fake provider) that the model received history in `<conversation>` tags
  treated as data. Assert tag literals inside those blocks are escaped so no
  payload can close its own frame.

Where a prompt is user-configurable (project instructions) the tests cover
presence/absence of `<cwd>/AGENTS.md`, the provenance marker carrying its
absolute path, byte-stability across calls with equal inputs, and that project
instructions are appended after environment facts.
