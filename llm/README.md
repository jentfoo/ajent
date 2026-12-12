# ajent/llm

`github.com/jentfoo/ajent/llm` is the provider layer of the [ajent](../README.md) coding agent, cut out as a nested Go module (`llm`) so another harness can use it without dragging the CLI's dependency tree along. The root `llm` package plus five subpackages:

* **`llm`** - one streaming interface over the three wire dialects (anthropic-messages, openai-responses, openai-completions) with vendor profiles on top: the content model, event stream, request normalisation (`Prepare`), blocking calls and scripted fakes.
* **`llm/config`** - the models-file schema: the types a models.json decodes into and a harness hands to `registry`, the same JSON ajent's own `models.json` uses. Split out so the root package carries runtime vocabulary only.
* **`llm/registry`** - configuration resolution: builds a catalogue from a `config.File`, resolves models, discovers and caches provider model lists, and caches adapters per endpoint. Everything that turns configuration into an adapter lives here.
* **`llm/internal/wire`** - the three dialect adapters themselves: SSE framing, request bodies and response decoding, normalised into the root package's event vocabulary. Internal on purpose: nothing outside the module imports it.
* **`llm/tokens`** - the message token estimator and the calibrator that corrects estimates against the counts providers report.
* **`llm/httputil`** - the hardened outbound HTTP client every request rides on: no redirects, explicit pool and timeout bounds, credential redaction before anything reaches a log or error.

## Install

```sh
go get github.com/jentfoo/ajent/llm
```

You may like this module if:
* You want one streaming API that covers local servers (llama.cpp, LM Studio) and hosted providers with no vendor SDK in sight. HTTP, JSON and SSE are all stdlib.
* You want vendor differences declared as capabilities rather than `if provider ==` branches in your own code.
* You want deterministic tests: the scripted fakes replay canned turns with no network and no sleeps.

The module is deliberately narrow. There is no agent loop, no tools, no persistence and no prompts. Everything an agent needs stays above it, where each harness builds those its own way.

The quick start imports three packages: the models-file schema lives in `llm/config`, configuration resolution in `llm/registry`, everything else here is package `llm`.

## Quick start

Build a `config.File` in memory from your own config (the schema is the struct tags on `File`, `ProviderConfig` and `ModelConfig`), hand it to `NewRegistry`, resolve a model and bind a client to it. No models file, no home directory, no I/O:

```go
f := config.File{Providers: map[string]config.ProviderConfig{
	"local": {API: llm.DialectOpenAICompletions, BaseURL: "http://localhost:8080/v1",
		Models: []config.ModelConfig{{ID: "qwen3.6-27b"}}},
}}
reg, warnings := registry.NewRegistry(f, nil, registry.RegistryOptions{})
for _, w := range warnings { // never fatal, but some mean a provider was skipped
	log.Println(w)
}
m, err := reg.ResolveExact("local/qwen3.6-27b") // llm.ErrUnknownModel: nothing matches exactly
if err != nil {
	return err
}
client, err := registry.NewProviders(reg).Client(m) // llm.ErrNoProvider, ErrNoAPIKey, ErrNoBaseURL, ErrNoDialect
if err != nil {
	return err // the configuration is in hand here, not on the first call
}
out, err := client.Complete(ctx, llm.Request{Messages: history})
```

`Client` is one model bound to its provider. `Stream` and `Complete` fill in `Model` themselves, and an edited models file (`Registry.SetFile` or `Load`) rebuilds the adapter under a client held across the edit. It is an `llm.Provider` through `Name()` and an `llm.Counter` through `CountTokens`, so code typed against either takes it directly. Keep `ProviderFor` per request instead when the model changes per request, as ajent's `/model` switching does. `Complete(ctx, p, req)` stays for that path.

Names resolve against the catalogue: both `Resolve` and `ResolveExact` accept an alias or a `provider/id` key. `Resolve` also falls back to unique id suffixes and name substrings, refusing ambiguity rather than guessing. `ResolveExact` binds only what is declared, so a configured name means exactly what it says.

`warnings` names configuration the registry adjusted (an unknown flavor, a duplicated alias, a provider with no models). Entries are typed: a `Warning` carries `Kind`, `Provider`, `Model` and a display-ready `Message`. Most are cosmetic, but some mean a skip. `UnsupportedAPI` at provider scope disables the provider entirely, so the next resolve fails with `ErrUnknownModel`. Surface every warning even for an in-memory config, or that mistake resurfaces later with the cause gone.

