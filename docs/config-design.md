# Configuration design

How `pkg/config` answers "where does this value come from", and how `/settings`
changes it. It is the single configuration system for ajent: layered loading
with per-key provenance, a schema-derived environment binding, session
overrides that survive resume, an ordered writer that preserves unknown keys,
and a mid-session re-read (`/reload`) that keeps all of that intact.

## The home directory

`pkg/paths` resolves the ajent home, honoring `AJENT_HOME`, as a leaf package both
this one and client-side packages import directly. Everything it creates under the
home is pinned to owner-only access (`DirPerm`, 0700). Its `SubDir` helper
materializes a named subdirectory such as the control socket dir or the sessions
root, tightening a group or world accessible mode in place and reporting what it
found as a warning. Callers surface that warning beside their other startup output:
the notice line interactively, stderr under serve and CLI paths.

The control directory holds one subdirectory per served session, and inside it one socket
plus one discovery record per running instance, named for that instance's writer
token (see `session-design.md`). Per-instance naming is what lets two processes serve
one session at a time and keeps every removal scoped to the remover's own token. The
layout belongs to the control surface (see `control-design.md`), and the directory is
created and pinned through the same `SubDir` path as every other ajent-owned directory.

## Layers

Configuration resolves lowest to highest precedence:

1. **default**: compiled in (`config.Defaults()`), kept as a JSON literal so it
   reports `(default)` like any other source.
2. **user**: the user's `~/.ajent/config.json`.
3. **project**: `<workspace>/.ajent/config.json`, committed at the team's discretion.
4. **env**: bound from `AJENT_*` variables, one per scalar key (a dotted path
   `p.q.r` binds to `AJENT_P_Q_R`). An unparseable number or boolean warns and
   keeps the lower layer rather than failing startup.
5. **flag**: set by the caller at startup over an empty base. Only `model`,
   `ui.render` and `agent.systemPrompt` ride it, and the one-shot flags
   deliberately do not (see below).
6. **session**: per-key session overrides that survive resume, recorded from
   `/settings` and runtime mode cycles, empty at a fresh start.

Merge is per-key: objects fold deeply, arrays and scalars replace wholesale. A
JSON `null` never replaces an object subtree (it cannot deep-fold), so it is
ignored at merge time instead of stripping every default beneath it. Object keys
that match the schema only by letter case are normalized to each field's
declared name when a file layer loads, so merge, provenance and typed decode
agree on one spelling.

File layers follow one document rule, shared with models.json and mcp.json via
`RelaxedObject`: blank or comment-only content behaves as an absent layer,
while any other top-level value that is not an object fails startup naming the
file and line. A stray word must never surface later as "layer user is not a
JSON object".

`Resolved.Explain(key)` returns the resolved value plus the layer that supplied
it. That is the difference between a config system and a mystery.

### Session override reset

`ClearSession` is the layer's one removal primitive: it drops keys (pruning
intermediate objects left empty) so normal precedence applies again. The Reset
overrides row in `/settings` offers `SessionOverrides`' dotted paths plus an
all-keys entry, and each reset re-applies the key's resolved value live, so the
surface never reports one layer while running another. A reset records a
JSON-null `setting_change` (never for permission mode), which the resume seed
reads back as removal rather than re-applying.

A `Set` is safe for concurrent use: settings are read while a turn runs (the
prompt pump, mid-turn compaction) and written from key handlers on another
goroutine (a permission mode cycle never waits for the turn). A mutex
serializes layer writes and merge, and each merged `Resolved` is immutable once
built, so readers hold a stable snapshot across later writes.

## Reload

`Set.Reload()` re-reads the user, project and environment layers in place. The
`*Set` pointer never changes, so closures holding it keep working. It **leaves session
overrides and flags untouched**, which is what makes a reload safe: those outrank every
file layer, so applying merged values can never undo a choice `/model`, Shift+Tab or a
"this session only" edit already made. No provenance check is needed anywhere on the
path. A failed layer read aborts the reload with an error and leaves the previous
configuration live, so a half-written `config.json` never takes effect.

Two rules bound what `/reload` (command-design.md) does with the merged result:

- **It writes nothing**: adopting a model the files name goes through the host's
  `applyModel`, which rebases state, ledger and status line without the
  persistence `SetModel` adds.
- **It never enables a tool, nor disables a live one.** `tools.enabled` is not
  re-applied. An MCP server this edit adds or widens keeps its live enabled set across
  re-registration (mcp-design.md), and nothing already running is turned off. A server
  dropped from the file still narrows the set.

One asymmetry: config.json's `model` is adopted mid-session, but models.json's
`defaultModel` is not. An edited file default waits for a restart.

Startup-only keys cannot be re-applied: `/reload` compares them against the
last reported values and names what moved, reporting an edit once instead of on
every later reload.

## Secrets

A literal `apiKey` belongs in the user layer only. Reading the project layer strips
`providers.*.apiKey` and warns per removed key. Those files end up on disk other people can
read or commit, so a shared secret is ignored rather than honored. The user layer keeps its
key but checks the file's permissions whenever it carries one, warning when the file is
group or world readable.

## The schema

The schema is a single typed settings root whose fields mirror the config
blocks: the default model key, reasoning level/retain as text names, the agent
turn-loop options (an optional per-turn step cap), and typed blocks for tools,
permissions, compaction, sub-agent settings, and UI render/palette.

Enum-valued keys are stored as their text names and parsed by the caller, each
package parsing its own.

