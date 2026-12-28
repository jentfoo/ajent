# Tool design

`pkg/tools` implements the agent's toolset: the `Tool` interface and registry,
the built-in tools, and the shared infrastructure (path policy, read tracking,
output limits, guard chain) they build on. It implements `pkg/agent.Tool`
directly and never imports `pkg/tui`, so the front end stays interchangeable.

## Core concepts

### Tool interface (`pkg/agent/tool.go`)

A tool exposes its name, a short UI header label, the description shown to the
model, its JSON schema for parameters, whether it may run in parallel with
siblings (`ModeSerial | ModeParallel`), and executes a call against an output
writer.

`Output` is the tool's display channel: writes stream to the UI as they arrive,
and `Diff(path, before, after)` commits a rendered file change. `ToolResult`
splits what the model sees (`Content`) from what history shows (`Display`) and
carries structured `Details` for extensions and the transcript. A tool
**either streams to `agent.Output` or sets `ToolResult.Display`, never both**,
otherwise its head renders twice (see the output-head rule in `tui-design.md`).
A failing tool returns an error *result* (`IsError: true`), not a Go error. The
turn continues and the model adapts.

### Schemas (`schema.go`)

`SchemaOf[T]()` derives a JSON Schema from a params struct via reflection over
`json`, `desc` and `enum` tags, with no external dependency. A field without
`omitempty` is required. Unsupported kinds panic at registration time, not at
call time.

### Registry (`registry.go`)

Holds the declared tools in registration order plus their enabled state, and
satisfies `agent.ToolSet` so the loop reads tools straight off it.

- `Register(t, defaultEnabled)` registers built-ins, extensions and MCP servers
  the same way: one toggleable `/tools` row (label + source) that always shares
  enable state with the tool it names.
- `Units(offered []Tool)` collapses offered tools into toggleable `/tools`
  rows: a group whose every member is present becomes one row carrying all of
  them, and a partial or non-atomic change falls back to per-member rows. The
  session file persists the resulting enable set across resume.
- Expanding any named tool group changes the prompt's tool block, so the cached
  schema list is invalidated, and disabled tools are invisible to the model. The
  sub-agent's tool set is built from this via a narrow `ToolSource`, so a child
  never sees shell or agent_* tools (see `subagents-design.md`).
- **Generic output bound**: every tool that does not bound its own output
  (`SelfBounding`) is wrapped at registration to keep model-visible content
  bound. Read-only marking is an explicit `MarkReadOnly` at declaration or, for
  MCP tools, `annotations.readOnlyHint` and config globs. The permission barrier,
  the sub-agent filter and the headless read-only scope all read this metadata.
- **`Close` teardown**: `Close` sits on `agent.Tool` itself rather than an
  optional interface, so teardown fans out without type assertions. The registry
  exposes `Close()` and `pkg/app` calls it on every run's exit paths. The owning
  decision: a tool that starts long-lived processes (background bash) owns their
  cleanup, so shutdown stays uniform no matter which tools are registered.
- **One change observer**: `OnChanged(fn)` fires after any tool-set mutation
  (registration, toggles, read-only marks, unregister), outside the registry lock.
  The session hub is the intended listener: it republishes the /tools rows so
  control surfaces track reshapes from any mutation site (MCP connect, plan
  scopes, config reapply) without per-site wiring.
- **Captures, not reads**: every consumer that needs several facts to agree takes
  one capture instead of several locked reads. `Snapshot()` returns the enabled
  tools as an immutable `agent.ToolSet`, and `Rows()` returns the /tools units
  with their enabled and read-only state. The registry itself keeps serving
  `Get`/`Lookup`/`Names` for callers that want live state.
- **Atomic source swap**: `ReplaceSource(source, tools, state)` drops a source's
  old list and registers the new one in one atomic step, so a reader never sees
  the source standing empty, which is what an MCP re-scan needs (see
  `mcp-design.md`). `Unregister` is the empty-list case.

### Preview seams

The optional-tool seams the guard chain relies on are methods on `Registry`:

- `DryRun(call agent.ToolCall) error` dispatches to the tool's optional
  `DryRunner` implementation (`editTool.DryRun`) so a doomed call can be
  detected. The barrier runs a doomed edit in every mode, block-all included,
  since approval cannot make a failing call succeed.