Instead of collecting the returned slice, set `OnWarning` on the options and each warning is delivered to the callback as it is produced, discovery included:

```go
reg, _ := registry.NewRegistry(f, nil, registry.RegistryOptions{
	OnWarning: func(w registry.Warning) { log.Println(w) },
})
```

The returned slice stays populated either way. Subscribe through one channel only, or every warning is logged twice.

A one-endpoint harness binds its single provider and model in one step instead of resolving through the catalogue: `registry.NewClient(name, cfg, id, opts)` matches the declared id exactly, case-insensitive and trimmed like `ResolveExact`'s bare-id path, with a duplicate id reported as `ErrAmbiguousModel`. It is id-only. Aliases never bind through it, so resolve those with `reg.ResolveExact(alias)` plus `registry.NewProviders(reg).Client(m)`. Construction fails at the call with the registry's warnings beside the error:

```go
client, warnings, err := registry.NewClient("local", cfg, "qwen3.6-27b", registry.RegistryOptions{})
if err != nil {
	return err // unknown id, or a provider the registry disabled
}
for _, w := range warnings { // same typed warnings as the catalogue path
	log.Println(w)
}
out, err := client.Complete(ctx, llm.Request{Messages: history})
```

A flavor or dialect bound from your own config parses with `llm.ParseFlavor` / `llm.ParseDialect`, which report false rather than decode silently into an unknown value.

An adapter without a catalogue comes from `registry.NewProvider(name, cfg, flavor, opts)`. A passed `FlavorUnset` or `FlavorUnknown` resolves the way the registry does: `cfg.Flavor`, then the provider name, then generic. Naming an entry after a known vendor picks up that vendor's defaults. Pass `FlavorGeneric` to force plain bearer-auth-and-no-base-URL behavior instead.

A message pairs a role with content, and content is an opaque tagged block list that round-trips through JSON without losing block kinds. A tool call is a block on the assistant message, its answer a block on the user message that follows it:

```go
history := []llm.Message{
	llm.Text(llm.RoleUser, "What version of Go is installed?"),
	{Role: llm.RoleAssistant, Content: llm.BlockList{
		llm.ToolCallBlock{ID: "call_1", Name: "shell", Input: json.RawMessage(`{"cmd":"go version"}`)},
	}},
	{Role: llm.RoleUser, Content: llm.BlockList{
		llm.ToolResultBlock{CallID: "call_1", ToolName: "shell",
			Content: llm.BlockList{llm.TextBlock{Text: "go1.26.5 linux/amd64"}}},
	}},
}
```

The five block kinds are `TextBlock`, `ThinkingBlock`, `ToolCallBlock`, `ToolResultBlock` and `ImageBlock`. The set is sealed, and the serialized shape of a message is a persistence contract pinned by goldens in `testdata/message/`. Accessors read a turn back out: `Message.Text` joins its text blocks, `Message.ToolCalls` lists its calls in content order, `Message.HasToolResults` answers the pairing question, and `llm.ToolResult(block)` builds the canonical tool reply (a user turn carrying that single block).

`Complete` returns the accumulated assistant `Message`, the `Usage` the provider reported, the `Stop` reason with the provider's own spelling beside it as `StopRaw`, and the stream `Meta`. Usage arrives on every error path too, for whatever was billed before the failure, and `Usage.Prompt` is the billed input total with cache reads and writes included. The returned message carries the same stop reason in `Message.Stop` and its `Origin` stamped from the requested model, so appending a fresh response to history keeps same-model handling without another stamp. `Origin` is never serialized, so a harness rebuilding history from its own transcript calls `llm.StampOrigin` once per rebuild.

A malformed tool call fails that one call, never the turn: its raw block stays in `Message` and `Completion.CallErrors` names it in call order. A `MaxTokens` stop is not an error. The caller owns that decision. `CompleteText` is the stricter wrapper that turns it into `ErrTruncated` and returns plain text. A stop classified as `StopIncomplete` means content filtering or a reason this build cannot name, so its text may be partial and `StopRaw` carries the provider's spelling.

