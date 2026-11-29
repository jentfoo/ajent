# Provider Design

How `pkg/llm` works, why it is shaped this way, and the rules you must not break
when changing it.

## What it is

One streaming interface over five vendors (anthropic, openai, openrouter,
llama.cpp and lm-studio), so nothing above `pkg/llm` knows which one is
answering. Differences that cannot be normalised (reasoning encoding, cache
control, tokenizer availability) are declared as *capabilities* rather than
leaking upward as special cases.

No provider SDKs. HTTP, JSON and SSE are stdlib, and the only third-party import is
`go-analyze/bulk` for collection helpers. Five vendors with one SDK each is five
dependency trees and five event models to normalise anyway, and four of the five
speak either OpenAI-compatible JSON or Anthropic Messages JSON over SSE. The
cost of that decision is owning schema drift, which is why every wire struct
decodes into named fields with the unknown ones ignored, and why there are
recorded response fixtures per provider.

## Layers

The package keeps a shared chat-completions dialect: three of the five providers
are a thin profile over `openaicompat.go` plus a discovery parser, so adding a
sixth of that shape is small and self-contained. The flavor catalogue leans on
that: a hosted provider with an env-var key on one of the three dialects is one
`flavorDefaults` entry away from support, and the setup wizard lists them all.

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

The rule `pkg/config ↛ pkg/llm` (see `config-design.md`) is why `models.json`
decodes in `pkg/llm/config.go` rather than in `pkg/config`.

## The content model

A message pairs a role with its content, and the content is an opaque tagged block
list. The `Block` surface is sealed: only the five concrete kinds (`TextBlock`,
`ThinkingBlock`, `ToolCallBlock`, `ToolResultBlock`, `ImageBlock`) exist, so
every switch over blocks is exhaustive and a new kind is a deliberate change.

Blocks are stored as **values, not pointers**, so a block is immutable once
appended. That is what makes `Prepare` safe to write as a filter.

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
| `Details` | openrouter | signatures are lost when routed to anthropic |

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

### Normalization (`Prepare`)

Every request path (each `build*Body`, the token estimator, and llamacpp's exact
counter) passes through one entry point so what is counted is exactly what is
sent:

- **Image downgrade** when the model cannot read images: an image becomes a text
  placeholder instead of failing the request. Consecutive placeholders collapse
  to one, and every role downgrades the same way, so a transcript-resumed
  assistant image never reaches a builder that would reject it.
- **Inline thinking recovery** for reasoning chat-completions models: when a
  turn desyncs mid stream the reasoning tail can arrive on the content channel
  still carrying its close tag. `Prepare` splits such text back into thinking
  and text blocks, with a close tag that has no opening tag opening the region
  at the previous boundary. Servers that render history through the model chat
  template parse those markers themselves, and one stray tag makes them re-emit
  the message for every later assistant turn, multiplying the real prompt far
  past what the estimator counted. Recovered blocks then flow through the normal
  retention, degradation and replay handling, so each model keeps or drops the
  reasoning as it needs. The transcript stays verbatim.
- **Cross-model degradation** keyed on each message's `Origin` (provider +
  dialect + model, stamped at append and rebuild, never written to the
  transcript). A message whose origin differs from the target is untrusted:
  redacted thinking is dropped, other foreign thinking flattens to plain text,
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
  An id a later exchange reuses is renamed instead of dropped: distinct round
  trips are distinct history, and both ship under unambiguous ids. (The agent
  loop rewrites degenerate and reused ids at the stream boundary, so live turns
  never carry them. The rename here covers transcripts recorded before that.)
- **Malformed tool-call input** rides as `{}`: argument JSON that never parsed
  fails its one call at the stream boundary (invariant 7), so substituting loses
  nothing. Shipping the raw bytes would break every later request instead:
  anthropic rejects them at body marshal and the compat dialects would send them
  silently inside their `arguments` string. The paired error result quotes the
  clipped original, which is where replay still sees what the model emitted.
- **User opener** for template-rendering servers: some render history through
  the model's chat template, and qwen-class templates raise when history opens
  on an assistant message, exactly what an assistant-first request (the
  `/init` survey) produces. A `RequiresUserOpener` pass after `repairTurns`
  leads such a request with one constant synthetic user turn. Head-of-list is
  the whole condition: transcripts never hold system messages, and the compat
  builders emit theirs as the first wire message themselves.

