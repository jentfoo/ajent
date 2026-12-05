# ajent SDK

`github.com/jentfoo/ajent/sdk` is the provider layer of the [ajent](../README.md) coding agent, cut out as a nested Go module so another harness can use it without dragging the CLI's dependency tree along. Three packages:

* **`sdk/llm`** - one streaming interface over the three wire dialects (anthropic-messages, openai-responses, openai-completions) with vendor profiles on top, the model registry, discovery, request normalisation, blocking calls and scripted fakes.
* **`sdk/tokens`** - the message token estimator and the calibrator that corrects estimates against the counts providers report.
* **`sdk/httputil`** - the hardened outbound HTTP client every request rides on: no redirects, explicit pool and timeout bounds, credential redaction before anything reaches a log or error.

## Install

```sh
go get github.com/jentfoo/ajent/sdk
```

No provider SDKs: HTTP, JSON and SSE are stdlib. No agent loop, no tools, no persistence, no file I/O, no prompts. "What the SDK does not do" below draws that boundary the other way.

The design record, including the why behind every rule here, is [`docs/providers-design.md`](../docs/providers-design.md) in the ajent repository.

Snippets below elide error checks.

## Quick start

Build a `File` in memory from your own config (the schema is the struct tags on `File`, `ProviderConfig` and `ModelConfig`), hand it to `NewRegistry`, get a provider, call `Complete`, which blocks until the full reply is in. No models file, no home directory, no I/O:

```go
reg, _ := llm.NewRegistry(f, nil, llm.RegistryOptions{})
m, _ := reg.Resolve(f.DefaultModel)
p, _ := llm.NewProviders(reg).ProviderFor(m)
out, err := llm.Complete(ctx, p, llm.Request{Model: m, Messages: history})
```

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

The five block kinds are `TextBlock`, `ThinkingBlock`, `ToolCallBlock`, `ToolResultBlock` and `ImageBlock`. The set is sealed, and the serialized shape of a message is a persistence contract pinned by goldens in `testdata/message/`.

`Complete` returns the accumulated assistant `Message`, the `Usage` the provider reported (on every error path too, for whatever was billed before the failure), the `Stop` reason and the stream `Meta`. A `MaxTokens` stop is not an error. The caller owns that decision. `RunSummary` is the stricter wrapper that turns it into `ErrTruncated` and returns plain text. Builders run `Prepare` themselves, so callers do not. `Prepare` normalises the request before send: thinking retention, image downgrade, orphan repair.

One knob trips most consumers: `Request.Reasoning.Level` only takes effect when the model entry declares `Reasoning: true`. A model without it stays silent whatever the request asks, so declare reasoning on every model that accepts it.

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
| `EventToolCallStart/Delta/End` | id and name, partial JSON arguments, the complete block |
| `EventUsage` | the whole response's usage so far, last frame wins |
| `EventDone` | `StopReason`, or `Err` when the turn failed |

An `Accumulator` folds the events back into the assistant `Message`, with `Usage`, `StopReason` and `Meta` alongside. Content assembles in stream order by event index, so parallel tool calls stay in the order the model emitted them even when their end events arrive out of order. A block whose end event never arrived still yields what was received, which is what you want from an aborted stream.

A stream that ends without its terminal frame is truncated, not clean: `st.Err()` reports `ErrStreamTruncated`. Never commit the partial answer. It is classified retryable by `llm.Recoverable`, so a harness that retries recoverable failures re-requests the whole call. A deliberate `Close` or a cancelled context stays clean (`Err` returns nil), so interruption and truncation never blur together.

## Token estimation

[`sdk/tokens`](tokens/) counts what a request would cost. `EstimateMessages` and `EstimateFor` run `llm.Prepare` before counting, so the number covers the request shape the provider will receive, after image downgrade, thinking retention and orphan repair. The remaining `Estimate*` helpers size raw text (`EstimateText`, with a per-content-`Kind` ratio), blocks and tool pairs directly. `EstimateFixed` sizes the message-independent part: system blocks and tool schemas.

