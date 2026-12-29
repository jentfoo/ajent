# Config

`config.json` holds everything except providers and models (those live in
`models.json`): which model starts a session, how the agent
behaves, what the barrier allows, and how the UI looks. This file lists every
key with its default, its `AJENT_*` environment binding, and whether an edit
takes effect live or needs a restart.

## Files and layers

Configuration resolves lowest to highest:

| Layer | Source | Who writes it |
|---|---|---|
| default | compiled in (reported as `(default)`) | never |
| user | `~/.ajent/config.json` | `/settings`, `/model`, the theme picker |
| project | `<workspace>/.ajent/config.json` | project-scope `/settings` saves. Commit at the team's discretion |
| env | one `AJENT_*` variable per scalar key | your shell |
| flag | `-m/--model`, `--render <mode>`, `--system <text>` | ajent, at startup |
| session | `/settings` edits | the running session, survives resume |

Files set any subset of the keys. A file that omits a key leaves lower layers
in charge. Merge is per-key: objects fold deeply, arrays and scalars replace
wholesale. `AJENT_HOME` moves the whole home directory (`~/.ajent` by default),
it is not a config key.

Both files parse leniently: `//` comments and trailing commas are
accepted, blank or comment-only content behaves as an absent file, unknown,
duplicate or wrong-typed keys warn instead of blocking startup, and a top-level
value that is not a JSON object fails with the file and line named. Key spellings
that differ only in letter case are normalized to each key's declared name.

One secret rule: a literal `apiKey` is honored in the user layer only.
The project layer has any `providers.*.apiKey` stripped with a warning,
because those files end up where other people can read them. A `/config set`
that targets the project layer still writes the key, so expect that warning
on the next start.

## Env bindings

Every scalar key binds mechanically from its dotted path, preserving case:
`p.q.r` becomes `AJENT_P_Q_R`, so `permissions.mode` is
`AJENT_PERMISSIONS_MODE` and `tools.limits.refInject.lines` is
`AJENT_TOOLS_LIMITS_REFINJECT_LINES`. The rules:

- slice keys (`tools.enabled`, `safeCommands`, the keymap lists) have no binding
- an unparseable number or boolean warns and keeps the lower layer's value, it
  never fails startup
- two keys also bind a documented alias: `agent.systemPrompt` answers to both
  `AJENT_AGENT_SYSTEMPROMPT` (mechanical) and `AJENT_AGENT_SYSTEM_PROMPT`, and
  `permissions.classifierModel` to both `AJENT_PERMISSIONS_CLASSIFIERMODEL` and
  `AJENT_PERMISSIONS_CLASSIFIER_MODEL`. When both are set the mechanical spelling wins

An env var outranks every config file, and a flag outranks an env var. To try a
value for one run, env is usually what you want (`AJENT_TOOLS_DIFFECHO=never ajent`).

## Model and reasoning

| Key | Default | Env binding |
|---|---|---|
| `model` | first known model from the registry | `AJENT_MODEL` |

The default model for a fresh start, as a `provider/model` key or any name the
registry resolves. A `/model` change writes your most recent choice to the user
layer, so it survives restarts. A value pinned in project config (or an
`-m` flag) still outranks that write, and a failed save only warns rather than
undoing your choice.

Two functions run on models of their own: `subagent.model` for sub-agent children
and `permissions.classifierModel` for the permission classifier. Each takes any
known model key, and an empty value or `default` means the session model, so
a `/model` switch carries a helper along until you pin it. A key the registry
cannot resolve warns at start and at `/reload` and falls back to the session
model.

| Key | Default | Env binding |
|---|---|---|
| `reasoning.level` | `medium` | `AJENT_REASONING_LEVEL` |
| `reasoning.retain` | unset, model's own default | `AJENT_REASONING_RETAIN` |
| `reasoning.budget` | none (provider decides) | `AJENT_REASONING_BUDGET` |
| `reasoning.hide` | `false`, thinking streams into the view | `AJENT_REASONING_HIDE` |

`level` names one of the seven reasoning strengths and `retain` how much
thinking stays in the history sent back (`default`, `none`, `lastTurn`,
`wholeTurn`, `all`). Only what gets sent changes, the transcript keeps
everything. `default` behaves like leaving `retain` out, following the model's
own policy.
A leftover `reasoning.show` key warns as unknown and does nothing.

## Agent turn loop

| Key | Default | Env binding |
|---|---|---|
| `agent.maxSteps` | unlimited | `AJENT_AGENT_MAXSTEPS` |
| `agent.turnRetries` | 4 | `AJENT_AGENT_TURNRETRIES` |
| `agent.systemPrompt` | ajent's own guidance | `AJENT_AGENT_SYSTEMPROMPT`, also `AJENT_AGENT_SYSTEM_PROMPT` |

`maxSteps` optionally caps one turn's tool-calling iterations, absent or zero
means unlimited. `turnRetries` is how many times a failed model call is
re-requested before the turn fails, with backoff: dropped connections,
truncated streams and overloaded providers retry, permanent errors (bad
request, no credentials) never do, and `0` keeps the default rather than
disabling retries.