A placeholder ladder gives empty or image-only tool results something to say
(or, when an image survives, a pointer to it). Some chat-completions providers
require the reasoning-as-text shape, a tool-result name, an assistant reply
between result turns and the next user message, or explicit non-strict tools,
all driven by their capability gates.

Tool definitions gate the same way: `ToolSchema.Deferred` and `.Grammar` and a
result's `AddedToolNames` are builder inputs, never agent-loop state, and every
dialect ignores them without its capability flag. The producer surface is the
tool's own `Schema()` (registry and sub-agent toolsets pass `Deferred`/`Grammar`
through) and `ToolResult.AddedToolNames`, which the loop copies onto the
transcript block, and no built-in tool declares either today. Kimi mode adds a
chat-completions serialization: tools a result loaded leave the top level list,
a bare system message re-offers their schemas at each load point on its own
`tools` field rather than the request's top-level key (which stays the immediate,
never-loaded set), and an empty list stays present when everything was loaded,
because some endpoints require the key once tool calls exist in history.

`Prepare` never writes through its input: clean stages return the caller's list
untouched and only a real edit materializes copies, with the origin stamp cloning
on first write. Output content can therefore share the caller's backing arrays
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
reads `req.Model.Caps`.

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
must set the image capability or those models could never receive one; compat
stays the escape hatch for a declaration an endpoint contradicts.

`api` and `baseUrl` are settable per model as well as per provider, so one
gateway serving two dialects is one provider entry. Dialect and endpoint are
therefore resolved at **model**-resolution time, and `Model.BaseURL` plus
`Model.Caps.Dialect` are what the adapter is built from, which never re-derives
them. `Providers` caches on `provider + dialect + baseURL` plus a per-provider
config era for that reason: the vendor name alone would collapse two models onto
whichever adapter was built first, and a models.json re-read that edited a
credential must build a fresh adapter rather than keep serving the stale one.

Detection returns a sparse `Compat` (a zero one when no vendor family matches)
and never sets `Reasoning`. Family matching (provider key and base URL) is
case-insensitive: the name and host are normalized once up front, so new
families must not add per-check casing. Whether a model reasons at all comes
from the flavor baseline, an explicit per-model entry, or openrouter's discovery
response. Hosted
openai-completions flavors default it on because their model lists cannot say
otherwise and nearly every model they serve today reasons. A per-model entry can
turn it back off for one that does not. Detection runs only for
chat-completions, and anthropic and responses providers are not detected.

Every `Compat` field is a pointer so "unset" is distinguishable from "explicitly
false". Without that tri-state, `"supportsTemperature": false` is
indistinguishable from not mentioning it, and the default silently wins.

Two `Compat` fields are aliases of one quirk: `supportsStreamUsage` is ajent's
historical spelling of `supportsUsageInStreaming`, and
`supportsThinkingTokenBudget` is the boolean form of `thinkingTokenBudgetField`.
A block setting both spellings is a conflict the canonical one wins, and the
author hears about it rather than it resolving silently. Layer precedence is a
separate rule: whichever layer speaks last wins regardless of which synonym it
used, so a declared or override opt-out stays an opt-out in either spelling.
Detection and discovery write canonical spellings only.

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

`Timeouts` fields are `*Duration` for the same reason: nil takes the dialect
default, an explicit `"0s"` disables the bound. A plain zero cannot say
"disabled", which is precisely what an lm-studio endpoint needs.

## Reasoning

The feature with the least agreement between vendors, so it gets the most
machinery.

**Levels** form a fixed standard set, so a `thinkingLevelMap` written against
them maps every key. A model may translate them with `Capabilities.LevelMap`, and a
`null` entry omits the parameter entirely for that level.