The ratio is a heuristic, not a tokenizer. `Calibrator` closes the gap: feed each `(predicted, reported)` prompt pair and it maintains a per-model EWMA multiplier applied at read time. `Min` and `Max` clamp the factor, and `Snapshot`/`Restore` move the map across runs, so a harness that persists factors keeps them in its own format. Keys are `Model.Key()` strings.

Where a provider offers an exact count, its `Provider` implements `llm.Counter`. Type-assert and prefer it over any estimate. What to do when the number grows, and when to compact, is the harness's decision. The SDK reports sizes and never acts on them.

## Request escapes

Three `Compat` fields splice server options into a built request body that the package does not model. Each is a per-provider default overridable per model.

| Field | Honoured by |
|---|---|
| `ExtraBody` | openai-responses, openai-completions (anthropic ignores it) |
| `ChatTemplateKwargs` | openai-completions |
| `ChatTemplateArgs` | openai-completions |

`ExtraBody` is the general form: a `map[string]json.RawMessage` merged verbatim over the built body at marshal time, so a key that collides with one the builder emits is replaced by the escape without warning. The two kwargs maps are the named convenience for vLLM, LM Studio and Qwen-template servers. They fill typed chat-completions fields only under the matching `thinkingFormat`, resolve object values through the reasoning effort map (`$var`, `omitWhenOff`) while literal scalars pass through, and under `qwen-chat-template` the builder's own `enable_thinking` and `preserve_thinking` keys win.

## Discovery without files

A provider entry with a server and no `Models` fills its catalogue by asking the server, once `Discover` is opted in:

```go
optIn := true
f := llm.File{Providers: map[string]llm.ProviderConfig{
	"local": {
		API:      llm.DialectOpenAICompletions,
		BaseURL:  "http://localhost:8080/v1",
		APIKey:   os.Getenv("LOCAL_API_KEY"),
		Discover: &optIn,
	},
}}
reg, _ := llm.NewRegistry(f, cache, llm.RegistryOptions{})
newCache, _ := reg.Refresh(ctx, llm.DiscoverOptions{UserAgent: "myharness/1.0"})
```

`NewRegistry` makes no request. `Refresh` asks each opted-in server's list endpoint and returns `map[string]CacheEntry`: reading, writing and naming the cache file belong to the harness, which hands the map back to `NewRegistry` on the next start. Refetch is conditional on `ETag`/`Last-Modified` and a per-kind time to live, `DiscoverOptions.Force` ignores it. `Registry.RefreshModels` is the convenience wrapper that runs one bounded pass and hands the resulting cache to a save function you supply, reporting warnings through a notify callback.

Discovery never blocks startup and never fails the run: a provider that fails keeps whatever was cached, and starting offline with no cache still resolves declared models.

Two probes answer "what does this URL speak" before it enters the `File`: `llm.ProbeProvider` runs one discovery pass for a provider entry whose flavor you know, and `llm.ProbeAll` tries every known list endpoint in turn for a URL of unknown family.

## Invariants you can rely on

1. Retry happens only before the first body byte, so no code path re-emits deltas mid-stream.
2. A stream is a synchronous pull, not a goroutine and a channel, so abandoning one leaks nothing.
3. `Close` abandons buffered events and is never an error. `CloseOnDone` is the caller-side pattern: close on cancellation, never drain.
4. Thinking blocks keep every provider's replay token, and blocks no provider on the target accepts are dropped rather than sent.
5. `Prepare` never writes through its input: retention and repair edit the request, never the transcript you stored.
6. A tool call completes at a structural boundary, not when its partial JSON happens to parse.
7. A malformed tool call fails that one call with `ErrMalformedToolArgs`, never the turn.
8. A declared model is always visible, whatever discovery reports.
9. Discovery never blocks startup and never fails the run.
10. Credentials are redacted before any log, error or returned body.
11. The SSE layer knows no dialect: no JSON, no vendor names.
12. Usage reports are merged per dialect with `Usage.Merge` semantics, because anthropic splits cumulative numbers across events.

## Testing with the SDK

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