A key copied once into objects built during startup is **startup-only**: no session
override reaches the live object, so `/reload` reports an edit instead of applying it.
Most such keys take no `/settings` row. A key deliberately absent from the
defaults layer makes `Explain` report `(default)` for it. `subagent.maxConcurrent`
and `maxSteps` keep theirs because an override still persists to a later run.
pkg/app's `startupKeys` snapshot is the full list.

Retain defaults per model rather than per layer: the global layers pin no
value, so an unset policy survives layering and resolves against the model's
caps. An explicit choice in any layer still wins through normal precedence.

Per-key semantics, defaults, env bindings and live-vs-restart behavior for every
block (`model`, `permissions`, `tools`, `subagent`, `agent`, `ui`, `images`,
`control`) are specified in `features/config.md`. Three of their rules are
architectural:

- One-shot permission flags and `--allow-tools` never write the flag layer. They
  settle calls and seed the barrier's session-allow memory, so `Explain` keeps
  reporting the file's own values (see `features/permissions.md` and
  `tools-design.md`, "Auto scopes").
- `permissions.safeCommands` and `deniedCommands` are barrier inputs, matched
  through the barrier's quote-aware analyser (`features/permissions.md` has the
  per-command rules). The denied check runs first in the barrier's verdict after
  user-initiation, and only an agent call hits it: a human's own staged `!` line
  owns its shell.
- The configured permission mode is authoritative on every start. A session
  resumes with its own transcript but starts from the resolved mode.

## The writer

Saving re-marshals an order-preserving object tree: unknown keys and key order
survive, formatting is normalized, comments are dropped. A save that lands
having dropped `//` comments warns about the loss. A refused or failed write
changes nothing, so it reports no warnings beside its error. Writes go through
`WriteFileAtomic` with secret permissions.

Only hand-edit artifacts the parser can fully consume are forgiven: `//` line
comments and trailing commas, blanked by RelaxJSON before the rewrite. A save
refuses content that cannot survive a tree rebuild instead of dropping it
silently (Load rejects these shapes too): bytes after the top-level value, and
a top-level value that is not an object. Setting a key must never discard the
document it was handed. The refusal names the file and position like every load
failure. Such content can only appear by editing while ajent runs.

A save is a whole-file replacement, so without coordination two concurrent
sessions compose last-writer-wins over every key. User-layer saves and the
models-file save (`SaveModelsFile`) therefore hold a cross-process advisory lock
across the entire read-modify-write through `config.LockSave`, a single
exclusive flock on one lock file in the config directory shared by every
locked writer. One file suffices because every locked target lives there and
each write takes milliseconds. A leftover lockfile after a crash is inert,
since the kernel releases flock on process death. Where flock does not exist
the file is never created.

Acquisition must never block dispatch, because command handlers run inline on
the prompt pump. `LockSave` polls briefly and then proceeds
unlocked, as it does wherever locking is unavailable. Degradation is silent,
since locking may not turn saves into errors or a hang ("a failed save stays
a warning"). The project layer deliberately stays outside the lock, where a
lockfile would be permanent untracked clutter in the user's repo. The
best-effort caches (the discovery cache, update check) stay outside it too,
because they read outside the writer so a write-side lock closes nothing.
Session files are covered in session-design.md.

`OverlayJSON` exposes the same preservation rule for typed saves elsewhere:
struct-marshaled JSON overlays a file's contents, keeping keys the given schema
does not declare (array elements pair by their `id`). models.json saving uses
it (see providers-design.md).

## Build version

`pkg/version` owns the exported `Version` var, a build-time value resolved by
precedence: ldflags injection → `debug.ReadBuildInfo` module version (when not
`(devel)`) → `dev`. It is deliberately **not** part of the layered config schema
or `config.json`, so it never appears in settings or overrides.

## Update check cache

Disposable caches live under a cache directory (`config.CachePath`), a sibling
directory to the layered config files. The remote-version check reads and writes
a small cache file there: the fetched version plus the time it was checked and
the time a notice was last shown.

Two TTLs bound it: how long a fetched version is reused before the tags endpoint
is hit again, and the minimum interval between update notices. The check only
reports for real builds, never `dev`. A failed fetch keeps the stale cached tag,
and only a failed check with no cached version reports an error. Both writes are
best-effort, so a broken cache directory cannot break startup.

`disableUpdateCheck` (a top-level Settings bool, env `AJENT_DISABLEUPDATECHECK`)
is read once at startup in pkg/app: it gates only the probe, so an edit has
nothing to restart into.

## The rule

`llm ↛ pkg/config`, always: the llm module is a separate module and cannot import
the root, and a boundary test in `llm/` fails the build that tries.
`pkg/config` reaches the other way for the models file only: `models.go`
imports `llm/config` for the shapes it decodes and saves, and the settings
schema and the writer stay free of llm types.

Keys ajent owns that the llm schema does not declare (per-model compaction
policy) are ajent's own file schema, built by embedding the llm types and
shadowing only the fields ajent keys sit beneath. A key is declared once, so
`UnknownKeys` and `OverlayJSON` see it with no exemption, and a key the llm
schema adds later is ajent's without an edit. Two invariants hold it together:
never redeclare a key the embedded type declares at the same depth, and build
a shadowed list on the shadow, since a copy left on the embedded field is
dropped at marshal. `ModelsFile.LLM()` is the registry's view and the only
thing that rides an llm type upward. Cross-schema folding happens in `pkg/app`
(`run.go` at startup, `reload.go` on `/reload`), above both.