- `Preview(call)` → `(Change, ok)` dispatches to a tool's optional `Previewer`
  (`editTool`, `writeTool`). `Change{Path, Before, After}` describes what the
  call would write, rendered before execution.
- `MustSerialize(calls)` reports whether any call would prompt, so dispatch
  runs the batch serially and approval dialogs open in submission order.

### Guards (`guard.go`, `asker.go`)

A guard decides a call (allow, deny or ask) and an installed asker turns any
`Ask` verdict into a final allow/deny.
The gate installs as one unit (`InstallGate`: guards plus their asker), so a
guard never exists without something to resolve its asks.

Guards run in registration order before a tool executes, and first non-allow wins.
Core registers none by default. The agent runs unguarded unless configured with
a guard. A denial becomes an error result carrying the reason, and nothing
touches disk.

`Ask` consults the installed asker. The asker turns it into a final allow or
deny, and returning `Ask` again is treated as a denial.

### Rendering a change before it runs

`guardedTool.Execute` renders a `Previewer`'s `Change` through `Output.Diff`
**before the guard chain**, not after the tool applies it. That ordering is the
point: an approval dialog is a transient live-block region capped at a handful
of rows, so a diff shown *inside* it is necessarily truncated. Committing the
full diff first puts the whole change in the permanent record and lets the
dialog sit below it with a one-line subject that names what is already on
screen.

Invariants:

- **Once per call.** The render sits before the guard loop, so a re-asking asker
  cannot print the change twice. What is rendered once stays in the record,
  followed by the denial summary or the error when the call was refused. A mode
  like `allow-all`, which never prompts, would otherwise show nothing at all.
- A `Preview` error (bad arguments, unreadable file) renders nothing and lets
  `Execute` surface its own error. Tools must therefore not rely on the render
  having succeeded before execution.

Cost: write/edit read the target file twice per call (preview, then execute).

### Permission classification

`permit.Barrier` supplies both halves of the gate: one guard running static
classification and its asker turning prompts into allow/deny with session memory.
Config's `permissions.safeCommands` may auto-allow extra tools, whole MCP server
namespaces (`sectool` covers every `sectool__*` tool) or bash command lines as
read-only. It can never name `write`/`edit`. Core never does.

Invariants the barrier holds, whichever mode or front end resolves the ask:

- Only verifiably read-only calls run unprompted. A head is trusted by name only
  when it is a bare word the PATH could resolve, so an executable written earlier
  under an allowlisted name never inherits its verdict. Anything unverifiable
  prompts.
- A per-invocation verdict must hold for the argv the process receives, so a
  segment carrying unresolved expansion (`$`, backticks, unquoted brace patterns)
  never verifies read-only.
- Deny matching resolves whatever hides a head and folds a path to its
  basename, since a refusal may over-match. Allow-side matching compares heads
  literally (listing `git` never blesses `git.sh`) and never scans a heredoc or
  subshell body, since an allow-side resolution could over-match into an
  allowance.
- Redirect targets are recorded and scope-checked, never assumed safe. Network is
  never read-only, by direction or by any verdict.
- Write scope resolves through the tool's own `PathPolicy`, so a symlink pointing
  outside the roots lands out of scope and still prompts. VCS metadata (`.git`,
  `.hg`, `.svn`) sits outside the roots.
- A staged `!` shell line rides the `WithUserInitiated` marker and is exempt in
  every permission mode, because it is the human's shell.
- A grant narrows to a subcommand for subcommand-verb heads and never overrides a
  hard reject or `permissions.deniedCommands`, both checked before the asker.

A reason typed with an allow or a denial is injected as a user message immediately
after the tool call it governs, never as tool output, so the model reads it as
operator intent (see `prompt-design.md`). Per-mode decision order, the approval
dialog and the per-command analyser rules are specified in
`features/permissions.md`.

### Headless: the tool set is the gate