`systemPrompt` replaces ajent's default prose guidance in the system prompt
(the opening sentence and guideline bullets) when set. Environment facts,
project instructions (`AGENTS.md`) and extension snippets still follow, since
tools depend on them. A trailing newline is trimmed. The `--system <text>` flag
sets it for one run.

## Tools

| Key | Default | Env binding |
|---|---|---|
| `tools.enabled` | `["read", "write", "edit", "bash"]` | none (slice) |
| `tools.shellCommands` | none beyond the built-in set | none (slice) |
| `tools.diffEcho` | `validate` | `AJENT_TOOLS_DIFFECHO` |

`enabled` is which built-ins start enabled, toggleable per session with
`/tools`. It replaces the default set rather than adding to it. `shellCommands`
names extra shell commands the `bash` tool description may advertise, alongside
the built-in set (`ls`, `grep`, `find`, `diff`, `wc`). A name is advertised only
if it exists on PATH and is not refused by `permissions.deniedCommands`.

`diffEcho` names when `write`/`edit` results echo a unified diff of the change:
`never`, `validate` (echo what was validated), `overwrite` (`write`'s
displaced-content diff only) or `always`. An unknown value warns and keeps the
default.

### Tool output limits

Each tool's output truncates at whichever limit it hits first. Every key
takes `lines`, `bytes` or both, and a value left out or set to `0` keeps that
tool's default below:

| Tool | Default lines / bytes | Env binding pattern |
|---|---|---|
| `tools.limits.bash` | 4000 lines / 32768 bytes (32 KB) | `AJENT_TOOLS_LIMITS_BASH_LINES`, `_BYTES` |
| `tools.limits.read` | 2000 lines / 536870912 bytes (512 MB) | `AJENT_TOOLS_LIMITS_READ_*` |
| `tools.limits.find` | 500 lines / 16384 bytes (16 KB) | `AJENT_TOOLS_LIMITS_FIND_LINES`, `_BYTES` |
| `tools.limits.grep` | 1000 lines / 131072 bytes (128 KB) | `AJENT_TOOLS_LIMITS_GREP_*` |
| `tools.limits.ls` | 500 lines / 16384 bytes (16 KB) | `AJENT_TOOLS_LIMITS_LS_LINES`, `_BYTES` |
| `tools.limits.git` | 100 lines / 16384 bytes (16 KB), shared by all four `git_*` readers | `AJENT_TOOLS_LIMITS_GIT_*` |
| `tools.limits.other` | 200 lines / 65536 bytes (64 KB), MCP and extension tools without their own bound | `AJENT_TOOLS_LIMITS_OTHER_*` |
| `tools.limits.refInject` | 2000 lines / 131072 bytes, per `@path` reference | `AJENT_TOOLS_LIMITS_REFINJECT_*` |
| `tools.limits.refTotal` | unbounded lines / 131072 bytes across all `@path` content | `AJENT_TOOLS_LIMITS_REFTOTAL_*` |

## Permissions

| Key | Default | Env binding |
|---|---|---|
| `permissions.mode` | `allow-read` | `AJENT_PERMISSIONS_MODE` |
| `permissions.headlessMode` | `auto+write` when unset | `AJENT_PERMISSIONS_HEADLESSMODE` |
| `permissions.classifierModel` | empty, the session model | `AJENT_PERMISSIONS_CLASSIFIERMODEL`, also `AJENT_PERMISSIONS_CLASSIFIER_MODEL` |
| `permissions.safeCommands` | empty | none (slice) |
| `permissions.deniedCommands` | empty | none (slice) |

`mode` is the interactive barrier mode: `allow-read`, `auto`, `auto+write`,
`allow-all` or `block-all`. Shift+Tab cycles it for the session without touching config.

`headlessMode` is the one-shot (`-p`, piped) barrier mode, kept separate from
`mode` because unattended sessions gate so differently. Interactive runs never
read it, and a scope flag beats both it and the default.

`classifierModel` names the model judging calls under `auto` and `auto+write`.

`safeCommands` lists extra auto-run entries. `deniedCommands` refuses its
entries without prompting in every mode, allow-all included, and may name core
writers as a safety gate. An entry can be a tool name, an MCP server
namespace or a bash command line.

## Compaction

| Key | Default | Env binding |
|---|---|---|
| `compaction.auto` | `true` | `AJENT_COMPACTION_AUTO` |
| `compaction.threshold` | `0.8` | `AJENT_COMPACTION_THRESHOLD` |
| `compaction.minSteps` | `2` | `AJENT_COMPACTION_MINSTEPS` |
| `compaction.verbatimFraction` | `0.1` | `AJENT_COMPACTION_VERBATIMFRACTION` |

Automatic context reduction fires when history reaches `threshold`, a fraction
of the model's window (or an absolute token count, when given as one).
`auto: false` stops the automatic trigger only: `/compact` still works, and an
overflow still recovers. A model that sets its own `compactThreshold` in
`models.json` keeps it, and this `threshold` is the default for those that do
not. Changing the threshold also re-arms automatic compaction after an earlier
attempt could not reduce the session.

