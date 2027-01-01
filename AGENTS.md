## Project Overview

`ajent` is a lightweight CLI coding agent written in Go: a terminal front end over a
turn loop that streams from an LLM provider, runs tools, and persists every turn as a
resumable JSONL transcript. The provider layer ships as a nested module at `llm/`.
No vendor SDKs, no TUI framework.

## Commands

```sh
make build        # -> ./bin/ajent
make test         # go test -short ./..., then the llm/ and demo/ modules
make test-all     # go test -race -cover ./..., then the llm/ and demo/ modules
make lint         # gofmt changed files, then golangci-lint + go vet (root, llm/, demo/)
```

## Documentation contract

`docs/*-design.md` describes the **high-level architecture**, never a mirror of the
codebase. Each doc covers one package boundary or cross-cutting concern: import rules,
ownership, and the invariants code changes must hold (purity, cache stability, ordering,
precedence), plus a short why for each. Read the doc before working in a package, and
update it only when your change alters the architecture or adds a boundary. Rationale
for helpers, fields or defaults belongs in code comments, user-facing reference in
`docs/features/`.

`docs/control-api.md` describes and mirrors the exact control wire format. Update it
together with `pkg/ctl` whenever a shape, method or vocabulary changes.

The README highlights what a newcomer needs, not every function or feature. Update it
when you introduce something new users need to find.

`docs/features/` completes that user-facing half: one usage-level file per surface,
written for the people using ajent rather than the engineers building it, so feature
questions get answered from what ajent actually does instead of guesswork, covering
everything the README trims out. Any change that adds, renames or alters something
user visible updates the matching file. One fact lives in exactly one file.
- `agents.md` - sub-agents (`agent_start`/`poll`/`list`) and the `/plan` two-model workflow
- `cli.md` - install, update, first run, every command-line flag, headless one-shots (prompt sources, exit codes, `-o json` events, scripting)
- `commands.md` - input-line grammar (`/command`, `!shell`, `!!`, `@path`), completion,
  every slash command, project instructions
- `config.md` - every `config.json` key with its layer, default and `AJENT_*` binding, live vs restart behavior
- `mcp.md` - `mcp.json` servers, read-only marking, loading and lifecycle, `/mcp`
- `models.md` - `models.json` providers, flavors, discovery, model declarations, reasoning controls
- `permissions.md` - the five barrier modes, decision order, classifier, approval dialog,
  session grants, safe/denied lists, headless refusals
- `sessions.md` - naming, resume matching, rewind/fork, deletion, concurrent processes,
  compaction, control socket overview
- `tui.md` - paint modes, screen anatomy, every keybinding per surface, status line,
  markdown rendering, images