A one-shot run (`-p`) has no dialog to open, so every ask is settled without one.
A permission flag names both the barrier mode (`ToolScope.barrierMode` in
`pkg/app`) and the **offered tool set**, and the two share the policy: the model
is only ever handed tools the scope lets it call, so it never spends a step
discovering a refusal the scope already made. With no flag the barrier runs
`auto+write` unless `permissions.headlessMode` says otherwise (`features/config.md`),
offering every built-in because that mode's gate covers bash and the writers.
Under `--read-only` the offered set is exactly what the registry reports
read-only, and `ask_user` is excluded from every headless scope because nobody
can answer it.

`permissions.deniedCommands` is the one exception: still installed and still
refusing before the allow-all short circuit, so it is the only refusal path an
`--allow-all` scope keeps. Such a refusal is an error result like any other, so
the turn adapts and continues.

The scope decides the built-in names outright, ignoring `tools.enabled`, so a
built-in disabled in config is offered again. Tools from other sources keep the
enable state their source registered, and only an explicit `--allow-tools`
entry lifts a disabled one.

#### Auto scopes: the verdict is the gate

The auto scopes (`--allow-auto`, `--allow-autowrite`, `--read-only` and the no-flag
default) settle an ask with the model classification as final: an allow
runs the call, while a deny, a failed or an unsure review all refuse with
`permission not given`. Plain `auto` promises no writes, so its unattended gate
stays structural and a line static analysis cannot fully name refuses without a
model call, since a read-only allow verdict must never bless what the barrier
cannot place. `auto+write` classifies exactly what the dialog path classifies,
because the workspace consent already covers the verdict's blast radius.

Every scope installs the interactive barrier's decision inputs, classifier
included, so a call is judged by one rule set and only the dialog differs. A
prompter that cannot open a dialog (plain render in an interactive session)
settles asks through this same unattended path, so permission behavior follows
whether a dialog can open here, never which front end is attached.

`--allow-tools` entries pre-populate the barrier's session-allow memory with the
keys a proactive "allow for session" answer would write, and they hold across the
mode changes that clear session memory. An entry naming a registered tool enables
it, even one its source registered disabled. An unattended allow is always
this-call-only, so no grant ever covers an unnameable line, and a grant never
overrides a hard reject or `permissions.deniedCommands`.

## Built-in tools

`read`, `write`, `edit` and `bash` are enabled by default. `find`, `grep`, `ls`
and the four `git_*` readers are registered disabled: with `bash` available the
model can reach `rg`/`find`/`ls` directly, and they exist for the sub-agent (which
has no shell) and for configurations that run without `bash`. The read-only extras
are `ModeParallel`, as is `read`. `write`, `edit` and `bash` are `ModeSerial`.
Their engine choice and safety model are covered under *Git inspection tools*
below.

The sub-agent trio (`agent_start`, `agent_poll`, `agent_list`) is also registered
under the builtin source, so `/tools` sorts it up front with the core tools, ahead
of any MCP group. The three are presented and toggled as one row: a single
`subagents` entry (`RegisterGroup`) appears instead of three individual tools.

### read (`read.go`)

Line-numbered (`cat -n` style) output so `edit` and the model agree on positions.
Output is bounded by lines, bytes (each at whole lines) and a per-line rune cap.
Binary files are refused. Every successful read is recorded in the tracker.

A text read streams the file in one pass and holds only the requested window,
each of its lines capped, so a one-line page of a huge log costs the window
rather than the file. The pass still runs to EOF: the footer's total and the
tracker's content hash both need the whole count, which is counted and hashed
as it goes past, never stored.

An image file reads as an image block plus its sizing note on a vision model, and
is refused with a note on a text-only model, so the model does not spend a read it
cannot be paid back for. The gate is a pull, not a mirror: `tools.Options.Vision`
closes over the llm registry's active model and is consulted inside `Execute`, so
a `/model` switch, a resume or a plan phase shows up on the very next read with no
host push. A sub-agent on a different `subagent.model` shares the parent's gate,
single-sourced on purpose.

The model always sees the full line-numbered content. The committed display
line carries the path with the section read (`path:start-end`), so no bespoke
summary string is produced here.

### write (`write.go`)

Writes a whole file atomically (temp file + rename) and creates parent
directories. Emits a `Change` (empty → content for new files) through
`Previewer`, rendered before the call is vetted rather than after it applies.
Overwriting an existing file returns a unified diff of what was displaced, the one
part of the change the model did not itself supply. A new file reports its line
count alone.