Builders run `Prepare` themselves, so callers do not. `Prepare` normalises the request before send: thinking retention, image downgrade, orphan repair, the leading system lift.

An outer retry loop sizes its waits with `RetryPolicy.Delay(attempt, retryAfter, rnd)` and bounds their total with `Window()`, so a context bounding the call adds only its per-attempt budget. Waits stop after the policy's `Attempts` (default four), so a loop running its own count must set it explicitly. Because `Timeouts.Total` spans every transport attempt, it is additive with any context bound. A failure after the first body byte never retries inside the transport, reported by `llm.AfterFirstByte`, and such a call is safe to re-request whole.

One knob trips most consumers: `Request.Reasoning.Level` only takes effect when the model entry declares `Reasoning: true`. A model without it stays silent whatever the request asks, so declare reasoning on every model that accepts it.

`Model.Features` is the consumer summary: whether the model reasons and at which levels, whether it takes images, accepts parallel tool calls, honors forced tool choice and a temperature. Read it instead of `Model.Caps`, which is adapter configuration: stable, but carrying ~60 vendor quirks and not meant for branching. New vendor quirks keep landing on `Caps`, so a harness that branches on it owns that dependency.

`Reasoning.Retain` follows the model or flavor default when left at the zero value (`RetainUnset`), so a harness that wants the default sets nothing: `Capabilities.RetainDefault` names it, `all` on LM Studio and llama.cpp, and a model declaring none strips. `RetainNone` is an explicit strip, and a provider that requires replay upgrades it to whole-turn retention rather than sending an invalid request. `ParseRetain` accepts "default" and "unset" for the zero, which `String` renders as "default".

Registry read paths return independent copies: `Models`, `Resolve`, `ResolveExact`, `Active` and `Client.Model` hand back a model whose maps and slices are the caller's own, so editing one never corrupts the catalogue. Use `SetActive` (or an edited models file) to change what the registry serves. `Model.Clone` makes the same kind of copy explicitly from any source.

## Preparing a request

Every request path normalises through `Prepare` before it is built or counted, and every builder re-runs the pass as a no-op, so handing an already-prepared request to `Stream` does not double-apply. The pass is idempotent and never writes through its input.

When you need to see what the pass did, `PrepareWithReport` returns the prepared request beside a `Report` of every change:

```go
prepared, report := llm.PrepareWithReport(req)
req = prepared // the prepared request is what the provider receives
if !report.Empty() {
	log.Printf("prepare changed %d things:\n%s", len(report.Changes), report)
}
```

A `Change` carries a `Kind`, plus `CallID` for call-scoped edits, `Text` for injected content or placeholders and a display-only `Reason`. `Report.Has(kind)` answers one question and the `Changes` slice drives diagnostics:

| Kind | Meaning |
|---|---|
| `ChangeSystemLifted` | a leading system message moved into `Request.System` |
| `ChangeImageDowngraded` | an image block replaced by a text placeholder (`Text`) |
| `ChangeInlineThinkingSplit` | inline reasoning tags split back into thinking blocks |
| `ChangeThinkingDropped` | a thinking block removed (`Reason` says why) |
| `ChangeThinkingDegraded` | a foreign thinking block flattened to text |
| `ChangeSignatureStripped` | a provider signature removed from a text block |
| `ChangeCallIDNormalized` | a tool-call id rewritten for the target (`CallID`) |
| `ChangeArgsRepaired` | an invalid tool-call input replaced with `{}` (`CallID`) |
| `ChangeToolCallDropped` | a tool-call block removed (`CallID`) |
| `ChangeToolResultDropped` | a tool-result block removed (`CallID`) |
| `ChangeMessageDropped` | a whole message removed (`Reason` says why) |
| `ChangeResultPlaceholderInjected` | a placeholder prepended to an empty or image-only result (`CallID`, `Text`) |
| `ChangeUserOpenerInjected` | a synthetic user turn led the history (`Text`) |
| `ChangeAssistantBridgeInjected` | a synthetic assistant turn bridged results to the next user turn (`Text`) |
| `ChangeToolReplyInjected` | a synthetic error result answered an unanswered call (`CallID`, `Text`) |
| `ChangeToolImagesInjected` | tool-result images moved into a following user message (`Text`) |
| `ChangeThinkingAsText` | kept thinking rendered back as inline text for a model that requires it |
| `ChangeToolNameBackfilled` | a result missing its tool name took the call's (`CallID`) |