**Thinking formats** decide how reasoning is encoded and parsed, carried as
`Capabilities.Thinking`. The canonical values are eleven (`openai`,
`openrouter`, `deepseek`, `together`, `baseten`, `zai`, `qwen`, `chat-template`,
`qwen-chat-template`, `string-thinking`, `ant-ling`) plus `none`, with two ajent
extensions: `anthropic` (the Messages budget shape) and `think-tags` (no request
parameter, and reasoning is parsed back out of content with inline tags). Response
parsing for the tag formats uses `ThinkOpen` / `ThinkClose`. An unknown value in
configuration warns rather than defaulting silently.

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
a non-empty `Field` is replayable regardless of policy.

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

- `none` — strip entirely.
- `lastTurn` — keep the most recent assistant message.
- `wholeTurn` — keep the current tool calling turn, strip completed turns. The
  default unless the flavor declares otherwise.
- `all` — never strip for policy reasons.

The default resolves per model: an unset policy takes
`Capabilities.RetainDefault` when the flavor declares one, else `wholeTurn`.
The local flavors (LM Studio, llama.cpp) declare `all` so the replayed prefix
stays identical to the engine's KV cache. Priced flavors keep `wholeTurn`,
since replayed thinking is billed input.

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

`~/.ajent/models.json`, kept in the familiar shape so an existing configuration
ports over cleanly:

```json
{
  "providers": {
    "lmstudio": {
      "baseUrl": "http://192.168.1.100:1111/v1",
      "api": "openai-completions",
      "apiKey": "lmstudio",
      "timeouts": { "idle": "0s" },
      "models": [
        {
          "id": "deepseek-v4-flash-0731",
          "name": "DeepSeek V4 Flash",
          "reasoning": true,
          "input": ["text"],
          "contextWindow": 400000,
          "maxTokens": 40000,
          "compat": {
            "thinkingFormat": "deepseek",
            "maxTokensField": "max_tokens",
            "requiresReasoningContentOnAssistantMessages": true
          },
          "thinkingLevelMap": { "off": "none", "xhigh": "high", "max": "high" }
        }
      ]
    },
    "openrouter": { "apiKeyEnv": "OPENROUTER_API_KEY" }
  }
}
```

Deliberate choices in this loader:

- **`api` and `flavor` are separate.** `api` names the wire protocol to speak.
  `flavor` selects discovery and quirk defaults. `flavor` defaults to the
  provider key when that names a known one, so a bare provider key needs no
  `flavor` field, but an OpenAI-compatible proxy in front of a known server can
  borrow that server's flavor and still get the right defaults.
- **Lenient syntax.** `//` line comments and trailing commas are accepted
  because a config you cannot paste in is not a config you can use. Comments and
  commas are blanked rather than deleted, so byte offsets still refer to the
  original file and a genuine syntax error reports the line, column and the text
  it is on.
- **Blank means absent, stray values abort.** An empty or comment-only
  models.json loads as nothing, like a missing one. Any other top-level value
  that is not an object (a stray `null`, array or scalar) rejects the file with
  the same line-accurate error instead of decoding as empty configuration.
- **Duplicate keys warn.** `encoding/json` keeps the last silently, so a
  repeated key is a setting that looks applied and is not. Hand-written configs
  do this.
- **Durations are finite.** A duration reads as a Go duration string or a bare
  number of seconds. `inf`, `nan` and values beyond time.Duration's range error
  like any other invalid spelling instead of becoming garbage transport bounds.
- **`reasoning` is boolean-only**: `true` enables reasoning with the model's
  resolved thinking format, and there is no style-name form.
- **Unrecognised keys warn rather than fail.** A typo silently ignored is worse
  than a warning, and a hard failure locks the user out of their agent.
- **No pricing.** ajent does not track cost, and a `cost` block is an
  unrecognised key: it warns like any typo rather than being silently accepted.

- **An unrecognised `api` or `flavor` disables one provider, not the file.**
  Some configs name protocols ajent cannot speak, and decoding used to return an
  error, which aborts `encoding/json` for the whole document and loads *zero*
  providers. Both now decode to `DialectUnknown` / `FlavorUnknown`. An unknown
  dialect disables its provider, because a wrong dialect is a wrong protocol and
  falling back would silently speak chat-completions at a Google endpoint. An
  unknown flavor only degrades to `generic`, since a flavor picks defaults and
  never the protocol.