Writes are never gated on readability. An unreadable existing file still goes
through, but no diff is possible: the preview marks the before side with the
file's byte size and the result reports that the existing content could not be
read, rather than passing the change off as additions.

### edit (`edit.go`)

String replacement against an in-memory buffer, written once at the end so a
multi-edit batch is all-or-nothing. One shared apply path serves both `Execute`
and `DryRun`, preceded by an order-independent validation pass (empty or
duplicated old text) so nothing fails after any write. Every op's span resolves
against the **original** buffer, never another edit's output: edits cannot cascade
and overlapping spans across ops are rejected.

A match ladder resolves each `oldText` through four tiers: exact byte-for-byte,
then canonical (unicode lookalikes folded to ASCII), a whole-block indent shift,
then a fuzzy per-line match. Escalation happens only on *zero* matches, and a tier
that finds several leaves the ambiguity for the caller to reject rather than
guessing. Canon and indent prove their span equal to the `oldText` it claims
before writing, so a mapping bug degrades into a no-match error instead of
corrupting the file. Fuzzy earns its span through bounded guards: a line the
region differs on must be one `newText` rewrites and must differ only inside the
part of that line `newText` rewrites, the region must be the clear best match, and
no line may overlap one an earlier edit wrote.

Only the run between the site's and the replacement's common affixes comes from
`newText`. Text the edit merely quoted keeps the file's own bytes, so a lookalike
the model flattened survives outside the change. Diagnostics run only after every
tier failed and reason in canonical space. Feedback returns a unified diff via
`go-udiff`, bounded by `Elide`, and rides only when there is reason to check the
result (a tier fired, one edit landed on several sites, or the apply duplicated
text). Both writers can echo that diff into their response, gated by
`tools.diffEcho` (see `features/config.md`).

Argument decoding tolerates what models emit in place of the declared schema (a
double-encoded object, a JSON-stringified `edits`, a single edit where an array is
declared). Singleton wrapping lives in `strutil.DecodeArgs` for every tool: a lone
value whose shape fits a declared array field heals into a one-element array, and
leaf values are never reinterpreted. Decode errors surface in model-facing shape
(field plus expected/actual JSON kind), never leaking Go type names.

### bash (`bash.go`)

One non-login `bash -c` process per call: a login shell would reset `PATH` to the
system default and hide user directories such as `~/.local/bin`, Homebrew or nvm.
There is no persistent shell, so `cd` and state cannot confuse later calls. The
shell streams stdout and stderr interleaved to the UI while teeing a bounded copy
for the model, with ANSI escapes stripped and the strip position carried between
chunks. Output past the limit (or carrying one
overlong line) spills **the complete stream** to a file under
`os.TempDir()/ajent-<session>` and the model gets a pointer to it.

The child runs in its own process group, and on timeout or cancellation the whole
group is killed so grandchildren cannot leak. Cancellation yields an **error
result** marked as interrupted with the shared interruption text, so the
transcript reads as an interruption. A timeout stays a distinct non-error result,
and only a death by signal under an expired deadline reads as a timeout, since a
finish that beat the kill keeps its plain status.

#### Background runs

`background: true` detaches the command from the call: the tool starts it and
returns the pid and two log file paths at once, and the model reviews output with
`tail` and stops the run with `kill`. Both files are created before the start, so
a start that fails removes every file it created and names no logs. Logs exist
only for runs that actually started, matching the foreground rule that nothing on
disk claims to hold output.

The run keeps its own process group, and its lifetime is owned by a dedicated
**background root context** on the tool, never the calling turn's, so an interrupt
or timeout cannot kill it. Shutdown cancels that root, so every background group
is killed. The log files are deliberately left behind: they are the record. Live
runs are counted per process on the tool, per-process truth only, so a resumed
session starts at zero and nothing replays them from the transcript. An optional
observer (`tools.Options.Backgrounds`) receives that count on every change as a
bare number, which keeps `pkg/tools` free of front-end dependencies. A publish
landing past teardown is dropped.

The timeout ceiling follows the caller: model calls default to two minutes and cap
at the maximum declared in the schema, while a user-initiated run (a staged `!`
line, marked by `WithUserInitiated`) may name any explicit ceiling or none at
all.