The report is deterministic: the same input yields the same changes in the same order, and idempotence becomes assertable:

```go
once, _ := llm.PrepareWithReport(req)
twice, report := llm.PrepareWithReport(once)
require.True(t, report.Empty()) // a settled pass changes nothing
```

One carve-out: on a chat-completions model that requires thinking as text and declares think tags, kept reasoning renders back into inline text, so prepared output re-splits on every pass. The bytes stay idempotent; such a request reports `ChangeInlineThinkingSplit` and `ChangeThinkingAsText` deterministically each time instead of settling.

There is no message index in the report. Passes shift positions, so a best-effort index would mislead: diff the input and output when you need the location. It has no JSON tags and `Reason` is log text, so treat it as a debug artifact rather than a persistence contract. The report covers only `Prepare`'s passes: adapter body changes (`ExtraBody` merges, header precedence, the compat `stream_options` downgrade) happen later and are not edits to messages. Blank-content padding is another thing the pass does not do, so a provider that needs it stays a caller concern.

## Streaming

A `Stream` is a synchronous pull: `Next` blocks until the next `Event` and returns false at end of stream, `Err` reports the failure that ended it, and `Close` is safe from another goroutine, unblocks a blocked `Next`, abandons whatever is buffered, and is never an error. Pair it with the context. `st` is a stream from `Provider.Stream`, `acc` an `Accumulator`:

```go
stop := llm.CloseOnDone(ctx, st)
defer stop()
for ev, ok := st.Next(); ok; ev, ok = st.Next() {
	acc.Add(ev)
}
```

The event vocabulary, in the order a well behaved provider produces it:

| Event | Carries |
|---|---|
| `EventMessageStart` | `Meta`: model id and request id |
| `EventThinkingStart/Delta/End` | reasoning deltas, `End` carries the replay tokens |
| `EventTextStart/Delta/End` | reply deltas, `Index` pairs start, deltas and end |
| `EventToolCallStart/Delta/End` | id and name, partial JSON arguments, the complete block, plus `Err` when the call's arguments failed |
| `EventUsage` | the whole response's usage so far, last frame wins |
| `EventDone` | `StopReason` with the provider's own spelling as `StopRaw`, or `Err` when the turn failed |

An `Accumulator` folds the events back into the assistant `Message`, with `Usage`, `StopReason`, `StopRaw`, `Meta` and `CallErrors` alongside. `MessageFor(model)` returns that message with its origin stamped, ready to append. Content assembles in stream order by event index, so parallel tool calls stay in the order the model emitted them even when their end events arrive out of order. A block whose end event never arrived still yields what was received, which is what you want from an aborted stream.

A stream that ends without its terminal frame is truncated, not clean: `st.Err()` reports `ErrStreamTruncated`. Never commit the partial answer. It is classified retryable by `llm.Recoverable`, so a harness that retries recoverable failures re-requests the whole call. A deliberate `Close` or a cancelled context stays clean (`Err` returns nil), so interruption and truncation never blur together.

A provider that ends with stop reason error but no error frame broke its contract, and both paths report it the same way: `Complete` returns `llm.ErrStopError` (with whatever usage was billed) and `Accumulator.Err` returns the sentinel after a stream whose `EventDone` carried `StopReason: StopError` without an `Err`. `Recoverable` reports false for it, so never add it to a retry set. A provider that sets both fields still returns its own error. If you drain manually instead of through `Complete`, check `st.Err()` before `acc.Err()`: truncation wins over the sentinel, since a stream that was also cut short is retryable in a way a contract violation is not.

## Token estimation

[`llm/tokens`](tokens/) counts what a request would cost. `EstimateFor` and `EstimateRequest` run `llm.Prepare` before counting, so the number covers the request shape the provider will receive: after image downgrade, thinking retention, orphan repair and the leading system lift. `EstimateMessages` and `EstimateFixed` count what they are given raw. The remaining `Estimate*` helpers size text (`EstimateText`, with a per-content-`Kind` ratio), blocks and tool pairs directly. `EstimateFixed` sizes the message-independent part: system blocks and tool schemas. `EstimateFor` excludes it, so a caller holding messages separately adds it from a prepared request.

