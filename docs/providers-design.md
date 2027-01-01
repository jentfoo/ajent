# Provider Design

How `llm` works, why it is shaped this way, and the rules you must not break
when changing it.

## What it is

One streaming interface over four wire dialects (anthropic-messages, the two
OpenAI dialects, and mistral's native conversations API), with vendor profiles
over chat-completions for everyone else, so nothing above `llm` knows which
one is answering. Differences that cannot be normalised (reasoning encoding,
cache control, tokenizer availability) are declared as *capabilities* rather
than leaking upward as special cases.

No provider SDKs. HTTP, JSON and SSE are stdlib, the only third-party imports
are `go-analyze/bulk` for collection helpers and `golang.org/x/image` for image
downscaling (`image.go`). One SDK per vendor is one dependency tree and one
event model to normalise each, and nearly every vendor already speaks one of
two shapes, OpenAI-compatible JSON or Anthropic Messages JSON, over SSE. The
cost of that decision is owning schema drift, which is why every wire
struct decodes into named fields with the unknown ones ignored, and why there
are recorded response fixtures per provider.

## Layers

The provider pipeline is four packages with one-way dependencies:

- **`llm`** is the content model and what crosses it: blocks, requests, events,
  capabilities, normalisation (`prepare.go`) and the runtime vocabulary
  (`Dialect`, `Flavor`, `Level`, `RetainPolicy`). It imports `httputil` for the
  transport vocabulary it re-exposes (`Timeouts`, `RetryPolicy`) and nothing
  else below.
- **`llm/config`** is the models-file schema: `File`, `ProviderConfig`, plus
  the per-provider and per-model knob shapes (`Compat`, `Routing`). It imports
  `llm` for that vocabulary, never the reverse: the content model stays free
  of configuration types.
- **`llm/internal/wire`** owns everything per-request against a dialect: the HTTP
  client and SSE decoding, the four adapters, stream pumping, discovery probing
  and adapter construction (`NewAdapter`). It imports `llm` and `llm/config`, and
  is internal: nothing outside the module imports it, so its surface is free to
  move.
- **`llm/registry`** resolves configuration into models: flavor defaults, vendor
  detection, the catalogue merge rules, the TTL cache and the provider cache. It
  imports all three.

The seam to hold when changing this: registry decides *what* is built
(resolution, warnings, caching), wire builds *how it speaks* (transport,
encoding). Vocabulary shared by root and wire lives in root as exported
spellings (`ValueNone`, `AffinityOpenRouter`, the `Field*` names) rather than
duplicating literals. Helpers with no consumer use stay unexported where their
single caller is.

The package keeps a shared chat-completions dialect: most flavors
are a thin profile over `openaicompat.go` plus a discovery parser, so adding
another of that shape is small and self-contained. The flavor catalogue leans on
that: a hosted provider with an env-var key on one of the four dialects is one
`flavorDefaults` entry away from support, and the setup wizard lists the
flavors with a model list (the regional variants stay reachable in models.json).
Mistral's native conversations dialect sits beside it as its own adapter
(`mistral.go`): the same scalar keys, but its own message chunks, thinking items
and id rules.

A compat profile (decorators, delta hooks, classifier, endpoint path) resolves
from the **same detection the capabilities use**, before falling back to the
configured flavor. An entry keyed as anything at all that points at
`openrouter.ai` therefore keeps openrouter's decorators, its `reasoning_details`
capture and its classifier, exactly as its detected capabilities already claim.

The endpoint path appends `/chat/completions` to the base URL **verbatim**, the
convention of a hosted OpenAI-compatible endpoint, so a base written elsewhere
with its full path drops in unchanged. The local server flavors (llama.cpp,
lm-studio) are the pinned exception. Their OpenAI tree sits under a fixed `/v1`,
so a base carrying a trailing `/v1` drops it and the chat path spells the
prefix out. Both spellings of the server URL (`http://host:8080` and
`http://host:8080/v1`) hit `/v1/chat/completions` exactly once.

The module rule (see `config-design.md`) is why `models.json` decodes outside
the provider layer: the file schema lives here, decoding the file does not.
The registry consumes a decoded `File`, and the harness reads and writes it.

## The content model

A message pairs a role with its content, and the content is an opaque tagged block
list. The `Block` surface is sealed: only the five concrete kinds (`TextBlock`,
`ThinkingBlock`, `ToolCallBlock`, `ToolResultBlock`, `ImageBlock`) exist, so
every switch over blocks is exhaustive and a new kind is a deliberate change.

Blocks are stored as **values, not pointers**, so a block is immutable once
appended. That is what makes `Prepare` safe to write as a filter. A pointer
still satisfies the sealed interface, so `Prepare` normalises pointers away on
entry and the public readers tolerate both.

`BlockList` carries the JSON round trip. A bare `[]Block` cannot be decoded (the
concrete type is lost), so `BlockList.MarshalJSON` writes a `{type, data}`
envelope per block and `UnmarshalJSON` reads it back. `Message.Content` and
`ToolResultBlock.Content` are both `BlockList`, so the session log can
round-trip a transcript directly.

`ThinkingBlock` deliberately carries every provider's replay token at once:

| Field | Provider | Without it |
|---|---|---|
| `Signature` | anthropic | the block is rejected on replay |
| `Redacted` | anthropic | the redacted payload cannot be sent back |
| `ItemID` | openai responses | the reasoning item cannot be referenced |
| `Encrypted` | openai responses | a stateless replay is rejected |
| `ReasoningDetails` | openrouter | signatures are lost when routed to anthropic |

`Redacted` is a `string` holding the base64 exactly as received, not `[]byte`.
Decoding and re-encoding risks a non-byte-exact round trip, and anthropic
tolerates a redacted block's absence but not its corruption.

## Life of a request

```
Request
  -> Prepare(req)                                one normalization pass (see below)
  -> build body                                  pure, no network (calls Prepare itself)
  -> httputil.Do                                 all retries happen here
  -> dialect stream over SSE                     synchronous pull
  -> Event...                                    normalised, same for every vendor
  -> Accumulator                                 rebuilds the assistant Message
```

Body construction is a pure function of the request, which is why request shape
can be asserted in tests without a server.

`Complete` is the blocking front door over that same pipeline: one call that
drives the stream to its end and returns the accumulated `Message`, the usage
billed so far on every error path, the stop reason (with the provider's own
spelling as `StopRaw`) and the stream metadata. The returned message carries
the stream's terminal reason in `Message.Stop`, always equal to
`Completion.Stop`. Its `Origin` is stamped from `req.Model`, so appending a
fresh response to history keeps same-model handling without another stamp.
A successful `Completion` never carries `StopError`: a provider that sends the
stop reason without an error fails the call instead with the `ErrStopError`
sentinel on both the blocking and streaming paths (invariant 13), since
`Prepare` drops such a message wholesale on the next request. A malformed tool
call fails that one call, not the turn: its raw block stays in the message and
`Completion.CallErrors` names it for a caller that wants to answer it. A
`MaxTokens` stop is not an error. The caller owns that decision (`CompleteText`
is the stricter wrapper that turns it into `ErrTruncated`). Builders run
`Prepare` themselves, so `Complete` does not.

Three `Compat` fields are **request escapes** for server options the package
does not model, each a per-provider default overridable per model:

| Field | Honoured by |
|---|---|
| `ExtraBody` | every dialect |
| `ChatTemplateKwargs` | openai-completions |
| `ChatTemplateArgs` | openai-completions |

Two per-request escapes layer above the config-level ones: `Request.Headers`
and `Request.ExtraBody`, both caller-owned maps that are never mutated.
Headers stack provider < model (`Model.Headers`) < session-affinity keys <
`Request.Headers`, so the per-request map wins everywhere, including over an
adapter-computed value such as `anthropic-beta`. That override is deliberate:
the request layer is the most specific escape and the caller owns what it sets,
per-tenant auth headers included. Bodies stack builder defaults < model
`Caps.ExtraBody` < `Request.ExtraBody`, honoured where the config-level field
is. Neither map is prompt content:
the estimator does not count them, so a counted field belongs in `System`,
`Messages` or `Tools`.

`ExtraBody` is the general form: a `map[string]json.RawMessage` merged verbatim
over the built body at marshal time, so a key that collides with one the builder
emits replaces it. A documented escape is a compatibility surface, so an
`ExtraBody` key keeps winning over one the builder later starts emitting,
silently. The two kwargs maps are the named convenience for vLLM, LM Studio and
Qwen-template servers. `applyThinking` routes them into typed fields on the
chat-completions body wherever they are set, whatever thinking format the model
speaks: a configured map under another format is honoured rather than silently
dropped, so consumers stop routing it through `ExtraBody`. `ChatTemplateArgs`
reads only under baseten and warns elsewhere. Object values resolve through
the reasoning effort map (`$var`, `omitWhenOff`) while literal scalars pass
through, and under `qwen-chat-template` the builder's own `enable_thinking`
and `preserve_thinking` keys win so a user cannot break the toggle.

### Normalization (`Prepare`)

Every request path (each `build*Body`, the token estimator, and llamacpp's exact
counter) passes through one entry point so what is counted is exactly what is
sent:

- **System lift** on a dialect that carries the system prompt as a top-level
  field rather than a role (anthropic today): the leading run of `RoleSystem`
  messages moves into `Request.System`, existing blocks first, then the run in
  list order. Without it such a builder silently drops the prompt of every
  consumer that keeps it at the head of history. The lift covers the head
  only, so it reruns after `repairTurns`: repairs that drop turns can expose
  a leading system message the first lift ran past. The
  two openai dialects keep their bodies: there a system message is an input
  item while `Request.System` is top-level `instructions`, so a lift would not
  be wire-neutral.
- **System fold**, the lift's companion on every dialect: unless the model sets
  `supportsMidConvoSystemMessages`, every `RoleSystem` message past the head
  folds into the leading prompt, so a later instruction is read rather than
  lost. The fold lands in `Request.System` when nothing leads, otherwise in the
  last leading one, preserving order. On anthropic this turns a hard failure
  into a repair, since the dialect has no slot for a mid-conversation system
  message, and one that still reaches its builder (`supportsSystemRole` set, a
  knob the dialect cannot honour) fails naming the index and pointing at
  `Request.System`.
- **Image downgrade** when the model cannot read images: an image becomes a text
  placeholder instead of failing the request. Consecutive placeholders collapse
  to one, and every role downgrades the same way, so a transcript-resumed
  assistant image never reaches a builder that would reject it.
- **Inline thinking recovery** for reasoning chat-completions models: a turn
  that desyncs mid stream can deliver the reasoning tail on the content channel
  still carrying its close tag, and `Prepare` splits it back into thinking and
  text blocks. One stray tag makes template-rendering servers re-emit the
  message on every later assistant turn, far past what the estimator counted.
  Recovered blocks flow through the normal retention, degradation and replay
  handling. The transcript stays verbatim.
- **Cross-model degradation** keyed on each message's `Origin` (provider +
  dialect + model, stamped on each response, at append and at rebuild, never
  written to the transcript). A message whose origin differs from the target is untrusted:
  redacted thinking is dropped, other foreign thinking flattens to plain text
  (inside the target's inline tags when it declares `requiresThinkingAsText`),
  responses signatures are stripped, and tool-call ids are normalized with their
  matching results rewritten in step. Unknown provenance counts as foreign.
- **Retention** (below) merged into the same pass so a `none` policy can still
  strip a block that degradation did not already turn to text.
- **Orphan repair**: an unanswered tool call gets a synthetic error result
  before any later turn or at the end of the list. Assistant turns whose stop
  reason is `error` are skipped, and their tool results dropped with them. This
  makes well-formedness a request-build invariant rather than just an abort-time
  repair. A call or result with an empty id drops, and two calls sharing one id
  in one assistant turn keep only the first, since neither shape can ever pair.
  A result whose id names no call emitted earlier in the request drops too:
  every dialect rejects it, so history surgery that removed the assistant turn
  but kept its results never reaches the wire. A harness that wants that
  output seen degrades it to user text before `Prepare`, which is its decision
  to make. An id a later exchange
  reuses is renamed instead of dropped: distinct round trips are distinct
  history, and both ship under unambiguous ids. (The agent loop rewrites
  degenerate and reused ids at the stream boundary, so live turns never carry
  them. The rename here covers transcripts recorded before that.)
- **Malformed tool-call input** rides as `{}`: argument JSON that never parsed
  fails its one call at the stream boundary (invariant 7), so substituting loses
  nothing. Shipping the raw bytes would break every later request instead:
  anthropic rejects them at body marshal and the compat dialects would send them
  silently inside their `arguments` string. The paired error result quotes the
  clipped original, which is where replay still sees what the model emitted.
- **Late result relocation**: an answer separated from its call by a turn
  boundary (an interrupted turn, history surgery) rides back to a results turn
  directly after the call's message, before orphan repair so a real answer
  always beats the synthetic error. Left where it lies, the tool role would
  trail a user turn on the wire, which strict endpoints reject. The latest
  call carrying an id owns the results after it, matching the rename rule for
  a reused id, and a new call with that id reopens the exchange so an earlier
  answer does not make a later result an echo.
- **User opener** for template-rendering servers: some render history through
  the model's chat template, and qwen-class templates raise when history opens
  on an assistant message, exactly what an assistant-first request (the
  `/init` survey) produces. A `RequiresUserOpener` pass after `repairTurns`
  leads such a request with one constant synthetic user turn, landing after
  any leading run of system messages: on a dialect that carries the prompt as
  a role that system message is the legal head, and the template needs it
  first. Only the first non-system message matters: earlier passes have
  already moved or folded every other system message, and the compat builders
  emit `Request.System` as the first wire message themselves.
- **User tail**, the opener's mirror: the same servers also reject a history
  ending on tool results, the shape every mid-turn request produces. A
  `RequiresUserTail` pass runs last and closes it with the same constant user
  turn, taking the assistant bridge ahead of itself on a target that requires
  one, since the appended turn would otherwise follow the results directly.

A placeholder ladder gives empty or image-only tool results something to say
(or, when an image survives, a pointer to it). Some chat-completions providers
require the reasoning-as-text shape, a tool-result name, an assistant reply
between result turns and the next real user message (a following results-only
turn joins the batch's tool messages on the wire, where an assistant reply
carrying no calls between two tool messages is itself rejected), or explicit
non-strict tools, all driven by their capability gates.

The pass can report what it changed: `PrepareWithReport` runs the identical
passes beside a report whose entries carry a typed kind per edit, so consumers
replace their defensive duplicates of this pass (padding, wrapping, empty-turn
dropping, body-sniffing) with assertions on named kinds. The report omits the
origin stamping that closes `Prepare`, since that is metadata rather than an
edit, and carries no message index because passes shift positions: a harness
that needs the location diffs input and output. One configuration never
settles: a model that requires thinking as text and declares think tags
re-splits prepared output every pass (the bytes stay identical), so such a
request reports deterministically instead of `Empty`.

Tool definitions gate the same way: `ToolSchema.Deferred` and `.Grammar` and a
result's `AddedToolNames` are builder inputs, never agent-loop state, and every
dialect ignores them without its capability flag. The producer surface is the
tool's own `Schema()` and `ToolResult.AddedToolNames`, which the loop copies
onto the transcript block. Kimi mode re-offers loaded tool schemas at each load
point on its own `tools` field, keeping the request's top-level list the
immediate, never-loaded set.

`Prepare` never writes through its input: clean stages return the caller's list
untouched and only a real edit materializes copies, with the origin stamp cloning
on first write and the system lift cloning `System` rather than appending into
the caller's array. Output content can therefore share the caller's backing arrays
(`State`'s included), so treat request messages as read-only once assembled. That
copy-on-write is what keeps each builder's re-pass over prepared messages a scan
rather than a rebuild, and it makes one invariant load-bearing: an output value
must never depend on whether a turn needed repairs (a rebuilt message carries its
turn's `Stop` through).

**Traps**: adapters never call the retention helpers directly: they go through
`Prepare`, which must stay idempotent (the Responses fallback builds the same
body twice in a session). A provider that genuinely never sends a
chat-completions finish reason must declare that it does not, or an otherwise
clean stream is reported as truncated.

## The event stream

`Event` is a struct with a type tag, not an interface. The repo already makes
this call twice (`histLine` and `key` in `pkg/tui` are tagged structs), and
events are transient, share `(Index, Text)` in most cases, and go through a hot
loop. An interface would force a heap allocation per event and a type switch
with a binding per arm at every consumer.

The order a well behaved provider produces:

```
message_start                        model id, request id
thinking_start / delta / end         end carries the replay tokens
text_start / delta / end
tool_call_start                      id and name known
tool_call_delta                      partial JSON arguments
tool_call_end                        complete, validated input
usage                                may arrive more than once, last wins
done                                 StopReason, or Err when the turn failed
```

Every `usage` frame carries **the whole response so far**, never an increment,
so a consumer may replace on each one. A frame reporting no numbers at all is
absent, not zero: the ledger's mid-stream snapshot must never go backwards.

A stream that ends without its terminal frame is truncated, not clean:
`ErrStreamTruncated` makes the turn loop retry instead of committing a partial
answer. A deliberate `Close()` or cancelled context stays clean. The triage is
one shared ladder across dialects, so the rule cannot drift between them.

`Index` is the content block index, pairing a start with its deltas and its end.
An `Accumulator` builds the final `Message`, falling back to concatenating
deltas for a block whose end never arrived, so an aborted stream still yields
what was received. Content assembles in **stream order (by event index)**,
never end-event arrival order: parallel tool calls can finish streaming out of
order, and everything downstream (result pairing, `OnToolBatch`, sub-agent id
reservation) reads the list as the order the model emitted the calls in.
Indexes are unique per block within one response, so a stable sort by index is
the reconstruction of what was sent.

`ScriptedProvider` and `SliceStream` are exported for exactly this reason: the
agent loop's tests and compaction all need a fake provider, and several packages
each inventing their own would drift.

## Capabilities

`Capabilities` is the fully resolved quirk set for **one model**, not one
provider. That distinction matters: a single lm-studio endpoint serves one model
that takes a reasoning effort and another that does not, and a provider-level
answer cannot express it. So capabilities live on `Model.Caps`, and the adapter
reads `req.Model.Caps`. `Caps` is adapter configuration: stable, but not a
harness API and not meant for branching. `Model.Features` is the consumer
summary, computed from `Caps` in one mapping function: reasoning support and its
levels, images, parallel tool calls, tool-choice forcing, temperature. The
registry stores no second copy, so the mapping is the whole layer.

Resolution is six layers, field by field, later winning. The detection layer
sits between the flavor defaults and configured compat: it derives the quirks
auto-detected from a chat-completions provider's name and base URL (never a
model id except openrouter's `anthropic/` / `openai/` prefixes), so an entry
carrying only a name and endpoint resolves with no explicit config.

```
flavorDefaults[flavor].caps
  ->  detected(name, resolved baseURL)
    ->  ProviderConfig.Compat
      ->  discovered model
        ->  modelOverrides[id]        (only where the provider declares no models)
          ->  models[] entry
            ->  schema defaults
```

Only the last layer is new in kind. Defaults run **last** so a discovered
context window is never replaced by a guess, and they are applied before the
thinking ladder is computed so a defaulted `maxTokens` caps it. They are the
schema defaults (a context window, a max completion size, a name derived from
the id and text input, plus reasoning from the flavor baseline that hosted
openai-completions families set on), so a bare `"id"` is a complete entry.
without them both values resolve to zero, and zero means the context bar has no
denominator, auto-compaction never fires, and Anthropic gets `max_tokens: 0`.

A declared `input` list feeds resolution rather than describing it. Discovery
reports vision only as modalities (llama.cpp, LM Studio), so naming `image`
must set the image capability or those models could never receive one, and
compat stays the escape hatch for a declaration an endpoint contradicts.

`api` and `baseUrl` are settable per model as well as per provider, so one
gateway serving two dialects is one provider entry. Dialect and endpoint are
therefore resolved at **model**-resolution time, and `Model.BaseURL` plus
`Model.Caps.Dialect` are what the adapter is built from, which never re-derives
them. `Providers` caches on `provider + dialect + baseURL` plus a per-provider
config era for that reason: the vendor name alone would collapse two models onto
whichever adapter was built first, and a models.json re-read that edited a
credential must build a fresh adapter rather than keep serving the stale one.

A flavor that serves several dialects natively (opencode) carries a baseline
per dialect, and the model's resolved dialect picks its baseline, so a Claude
model under it gets thinking replay and cache breakpoints rather than the
chat-completions quirks. A flavor whose models each sit on their own endpoint
warns rather than fails when an entry leaves the endpoint to the provider
default.

Detection returns a sparse `Compat` (a zero one when no vendor family matches)
and never sets `Reasoning`. Family matching (provider key and base URL) is
case-insensitive: the name and host are normalized once up front, so new
families must not add per-check casing. Whether a model reasons at all comes
from the flavor baseline, an explicit per-model entry, or openrouter's discovery
response. Hosted
openai-completions flavors default it on because their model lists cannot say
otherwise and reasoning is the norm across those catalogs. A per-model entry can
turn it back off for one that does not. Detection runs only for
chat-completions, and anthropic and responses providers are not detected.

Every `Compat` field is a pointer so "unset" is distinguishable from "explicitly
false". Without that tri-state, `"supportsTemperature": false` is
indistinguishable from not mentioning it, and the default silently wins.

Two `Compat` fields are aliases of one quirk: `supportsStreamUsage` is ajent's
historical spelling of `supportsUsageInStreaming`, and
`supportsThinkingTokenBudget` is the boolean form of `thinkingTokenBudgetField`.
Aliases canonicalise once, where a models file enters the registry: an
entry setting both warns and keeps the canonical one, and no later layer ever
sees an alias. Layer precedence is a separate rule: whichever layer speaks last wins
regardless of which synonym it used, so a declared or override opt-out stays an
opt-out in either spelling. Detection and discovery write canonical spellings
only.

Usage reporting is asked for rather than configured. Every chat-completions
request carries `stream_options.include_usage` by default, because an exact
context bar and spend ledger are worth one extra key on the wire and an exact
answer cannot be asked after the fact. A server that rejects the key downgrades
the capability at runtime: the adapter matches the refusal by status plus the
key's own name in the body, latches the downgrade for the adapter's lifetime,
and retries the request once without it, so an old engine costs one rejected
call instead of every turn. An error naming no usage key keeps surfacing, since
eating an unrelated 400 would hide real breakage. Anthropic and Responses
report usage unconditionally, so no flag exists on those dialects.

Reasoning has the matching upgrade. An endpoint that mandates reasoning refuses
the disable marker an `off` request sends. OpenRouter's catalogue publishes the
mandate and discovery declares it as the `off: null` map entry (Levels, below),
so the common case never sends the marker. The chat-completions adapter still
matches the refusal like the usage latch, in case a cache is stale or another
vendor mandates without saying so: it latches per **model id** for the adapter's
lifetime (one router serves models on both sides of it) and retries once at the
lowest depth. Declared or latched, the mandate reaches the encoders only through
level resolution, so no caller above this package knows a vendor. Messages and
Responses act on the declared entry alone, since neither vendor is known to
refuse a disabled request.

`Timeouts` fields are `*Duration` for the same reason: nil takes the dialect
default, an explicit `"0s"` disables the bound. A plain zero cannot say
"disabled", which is precisely what an lm-studio endpoint needs.

## Reasoning

The feature with the least agreement between vendors, so it gets the most
machinery.

**Levels** form a fixed standard set, so a `thinkingLevelMap` written against
them maps every key. A model may translate them with `Capabilities.LevelMap`,
where a `null` entry omits the parameter for that level, and `off: null`
declares a model that cannot stop thinking, whose off requests resolve to its
lowest supported depth instead of a disable marker. The zero value, `LevelUnset`,
is unset rather than off: it writes no directive on any dialect, leaving the
backend's own default, so only `Off` is an explicit off.

**Thinking formats** decide how reasoning is encoded and parsed, carried as
`Capabilities.Thinking`. The canonical values are eleven (`openai`,
`openrouter`, `deepseek`, `together`, `baseten`, `zai`, `qwen`, `chat-template`,
`qwen-chat-template`, `string-thinking`, `ant-ling`) plus `none`, with three ajent
extensions: `anthropic` (the Messages budget shape), `think-tags` (no request
parameter, and reasoning is parsed back out of content with inline tags) and
`mistral` (the `prompt_mode` key, for models that take no effort level).
Response parsing for the tag formats uses `ThinkOpen` / `ThinkClose`. An unknown
value in configuration warns rather than defaulting silently.

**Reasoning replay round-trips to its source field.** On chat-completions
ingest, the first non-empty of `reasoning_content` → `reasoning` →
`reasoning_text` wins (that order, since some providers echo the same text into
two fields), and that delta name is recorded on the thinking block
(`ThinkingBlock.Field`). Inline-tag reasoning arrives on the content channel
rather than a delta, so ingest records `Capabilities.ReasoningField` on it:
every compat thinking block carries the channel it replays on. On replay every
surviving non-blank thinking block joins with `"\n"` and is written back under
`Capabilities.ReasoningField` when set, else the first block's own `Field`. That
resolves the reasoning replay field, which detection can remap per vendor,
reproducing a hardcoded remap through configuration. A compat-dialect block with
a non-empty `Field` is replayable regardless of policy. Mistral is the
exception by shape rather than rule: its thinking arrives as typed content
items and replays as the same chunk, so the text itself is the token a block
must carry.

**Tool-result images split out on chat-completions.** When the model accepts
images and its body is built by the shared chat-completions builder
(`usesCompatBody`: the dialect itself, or a Responses model riding the
chat-completions fallback selected by `max_completion_tokens`), `Prepare` moves
image blocks after the placeholder ladder runs, so the result keeps its pointer
to the attached image text part and the following user message carries them as
text + `image_url` parts, optionally preceded by an assistant bridge when
`requiresAssistantAfterToolResult`. Anthropic and Responses keep images inside
the tool result, which is the convention there.

**Retention** is what the user configures, applied at request build time only.
The transcript always holds everything.

- `none`: strip entirely.
- `lastTurn`: keep the most recent assistant message.
- `wholeTurn`: keep the current tool calling turn, strip completed turns.
- `all`: never strip for policy reasons.

An unset (zero-value) policy takes `Capabilities.RetainDefault` when the
flavor declares one, else `wholeTurn`. The local flavors (LM Studio,
llama.cpp) declare `all` so the replayed prefix stays identical to the
engine's KV cache. Priced flavors keep `wholeTurn`, since replayed thinking
is billed input.

Two rules make it survive contact with real providers:

1. A provider that **requires replay** upgrades `none` and `lastTurn` to
   `wholeTurn`. Stripping thinking from the current tool-use turn makes the
   request invalid, and a turn may contain several assistant messages, so
   `lastTurn` is not enough either.
2. A block carrying no token the provider accepts is
   **dropped whatever the policy says**, including under `all`. It cannot be
   sent, so keeping it only guarantees a rejected request. This is what stops a
   transcript resumed under a different provider from failing on its first
   request.

A turn boundary is a `RoleUser` message containing at least one block that is
not a `ToolResultBlock`. Anthropic delivers tool results as user-role messages,
so a naive "last user message" makes every tool round trip look like a new turn
and collapses `wholeTurn` into `lastTurn`.

An assistant message emptied by stripping is dropped entirely (an empty
assistant message is rejected by anthropic and confuses local chat templates)
unless it still holds tool calls.

## Configuration

The `~/.ajent/models.json` shape, its flavors, lenient syntax and key resolution
are user-facing and specified in `features/models.md`. The file schema is the
llm module's (see "Layers"), while reading and writing the file are ajent's,
in `pkg/config`:

- Saves go through `config.OverlayJSON`, following config-design.md's writer
  contract.
- `models.json` is user scope only, because it may hold a literal `apiKey`.

The first-run wizard (`command.ProviderSetup`, see `features/cli.md`,
"First run") is a thin caller over `ProbeProvider` (one discovery pass,
`ProbeAll` for the custom row whose server family is unknown), `Registry.Load`
for the in-place reload and the models-file save above. It adds no provider
machinery of its own. Serve mode never opens it: there is no terminal to
render it on, and a dialog that cannot be answered must not own startup.

## Registry and discovery

Nothing about models is compiled in except per-flavor endpoint and capability
defaults. Models come from `models.json` and from asking the provider.

`Registry.Resolve` matches, in order: alias, `provider/id`, bare id, unique id
suffix, unique key substring, unique name substring. An ambiguous name is an
error listing the candidates, never a coin flip. That extends to aliases: two
models claiming the same alias are detected at build time (a warning names
both), and resolving that alias reports the ambiguity rather than silently
picking whichever model sorted last. `ResolveExact` is the config-driven form:
a declared id or alias, matched exactly, with none of the suffix and substring
fallbacks, so a stored model name binds what it says.

**Read paths return independent copies.** Registry read methods hand back
deep copies of the model and provider configuration they serve, so a local
edit never corrupts the catalogue. Internal-only paths keep sharing because
they only read, and the copy cost rides model reads: never per token or per
frame.

**Duplicate ids warn.** Two entries sharing one provider's id both stay
listed, with a warning at rebuild instead of a silent pass. The key index
keeps the later entry so `provider/id` still resolves, and bare-id resolution
reports the pair as ambiguous.

**The merge rule:** when a provider declares models, that list *is* the list for
that provider. Discovery may fill fields the declaration left unset
(per-model `api` and `baseUrl` included) and never
adds or removes an entry, unless the provider opts into additions with
`discoverAdd`. An addition is deliberately narrower than discovery's full
result: "loaded" takes only what the server reports as serving right now and
"all" takes everything listed, and a declared id always beats its discovered
twin. Discovery still supplies the whole list only for a provider that declares
nothing. This is what lets you name three lm-studio models you actually use
without the picker filling with everything the server has, while still learning
the real loaded context length of the ones you named, and it lets a server that
swaps or lazy-loads models surface them without a config edit.

**Blank ids never register.** Rebuild drops an entry with an empty id whether it
was declared or discovered: `Resolve("")` already rejects it and it would sort
first as a bare `provider/` row, so parse-time guards are convenience, not the
rule.

**Every change swaps one snapshot.** The registry's mutable state is one
immutable snapshot: each mutating entry point (`Load`, `SetFile`, `Refresh`,
`SetActive`) computes the whole next view and swaps it in under a single
write, so a reader never sees a new catalogue beside an old file. `Refresh`
installs its result only if nothing moved while discovery ran, so an edit
landing mid-pass is never reverted and a concurrent switch is never stomped.

**The active pointer survives refresh in place.** A rebuild re-points an
unchanged active model onto its rebuilt entry so new window and capability data
take effect without a restart, but it never swaps which model serves the next
turn: one that left the catalogue keeps serving as-is and is reported through
the warnings channel (keep-and-notify, like `/model`'s unknown-name handling),
because auto-switching would silently change what answers.

**`modelOverrides`** adjusts a *discovered* model by id without restating it as
a full `ModelConfig`. It only ever applies to discovered models: an override on
a declared id is inert and warns, and an id discovery has not delivered yet
stays silent, because discovery is asynchronous.

Discovery endpoints supply a subset of model metadata, and the rest comes from
`models[]`, `modelOverrides`, or the schema defaults. Reasoning is discovered at
runtime only by openrouter, which also publishes the efforts a model takes and
whether it mandates reasoning, so every other chat-completions flavor carries
reasoning support in its baseline (see Capabilities). The local endpoints report
the context length the model was *loaded* with, which nothing else can know, and
whether a model is serving right now, which `discoverAdd: "loaded"` keys off. A
flavor's native endpoint is tried first and the standard chat-completions list
backs it up. Two gateway lists ride that standard endpoint with their own
parsers: the Vercel AI Gateway's (tool-capable chat models, `provider/model`
slug ids) and OpenCode's, whose entries name the protocol each model is served
on, so the parser records the recommended one ajent speaks as `api` and
`baseUrl`. The discovery path resolves against the base URL, collapsing a
`/v1` prefix the base already carries, while the native local endpoints anchor
at the server root. Endpoint walking and response parsing are wire surface
(`wire.ProbeFlavor`, `wire.ProbeAny`): the registry owns opt-in, freshness and
the cache, and hands each probe its resolved endpoint, headers and timeouts.

Refetch is conditional on `ETag` / `Last-Modified`. `Discover` and `Refresh`
return `CacheEntry` maps and the caller decides what to do with them: reading,
writing and naming the cache file belong to the harness. ajent persists it
under the config dir, hands it back on the next start, and `/reload` runs its
pass with the time to live ignored.

Discovery **never blocks startup and is never fatal**: `NewRegistry` is cache
only, `Registry.Refresh` runs in the background, and a provider that fails keeps
whatever was cached. Starting offline with a populated cache works, and starting
offline with no cache still resolves declared models.

**`RegistryOptions` is the one place a harness sets `Env`, `Transport`, `Log`
and `UserAgent`.** The registry stores all four and threads them into every
adapter `Providers` builds and into every discovery client `Refresh`, `Probe`
and `ProbeAll` build, so a test through a fake environment or transport, or a
wire log, covers chat and discovery with one knob. `ProviderOptions` keeps its
own copies as `NewProvider`'s seam for a caller building an adapter without a
registry. That constructor resolves an unset or unknown flavor the way the
registry does (configured flavor, then provider name, then generic), so naming
an entry after a vendor no longer means Bearer-auth defaults by accident.
`Log` is a code-level hook, never a `ProviderConfig` field: it runs
synchronously on the request goroutine, once per attempt with its outcome
(status, transport error or request construction error) and credentials
already redacted.

**`Client` is one model bound to its provider.** `Providers.Client(m)` builds
the adapter at construction, so an unknown provider, a missing key or a missing
base URL fails there rather than on the first call. Every `Stream` and
`Complete` then resolves the model again through the registry (by exact key,
falling back to the bound definition when it left the catalogue, as the active
pointer does) and the adapter through `Providers`, so an edited models file
rebuilds under a client held across the edit. Both overwrite `req.Model`. The
client carries no policy: no pool, no retry, no model switching method. It is an
`llm.Provider` through `Name` and an `llm.Counter` through `CountTokens`
(`ErrNoTokenizer` where the endpoint cannot count), so code typed against either
takes it directly. A harness that switches models per request holds two clients
or keeps `ProviderFor` per request, which is what ajent's `/model` switching
does. The one-endpoint form, `NewClient(name, cfg, id, opts)`, resolves `id`
through the same exact matcher as `ResolveExact`'s bare-id path (lowercased,
trimmed, duplicate ids ambiguous) and stays id-only: aliases never bind
through it.

**Warnings are typed.** Every registry entry point that reports configuration
problems returns `[]Warning`, each carrying `Kind`, `Provider`, `Model` and a
display-ready `Message` that `String` returns. A harness branches on `Kind`
(`WarningUnsupportedAPI` at provider scope means the provider was disabled entirely)
and logs the message unchanged, so a logger that printed the earlier strings
keeps its output and a test can assert it byte for byte.
`RegistryOptions.OnWarning` and `DiscoverOptions.OnWarning` receive every
warning in addition to the returned slice, so a harness picks one channel,
since subscribing to both logs twice. Providers are visited in sorted name
order, so the sequence is deterministic across runs.

## Errors, retry and overflow

Transport and provider failures surface as a structured error carrying the
provider name, HTTP status, an optional code and message, whether it is
retryable, any `Retry-After` hint, and the (redacted) response body.
`llm/httputil` owns the retry ladder and calls back into `httpClient.apiError`
to build it, so the shape stays llm's while the mechanism is shared.

Retryability is decided once, at the point where a classified error meets the
transport's parsed `Retry-After`. The status table and that wait together drive
whether the call retries and how long to back off, so a classified 409 with a
`Retry-After`, or any transient failure carrying one, keeps its server-directed
wait. Overflow is the single exception: it always wins over the status table,
which matters because llama.cpp reports overflow as a 500 that would otherwise
transient-retry. Classifiers only parse vendor error shapes and set no retry
verdict of their own, with one upgrade on record: an lm-studio 400 quoting its
host's upstream engine failure (a Node fetch error) marks itself retryable,
because the condition is transient and the status table would otherwise burn
the turn. Classification upgrades a fatal verdict but never downgrades a
transient one, and overflow still wins over both.

Retry covers transient failures (rate limiting, request timeouts, server
errors, Anthropic's 529 overload status and connection errors) plus a
conflict only when the server sent a `Retry-After` (some gateways use it
for "model loading"). Connection-shaped means transient: every `hc.Do`
failure wraps its cause in a `*url.Error`, so transport classification unwraps
to judge what is inside (`httputil.ShouldRetryTransport`, also the verdict
behind `llm.Recoverable`). Timeouts and dial failures retry. Unsupported
schemes or TLS verification failures fail fast instead of burning attempts.
Exponential backoff with jitter,
honouring `Retry-After` but **capped**: beyond the cap the request fails
immediately, because an agent that silently sleeps is indistinguishable from a
hang. A failure that survives the transport ladder, or happens once the body is
streaming, is classified by `llm.Recoverable`, which reports whether re-issuing
the call can recover and any server-directed wait. The turn loop runs its own
bounded recovery on that verdict (see agent-loop-design.md).

Error frames that arrive mid-stream ride the same ladder as a pre-stream
response. The frame's error code resolves to the HTTP status the same
condition carries before first byte, and the shared status table plus the
overflow checks decide the verdict, so a mid-stream `overloaded_error`
retries like the pre-stream 529 it mirrors. Only the server-directed wait
is unavailable mid-stream. A frame whose code resolves to nothing consults
the message's prose before giving up: transient wording (a dropped connection,
a reset, a gateway out of capacity) retries with no wait, prose implying the
request must not be repeated never retries, and unrecognized prose stays
unrecoverable. A verdict of their own is what would let one failure turn
retryable before first byte and permanent mid-stream.

Every provider signals "too many input tokens" differently, so `classify.go`
keeps one merged phrase table every flavor matches, with a 500 gated on
llama.cpp's wording, a 413 on status alone, and request-size wording on a
400, and maps its form to `ErrContextOverflow`, which callers catch with
`errors.Is`. Matching vendor prose is fragile by nature, so a harness that
acts on the verdict pairs it with its own token estimate, and the table will
need additions. A second table maps a 4xx whose prose rejected the message
array, not its content, to `ErrMessageShape`, which a harness replaying a
store answers by dropping the offending turn and retrying once.

Timeouts are five separate bounds (connect, TLS, header, idle and total),
enforced by `llm/httputil`, because one `http.Client.Timeout` covers the body
read, which is the one thing that must be allowed to take minutes. Local flavors
tune the individual bounds per provider: a just-in-time model load can hold the
first response headers for minutes and a local server may sit silent between
reads, so the header and idle bounds are released where that applies, and the
total is disabled everywhere, opt-in only.

The idle bound wraps the response body rather than living in the SSE reader, so
a `: ping` comment frame counts as progress even though it dispatches no event.

## Prompt caching

Anthropic gets explicit `cache_control` breakpoints on the last system block,
the last tool definition and the last `KeepLast` message boundaries, recomputed
every request so the cached prefix grows with the conversation. The newest
message is final (assembly is pure and state only appends), so it receives a
breakpoint too and the next request reads it at cache price instead of paying
the write premium again. Inside a message the breakpoint lands on the last
block that can carry one, skipping a trailing thinking-family block. The API
allows four, and the code will not emit more. Models declaring
`supportsLongCacheRetention` get the extended `ttl` tier.

OpenAI, openrouter and Mistral cache automatically and report it through
`Usage.CacheRead`. With `CachePolicy` and a session id, models accepting it get
`prompt_cache_key` (clamped to 64 chars) for cache routing: the openai
dialects through the `promptCacheKeyMode` tri-state whose default defers to
the flavor, Mistral through its flavor's explicit-prompt-cache gate (the modes
are documented in `docs/features/models.md`). Local providers reuse their own
KV cache and need nothing sent, beyond llama.cpp's `cache_prompt` and
`preserve_thinking`, which keeps the template from dropping reasoning on turns
without tool calls.

## Provider notes

Per-vendor behavior the shared layer cannot absorb. The knobs and their wire
shapes are documented in the models-file reference (`docs/features/models.md`),
so these notes hold only what each vendor forces on the adapter design.

### anthropic

- System is a top-level field, not a message (`Prepare` lifts and enforces
  this, see Normalization). The API's placement rule for a kept system
  message is strict: it must immediately follow a user turn (or an assistant
  one ending in a server tool result), and it must be the last entry or
  directly precede an assistant turn. One anchor carries one system message,
  so everything waiting on it merges, an effort marker included: its
  `output_config` rides the merged message, so a tool addition landing on the
  same anchor never costs the reply its level. An effort-only marker needs no
  anchor, so one left waiting rides alone. Any other message with no anchor in
  the request (one recorded after an assistant turn with no user turn
  following) sits the request out rather than rendering a placement the API
  rejects, and rides once a later user turn anchors it.
- Tool results ride on **user** messages, never a tool role, and consecutive
  same-role messages must be merged.
- Temperature must be dropped when thinking is enabled: silently, never an
  error, because erroring would make a `/settings` temperature change fail
  confusingly on exactly the models people reason with.
- Usage is split across events: input and cache numbers arrive at
  `message_start`, final totals with `output_tokens_details.thinking_tokens`
  only on the terminal `message_delta` (see invariant 12).
- `count_tokens` is exact but billed, so it is a method and never called
  automatically.
- Strict tools (`supportsStrictTools`) opt in per tool after rewriting the
  schema to the strict subset, and a tool that cannot be rewritten is sent
  non-strict rather than failing the whole request.
- Deferred tools ride a beta header: `defer_loading` definitions, and
  `tool_reference` blocks replacing the result content they load, which cannot
  share a block with it. Displaced content follows every tool_result, and each name is
  referenced at most once per request. When every offered tool would be deferred
  there is nothing to reference later, so all are promoted to immediate.
- `model_context_window_exceeded` maps to `StopMaxTokens`, matching the
  responses dialect: a reply cut off by the window is output-side truncation,
  not a refusal-class stop. It must not land on `StopIncomplete`, which the
  kernel reports as an error, since the reply may simply be complete.
- `supportsMidConvoEffort` turns thinking adaptive: a fixed effort marker
  would land before preserved thinking and invalidate it.
- A `cache_control` marker never lands on a `defer_loading` tool definition: the
  breakpoint meant for the last tool goes to the last immediate one instead.

### openai

- Responses API primary, with tools flat, not nested under a `function` key.
  `max_output_tokens`, not `max_tokens`.
- Reasoning items replay by id, and statelessly only with `encrypted_content`,
  which requires asking for it via `include`. `store` stays pinned false, so an
  id carrying no captured payload is dropped rather than stubbed.
- Falls back to chat-completions per model, decided from resolved capabilities
  rather than sniffed.
- Refusal output is the assistant's own text: `response.refusal.delta` streams
  as text deltas, and a terminal response's `refusal` content parts re-surface
  as a text block when no text delta streamed for their item, so a refusal-only
  reply is neither empty nor duplicated. Stop reasons stay untouched by either
  path, and completed `output_text` content without deltas does not backfill.
- A terminal `incomplete` stop is output-token truncation (`StopMaxTokens`) only
  when `incomplete_details.reason` says so. Any other reason maps to
  `StopIncomplete`, so a content-filtered turn is not retried as though it ran
  out of room, and an absent reason keeps the safe truncation default.
  Chat-completions maps its `content_filter` finish the same way, while an
  unrecognized stop spelling resolves like an absent one on every dialect that
  reports one: the module cannot call what it cannot name a refusal, so a
  proxy's custom value or a reason this build has not met ends the turn from
  the blocks the stream assembled. `StopRaw` keeps the spelling for logs.
  Stop-reason matching folds wire-spelling case on every dialect, so a
  capitalised variant classifies identically.
- Function tools carry explicit `strict: false` under the strict gate, and a
  grammar turns one into a `custom` tool.
- A result's `AddedToolNames` materialize right after its output: an
  `additional_tools` item, or a client-executed
  `tool_search_call`/`tool_search_output` pair with `defer_loading` tools when
  search is capable. Dedup is per request build, so a name loaded earlier in the
  same request is not re-emitted.
- With `supportsMidConvoSystemMessages`, a mid-conversation system message
  stays its own system/developer item (responses) or message (completions)
  instead of folding into the leading prompt (see Normalization).

### openrouter

- Carries reasoning in a `reasoning` object rather than `reasoning_effort`.
- `reasoning_details` must be echoed back verbatim or a model routed to
  anthropic loses its signatures.
- Pricing fields in the discovery response are dropped.

### mistral

- The native `mistral-conversations` dialect posts to `/v1/chat/completions`
  with Mistral's own scalar keys and never `stream_options`: usage rides the
  final chunk unasked.
- GLM models send empty string deltas around thinking items. An empty delta
  opens no block, so one thinking block replays as one chunk, the shape
  Mistral accepts (it rejects thinking split by empty deltas).
- Tool call ids are exactly nine alphanumerics, so every id on the wire, call
  and result alike, goes through one per-request map: a fitting id passes
  through, anything else hashes deterministically to one, so the pair stays
  paired whatever the transcript recorded. A stream that spells an absent id
  as the literal `null` reads as no id.
- Mistral's prompt cache lives on individual inference pods, so the adapter
  sends an `x-affinity` header with the session id under the same
  explicit-prompt-cache gate that carries `prompt_cache_key`, never over a
  value the model or request headers already carry.
- Mistral models reject mid-conversation system messages, so the builder
  renders the prompt and any leading system messages as one leading system
  message (see Normalization).
- A `finish_reason` of `error` ends the turn as an error with whatever
  streamed kept. Errors read the flat `message`/`type`/`code` body, a bare
  `detail`, or the OpenAI-nested shape a proxy wraps.

### llama.cpp

- Stream usage is asked for like every completions endpoint, with no `/props`
  probing. A build that rejects the key takes the shared runtime downgrade.
- `/tokenize` is exact, local and cheap, so it is the one tokenizer used freely.

### lm-studio

- Header and idle bounds default to disabled for JIT loads.
- Tool support varies per loaded model, so it is a capability.
- Upstream engine failures answer as 400 bodies quoting a fetch error,
  classified retryable (see Errors, retry and overflow).
- History opening on an assistant message leads with one synthetic user turn,
  and one ending on tool results closes with one (`requiresUserOpener`,
  `requiresUserTail`, see Normalization).

## Invariants

These are load bearing. Each exists because breaking it produced, or would
produce, a real bug. They are also the llm module's compatibility contract: every
harness on the module builds on them, so a change to any one is a breaking
change for every consumer.

**1. Retry happens only before the first body byte.** `httputil.Do` performs
every attempt and returns only once the status is 2xx and headers are read. The
stream then reads with no retry underneath it, so no code path inside the
provider can re-emit deltas. A mid-stream failure surfaces the partial plus an
error for the caller to handle, and the turn loop's recovery re-requests the whole
call and owns closing what the failed attempt rendered.

**2. A stream is a synchronous pull, not a goroutine and a channel.** Each
adapter's stream holds the response, the SSE reader and a pending queue. Nothing
leaks when a caller abandons a stream, `Close` is closing the body, and
cancellation is the ctx-bound body unblocking the read. The goroutine shape is
what people reach for first and it leaks on every early `Close`.

**3. `Close` abandons whatever is still buffered, and is not an error.** `Next`
checks the closed flag before draining pending events, and `Err` returns nil
after a deliberate close. The caller-side pattern (watch ctx and Close so a
blocked `Next` unblocks instead of draining on cancellation) is codified in
`llm.CloseOnDone`, used by the agent loop and every one-shot call (classifier,
compaction summary), so cancellation is Close-not-drain everywhere.

**4. Thinking blocks keep every provider's replay token, and unreplayable ones are dropped.**
See "The content model" and "Reasoning".

**5. Retention edits the request, never the transcript.**

**6. A tool call completes at a structural boundary, not when its JSON parses.**
Partial arguments parse successfully far more often than not (`{"a":1}` is valid
long before `,"b":2` arrives), so completion is decided by a new index
appearing, a finish reason, or the stream ending. Validation happens there.

**7. A malformed tool call fails the call, not the turn.** The end event is
still emitted with `Err` set, and no adapter promotes it into the stream error.
The loop answers a call with invalid arguments as an error result instead of
running it. Local models produce broken argument JSON routinely, and losing the
whole turn each time is unusable. No repair heuristics: an argument that
"repairs" into a valid-but-wrong call is worse than a visible failure.

**8. A declared model is always visible.**

**9. Discovery never blocks startup and never fails the run.**

**10. Credentials never reach a log or an error.** Redaction happens inside
`llm/httputil` before the hook is called, so a hook cannot leak by forgetting.
One matcher serves header names and query parameters: after lowercasing and
stripping separators, a name in the seed list (`authorization`,
`proxy-authorization`, `cookie`, `set-cookie`, `openai-organization`, `auth`)
is masked, and so is any name ending in `key`, `token`, `secret` or
`signature`, which keeps custom and compound names covered without an
exhaustive list. The same rule masks URL userinfo and query values, the error
body some providers echo the key into, transport errors and construction
failures alike, and body scrubbing runs before clipping so a credential
straddling the cut cannot survive as a partial prefix.

**11. `sse.go` knows no dialect.** No JSON, no vendor names, one const for the
`[DONE]` sentinel and a method to report it, with the policy left to the caller.
An MCP transport can reuse it, and `openaicompat` breaks on `[DONE]` while MCP
ignores it.

**12. Anthropic's usage reports are cumulative and split across events, so the adapter folds them with `Usage.Merge`, never by overwriting.**
`message_start` carries input and cache numbers with a seed output, and the final
totals plus `output_tokens_details.thinking_tokens` arrive only on the terminal
`message_delta`, which may carry no usage at all. Overwriting drops the thinking
breakdown that `pkg/tokens` bills apart from `Output`, and summing would double
it. The other two dialects report once per turn and keep plain assignment: their
`Input` is derived by subtracting cached tokens from a prompt total, so merging
two reports that disagree about that nesting can inflate it.

**13. A successful `Completion` never carries `StopError`.** A provider that
ends with a stop-reason error but no error frame broke its contract, and both
paths report it the same way: `Complete` returns `ErrStopError`, and
`Accumulator.Err` returns the sentinel after a stream whose terminal frame
carried the reason without an error. Usage billed before the failure is kept,
and `Recoverable` reports false because re-requesting cannot fix it.

**14. A `Provider` is safe for concurrent `Stream` calls.** So are
`registry.Client`'s methods and `Providers.ProviderFor`. A `Stream` itself is
not safe for concurrent use: `Next` and `Err` belong to the draining
goroutine, and `Close` is the only method safe from another. A provider owns
no conversation state across requests: each carries its whole history, so the
only cross-request state is endpoint-refusal latches, which are atomic.

## Testing

Fixtures are **raw wire bytes**, byte-identical to what the vendor sends, under
`llm/testdata/<provider>/`. No invented fixture dialect. Two replay servers
prove the SSE reader reassembles a frame split at any write boundary, and golden
expectations are Go literals so a field rename becomes a compile error rather
than a silent mismatch.

**No test touches the network, and no test sleeps.** Retry asserts the durations
handed to an injected `sleep`, and timeout paths fire through injected timers
ordered against the read with no polling.

**Cross-dialect parity** is pinned separately, in `contract_test.go`.
`testdata/contract/` holds each dialect's encoding of the *same* logical
exchange, and every scenario asserts the normalised outcome (accumulated text,
thinking, tool name and decoded arguments, stop reason, input, output and
reasoning tokens) is identical across anthropic, responses, chat-completions
and mistral-conversations.

Two things are deliberately **not** compared, because they differ by design and
comparing them would encode a false contract: **event ordering** (anthropic
reports usage up front, chat-completions last, so the matrix compares the
distinct set of event kinds) and **tool call ids** (derived per dialect on
purpose, while a result still answering its call is asserted on the built body
of all three builders).

The contract fixtures are separate from the per-dialect ones on purpose, so one
test's needs never leak into unrelated tests.

## Traps

- **Do not add a model to `flavorDefaults`.** A stale context window silently
  corrupts the context bar, which is worse than not knowing it. A test asserts
  the table ships no models, and the setup wizard obeys the same rule.
- **Do not mutate the shared client's headers for a per-call header.** Discovery runs
  in the background, so use the request's own headers, which merge over the
  client's.
- **Anthropic sends a thinking shape once a level is chosen.** Reasoning models
  emit `thinking:{"type":"disabled"}` when the level resolves to off (see Levels
  for the `off: null` exception), the budget shape when on, and the
  adaptive shape (`thinking:{"type":"adaptive"}` plus `output_config.effort`) on
  models that require it. `max_tokens` is inflated by the thinking budget
  first, capped at the model cap, so the reply keeps its full window. The
  budget clamps against a model-fixed ceiling, never the live request cap, so
  `budget_tokens` stays identical across a session (a moving budget invalidates
  the cached prefix). The compat `thinking_token_budget` follows the same rule.
  `display` is deliberately never sent.
- **Enums encode as text, not JSON.** The thinking level map is keyed by
  `Level`, so implementing only `UnmarshalJSON` compiles and fails at runtime.
- **Compat block indexes come from one shared counter.** Thinking/text regions
  and tool calls both claim from it, in either order: reasoning interleaved
  after `tool_calls` deltas began is routine for the compat vendors, and fixing
  only one direction leaves a silent collision where one block's end event
  replaces the other's, losing tool arguments or text with no error. The
  counter lives on `compatState` and is handed to the tool accumulator.
- **Compat wire-index reuse forks or fails, never merges.** Some proxies
  restart `tool_calls` numbering at 0 within one response, and merging would
  concatenate two argument payloads into invalid JSON, silently losing the
  second call. A `finish_reason` is therefore a close boundary (invariant 6),
  ending open regions and streamed calls together. An arrival on a used index
  then either carries a differing id or name and opens its own block, or fails
  that one call with `ErrReusedToolIndex` (invariant 7).
- **`<think>` extraction must withhold a partial tag.** Emitting `"<"` as text
  and correcting later is visible corruption. The splitter holds back the
  longest suffix that could still become the tag. At stream end that withheld
  tail must ride the same emit path as a delta, so the end block commits it,
  opening a fresh block when the tag never produced content. Emitting it as a
  lone delta drops it, since the accumulator prefers the end event's block.

## Extending

Adding a provider that speaks chat-completions:

1. Check whether detection (`llm/registry/detect.go`) already covers the vendor by
   name or base URL. Most chat-completions families that are auto-detected are
   handled there and need no flavor at all.
2. If it still needs its own defaults, add a `Flavor` and an entry in
   `flavorDefaults`: base URL, dialect, key variable, capabilities. No models.
   Share `chatCaps()` / `responsesCaps()` / `anthropicCaps()` unless the family
   genuinely diverges.
3. If it needs request fields nobody else sends, write a `decorate` hook. If it
   needs response fields nobody else reads, write an `extra` hook. Needing a
   third hook is the signal that the thing belongs in the shared layer.
4. If it can list its own models, write a parser and add it to `discoverySpecs`
   (the shared `openAIListSpec` / `openAIModelsSpec` cover the common shapes).
5. If a first-time user could reasonably start from it, add a
   `providerSetupChoices` row in `pkg/command/setup.go`.
6. Add its overflow phrases to `overflowPhrases` and its message-shape wordings
   to `messageShapePhrases`, the merged sets every flavor matches: a local
   server behind an unnamed proxy reports in its own vocabulary.
7. Record fixtures and run them through the same `collect` helper every other
   provider uses. That the assertions differ only in content, never in shape, is
   the real proof that normalisation worked.

A provider whose auth is not an env-var API key (OAuth device flows, cloud
account credentials, per-model gateways) stays configuration-only: no flavor,
no wizard row, since `models.json` cannot express it.

A genuinely new **dialect** is a new `Dialect`, a `*_wire.go`, an adapter
implementing `Provider`, and a case in `NewAdapter` (`newprovider.go`). It also
adds a row to `contractDialects` and a `testdata/contract/<dir>` beside the
others, and a dialect that is not in the parity matrix is not known to agree
with the rest. Reach for one only when a profile cannot carry the difference:
request keys, delta fields and error shapes fit `decorate`, `extra` and
`classify`, while a different message or delta shape, or an id rule that must
hold on every replay, reaches the shared parser the way `mistral.go` does. Its
stream reuses the compat region tracker (`compatState`) and tool accumulator
rather than forking them.