### find / grep / ls (`find.go`, `grep.go`, `ls.go`)

Off-by-default extras for no-shell agents. All three stay inside their root and
never follow a symlink out of it.

- `find`: glob matching with `**` support, listing files via the shared
  `GitTrackedFiles` helper (see *Repository file listing* below) and falling back
  to a bounded Go walk when git is unavailable or yields nothing.
- `grep`: searches file contents in `files`, `content` and `count` modes. The rg
  path and the Go fallback share one output contract, so results read identically
  whichever engine ran. Enumeration stops at the match cap with a named note,
  never silently. Both engines stream: the fallback reads each candidate line by
  line after its binary sniff, so a scan holds one line plus its context window,
  never the file, and a read that fails mid-file reports the file as not searched.
- `ls`: one directory's entries, or the files a wildcard pattern matches. A path
  that exists on disk wins over glob expansion, and a glob with no matches is an
  error so it is never mistaken for an empty listing.

### Git inspection tools (`git.go`, `status.go`, `log.go`, `show.go`, `diff.go`)

`git_status`, `git_log`, `git_show` and `git_diff` inspect repository content, and
a repository is attacker-shaped input. The parent already has `bash`, so it can
run `git` freely through the permission barrier. These tools exist, like
find/grep/ls, for read-only sub-agents that have **no shell** and, more
importantly, **no permission guard**. A child's tool set is structural: it gets
exactly the named read-only tools and nothing can widen it. So a git tool offered
to a child must be *verifiably* read-only against an untrusted repository, not
merely intended to be.

#### Engine: go-git only

A work tree is attacker-shaped: `.gitattributes`, `.git/config`,
`core.hooksPath` and pager or alias configuration all come from whoever owns the
checkout, and several read-only-looking plumbing paths turn that into execution
(textconv/clean/smudge filters, hooks, pagers and config includes). The permission
barrier would normally catch this, but a **sub-agent has no barrier**: its tool
set *is* the gate, so executing system `git` there turns an attacker's repository
into arbitrary code execution with no approval step.

**Decision: go-git is the engine.** It parses objects, trees, refs and diffs
in-process with no subprocess, so a malicious work tree cannot run code. The cost
(a dependency and slower history walking) is acceptable because these are opt-in,
off-by-default tools used by no-shell children on focused investigations. The
module pins go-git v5.

A runtime fallback from go-git to system `git` is rejected: a flag letting an
operator flip a child's tool onto system `git` would reintroduce the execution
surface this design removes and split behaviour between two code paths. The tools
are go-git only. Where the two differ in output shape or correctness, a tool
degrades to a clear error rather than silently emitting something git-shaped but
wrong.

Tree enumeration reads entries by name only and never reaches the filesystem.
go-git's own walkers fetch a blob per path, hard-error blob-filtered clones and
report a failed subtree fetch as end-of-iteration, silently truncating the
listing, so the readers walk trees themselves and every subtree failure surfaces,
all-or-error. Content reads stay strict, so a blob a rendering needs but cannot
read is an error, never a phantom add or deletion.

Unified hunks are rendered by the same go-udiff engine the `edit` preview uses, so
both surfaces produce one diff dialect. go-git supplies the object model and
`git.go` shapes git-style per-file blocks around the shared hunks. Rename pairing
follows content alone the way git's does, since go-git's detector never pairs sides
whose file modes differ.

#### Bounded output

git_show and git_diff stream per-file blocks through the shared bound machinery
instead of building the whole patch in memory: once the result bound is reached
rendering stops and remaining in-scope paths are counted into the footer. Notes
that explain the view (merge basis, untracked and skipped counts) are the only
lines past the bound, since a summary must survive the cut it describes. One
side's content is capped at a blob ceiling, with text past it withheld behind an
explicit note rather than hunks over a truncated view.

A `file` argument is normalized once at parameter parse, so the common model
spellings of "limit to this directory" cannot filter everything out.

`git_log` bounds its own walk: 30 commits by default, up to 1000 with an
explicit `limit`, reporting when history continues past the cut. A directory
scope matches every change beneath it, one file's birth or deletion there
never ends the walk, and only an exact file follows renames (`git log
--follow` style).