The ratio is a heuristic, not a tokenizer. `Calibrator` closes the gap: feed each `(predicted, reported)` prompt pair and it maintains a per-model EWMA multiplier applied at read time. `Min` and `Max` clamp the factor, and `Snapshot`/`Restore` move the map across runs, so a harness that persists factors keeps them in its own format. Keys are `Model.Key()` strings.

Where a provider offers an exact count, its `Provider` implements `llm.Counter`. Type-assert and prefer it over any estimate. `registry.Client.CountTokens` runs it over the bound model with `req.Model` filled in, and reports `ErrNoTokenizer` when the endpoint has none. What to do when the number grows, and when to compact, is the harness's decision. The module reports sizes and never acts on them.

## Request escapes

Three `Compat` fields splice server options into a built request body that the package does not model. Each is a per-provider default overridable per model.

| Field | Honoured by |
|---|---|
| `ExtraBody` | openai-responses, openai-completions (anthropic ignores it) |
| `ChatTemplateKwargs` | openai-completions |
| `ChatTemplateArgs` | openai-completions |

`ExtraBody` is the general form: a `map[string]json.RawMessage` merged verbatim over the built body at marshal time, so a key that collides with one the builder emits is replaced by the escape without warning. The two kwargs maps are the named convenience for vLLM, LM Studio and Qwen-template servers. They fill typed chat-completions fields wherever they are set, whatever thinking format the model speaks: a configured map under another format is honoured rather than silently dropped, so consumers stop routing it through `ExtraBody`. `ChatTemplateArgs` reads only under baseten and warns elsewhere through the registry. Values resolve object entries through the reasoning effort map (`$var`, `omitWhenOff`) while literal scalars pass through, and under `qwen-chat-template` the builder's own `enable_thinking` and `preserve_thinking` keys win.

Two per-request escapes layer above those config-level ones: `Request.Headers` and `Request.ExtraBody`. Both are caller-owned maps merged per call and never mutated. Headers stack provider < model (`Model.Headers`) < session-affinity keys < `Request.Headers`, so the per-request map wins everywhere, including over an adapter-computed value such as `anthropic-beta`. The override is deliberate: the request layer is the most specific escape, and a caller may need it for per-tenant auth. Bodies stack builder defaults < model `Caps.ExtraBody` < `Request.ExtraBody`, honoured by both openai dialects and ignored by anthropic like its config-level twin.

Neither map is prompt content: the token estimator does not count them, so a counted field belongs in `System`, `Messages` or `Tools`.

## Discovery without files

A provider entry with a server and no `Models` fills its catalogue by asking the server, once `Discover` is opted in:

```go
optIn := true
f := config.File{Providers: map[string]config.ProviderConfig{
	"local": {
		API:      llm.DialectOpenAICompletions,
		BaseURL:  "http://localhost:8080/v1",
		APIKey:   os.Getenv("LOCAL_API_KEY"),
		Discover: &optIn,
	},
}}
reg, warnings := registry.NewRegistry(f, cache, registry.RegistryOptions{})
newCache, refreshWarnings := reg.Refresh(ctx, registry.DiscoverOptions{UserAgent: "myharness/1.0"})
// surface both: a provider skipped here resurfaces later as ErrUnknownModel with the cause gone
```

`NewRegistry` makes no request. `Refresh` asks each opted-in server's list endpoint and returns `map[string]config.CacheEntry`: reading, writing and naming the cache file belong to the harness, which hands the map back to `NewRegistry` on the next start. Refetch is conditional on `ETag`/`Last-Modified` and a per-kind time to live, `DiscoverOptions.Force` ignores it.

Discovery never blocks startup and never fails the run: a provider that fails keeps whatever was cached, and starting offline with no cache still resolves declared models.

Two probes answer "what does this URL speak" before it enters the `File`: `registry.ProbeProvider` runs one discovery pass for a provider entry whose flavor you know, and `registry.ProbeAll` tries every known list endpoint in turn for a URL of unknown family.

Marshaling a `config.File` writes `apiKey` verbatim, so a harness that writes configuration to disk owns redaction. `apiKeyEnv` is the safe path for anything persisted: it names the environment variable the key is read from at run time instead of storing the key.