## Sub-agents

| Key | Default | Env binding |
|---|---|---|
| `subagent.model` | empty, the session model | `AJENT_SUBAGENT_MODEL` |
| `subagent.maxConcurrent` | 8 | `AJENT_SUBAGENT_MAXCONCURRENT` |
| `subagent.maxPollWait` | `"10m"` | `AJENT_SUBAGENT_MAXPOLLWAIT` |
| `subagent.maxSteps` | 200 | `AJENT_SUBAGENT_MAXSTEPS` |

`model` pins children to a model of their own, else they follow the session
model. `maxConcurrent` caps parallel jobs with the rest queued in
order, `maxPollWait` is how long one `agent_poll` blocks before reporting the
job still running (like `"20m"` or `"90s"`, a bad value warns and keeps the
default), and `maxSteps`
bounds one child's turn so a runaway investigation cannot burn tokens forever.

## UI

| Key | Default | Env binding |
|---|---|---|
| `ui.render` | `auto` | `AJENT_UI_RENDER` |
| `ui.color` | `auto` | `AJENT_UI_COLOR` |
| `ui.theme` | `dark` | `AJENT_UI_THEME` |
| `ui.keymap.submit` | `["enter"]` | none (slice) |
| `ui.keymap.newline` | `["ctrl+j", "alt+enter"]` | none (slice) |

`render` is the paint mode: `auto`, `inline`, `alt` or `plain`. An unknown value fails
startup, since there is no safe paint mode to guess.

`color` names a color depth: `auto` (detects from `TERM` and `COLORTERM`),
`none`, `basic`, `256` or `true`. Any other value than those names the depth
outright. This is the escape hatch for a terminal classified badly in either
direction (`256` turns on syntax highlighting where detection was too
conservative, `none` turns color off). An unknown name warns and falls back to
detection.

`theme` picks one of the built-in palettes: `dark`, `dark-cool`, `dark-warm`,
`dark-muted`, `light`, `light-cool`, `light-warm`, `light-muted`. The first-run picker appears only when no config file, environment
variable or command-line flag has already chosen a theme. Picking one writes it
here, and `/settings → Theme` recolors the live UI. An unknown name warns and
uses the default.

The keymap lists are overrides over hard-coded defaults, so an unlisted key
keeps its default. To make Enter insert a newline and Alt+Enter send:
`"keymap": { "submit": ["alt+enter"], "newline": ["enter"] }`. A key bound to
both actions, or an override leaving nothing to submit, warns and falls back to
the defaults at startup.

## Images and control

| Key | Default | Env binding |
|---|---|---|
| `images.block` | `false` | `AJENT_IMAGES_BLOCK` |

`block`, when true, prevents any image block from reaching the model: pastes,
`@file.png` references and tool images all become an
`Image reading is disabled.` text note, and `/settings → Block
images` flips it live for the session.

| Key | Default | Env binding |
|---|---|---|
| `control.enabled` | `false` | `AJENT_CONTROL_ENABLED` |
| `control.oneshot` | `false` | `AJENT_CONTROL_ONESHOT` |

`enabled` exposes the running session on a same-user unix socket so other
programs or terminals can join it, and allows `--serve`, which implies it
whatever config says.

`oneshot` gives one-shot runs (`-p`, positional or piped prompts) that socket
while their turn runs, serving observers plus the two turn verbs: submit steers
mid-turn and interrupt aborts it, which ends the run. Only a one-shot reads it,
at startup, so each run picks up an edit on its own.

## Update check

| Key | Default | Env binding |
|---|---|---|
| `disableUpdateCheck` | `false` | `AJENT_DISABLEUPDATECHECK` |

Turns off the startup update-available notice.

## Editing settings

`/settings` lists every key that can be edited safely, each row showing its
current value and which layer supplied it. Saving offers user or project as the
target layer, or "this session only", which holds an override in the session
layer instead of writing any file.

Session overrides survive resume: they are recorded on the transcript and
re-applied when the session comes back, above every file layer.
`permissions.mode` is the one exception, its cycles apply for the run only and
a resumed session starts from the configured (or default) mode. `/settings →
Reset overrides` removes them one at a time or all at once, so lower layers
apply again.

Some keys are copied into objects built during startup and cannot be re-applied
to a running session: everything in the agent turn loop, the sub-agent
concurrency, step and poll caps, UI render/color/keymap setup,
`tools.shellCommands`, `tools.diffEcho`, the barrier's safe/denied lists and
`control.enabled`. A `/reload` (which re-reads all three files plus env) names
any of these that changed instead of applying them. `disableUpdateCheck` also
reads once at startup, but it gates only the update probe, so an edit has
nothing to restart into and a reload has nothing to report. A reload adopts
everything else live: model, the sub-agent and classifier models, reasoning
rows, compaction bounds, permission mode, theme and image blocking.
The one further exception is `tools.enabled`, which a reload deliberately skips:
it never enables a tool or disables a live one, toggles stay with `/tools`.