- **Models are displayed by `Display()`, which prefers `name`.** The `id` is
  shown as a secondary detail while `name` drives matching. Defaulting `name` to
  `id` makes the two agree for every entry that omits one. The divergence
  remains only where a user set a descriptive `name`, and there showing it is
  the point.

`models.json` is user scope only, because it may hold a literal `apiKey`. The
loader warns when such a file is group or world readable. Key resolution order
is the configured env var, then the literal, then the dialect's conventional
variable, then an error naming what to set.

### First-run setup

When the driver starts with zero providers configured, `command.ProviderSetup`
(pkg/command) walks through the flavor catalogue: pick a provider, add a key or
server URL, settle the models, write the file. The menu leads with the local
servers and the custom URL row, then the hosted flavors (one per vendor), so
regional catalogue variants (`-cn`, token-plan regions) stay reachable through
`models.json` but are not listed. The wizard is a thin caller over the
package's own pieces: `ProbeProvider` for one discovery pass (`ProbeAll` for
the custom row, whose server family is unknown), `SaveUserFile` for the write,
and `Registry.Load` for the in-place reload. It adds no provider machinery of
its own. Its rule is the catalogue's: models come from discovery or from an id
the user declared, never a compiled-in table, and the write merges over the
existing file so setup only ever adds. A local server URL pasted without a path
inherits the flavor default's path, so a bare `http://host:port` still reaches
the OpenAI-compatible chat endpoint.

Serve mode never opens the wizard (or any other first-run picker): there is no
terminal to render it on, and a dialog that cannot be answered must not own
startup. An unconfigured serve run skips straight past setup and tells
controllers through a notice how to configure a provider instead.

`SaveUserFile` follows config.json's writer contract (see
config-design.md "The writer") by saving through `config.OverlayJSON`: declared
fields follow the saved struct, unrecognized keys anywhere in the current file
survive, array elements pair by their `id`, and a save over a commented file
warns first. Declared-but-unset fields do not resurrect: what the struct view
omits is gone.

## Registry and discovery

Nothing about models is compiled in except per-flavor endpoint and capability
defaults. Models come from `models.json` and from asking the provider.

`Registry.Resolve` matches, in order: alias, `provider/id`, bare id, unique id
suffix, unique key substring, unique name substring. An ambiguous name is an
error listing the candidates, never a coin flip. That extends to aliases: two
models claiming the same alias are detected at build time (a warning names
both), and resolving that alias reports the ambiguity rather than silently
picking whichever model sorted last.

**Duplicate ids warn.** Two entries sharing one provider's id both stay
listed, with a warning at rebuild instead of a silent pass. The key index
keeps the later entry so `provider/id` still resolves, and bare-id resolution
reports the pair as ambiguous.

**The merge rule:** when a provider declares models, that list *is* the list for
that provider. Discovery may fill fields the declaration left unset but never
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