| Document | Package(s) / scope | What it contains |
|---|---|---|
| `agent-loop-design.md` | `pkg/agent` | The turn loop (prompt → stream → tool-call → repeat), single-owner `State`, the event sink front ends adapt onto, interruption as a first-class operation. Reference for how tools, sessions and compaction build on it. |
| `providers-design.md` | `llm` (+ ajent's loader in `pkg/config`) | One streaming interface over four wire dialects: the content model, event stream, normalisation pass (`Prepare`), capabilities vs special cases, discovery, retry. Rules for wire structs and what must never leak upward. The consumer-facing contract is `llm/README.md`. |
| `tools-design.md` | `pkg/tools` (+ `pkg/agent.Tool`) | The `Tool` interface and registry, built-in tools (incl. the four read-only git readers on go-git), and shared infra: path policy, read tracking, output limits, the guard chain. |
| `session-design.md` | `pkg/session`, CLI resume | Append-only JSONL transcript as source of truth with an entry/parent tree, branching, rewind/fork, resume (`--resume`, `--continue`, `--session <name>`) and named sessions, deletion (`--delete`, `--delete-old` via `DeleteSession`/`DeleteOldSessions`). Schema and replay rules. |
| `compaction-design.md` | `pkg/compact` (+ session) | Verbatim-band + checkpoint model: keep the most recent steps verbatim, fold everything older into one structured summary recorded on a compaction entry and replayed. Free structural reduction shapes only the summariser's transcript. Uses `prompt-design.md` summaries. |
| `command-design.md` | `pkg/command`, `pkg/refs`, TUI overlay | Dispatch of every non-prompt line: slash-command registry (open to MCP), direct `!` shell execution via the stager (`!!` runs excluded from context), `@`-path expansion with auto-read and completion. |
| `tui-design.md` | `pkg/tui` | Render modes, the paint layer, interaction rules, and the goals in priority order (scrollback survival, minimal chrome, correct formatting) that drive every hard decision. No external TUI framework. |
| `mcp-design.md` | `pkg/mcp` (+ registry states in `pkg/tools`, `/mcp` in `pkg/command`, TUI group rows) | The MCP client and server manager: config merge of `mcp.json`, transports, the bridge that turns remote tools into `agent.Tool`, lifecycle (startup modes, reconnect), deferred loading. Boundary rules for keeping mcp-go isolated to `pkg/mcp`. |
| `config-design.md` | `pkg/config`, `pkg/paths` | Layered loading with per-key provenance and precedence (default → user → project → local), schema-derived environment binding, session overrides that survive resume, the ordered writer, secrets handling (`apiKey`) rules. `pkg/paths` is the ajent-home resolution both config and client-side packages share. |
| `subagents-design.md` | `pkg/subagent` (+ seams in `pkg/agent`, `pkg/tokens`, `pkg/config`) | Fan-out of read-only investigation into throwaway child agents: the structural tool filter (never `agent_*`, never shell), activity-row sink, bounded concurrency and per-job cancellation, completion notification with delivery confirmation (`Input.Delivered`), child spend accounting. Boundary rules keep it decoupled from tools/tui/command via narrow interfaces supplied by pkg/app. |
| `plan-design.md` | `pkg/plan` (+ seams in `pkg/agent`, `pkg/session`, `pkg/tools`) | The two-model `/plan` workflow: phases as branches of the session tree rather than projections of one message list, the `Host` boundary, the user gate on the drafted plan, per-phase model and tool scope with guaranteed restore, `dev_*` control tools and `ToolResult.EndTurn`, persistence and resume. |
| `control-design.md` | `pkg/client`, `pkg/ctl` (+ the server in `pkg/app`) | The per-session control socket, serve mode and attach mode: the single control seat (claim, release-on-EOF, observer refusals), one routing path for every write method, transcript `origin` provenance for controller prompts, fail-open delivery with seq ordering and the watermark rule, the security model. |
| `control-api.md` | external controllers, the wire contract of `pkg/ctl` and `pkg/client` | The API reference a controller implements against: transport and framing, discovery records, every method and event with exact payload keys, error codes and vocabularies, reconciliation rules, transcript backfill. Mirrors the wire by design, so update it whenever a shape changes. |
| `prompt-design.md` | every string sent to a model | Each prompt surface ajent sends, plus the principles enforced by tests: cache-stability of the system block, cheap/stable/honest prompts, provenance markers on all injected content. The single reference for prompting. |

## Architecture

### The llm module (`llm/`)

The provider layer is a nested Go module at `llm/`: the root `llm` package
plus `tokens`, `httputil` and `loop`. The llm module imports nothing from the root,
which `llm/boundary_test.go` turns into a build failure rather than a style
point. Its consumer-facing contract is `llm/README.md`.

### Outbound HTTP (`llm/httputil`)

Every outbound request goes through this one hardened leaf package. It knows nothing
about providers and owns all hardening (no redirects, env proxies, explicit pool bounds,
credential redaction). MCP traffic is not on this client. mcp-go owns its own transports.

### The turn loop (`pkg/agent`)

`Agent` owns one `State`, owned by the goroutine running the turn. Input is single-owner:
mid-turn steering and follow-up are separate paths, never a second concurrent prompt.
The turn itself is `llm/loop.Run` over a `Transcript` adapter: the kernel owns the step
transitions, and ajent keeps its queue driver, `Input` framing, permission barrier,
`Output` streaming, ledger and transcript-tree compactor.

Invariants worth memorising:

- Assembling messages from state is **pure**. Compaction and plan projection transform
  the assembled list, never `State`.
- The system block stays **cache-stable** across requests in a session (only day-granular
  date and project-instruction reloads may differ).
- On abort every unanswered tool call gets an error result. A dangling one breaks the next
  request permanently. Tool errors are results appended in **call order**, not Go errors.
- Parallel dispatch only when every call allows it and the model supports it.

### Providers (`llm`)

One streaming interface over four wire dialects (three ride one compat shim). Differences that
can't be normalised are declared as `Capabilities`, never leaked upward. A single
normalisation pass means what is counted is what is sent.

### Sessions and compaction

The transcript is the source of truth: append-only JSONL forming a **tree** via parent ids,
never deleted. Rewinding forks from an earlier point. Compaction folds everything before a
verbatim band into one checkpoint recorded on a `compaction` entry and replayed on every
rebuild. Only the newest applies, so each run recomputes cumulatively.

### Front end and dispatch

`pkg/app` is the only wiring layer. It classifies each line as prompt /
`/command` / `!shell`, feeds ordering to a single **prompt pump** goroutine, and sends shell
lines straight to a non-blocking stager. A one-shot (`-p`, or any piped stdio) run wires the same
loop onto a stdout drain instead of the TUI. Its safety model is the auto+write default (the
tool set still carries part of it: scope flags decide what's offered), not unrestricted
allow-all. Exit codes are `app.ExitOK`/`ExitUsage`/
`ExitTurn`: 0 answer, 1 usage/setup error, 2 failed turn.

### Permission barrier (`pkg/permit`)

The tool gate classifies every call and prompts for approval. It imports only agent/tools,
never tui, so headless stays free. Only **verifiably read-only** actions run without
approval: built-in readers by name, declared-read-only tools (MCP hint / config globs),
bash through a quote-aware analyser. Network commands are never read-only.

### Package map

One line per package: role, then import boundaries (`(leaf)` = no internal deps).
Depth lives in the design docs above.

- **`pkg/agent`**: the turn loop, which everything else builds on. The step kernel is
  `llm/loop`; this package is its ajent driver.
- **`llm/loop`**: the turn's step kernel: one hardened model call, tool dispatch under
  three scheduling modes, the paired results message, the fills on cancel and step limit,
  the overflow retry and the compaction occasions. Owns no history, prompts or persistence.
- **`pkg/app`**: the only wiring layer, nothing imports it. Root `main()` short-circuits
  `--version`/`--update`/`--delete`/`--delete-old` before calling into `app`. Also owns the
  control-socket server, serve mode and attach mode (`control*.go`, `attach*.go`, see
  `control-design.md`).
- **`pkg/clipboard`**: shared clipboard writer, platform-native first and OSC 52 on remote (leaf).
- **`pkg/command`**: `/slash`, `!shell`, prompt-line classification and completion.
- **`pkg/compact`**: compaction: verbatim band, cut point, summary checkpoint.
- **`pkg/paths`**: ajent home resolution: `AJENT_HOME`, config dir creation (leaf).
- **`pkg/config`**: layered settings with per-key provenance, plus the models-file loader (resolves its home via `paths`, decodes `llm/config`'s `File` shapes).
- **`pkg/client`**: the control-socket client (dial, discovery, typed calls, event stream, file-based backfill), importable by external controllers since it imports only ctl/paths/session.
- **`pkg/ctl`**: control-socket wire types and line codec, the versioned protocol both the app server and controllers import (leaf).
- **`llm/httputil`**: the hardened outbound HTTP client (leaf).
- **`pkg/img`**: image sniff/downscale for model input (leaf).
- **`llm`**: the streaming provider interface, capabilities, model registry (imports `llm/httputil`).
- **`pkg/llmtext`**: display rendering of llm messages: clipboard turns, final
  answers, image placeholders (leaf, imports `llm` and strutil).
- **`pkg/mcp`**: MCP client/server manager. It never imports tools/tui/command, and its adapters live in `pkg/app`.
- **`pkg/modelbench`**: the `/model-bench` set: embedded tool-classify cases, the three-way
  prompt, concurrent evaluation and the scored report. Imports only `llm` and `strutil`, never the session.
- **`pkg/permit`**: permission barrier, importing only agent/tools and never tui.
- **`pkg/plan`**: the `/plan` two-model workflow, never importing tools/tui/command/session.
- **`pkg/projinit`**: `/init` scaffolding, never importing tui/command/session/subagent.
- **`pkg/refs`**: `@`-path expansion with auto-read and per-directory path completion.
- **`pkg/session`**: the append-only JSONL transcript tree.
- **`pkg/strutil`**: tiny shared string helpers (leaf).
- **`pkg/subagent`**: read-only child agents, never importing tools/tui/command/session/permit.
- **`pkg/tokens`**: the interactive ledger and compaction trigger. Estimators live in `llm/tokens`.
- **`llm/tokens`**: the message estimator and EWMA calibrator (imports only `llm`).
- **`pkg/tools`**: tool registry, built-ins, guard chain, path policy.
- **`pkg/tui`**: no-framework terminal UI. `tui/sink` is the agent event sink over the paint layer.
- **`pkg/version`**: version string + self-update.

### Context lifecycle

Three tiers, not one pattern:

- **App-owned root**: `pkg/app` derives one from background, cancelled on quit and every return
  path. It feeds the prompt pump, the stager (staged shells), setup probes and clipboard reads.
- **Owned root + explicit cancel**: for components that tear themselves down via `Close`. The MCP
  manager keeps reconnect outliving transient callers. The sub-agent manager seeds its job-root
  from the host (`Options.Root`, app-root or the headless signal context) and cancels it in
  `Close`. Per-job contexts are reached through the manager's handles.
- **Self-bounded one-shots**: short operations with their own timeout need no parent (shell
  completion, model refresh, update check).

Exception: guard probes (`tools.MustSerialize`, `permit`) answer for model calls, which are never
user-initiated, so they probe on bare background, never an inherited exemption mark. The kernel's
`PlanBatch` and `BeforeStep` hooks run on the turn goroutine, so they may block on that turn's ctx
and must not take the agent lock.

Derive from an existing root rather than adding a fresh `context.Background()`. When a new root
is genuinely needed, comment why. The llm module never needs one: it takes a `ctx` on every call and
never derives its own root, so it is always reached from a caller's context.

## Code Style

- Use `var` style for zero-value initialization: `var foo bool`, not `foo := false`. Applies to every type.
- Comments are concise short phrases, not full sentences, added only where they give non-obvious context and never to restate a single line of code
- Godocs describe usage, inputs and outputs, not repeating the function implementation

**Collection handling**: reach for stdlib `slices`/`maps`/`strings` and `github.com/go-analyze/bulk` before a manual loop:

- Clone whole slice/map: `slices.Clone(src)` / `maps.Clone(src)`, not `make`+`copy` (`copy` is still correct for sub-slice writes into an existing buffer).
- Filter (same element type): `bulk.SliceFilter(pred, s)`, or `bulk.SliceFilterInPlace` when the input backing array isn't reused.
- Slice → set: `bulk.SliceToSet(s)` (`map[T]struct{}`), test with `if _, ok := set[k]; ok`. `bulk.SliceToSetBy` for a key func (see `sidescale/dispatch.go`).
- Map → keys/values slice: `bulk.MapKeysSlice(m)` / `bulk.MapValuesSlice(m)`, not a `for k := range m` append loop.
- Membership: `slices.Contains` (comparable) / `slices.ContainsFunc` (predicate).
- Custom sort: `slices.SortFunc` / `slices.SortStableFunc`, not `sort.Slice{,Stable}`.

## Testing

Structure and conventions:
- One `_test.go` file per implementation file that requires testing
- Test functions have no godocs
- One `func Test<FunctionName>` per target function, using table-driven tests or `t.Run` cases.
- Test case names are at most 3 to 5 words, lower case with underscores
- `t.Parallel()` at test-function start when there's no shared state, but not in the individual cases
- Isolated temp dirs via `t.TempDir()`, and context timeouts via `t.Context()` for tests with I/O
- Cleanup via `t.Cleanup`, not `defer`

Assertions and validation:
- `testify`: `require` for setup, `assert` for assertions.
- No assertion messages unless the message adds context beyond the test point itself.
- Never `time.Sleep`. Use `require.Eventually` or a deterministic trigger.
- Check every returned error with `require.NoError` / `assert.NoError` whenever `*testing.T` is in scope, except inside `t.Cleanup` and goroutines.
- Verify with `make test-all` and `make lint` before considering a change complete.