#### Plan scopes

The plan workflow enables find/grep/ls and the four git readers explicitly for its
planning and review scopes, so a planner or reviewer can inspect history without
shell. See `plan-design.md`, which needs no new seam since it names read-only
built-ins by name already.

#### Repo resolution

Each call takes an optional `path` (default session cwd, resolved through the
shared `PathPolicy`). The repo root is found from that path, so every object read
is scoped to **that** repository. A `git_show <sha>` never resolves against some
other checkout reachable via `.git` alternates or submodules unless the caller's
path lands inside it.

#### Read-only metadata

The four are registered disabled under source `builtin`, and their names join
`ReadOnlyBuiltins`, which is marked read-only right after registration beside
`ask_user`. That metadata is then the single source of truth downstream: the
headless `--read-only` scope offers exactly what `Registry.ReadOnly` reports, the
permission barrier allows on it under its core-writer veto, and the sub-agent
filter includes a tool only when the parent marks it. No consumer keeps its own
name list or special-cases these names.

Because the mark rides registration rather than enable state, these
disabled-by-default readers keep it: they reach a child and every headless
scope that offers built-ins regardless of enable state, while the interactive
default set stays `read`/`write`/`edit`/`bash` until `tools.enabled` or
`/tools` adds them.

The sub-agent repo-context gate (a child gets git tools only when its own cwd is
inside a work tree) lives with the rest of that filter in
`pkg/subagent/toolset.go`, described in `subagents-design.md`.

#### Work-tree diffs

`git_diff {to: "worktree"}` covers uncommitted changes: base defaults to HEAD and
`from` names any commit-ish, so one call answers both "what changed since I last
committed" and "what changed since release-X". Work-tree mode diffs **everything
since the base**, committed and uncommitted together, as `git diff <ref>` does.
Candidate paths are the union of the base tree, HEAD's tree and the status
entries, since status alone is HEAD-relative. Untracked files are named in a
trailing note, never diffed, and contents inside a checked-out gitlink never count
as untracked, since they belong to the nested repository. `worktree` is only valid
as `to`, so `from: "worktree"` is a usage error.

#### Gitlinks and submodules