## Invariants you can rely on

1. Retry happens only before the first body byte, so no code path re-emits deltas mid-stream.
2. A stream is a synchronous pull, not a goroutine and a channel, so abandoning one leaks nothing.
3. `Close` abandons buffered events and is never an error. `CloseOnDone` is the caller-side pattern: close on cancellation, never drain.
4. Thinking blocks keep every provider's replay token, and blocks no provider on the target accepts are dropped rather than sent.
5. `Prepare` never writes through its input: retention and repair edit the request, never the transcript you stored.
6. A tool call completes at a structural boundary, not when its partial JSON happens to parse.
7. A malformed tool call fails that one call with `ErrMalformedToolArgs`, never the turn. `Completion.CallErrors` reports it.
8. A declared model is always visible, whatever discovery reports.
9. Discovery never blocks startup and never fails the run.
10. Credentials are redacted before any log, error or returned body.
11. The SSE layer knows no dialect: no JSON, no vendor names.
12. Usage reports are merged per dialect field by field, taking the max of each number, because anthropic splits cumulative totals across events. The merge is adapter plumbing. Callers read the `Usage` a `Completion` or the accumulator reports.
13. A successful `Completion` never carries `StopError`: a provider that sends the stop reason without an error fails the call instead with `ErrStopError`, since `Prepare` would drop such a message wholesale on the next request.
14. A `Provider` is safe for concurrent `Stream` calls, and so are `registry.Client`'s methods. A `Stream` itself is not safe for concurrent use: `Next` and `Err` belong to the draining goroutine, and `Close` is the only method safe from another.

## Versioning

Pre-v1. Tags are `llm/vX.Y.Z`, so `go get github.com/jentfoo/ajent/llm@vX.Y.Z` resolves inside the ajent repository. The `go` directive in `llm/go.mod` tracks the oldest consumer toolchain the module is tested against. The default `UserAgent` reports the module version the consumer linked, read through `debug.ReadBuildInfo`.

The module stays nested in ajent, with a written extraction trigger: the first outside contributor, or the first ajent-specific requirement that cannot live above the module, moves it to its own repository. Until then the nested layout keeps a breaking change one coordinated phase rather than a cross-repo release.

`ResponseFormat` (JSON mode, structured output) is deferred to the first minor after the first tag. Until then the documented path is forcing one strict tool through `ToolSchema` plus `ToolChoice` specific, which every dialect honors today.

Message's serialized shape is the compatibility surface every harness stores, and `encoding/json` ignores unknown fields on decode:

- **Minor**: a new optional field on an existing block or on `Message`. Transcripts written before it still decode, and ones written after it decode on the previous version with the field dropped.
- **Major**: a new block type, because the decoder rejects an unknown discriminator by design. Also removing or renaming a field or block type, changing a field's JSON type, or changing the `{type, data}` envelope.

The stream contract (`Event`, `Stream`) and `Prepare`'s guarantees follow the same line: an addition is minor, a change to what a caller already relies on is major.

## Consumer notes

Where a harness found the module harder than its own client, and the workaround it took. Each pilot appends its list, and every entry is an input to the next change.

- **Inline replay spelling.** Reasoning that arrives as inline `think` tags stays inside the model's declared tags on replay, including history rebuilt without an `Origin` stamp or degraded from another model.
- **Overflow wording.** One merged phrase set matches every vendor at 400. Only llama.cpp's own wording gates a 500 from retry, and every other 5xx stays retryable.

## Testing with ajent/llm

No network and no sleeps. `ScriptedProvider` replays canned turns in order and records every `Request` it was given, `SliceStream` is a `Stream` over a fixed event slice, and the `Accumulator` runs over a hand-built event slice the same way it runs over a live one:

```go
p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: []llm.Event{
	{Type: llm.EventTextStart, Index: 0},
	{Type: llm.EventTextDelta, Index: 0, Text: "go1.26.5"},
	{Type: llm.EventTextEnd, Index: 0},
	{Type: llm.EventDone, StopReason: llm.StopEndTurn},
}}}}
out, err := llm.Complete(ctx, p, req)
```

`ScriptedProvider.Stream` reports `ErrScriptExhausted` once out of turns, so a test that expected a reply cannot silently pass without one.
