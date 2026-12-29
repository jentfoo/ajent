# Models

Where models come from and how they are configured: the `~/.ajent/models.json`
file that defines providers, the discovery that fills in what you do not
declare, and the reasoning controls (levels, budgets, retention, visibility)
that shape how a model thinks.

## Where models come from

ajent ships no model catalogue. Everything the picker offers comes from two
places, both under the provider they belong to:

- **declarations** - your per-provider `models` list in models.json
- **discovery** - asking the provider for its model list (see below)

The merge rule: when a provider declares models, that declaration is the
whole list for that provider. Discovery fills fields an entry left unset and
never removes entries. It adds models to
a declared list only through `discoverAdd` (below). A provider that declares
nothing gets whatever discovery reports. A model that left the catalogue keeps
serving until you switch away.

Nothing is compiled in except per-flavor endpoint and quirk defaults, so a
bare `"id"` is already a complete model entry: it gets a name derived from the
id, text input, and the reasoning baseline its flavor sets.

## The models.json file

`~/.ajent/models.json` (or `$AJENT_HOME/models.json`) is the only models file.
There is no project-level layer because a provider entry may hold a literal API
key. It is written with secret permissions, and a save over a file that is
group or world readable warns.

The loader is deliberately lenient:

- `//` line comments and trailing commas are accepted, so an existing
  configuration pastes in unchanged
- a missing, empty or comment-only file loads as no providers
- unrecognized keys warn instead of failing, so a typo never locks you out
- duplicate keys warn (a repeated key would otherwise silently keep the last)
- any other top-level value that is not an object rejects the file with the
  line and column it is on

```jsonc
{
  "defaultModel": "lmstudio/deepseek-v4-flash",   // what a fresh session picks
  "providers": {
    "lmstudio": {
      "baseUrl": "http://192.168.1.100:1111/v1",
      "api": "openai-completions",
      "timeouts": { "idle": "0s" },
      "models": [ /* ... */ ]
    },
    "anthropic": { "apiKeyEnv": "ANTHROPIC_API_KEY" }
  }
}
```

`defaultModel` is optional: a fresh session picks it when neither a config
`model` nor an `-m` flag names anything (the full resolution order is below).

## Providers

One provider entry is one endpoint, and its `api` value names which request
style ajent speaks to it: `anthropic-messages`, `openai-responses`,
`openai-completions` or `mistral-conversations`. A gateway serving two of those
at once is simply two providers. An unrecognized `api` disables just that
provider with a warning naming the valid choices.

Per provider you can set:

| Field | Description |
|---|---|
| `baseUrl` | the endpoint. Omitted means the flavor's own default, so a bare `"anthropic"` or `"zai"` entry needs nothing else. The OpenAI-compatible chat path is appended verbatim, and a trailing `/v1` is accepted either way (local server flavors normalize both spellings to one request) |
| `flavor` | selects discovery endpoints and quirk defaults. Defaults to the provider key when that names a known flavor. An unknown flavor degrades to `generic` with a warning |
| `apiKeyEnv` / `apiKey` | where the secret comes from, in this order: the configured env var, then the literal key, then the request style's conventional variable (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, ...), then an error naming what to set |
| `headers` | extra request headers |
| `timeouts` | connect / TLS / header / idle / total bounds as durations. Durations take a Go string ("90s") or a bare number of seconds. An explicit `"0s"` disables a bound, which is how you wait out a just-in-time model load (lmstudio's defaults already release header and idle, llamacpp its idle) |
| `retry` | transport retry policy for requests outside a chat turn (compaction, `/help`, permission checks): `attempts`, `base`, `max`, `jitter`, `maxRetryAfter` (base and max are durations like timeouts). Honors a server's `Retry-After` but caps the wait at `maxRetryAfter` (one minute by default), so an agent never sleeps silently instead of failing. Chat turns retry through `agent.turnRetries` instead |
| `discover` | whether this provider's models are fetched from the server. On by default for every flavor with a known model list (below). The `opencode` flavors and any other OpenAI-compatible endpoint opt in with `"discover": true`, which asks its `/v1/models` |
| `discoverAdd` | what discovery may add to a declared list: `"loaded"` adds only entries the endpoint reports resident right now, and `"all"` adds everything it listed. Aimed at lazy-loading proxies like llama-swap, where an unloaded entry still serves a turn |
| `routing` | openrouter only: upstream provider preference (`order`, `allowFallbacks`, `dataCollection`, `only`, `ignore`, `sort`, `max_price`, ...). Both ajent's camelCase and OpenRouter's own snake_case spellings load unchanged |
| `compat` | quirk defaults applied to every model under the provider. Same fields as a model's own compat block (below) |
| `models` | your declared list for this provider, see Model declarations |
| `modelOverrides` | partial edits onto discovered models by id, see below |
| `disabled` | `true` configures without connecting |

### Flavors

The built-in flavors: `anthropic`, `openai`, `zai`, `zai-coding-cn`,
`openrouter`, `vercel-ai-gateway`, `deepseek`, `together`, `xai`, `groq`,
`mistral`, `moonshotai`, `moonshotai-cn`, `kimi`, `opencode`, `opencode-go`,
`google`, `cerebras`, `nvidia`, `huggingface`, `minimax`, `minimax-cn`,
`baseten`, `ant-ling`, `fireworks`, `qwen-token-plan`, `qwen-token-plan-cn`,
`xiaomi`, `xiaomi-token-plan-cn`, `xiaomi-token-plan-sgp`,
`xiaomi-token-plan-ams`, `lmstudio`, `llamacpp` and `generic`.

Discovery is on by default for every flavor with a known model list: all of
the above except `kimi`, `minimax`, `minimax-cn`, `fireworks`, `opencode` and
`opencode-go`, which have no list or only an opt-in one, and `generic`, which
is opt-in everywhere.

A flavor only picks defaults, never the protocol. That is what lets an
OpenAI-compatible proxy in front of a known server borrow it: say
`{"flavor": "lmstudio"}` on any provider key and you get lmstudio's timeouts,
thinking format and discovery endpoints pointed at your `baseUrl`. The hosted
catalogue flavors each carry their real endpoint and conventional env var, so
regional variants (`-cn`, token-plan regions) are reachable in models.json even
though the first-run wizard does not list them.

The `mistral` flavor speaks Mistral's native `mistral-conversations` style:
reasoning as an effort level (or `prompt_mode` for Magistral, via
`"thinkingFormat": "mistral"`). Two compat knobs tune it:
`supportsStrictMode` opts strict tools in (off by default, since a strict tool
call can stall Mistral Large 4 for minutes), and `supportsMidConvoSystemMessages`
lets later system messages stay in place (see Compat knobs). A proxy in front of
Mistral that only speaks plain OpenAI keeps working with
`"api": "openai-completions"` on the provider.

The anthropic-protocol flavors (`kimi`, `minimax`, `fireworks`)
offer no model list, so their wizard row asks for one id instead.

The `vercel-ai-gateway` flavor routes every vendor Vercel's gateway serves
over its OpenAI-compatible endpoint, keyed by `AI_GATEWAY_API_KEY`. Discovery
reads the gateway's list and keeps the chat models that take tools: ids are
`provider/model` slugs (so `/model anthropic/claude-sonnet-4.5` reaches one),
and each model's reasoning flag, window, output cap and image input come from
the list. `compat.vercelGatewayRouting` (`{only, order}`) names the upstream
providers a request may route to.

The `opencode` and `opencode-go` flavors cover OpenCode Zen and OpenCode Go,
both keyed by `OPENCODE_API_KEY`. OpenCode serves each model on its own
protocol endpoint, so a model entry carries both `api` and `baseUrl`: Claude
models on `anthropic-messages` (the base without its `/v1`), OpenAI models on
`openai-responses`, the rest on `openai-completions`. A model on another style
than the provider's takes that style's own defaults (thinking replay and cache
breakpoints on anthropic). Discovery is opt-in (`"discover": true`) because
the list is long, and the first-run wizard probes it once and writes the
opt-in: the probe fills each model's `api` and `baseUrl` from the server's own
list, in the protocol OpenCode recommends, and skips models served only on a
protocol ajent cannot speak (Gemini). A model naming neither warns, since the
provider's chat-completions endpoint then stands in for its own.

## Model declarations

```jsonc
{
  "providers": {
    "lmstudio": {
      "models": [
        {
          "id": "deepseek-v4-flash-0731",
          "name": "DeepSeek V4 Flash",
          "aliases": ["flash"],
          "reasoning": true,
          "input": ["text"],
          "contextWindow": 400000,
          "maxTokens": 40000
        }
      ]
    }
  }
}
```

Per model you can set:

| Field | Description |
|---|---|
| `id` (required) | the provider's model identifier, also how overrides address it |
| `name` / `aliases` | display name and extra names the registry resolves. The picker shows the name when set, falling back to the id |
| `reasoning` | a boolean: `true` enables reasoning with the model's resolved thinking format. `false` sends no reasoning parameter at all, for an endpoint that rejects the key itself. There is no style-name form (see Reasoning levels) |
| `input` | accepted modalities (`text`, `image`). Declaring them is what enables image reads and pastes on providers whose defaults lack vision. Omitting the field falls back to text plus image when the model's capabilities allow it. Images sent to a text-only model degrade to a placeholder note instead of failing the request |
| `contextWindow` / `maxTokens` | input window and output cap in tokens. Discovery fills these when unset, so you typically declare them only to pin something discovery got wrong. A zero window leaves the context bar without a denominator and auto-compaction never fires |
| `contextReserve` | tokens held back from the window for the response: a fraction below 1 (default 0.2) or an absolute count at 1 or more, clamped to 90% of the window |
| `compactThreshold` | where automatic compaction fires for this model: a fraction of the window (or an absolute token count). Overrides `compaction.threshold`, which is otherwise the default. A `0` here counts as leaving it out, not as off |
| `api` / `baseUrl` | per-model request-style and endpoint override, so one provider entry can serve two styles. OpenCode models should carry both, see Flavors |
| `compat` | capability overrides for this model: thinking format, tokenizer, cache-control encoding, parallel tools, temperature, images, and so on. Every field is optional, so an override turns one quirk on without restating the others. A set field the resolved request style does not use warns. The request-shape switches are listed under Compat knobs |
| `thinkingLevelMap` / `thinkingBudgets` | how ajent's reasoning levels map onto this provider's effort values and token budgets (below) |
| `headers` | per-request headers, merged over the provider's |
| `samplingParams` | opaque additions folded into the request body |

### Resolving a name

`/model claude`, `-m flash` and config `model` all resolve through one match
order: alias, then `provider/id`, bare id, unique id suffix, unique key
substring, unique name substring. An ambiguous match is an error listing the
candidates rather than a coin flip. Two entries sharing one provider's id both
stay listed with a warning, and only `provider/id` picks between them.

### modelOverrides

`modelOverrides` adjusts a discovered model by id without restating it as a
full declaration:

```jsonc
"lmstudio": {
  "discover": true,
  "modelOverrides": {
    "qwen3.8-27b": { "contextWindow": 128000, "reasoning": false }
  }
}
```

It accepts the display and capability fields (`name`, `reasoning`, `input`,
`contextWindow`, `maxTokens`, `compat`, `thinkingLevelMap`, `headers`,
`samplingParams`) but cannot introduce a model, rename an id or move an
endpoint. An override on an id you declared is inert and warns: edit the
declaration instead (with or without `discoverAdd`, a declared entry always
beats its discovered twin). Overrides naming ids discovery has not reported yet
are kept, not warned about.

### Compat knobs

Most compat fields describe what an endpoint accepts. A smaller set switches a
request shape on or off for the proxies and gateways that need it. Each is a
`compat` key, set on the provider or on one model, and off unless stated. One
that names a request style ajent did not use for that model warns and does
nothing.

| Knob | Request style | What it does |
|---|---|---|
| `supportsMidConvoSystemMessages` | all | Keeps a system message sent after the first turn where it is. Without it ajent folds every later system message into the leading system prompt, so the model still reads it. Models that reject mid-conversation system messages (Mistral, most Claude models) need nothing set |
| `promptCacheKeyMode` | openai-completions, openai-responses | `auto` (the default) sends `prompt_cache_key` on api.openai.com and wherever `supportsExplicitPromptCacheMode` opts in. `enabled` sends it whenever caching is active, for a proxy that routes on it. `disabled` never sends it, for a proxy that refuses the key |
| `requiresToolsWithToolHistory` | openai-completions | Sends `"tools": []` once the history carries tool calls or results and the request offers no tools. Needed by older LiteLLM proxies in front of Anthropic, which reject the missing key |
| `requiresNonNullAssistantContent` | openai-completions | Sends `""` rather than no content when replaying an assistant message that only called tools, which some proxies require |
| `supportsMidConvoEffort` | anthropic-messages | Sends reasoning level changes inside the conversation instead of at the top level, so changing the level keeps the prompt cache. Needs `supportsMidConvoSystemMessages` |
| `supportsMidConvoToolChanges` | anthropic-messages | Offers tools a tool result loaded as `tool_addition` blocks on a system message, instead of references inside the result. Needs `supportsMidConvoSystemMessages` |
| `allowedFallbackModels` | anthropic-messages | Up to three models Anthropic may retry a refused request on, each `{ "model": "..." }` (`provider` and `cost` are accepted and ignored). An empty list omits the field, which Anthropic requires for a model with no permitted targets |

## Discovery

Discovery runs in the background and never blocks startup or fails the run:
an offline start with a populated cache works, and an offline start with no
cache still resolves declared models. Results cache under
`~/.ajent/cache/models.json` and refetch is conditional (`ETag` /
`Last-Modified`, so a 304 keeps the models). Cached results stay fresh for 24
hours on hosted catalogues and one minute on local servers, whose loaded model
changes far more often.

Endpoint behavior worth knowing:

- lmstudio asks `/api/v1/models` (0.4 and later), falls back to `/api/v0` for
  older builds, then the OpenAI list. Its native report includes the context
  length the model was *loaded* with, which is often smaller than its maximum
- llamacpp reports only id and window on `/props`, so a multi-model router
  that serves no single loaded model falls through to `/v1/models`
- hosted catalogues report the most: identifiers, windows, completion sizes,
  modalities, reasoning and tool support. OpenRouter's list is also where a
  hosted model's reasoning flag comes from
- the `generic` flavor discovers only through the OpenAI list, and only when it
  opted in
- the Vercel AI Gateway list is filtered to chat models that take tools, and
  its ids are `provider/model` slugs
- OpenCode's list names the protocol endpoint each model is served on, so an
  opted-in probe fills a per-model `api` and `baseUrl` rather than one style
  for the whole provider

At startup ajent refreshes every provider quietly: models discovery adds show
up as one notice (`discovered N more models`). The active pointer survives a
refresh in place, so new window or capability data take effect without a
restart. `/reload` re-polls every provider regardless of cache age and reports
when all have been polled.

## Reasoning levels

Seven levels name how hard a model thinks: `off`, `minimal`, `low`, `medium`,
`high`, `xhigh`, `max`. The default is `medium` (`reasoning.level`),
changeable per run with `/reasoning <level>` and for the session in
`/settings`.

A model offers what it can express. Most models take every level, translating
them through their own effort vocabulary:

- a model's `thinkingLevelMap` translates the seven names onto its provider's
  values, including the ones that are spelled differently (`"xhigh": "high"`)
  or sent as numbers. A `null` entry omits the reasoning parameter for that
  level, except `"off": null`, which marks a model that cannot stop thinking:
  an `off` request then runs at its lowest depth instead
- `xhigh` and `max` are opt-in: they appear in `/reasoning` only when the map
  gives them an explicit non-null entry
- a level a model does not support snaps to the nearest one it does. `/reasoning`
  warns about the snap rather than doing it silently, and `off` stays off on a
  model that can honor it

OpenRouter models carry this map in their catalogue, so `/reasoning` offers
what the model takes and an `off` request runs at its lowest depth. Another
endpoint that mandates reasoning without saying so costs one refused call:
ajent retries at the lowest depth and remembers for the rest of the run. Declare
`"off": null` on the model to skip that call.

The two declarations answer different endpoints. `"off": null` is for a model
that cannot stop thinking but takes the parameter. `reasoning: false` is for an
endpoint that rejects the parameter itself, so ajent never sends one whatever
the session level. Reasoning text in the response is still parsed either way.

Anthropic models always carry an explicit thinking marker: disabled when the
level is off, a token budget when on. Temperature is dropped for those requests
rather than erroring, since Anthropic rejects the pair.

## Reasoning budgets

A budget caps the reasoning phase in tokens and overrides whatever the level
would pick:

- `reasoning.budget` in config.json (or `/settings`) sets an explicit cap. It
  reaches anthropic as `budget_tokens` and openrouter as a reasoning token cap.
  Anthropic raises small values to its own 1024-token floor, and the cap always
  leaves room for an answer of at least ~1k tokens
- without one, levels map onto a built-in ladder: minimal 1024, low 2048,
  medium 8192, high 16384, xhigh 32768, max 64000, clamped under the model's
  output cap
- a model's `thinkingBudgets` in models.json overrides that ladder per level
  for models with a reasoning token budget request field (vLLM-style), so a
  local server can get exact values:

```jsonc
{ "id": "qwen3.8-27b", "reasoning": true,
  "thinkingBudgets": { "medium": 4096, "high": 12288 } }
```

## Reasoning retention

`reasoning.retain` controls how much of a model's past thinking rides back
into later requests:

| Policy | What is sent |
|---|---|
| `default` (unset) | the model's own policy |
| `none` | no thinking at all |
| `lastTurn` | only the most recent assistant message keeps its thinking |
| `wholeTurn` | the current tool-calling turn keeps it, completed turns strip |
| `all` | nothing is ever stripped |

Retention edits what is sent, never the transcript: everything stays on disk
and in context accounting.

Leave `retain` unset to take the model's default: local servers (LM Studio,
llama.cpp) keep `all`, so the replayed prefix stays identical and their KV
cache keeps serving. Priced providers keep `wholeTurn`, since replayed thinking
is billed input every request. A compat block can set this per model with
`"retainDefault"`.

Two safeguards run regardless of the policy, because a request that breaks is
worse than one missing thought:

- a provider that requires its own reasoning back upgrades `none` and
  `lastTurn` to `wholeTurn`
- thinking a provider cannot accept on replay (carried over from another
  provider, or missing its signature) drops rather than poisoning the request,
  which is what lets a transcript resumed under a different model work

## Showing thinking

Thinking streams in the terminal shaded so it does not read as a reply. It is
shown by default: set `"reasoning": {"hide": true}` to keep it out of view, or
flip **Show thinking** in `/settings` for the session.

## Choosing a model at startup

A fresh session resolves its model this way, first match wins:

1. `-m/--model <key>` (the flag layer)
2. config.json's `model` key, where `/model` persists your most recent choice
3. models.json's `defaultModel`
4. the first known model

A name that resolves to nothing warns and falls back instead of failing the
run. The picker shows each row as key, display name, context window and a
`reasoning` mark when the model thinks.