**The active pointer survives refresh in place.** A `Refresh` re-points an
unchanged active model onto its rebuilt entry so new window and capability data
take effect without a restart, but it never swaps which model serves the next
turn: one that left the catalogue keeps serving as-is and is reported through
the warnings channel (keep-and-notify, like `/model`'s unknown-name handling),
because auto-switching would silently change what answers. Reconciliation reads
the live pointer at apply time under one lock rather than a value captured
before discovery ran, so a concurrent `/model` switch governs and no fallback
computed from a stale key can stomp it.

**`modelOverrides`** adjusts a *discovered* model by id without restating it as
a full `ModelConfig`. It exists because discovery is the primary source for
openrouter, lm-studio and llama.cpp, and correcting one field of one discovered
entry should not cost a whole declaration. It only adjusts discovered models:
ajent has no catalogue, so the only models a user has not defined are discovered
ones. A user who declares a model declares it with the configuration they want,
so an override on a declared id is **inert and warns**, rather than being
ignored silently. Whether an undeclared id can be reached follows the merge
rule: without additions the declaration is the whole list, so matching
overrides warn as inert, while `discoverAdd` makes them apply to whatever
arrives. An id that has not arrived yet stays silent either way, because
discovery is asynchronous and its absence is not a mistake.

Discovery endpoints supply a subset of model metadata, and the rest must come from
`models[]`, `modelOverrides`, or the schema defaults. The hosted catalogue
reports the most (identifiers, context window, completion size, modalities,
reasoning and tool support), while the local servers report less, and llama.cpp
reports only the id and the context window. Reasoning is discovered at runtime
only by openrouter, and every other chat-completions list cannot say whether a model
reasons, so those flavors carry it in their baseline (see Capabilities). The
local endpoints report the context length the model was *loaded* with, which is
often smaller than its maximum and which nothing else can know. Discovery also
records whether an endpoint affirmatively reports a model as serving right now,
since only the server knows that: `discoverAdd: "loaded"` keys off it, so such
additions stay empty for endpoints without any load-state concept. A flavor's
native endpoint is tried first, and the standard chat-completions list
(`/v1/models`) backs it up when that
yields nothing usable. A llama.cpp router serves no single loaded model on
`/props`, so discovery falls through to the OpenAI list. lm-studio's native
list moved to `/api/v1` in 0.4, and its candidates walk `/api/v1`, then `/api/v0`
for older builds, then the OpenAI list. The generic flavor discovers only
through that list, and only when `discover: true` opts in.

The discovery path is resolved against the provider's base URL, collapsing a
`/v1` prefix the base already carries: a server configured as `http://host/v1`
serves its model list at `/models`, so asking for both would hit
`.../v1/v1/models` and 404. The native local endpoints (`/api/v1/models`,
`/api/v0/models`, `/props`) anchor at the **server root** instead, since they
sit outside the OpenAI-compatible prefix: a base carrying `/v1` is asked for
`http://host/api/v1/models`, never `http://host/v1/api/v1/models`, which is
what keeps lm-studio's loaded-context-length metadata on the winning endpoint
instead of two wasted 404s.

The endpoints themselves are the touchpoints to extend when adding another
server: the hosted catalogue's `/models`, lm-studio's `/api/v1/models` (and
the `/api/v0` fallback), llama.cpp's `/props`, and the standard `/v1/models`
fallback. `probeAllSpec` unions the known endpoints for `ProbeAll`, the
setup wizard's probe for a custom URL of unknown family.

Refetch is conditional on `ETag` / `Last-Modified`, and a `304` keeps the models and
only bumps the check time. Results cache to a file under the config dir. Time to
live is generous for hosted catalogues and short for local servers, whose loaded
model changes far more often. `/reload` runs its pass with the time to live
ignored, so an edited server shows up without a restart.

Discovery **never blocks startup and is never fatal**: `NewRegistry` is cache
only, `Registry.Refresh` runs in the background, and a provider that fails keeps
whatever was cached. Starting offline with a populated cache works, and starting
offline with no cache still resolves declared models.

## Errors, retry and overflow

Transport and provider failures surface as a structured error carrying the
provider name, HTTP status, an optional code and message, whether it is
retryable, any `Retry-After` hint, and the (redacted) response body.
`pkg/httputil` owns the retry ladder and calls back into `httpClient.apiError`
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
is unavailable mid-stream. A frame whose code resolves to nothing stays
unrecoverable, and known non-retryables (overflow, auth) keep their
verdicts, because the status table decides rather than the frame. A verdict of
their own is what would let one failure turn retryable before first byte and
permanent mid-stream.

Every provider signals "too many input tokens" differently, so each flavor has a
phrase table in `classify.go` and maps its form to `ErrContextOverflow`, which
callers catch with `errors.Is`. Matching vendor prose is fragile by nature, so treat the table as
something that will need additions.

Timeouts are five separate bounds (connect, TLS, header, idle and total),
enforced by `pkg/httputil`, because one `http.Client.Timeout` covers the body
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

OpenAI and openrouter cache automatically and report it through
`Usage.CacheRead`. With `CachePolicy` and a session id, models accepting it get
`prompt_cache_key` (clamped to 64 chars) for cache routing: default on
api.openai.com, `supportsExplicitPromptCacheMode` opts in elsewhere. Local
providers reuse their own KV cache and need nothing sent, beyond llama.cpp's
`cache_prompt` and `preserve_thinking`, which keeps the template from dropping
reasoning on turns without tool calls.

## Provider notes

### anthropic

- System is a top-level field, not a message.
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
- `model_context_window_exceeded` maps to `StopIncomplete`, matching the
  responses dialect: a reply cut off by the window is not recorded as a natural
  turn end.

### openai

- Responses API primary, with tools flat, not nested under a `function` key.
  `max_output_tokens`, not `max_tokens`.
- Reasoning items replay by id, and statelessly only with `encrypted_content`,
  which requires asking for it via `include`. `store` stays pinned false, so an
  id carrying no captured payload is dropped rather than stubbed.
- Falls back to chat-completions per model, decided from resolved capabilities
  rather than sniffed.
- A terminal `incomplete` stop is output-token truncation (`StopMaxTokens`) only
  when `incomplete_details.reason` says so. Any other reason maps to
  `StopIncomplete`, so a content-filtered turn is not retried as though it ran
  out of room, and an absent reason keeps the safe truncation default.
  Chat-completions maps its `content_filter` finish the same way, while
  unknown stop reasons keep the `EndTurn` default on every dialect.
  Stop-reason matching folds wire-spelling case on every dialect, so a
  capitalised variant classifies identically.
- Function tools carry explicit `strict: false` under the strict gate, and a
  grammar turns one into a `custom` tool.
- A result's `AddedToolNames` materialize right after its output: an
  `additional_tools` item, or a client-executed
  `tool_search_call`/`tool_search_output` pair with `defer_loading` tools when
  search is capable. Dedup is per request build, so a name loaded earlier in the
  same request is not re-emitted.

### openrouter

- Carries reasoning in a `reasoning` object rather than `reasoning_effort`.
- `reasoning_details` must be echoed back verbatim or a model routed to
  anthropic loses its signatures.
- Pricing fields in the discovery response are dropped.

### llama.cpp

- Stream usage is asked for like every completions endpoint, with no `/props`
  probing: builds before upstream b6508 ignore the key and report usage on the
  final chunk anyway, and b6508 (which made reporting conditional) honours it.
  A build that rejects the key takes the shared runtime downgrade.
- `/tokenize` is exact, local and cheap, so it is the one tokenizer used freely.

### lm-studio

- Header and idle bounds default to disabled for JIT loads.
- Tool support varies per loaded model, so it is a capability.
- Upstream engine failures answer as 400 bodies quoting a fetch error,
  classified retryable (see Errors, retry and overflow).
- History opening on an assistant message leads with one synthetic user turn
  (`requiresUserOpener`, see Normalization).

## Invariants

These are load bearing. Each exists because breaking it produced, or would
produce, a real bug.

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
`pkg/httputil` before the hook is called, so a hook cannot leak by forgetting.
One matcher covers header names and query parameters: after lowercasing and
stripping `_`/`-`, a name matching the seed list (`authorization`,
`proxy-authorization`, `cookie`, `set-cookie`, `openai-organization`, `auth`)
is masked, as is any name ending in `key`, `token`, `secret` or `signature`.
The ending rule keeps custom and compound names covered without an exhaustive
list, and over-masking a benign name only costs log detail. Masked surfaces:
every credential request header (the map is walked rather than probed, so
non-canonical casing cannot slip past), URL credentials (userinfo dropped,
query parameters matched by the same rule) and the error body some providers
echo the key into. The body scrubs common key shapes (`sk-…`, `AIza…`,
`Bearer …`) ahead of literal request credential values, drawn from headers,
query values and userinfo alike in every spelling an echoed URL can render,
longest-first so a value that prefixes another cannot leave its tail visible.
The pattern pass leads because a literal replacement could split a longer key
past recognition, and literals too short or too plain to tell apart from body
noise stay out rather than mangling ordinary text. Everything applies before
clipping to its keep limit, so a credential straddling the cut cannot survive
as a partial prefix. Transport errors get the same treatment: the `*url.Error`
URL is rewritten to its redacted form before leaving the package, so what a
caller prints agrees with the LogEvent. Construction failures are covered too:
no parsed request exists to scrape, so the raw URL string has userinfo dropped
and credential query values masked structurally, in both the returned error and
the attempt's LogEvent.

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

## Testing

Fixtures are **raw wire bytes**, byte-identical to what the vendor sends, under
`pkg/llm/testdata/<provider>/`. No invented fixture dialect. Two replay servers
prove the SSE reader reassembles a frame split at any write boundary, and golden
expectations are Go literals so a field rename becomes a compile error rather
than a silent mismatch.

**No test touches the network, and no test sleeps.** Retry asserts the durations
handed to an injected `sleep`, and timeout paths fire through injected timers
ordered against the read with no polling.

**Cross-dialect parity** is pinned separately, in `contract_test.go`. The
per-dialect suites above each prove one adapter reads its own vendor correctly,
but none of them prove the three agree. The contract matrix does:
`testdata/contract/` holds each dialect's encoding of the *same* logical
exchange, and every scenario asserts the normalised outcome (accumulated text,
thinking, tool name and decoded arguments, stop reason, input, output and
reasoning tokens) is identical across anthropic, responses and chat-completions.

Two things are deliberately **not** compared, because they differ by design and
comparing them would encode a false contract:

- **Event ordering.** Anthropic reports usage up front, chat-completions reports
  it last. That is a real difference in when a number arrives, not in the
  vocabulary, so the matrix compares the distinct set of event kinds and not the
  sequence.
- **Tool call ids.** `normalizeCallID` derives them per dialect on purpose. What
  must hold is that a result still answers its call, which
  `TestContractRequestParity` asserts on the built body of all three builders
  using a deliberately awkward `call|item` id that every dialect has to rewrite.

The contract fixtures are separate from the per-dialect ones on purpose: those
are shared by many call sites with their own assertions, so editing them to make
payloads line up would leak one test's needs into unrelated tests.

## Traps

- **Do not add a model to `flavorDefaults`.** A stale context window silently
  corrupts the context bar, which is worse than not knowing it. A test asserts
  the table ships no models, and the setup wizard obeys the same rule.
- **Do not mutate the shared client's headers for a per-call header.** Discovery runs
  in the background, so use the request's own headers, which merge over the
  client's.
- **Anthropic always sends a thinking shape.** Reasoning models emit
  `thinking:{"type":"disabled"}` when the level resolves to off (suppressed only
  by an explicit `off:null` in the level map), the budget shape when on, and the
  adaptive shape (`thinking:{"type":"adaptive"}` plus `output_config.effort`) on
  models that require it. `max_tokens` is inflated by the thinking budget first,
  capped at the model cap, so the reply keeps its full window. The budget clamps
  against a model-fixed ceiling, never the live request cap, so `budget_tokens`
  stays identical across a session (a moving budget invalidates the cached
  prefix). The compat `thinking_token_budget` follows the same rule. `display`
  is deliberately never sent.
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

1. Check whether detection (`pkg/llm/detect.go`) already covers the vendor by
   name or base URL. Most chat-completions families that are auto-detected are
   handled there and need no flavor at all.
2. If it still needs its own defaults, add a `Flavor` and an entry in
   `flavorDefaults`: base URL, dialect, key variable, capabilities. No models.
   Share `chatCaps()` / `anthropicCaps()` unless the family genuinely diverges.
3. If it needs request fields nobody else sends, write a `decorate` hook. If it
   needs response fields nobody else reads, write an `extra` hook. Needing a
   third hook is the signal that the thing belongs in the shared layer.
4. If it can list its own models, write a parser and add it to `discoverySpecs`
   (the shared `openAIListSpec` / `openAIModelsSpec` cover the common shapes).
5. If a first-time user could reasonably start from it, add a
   `providerSetupChoices` row in `pkg/command/setup.go`.
6. Add its overflow phrases to `overflowPhrases`.
7. Record fixtures and run them through the same `collect` helper every other
   provider uses. That the assertions differ only in content, never in shape, is
   the real proof that normalisation worked.

A provider whose auth is not an env-var API key (OAuth device flows, cloud
account credentials, per-model gateways) stays configuration-only: no flavor,
no wizard row, since `models.json` cannot express it.

A genuinely new **dialect** is a new `Dialect`, a `*_wire.go`, an adapter
implementing `Provider`, and a case in `factory.go`. It also adds a row to
`contractDialects` and a `testdata/contract/<dir>` beside the others, and a dialect
that is not in the parity matrix is not known to agree with the rest.