Pointer changes render in git's `--submodule` forms: `short` (the default
hunks), `log` (child commit subjects between the pointers) and `diff` (the
child's own patch). The forms relate the two pointers with a bounded
two-sided walk, and a capped walk claims no relation: it reports that its
listing stopped instead of asserting ancestry it did not reach. The work-tree
side of a gitlink is the commit its checkout holds, read through the nested
repository rather than `.gitmodules`, so declared and undeclared submodules
report alike. Nothing checked out leaves the staged index pointer standing,
dirty checkout contents stay quiet (the engine compares commits, not files),
and `git_status` shares these checkout rules, so an undeclared checkout
reports its pointer or nothing instead of a deletion plus a spurious
untracked row.

#### Prompt surface

Descriptions must state what each tool reads, because a child learns them from the
schema channel alone (no "Available tools" list in its system block): that it
operates on the repository at `path`, that it is **read-only**, and when output
was truncated or a delta could not be rendered faithfully, so a partial answer is
never mistaken for complete. Provenance rules in `prompt-design.md` apply. There
is no new prompt block, just tools like any other.

### ask_user (`ask.go`)

Also off by default. `ask_user(question, options?)` puts a decision back to the
user and waits: a closed choice when `options` are given, free text otherwise. It
takes an injected `Options.Ask`, which `pkg/app` supplies over `(*tui.UI).Ask`, so
the tool never imports `pkg/tui`.

No option list is closed: a typed reply returns a **negative index**, reported as
a non-choice rather than a selection, since a reply dressed as an option would
have the model act on a decision the user never made.

`ModeSerial`: a question owns the terminal until answered. Every outcome is a
**normal** result, never an error: a declined question, a missing terminal and an
asker failure all come back as text telling the model to decide for itself and
state its assumption, so a headless run never blocks and never fails a turn. It
touches nothing on disk, so it is marked read-only and needs no approval. Its
description tells the model to ask only when the decision is genuinely the user's,
and never to ask permission to act. That is the barrier's job.

### Plan control tools (`pkg/plan`, source `plan`)

`dev_implement`, `dev_review`, `dev_revise` and `dev_complete` are registered by
`pkg/plan` under source `"plan"` as one `/tools` group,
**lazily on `/plan` and unregistered on every exit path**, so they never exist
outside a workflow. They are marked read-only, so the barrier runs them free
without being widened for anything else. They are the only tools that set
`ToolResult.EndTurn`, and only on their success path. See `plan-design.md` and
`agent-loop-design.md`.

Unregistering a source drops its tools but leaves the registry's group
bookkeeping in place, and group rows hide themselves when their members are
gone, so a second `/plan` re-registers cleanly.

## Shared infrastructure

### Repository file listing (`walk.go`)

`find`, `grep` and projinit's `/init` survey share one enumeration seam:
`GitTrackedFiles(ctx, root)` lists tracked plus untracked non-ignored regular
files as slash names relative to root, empty whenever git cannot answer (not a
work tree, a failure, nothing listed). The helper owns no fallback. Each caller
walks its own way on an empty result (`allWalk` here, projinit its own
dot-skipping file-capped walk), so a failed git or an empty repository degrades
exactly as it did before the copies were shared. Scoping stays inside the
listing: the `.` pathspec plus a `WithinRoot` guard keep names under root even
when an older git emits `../`, Lstat drops symlinks and deleted-but-tracked
entries so no engine follows a link out of root, and unmerged index stages
dedupe. A wedged git dies on the shared 10-second quiet-run bound.

### Path policy (`path.go`)

All file tools resolve arguments through one `PathPolicy`: a leading `~` or
`~/…` expands to the user's home directory, other relative paths join the
session cwd, and symlinks in the longest existing prefix are folded so every
tool agrees on one canonical path (which is also the tracker key). There is no
containment check by default. Extensions layer their own limits via guards.

### Special files (`fileutil.go`)

No tool opens a path that stats as a named pipe, device or socket: the open can
block forever (an unopened FIFO waits for a writer) and such a file carries no
diffable content anyway. One shared predicate and refusal serve every ajent open
site, and the billy filesystems handed to go-git wrap the same refusal
(`guardedFS`), so go-git's own opens of `HEAD`, `config`, the index, refs, object
files and `.gitmodules` cannot hang inside repo opening either. The one go-git
read left unguarded is the work-tree hashing walk, which skips non-regular nodes
before opening. The same rule guards AGENTS.md loading in `pkg/agent` with its own
mask, since agent cannot import tools.

Each surface keeps its own behaviour for a special path: the file tools refuse (a
write must not unlink a node it cannot inspect), measure reports `KindSpecial` so
`@ref` annotates the path, git work-tree diffs render the side as deleted, and the
tracker treats it as changed. Directory listings need no guard, since a fifo fails
the directory open immediately.

### Read tracking (`track.go`)

The tracker records, per observed path, enough to detect that the file is
unchanged on a later read (its modification time, size and a content hash) plus
whether the read was whole. `read` streams its hash in rather than handing over
the bytes, so a windowed read costs the window yet leaves the same baseline a
whole one would. `@ref` expansion uses those records (via
`Unchanged`) to dedupe against an unchanged in-context read, at plan time and
again as each injection runs, so a batch of messages naming one path reads it
once. Only a whole observation, every line displayed from the first, vouches: a
windowed read observes incomplete, so an `@ref` re-injects rather than trusting
a fragment even though the file on disk matches. Images are unpaged and
write/edit produce the full file, so those observe complete. A gate-blocked
image read observes with a note-only mark that stops vouching once images are
enabled (see *Images*): the note dedupes later reads while the gate stays off,
never after it flips.
It is shared by
`read`/`write`/`edit`, which each observe the content they produce so a later
`@file` reflects current state, and exported for reuse outside the package. Safe
for concurrent use.

The tracker also observes directory listings (`ObserveDir`) via an entry-name
fingerprint. `ls` records every real dir it lists (agent calls and injected `@`
refs alike), and `@ref` dedupes a repeat listing through `UnchangedDir`. Unlike
files there is no stable hash, so only the entry set can be compared.

Records describe the *process*, not the context, so a rewind, fork or compaction
can leave them claiming a file is in context when its read was dropped or
elided. The host calls `Reset` from every rebuild path, which makes the next
`@file` re-inject rather than dedupe against a read the model can no longer see.

### Output limits (`limits.go`, `spill.go`)

Each tool has a line/byte budget, and whichever bound is reached first truncates.
The find/grep/ls readers share one budget with the four `git_*` readers (exposed
as `GitResultLimit()`). Limits are `tools.limits` keys (`features/config.md`).

Recovery is one shared path with a single exception:

- **Spill** (bash, grep, find, ls, the `git_*` readers and the generic registry
  bound). Truncation is head-only at whole-line boundaries: keep the leading lines
  that fit within the budget, writing the complete remainder to a fresh file under
  `os.TempDir()/ajent-<session>`. Every spill is its own exclusive fresh file in
  that session dir, so concurrent or sequential spills never share a path and each
  footer pointer names exactly one call's output. A footer only makes that claim
  when the spill file was created and every byte reached it: on failure the note
  says the output could not be written rather than pointing at a missing or
  partial file.
- **Native paging** (read). The source file is the recovery: the footer names the
  next offset and nothing is written to disk. A range wider than the limit is
  refused rather than truncated. The result also carries a
  `ReadTruncatedDetail` mark in `Details`, so a caller injecting it as a whole
  file refuses instead of drafting over a partial view.

`Elide`, rune-capped head and tail with a marker, survives for compaction's
structural reduction and edit feedback only.

### Line endings

Model-visible output is always LF, the package-wide convention, while a write
copies untouched regions verbatim and gives each replacement its neighbouring
lines' ending. `write` overwrites with the existing file's majority ending, and
a new file gets LF.

### Images

Image decode, resize and re-encode lives in `pkg/img` behind a bytes-in,
blocks-out seam: the only package that touches an imaging codec. The rules:

- **Fit, don't reject.** User-supplied images are transformed to fit the inline
  pixel and encoded-size ceilings rather than refused, converting foreign
  formats to png. Anything whose pixels change (a re-encode, EXIF orientation,
  flattening an animation to its first frame) gets a coordinate-mapping note
  beside it so spatial answers stay correct against the source. Animation never
  survives: inline image endpoints document still images only, so every
  animated source is flattened to its first frame before the fit decision and
  the loss is disclosed in the note with the frame count. An animated source
  with no extractable frame is refused like any other undecodable input.
  Refusal is left for what no transform can rescue and for headers claiming
  more pixels than decoding may allocate, checked on the header alone so a
  small file cannot promise gigabytes.
- **Normalize once, at history's door.** The registry guard wrapper is the one
  path every tool result takes, so tool-produced images are fitted there before
  session history persists them. The transcript replays blocks verbatim forever,
  and an oversized image let into history would poison every later request. A
  failure keeps the original block with a note beside it rather than dropping
  output. Bytes that neither decode nor resemble recoverable content become the
  note alone. Sub-agent children run raw tools with no guard chain, so the
  `ToolSource` adapter in `pkg/app` wraps each one with the same rewrite
  (`NormalizeImages`). A child's history is short-lived but it is still history.
- **One gate.** The block-images setting replaces every image with a text note
  at that same seam, so mid-session changes take effect without restarts.
- **Classification before bytes.** The text/binary/image sniffer trusts image
  headers over the NUL scan, because most image headers contain NULs and would
  otherwise read as binary.

## Agent integration

`pkg/app` builds the set with `tools.Builtins(Options{Cwd, SessionID,
ShellCommands})` and hands the registry to the agent loop as its `ToolSet`.
Per turn the loop:

1. Mirrors the enabled names into state from one snapshot, so the transcript
   records what the turn could call and a later resume can restore the same set.
2. Takes one snapshot per step and builds the step's handlers from it, so the
   kernel never advertises a name the step cannot answer (per-step resolution,
   see `agent-loop-design.md`).
3. Dispatches tool calls: parallel when the model supports it and every call is
   `ModeParallel`, serial otherwise. Results are appended in call order.
4. Runs each call through the guard chain and any asker inside `Execute`, and
   surfaces permission outcomes as `Display`/`Details` onto the recorded
   `ToolResultBlock`, so the transcript shows why a call ran or was refused.
