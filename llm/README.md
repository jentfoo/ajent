# ajent/llm

`github.com/jentfoo/ajent/llm` is the provider layer of the [ajent](../README.md) coding agent, cut out as a nested Go module so another harness can use it without dragging the CLI's dependency tree along. One root package plus the subpackages you will touch:

* **`llm`** - one streaming interface over the four wire dialects (anthropic-messages, openai-responses, openai-completions, mistral-conversations) with vendor profiles on top: the content model, the event stream, request normalisation (`Prepare`) and scripted fakes.
* **`llm/config`** - the models-file schema, the same JSON ajent's own `models.json` uses. Build a `config.File` in memory or decode one from disk and hand it to `registry`.
* **`llm/registry`** - configuration resolution: builds a catalogue from a `config.File`, resolves models, discovers and caches provider model lists, and binds one client per model.
* **`llm/tokens`** - the message token estimator and the calibrator that corrects estimates against the counts providers report.
* **`llm/loop`** - the turn kernel: one hardened model call per step, tool dispatch, and the fills on cancel and step limit. A driver borrows it per turn.

Everything else is plumbing. The dialect adapters (`llm/internal/wire`) are internal on purpose, and the hardened HTTP client (`llm/httputil`) sits under every request. You never call either. The guarantees you lean on are listed under [Invariants](#invariants).

## Why

You may like this module if:
* You want one streaming API that covers local servers (llama.cpp, LM Studio) and hosted providers with no vendor SDK in sight. HTTP, JSON and SSE are all stdlib.
* You want vendor differences declared as capabilities rather than `if provider ==` branches in your own code.
* You want deterministic tests: the scripted fakes replay canned turns with no network and no sleeps.

The module is deliberately narrow. There is no driver, no history, no persistence and no prompt of yours: the only text it writes into a conversation is a few fixed validity strings, listed under [Preparing a request](#preparing-a-request). `llm/loop` is the step kernel a driver borrows per turn. Everything an agent needs around a turn stays above it, where each harness builds those its own way.

## Install

```sh
go get github.com/jentfoo/ajent/llm
```

## Quick start

Build a `config.File` in memory, hand it to `NewRegistry`, resolve a model and bind a client to it. No models file, no home directory, no I/O:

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

A `Client` is one model bound to its provider. `Stream`, `Complete` and `CountTokens` fill in `Model` for you, and it is an `llm.Provider` and an `llm.Counter`, so code typed against either takes it directly. When the model changes per request instead, resolve per request and call `llm.Complete(ctx, p, req)`, as ajent's `/model` switching does.

Names resolve against the catalogue. Both `Resolve` and `ResolveExact` accept an alias or a `provider/id` key. `ResolveExact` binds only what is declared, so a configured name means exactly what it says. `Resolve` also falls back to unique id suffixes and name substrings, refusing ambiguity rather than guessing.

Warnings name configuration the registry adjusted (an unknown flavor, a duplicated alias, a provider with no models). Most are cosmetic, but `WarningUnsupportedAPI` disables a provider entirely, so the next resolve fails with `ErrUnknownModel`. Surface every warning even for an in-memory config, or that mistake resurfaces later with the cause gone. To receive each warning as it is produced, discovery included:

```go
reg, _ := registry.NewRegistry(f, nil, registry.RegistryOptions{
	OnWarning: func(w registry.Warning) { log.Println(w) },
})
```

## Ways in

Every harness walks the same few paths. The next three sections cover each way of getting a model, and the rest of the document follows the table:

| You want | Reach for |
|---|---|
| a models file instead of Go structs | decode a `config.File`, `registry.NewRegistry`, `Refresh` for discovery |
| one endpoint, no catalogue | `registry.NewClient` |
| no registry at all | `registry.NewProvider`, or your own `llm.Provider` over your own `llm.Model` |
| one blocking answer | `client.Complete`, or `llm.CompleteText` for plain text |
| a tool-calling turn, dispatched for you | `loop.Run` over a `Transcript` |
| events as they arrive | `client.Stream` with an `Accumulator` |
| a size before sending | `tokens.EstimateRequest` and `Calibrator` |
| a canned provider for tests | `llm.ScriptedProvider` |

## Config from a file

The quick start builds a `config.File` in Go. The same schema decodes from JSON, which is how ajent reads its own `models.json`:

```jsonc
{
  "defaultModel": "lmstudio/qwen3.6-27b",
  "providers": {
    "lmstudio": {
      "flavor": "lmstudio",
      "baseUrl": "http://127.0.0.1:1234/v1",
      "timeouts": { "idle": "0s" }
    },
    "anthropic": {
      "apiKeyEnv": "ANTHROPIC_API_KEY",
      "models": [{ "id": "claude-sonnet-4-5", "reasoning": true, "contextWindow": 200000 }]
    }
  }
}
```

```go
data, err := os.ReadFile("models.json")
if err != nil {
	return err
}
var f config.File
cache := loadCache() // map[string]config.CacheEntry from the last discovery pass, nil on first run
if err := json.Unmarshal(data, &f); err != nil {
	return err // strict JSON here: strip comments and trailing commas before decoding
}
reg, warnings := registry.NewRegistry(f, cache, registry.RegistryOptions{})
```

A provider entry carries the endpoint (`api`, `baseUrl`, `apiKeyEnv` or `apiKey`, `headers`, `timeouts`, `retry`) and a `models` list. A model entry declares what discovery cannot know: `reasoning`, `contextWindow`, `maxTokens`, `input` modalities, `aliases` and per-model `compat` overrides. The struct tags on `File`, `ProviderConfig` and `ModelConfig` are the reference.

`File` describes what the registry reads, so it carries no document envelope: a version field or any other key describing the file is the harness's. A harness whose file needs a key the registry does not know embeds these types in its own envelope and shadows only the field the key sits beneath, so every field the module adds later arrives without an edit.

The registry makes no request at construction. `Load` swaps in a new file and cache, `SetFile` swaps in the file alone, and both rebuild in place while keeping the active model when it still resolves. Every client held across the edit rebuilds its adapter and picks up the change on its next call.

## Binding without a catalogue

`NewClient` binds one declared id exactly, reporting a duplicate as `ErrAmbiguousModel`. It is id-only, so resolve aliases through a registry and `registry.NewProviders(reg).Client(m)` instead. Construction performs no I/O and reports problems as errors:

```go
cfg := config.ProviderConfig{
	API: llm.DialectOpenAICompletions, BaseURL: "http://localhost:8080/v1",
	Models: []config.ModelConfig{{ID: "qwen3.6-27b"}},
}
client, warnings, err := registry.NewClient("local", cfg, "qwen3.6-27b", registry.RegistryOptions{})
if err != nil {
	return err // unknown id, or a provider the registry disabled
}
for _, w := range warnings { // same typed warnings as the catalogue path
	log.Println(w)
}
out, err := client.Complete(ctx, llm.Request{Messages: history})
```

`registry.NewProvider(name, cfg, flavor, opts)` builds a bare adapter when you do not want a catalogue at all, and returns the `llm.Model` to carry on every request through it. It resolves the flavor the way the registry does (`cfg.Flavor`, then the provider name, then generic), applies the auth header that flavor expects, and fails when no base URL, key or dialect resolves. The returned model is `cfg`'s first declared entry resolved like a registry entry, or the flavor's defaults with an empty `ID` when `cfg` declares none. Set `ID` in that case: every request body is built from `Model.Caps`, so a hand-built `Model` with zero `Caps` sends an unconfigured one.

```go
p, m, err := registry.NewProvider("local", cfg, llm.FlavorUnset, registry.ProviderOptions{})
if err != nil {
	return err
}
m.ID = "qwen3.6-27b" // when cfg declared no model
out, err := llm.Complete(ctx, p, llm.Request{Model: m, Messages: history})
```

`llm.Provider` is two methods, so a harness with its own transport can implement it directly and stay on the module's content model and event vocabulary:

```go
type Provider interface {
	Name() string
	Stream(ctx context.Context, req Request) (Stream, error)
}
```

`llm.ParseFlavor` and `llm.ParseDialect` parse a flavor or dialect from your own config and report false rather than decode silently into an unknown value.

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
// surface both
```

`Refresh` asks each opted-in server's list endpoint and returns `map[string]config.CacheEntry`: reading, writing and naming the cache file belong to the harness, which hands the map back to `NewRegistry` on the next start. Refetch is conditional on `ETag`/`Last-Modified` and a per-kind time to live, `DiscoverOptions.Force` ignores it.

A provider whose discovery fails keeps whatever was cached (invariant 5), so the returned cache is always safe to persist.

Two probes answer "what does this URL speak" before it enters the `File`: `registry.ProbeProvider` for an entry whose flavor you know, `registry.ProbeAll` for a URL of unknown family.

Marshaling a `config.File` writes `apiKey` verbatim, so a harness that writes configuration to disk owns redaction. `apiKeyEnv` is the safe path for anything persisted: it names the environment variable the key is read from at run time instead of storing the key.

## Messages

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

The five block kinds are `TextBlock`, `ThinkingBlock`, `ToolCallBlock`, `ToolResultBlock` and `ImageBlock`. The set is sealed, and the serialized shape of a message is a persistence contract pinned by goldens in `testdata/message/`. `Message.Text`, `Message.ToolCalls` and `Message.HasToolResults` read a turn back out, and `llm.ToolResult(block)` builds the canonical tool reply, a user turn carrying that single block.

Two fields never serialize: `Origin` and `Stop`. A harness rebuilding history from its own transcript sets both again before the next request: `Stop`, because `Prepare` drops a `StopError` turn and its results, and `Origin` per message, or `llm.StampOrigin` when one model made the whole history.

## Calling a model

`Complete` returns a `Completion` with:
  * `Message` - the assistant reply, `Origin` stamped so it can be appended to history as is
  * `Usage` - what the provider billed, filled on every error path too
  * `Stop` - why the model stopped, with the provider's own spelling beside it as `StopRaw`
  * `Meta` - the model id and request id the response carried
  * `CallErrors` - tool calls whose arguments failed, in call order

`Origin` and `Stop` are never serialized (see [Messages](#messages)). A cancel or a mid-reply failure keeps the partial reply in `Message`, so text the user watched stream is not lost. A malformed tool call fails that one call, never the turn: its raw block stays in `Message` and `CallErrors` names it. A `MaxTokens` stop is not an error, the caller owns that decision. `CompleteText` is the stricter wrapper that turns it into `ErrTruncated` and returns plain text. A stop classified as `StopIncomplete` means content filtering, so its text may be partial.

### Handling a failure

Two predicates decide what a failed call means:

```go
_, err := client.Complete(ctx, req)
if retry, after := llm.Recoverable(err); retry {
	delay, _ := policy.Delay(attempt, after, rand.Float64()) // after: a server Retry-After, else 0
	time.Sleep(delay)                                       // then re-request the whole call
} else if llm.IsOverflow(err) {
	// the prompt no longer fits the window: shrink history before asking again
}
```

`llm/loop` runs this ladder for you through `Retries` and `RetryPolicy`, and with a `Compact` hook set it shrinks and retries an overflow itself.

Two rejections take more than a resend. `IsMessageShape` reports a 4xx rejecting the message array itself, a shape `Prepare` does not model: drop the offending turn and retry once. An `APIError` may carry a `Hint` naming the config setting that fixes a rejection the provider's own message does not explain.

## Turn kernel

[`llm/loop`](loop/) owns the transitions inside a turn: one hardened model call with loop-level retry, tool calls dispatched under three scheduling modes, one user message answering every call in call order with gaps filled, and the fills on cancel and step limit. The kernel-owned strings that fill a call it cannot run are `InterruptedText`, `StepLimitText`, `NoToolsText`, `UnknownToolText` and `MalformedArgsText`. Wording is stable but not a persistence contract.

A minimal turn is a provider, a system block, a tool list and a history. The prompt goes in before `Run`, the kernel appends the assistant reply and every tool result itself, and the next user prompt is another `Run` over the same history:

```go
mem := loop.NewMemory(llm.Text(llm.RoleUser, "What version of Go is installed?"))
tools := []loop.Tool{{
	Name: "shell", Description: "Run a shell command",
	Parameters: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}`),
	Handler: func(ctx context.Context, call loop.Call) (loop.Result, error) {
		var args struct{ Cmd string }
		if err := json.Unmarshal(call.Input, &args); err != nil {
			return loop.Result{}, err
		}
		out, err := exec.CommandContext(ctx, "sh", "-c", args.Cmd).CombinedOutput()
		return loop.TextResult(string(out)), err
	},
}}
summary, err := loop.Run(ctx, mem, loop.Options{
	Provider: loop.FixedProvider(client, client.Model()),
	System:   llm.BlockList{llm.TextBlock{Text: "You are a helpful assistant."}},
	Tools:    loop.FixedTools(tools),
	MaxSteps: 8,
	Retries:  2,
	OnEvent: func(_ context.Context, ev llm.Event) {
		if ev.Type == llm.EventTextDelta {
			fmt.Print(ev.Text)
		}
	},
})
fmt.Println("steps:", summary.Steps, "stop:", summary.Stop, "spent:", summary.Spend())
```

A `Client` and `loop.FixedProvider` are the whole model side. A harness that switches models between turns supplies its own closure instead. `Tool.Deferred` and `Tool.Grammar` reach the wire as `ToolSchema`'s do, and a result's `AddedToolNames` loads a deferred tool.

The history is any store behind two methods, the contract that makes this work:

```go
type Transcript interface {
	Messages() []llm.Message // exactly what the next call should send, system excluded
	Append(loop.Appended)    // one kernel-produced message, on the step goroutine
}
```

The kernel reads `Messages` fresh at every step and never rewrites history, so whatever the host does at a step boundary shapes the next request with no notification. `loop.Memory` is a mutex-guarded store for the quick start, `loop.Adapt` builds a `Transcript` from two closures over an existing history, and `loop.AdaptReplacer` adds the replace closure for hosts that can install a whole new view. Only `loop.Fold` needs that replace closure, and it reports a typed error on a transcript that cannot.

### Adding hooks in five steps

A minimal harness sets four fields: `Provider`, `System`, `Tools`, `MaxSteps`. Every other hook is optional and nil-defaulted.

1. **Zero hooks.** `Provider`, `System`, `Tools`, `MaxSteps`, plus `Retries` (and a `RetryPolicy` for the wait shape) if the turn should survive a recoverable failure, see [Timeouts and retries](#timeouts-and-retries).
2. **Compaction.** `CompactAt` for the threshold and `Fold` for the act, or `ShouldCompact` and `Compact` for both. `OccasionManual` is the host's to fire. `Fold` requires a `Summarizer` and stamps its head in `Message.Meta` so a later fold replaces the earlier summary. Persist `Meta` to keep that. `HeadOptions.NoStamp` opts out for a host that keeps `Meta` its own, at the cost of an earlier summary surviving refolds. `HeadOptions.EscapeTags` names the close-tag literals a summary must not carry raw, defaulting to the summary frame tags `llm.EscapeTagLiterals` escapes.
3. **Plan and scheduling.** `PlanBatch` sees every step's calls in message order before any runs and may substitute repaired arguments through `Planned.Args`. `OnDispatch` reports the kernel's per-call concurrency decision before the first launch. `Dispatch` picks one of three modes and `Serialize` forces a batch serial.
4. **Streaming and accounting.** `OnEvent` for deltas, `OnAttemptStart`/`OnAttemptEnd` around each model call, `OnRetry` for the wait, `OnStepEnd` for the settled step. Every hook that can block receives the turn's `ctx`.
5. **Steering.** `Decorate` edits each request after assembly: reasoning level, output cap, cache policy, headers. `BeforeStep` runs on the step goroutine before compaction and the request build, on every step and again on an overflow retry.

### Step order

1. A done ctx ends the step as a cancel, nothing appended.
2. `BeforeStep`. The overflow retry re-enters here.
3. `Provider`, then `Tools`. A duplicate tool name fails the step.
4. One `Messages` read, `Decorate`, then `Prepare`. `Run`'s first step fires `OccasionTurn`, every later step and every `Step` call fires `OccasionStep`.
5. `ShouldCompact`, then `Compact` on true, rebuilding from a fresh `Messages` when it reports a change.
6. Send: `OnAttemptStart`, the stream with events forwarded, `OnAttemptEnd`. Recoverable failures then run `OnRetry` and the wait, and re-request without rebuilding until the step's try count is spent. The transport itself never retries.
7. On error: an overflow compacts and retries once, a done ctx (the caller's own cancel or deadline) appends nothing for the failed call and ends `EndCanceled`, anything else is `EndError` with the billed usage, a `Timeouts.Total` deadline included.
8. Append the assistant. A cancel after this point keeps the partial reply and fills its calls.
9. No calls ends the turn. An incomplete stop (`StopIncomplete`) instead fills its calls with the reason and ends `EndError` with the partial reply standing. In `Run`, `MaxSteps` fills the batch and ends `EndStepLimit`.
10. `PlanBatch`, then `OnDispatch` with the schedule, then dispatch under `Dispatch` and `Serialize`, appending the results in call order.
11. `OnStepEnd`. The step has settled when it runs: `Done` and `End` carry the final verdict, `End` zero (`EndModelStop`) while the step continues.

### Dispatch modes

| Mode | Order | What overlaps |
|---|---|---|
| `DispatchInOrderBackground` (default) | Walk in call order. A `Parallel` call launches and the walk continues. A non-`Parallel` call waits for every in-flight call, then runs on the step goroutine. | Runs of consecutive `Parallel` calls. A serial call never overlaps anything. |
| `DispatchAllOrNothing` | Every call at once when every call is `Parallel`, otherwise the whole batch serial. | The whole batch, or nothing. |
| `DispatchParallelAtEnd` | Non-`Parallel` calls first, in order and each blocking, then every `Parallel` call at once. | The trailing parallel group. |

`MaxConcurrency` bounds concurrent handlers, and results append in call order under every mode.

### Guarantees

Every exit path from a step leaves the transcript well formed: each call the model made has exactly one result, in call order, in one user message. Cancel before the stream appends nothing. Cancel mid-stream keeps the partial reply and fills its calls. Cancel during dispatch keeps landed results, joins every launched handler and fills the rest. Malformed arguments, unknown names and calls that failed at the stream boundary never reach a handler, a handler error is a result rather than a turn failure, and `Run` returns a nil error on a cancel. A failed plan fills the batch without dispatching, and a compaction that reports a change sends a rebuilt request.

Billed usage lands exactly once per attempt. `StepResult.Spend()` and `TurnSummary.Spend()` return a step's or turn's full spend, retried-away attempts included. A step that appended nothing reports only through the summary, as `TurnSummary.Unlanded`. `StepResult.Done()` is true exactly on the terminal paths and `End()` names which one, so a host reads the kernel's verdict instead of re-deriving it from stop reasons and call counts. A reply stopped at the output cap is a clean `EndModelStop` with a nil error, so a host that must not act on a truncated answer reads `Stop`.

## Requests

Three knobs cover most of what a request asks for:
  * `Reasoning.Level` - only takes effect when the model entry declares `Reasoning: true`. The zero level `LevelUnset` sends no reasoning directive, so the provider's own default applies. `LevelOff` is the explicit choice and still writes the model's off spelling.
  * `Reasoning.Retain` - how much prior thinking is replayed. `RetainUnset` follows the model or flavor default, and `RetainNone` is an explicit strip. A provider that requires replay upgrades a strip rather than sending an invalid request.
  * `Model.Features` - whether the model reasons and at which levels, takes images, accepts parallel tool calls, honors forced tool choice and a temperature. Branch on it, not on `Model.Caps`, which is adapter configuration carrying ~60 vendor quirks.

Registry read paths return independent copies, so editing a resolved model never corrupts the catalogue. Use `SetActive` or an edited models file to change what the registry serves.

### Timeouts and retries

Four shapes bound a call, and each produces a different verdict:

| Shape | Where set | What the caller sees | What happens |
|---|---|---|---|
| First byte | `Timeouts.Header` | the transport's `*url.Error`, `Recoverable` true | the retry ladder re-requests the whole call |
| Between bytes | `Timeouts.Idle` | `httputil.ErrIdleTimeout`, `AfterFirstByte` true | retried by the ladder |
| Whole exchange | `Timeouts.Total` | an error wrapping `context.DeadlineExceeded`, `Recoverable` false | no retry, this is the send budget |
| Caller ctx | the harness | `ctx.Err()` set | the call ends as a cancel |

For `Complete` callers `Timeouts.Total` spans every transport attempt, so it is additive with any context bound. Under `llm/loop` every `Stream` is one transport attempt, so `Total` bounds a single exchange: size it for the slowest response, not for a retry window.

Retry waits are sized with `RetryPolicy.Delay(attempt, retryAfter, rnd)` and bounded in total by `Window()`. Waits stop after the policy's `Attempts` (default four), so a loop driving `Stream` with its own count must set it explicitly. Under `llm/loop` the kernel owns the count: `Retries` is the number of re-requests per step, and a `RetryPolicy.Attempts` above zero overrides it as the total tries. A failure after the first body byte never retries inside the transport, so re-requesting the whole call is safe.

### Escapes

Three `Compat` fields splice server options into a built request body that the package does not model. Each is a per-provider default overridable per model.

| Field | Honoured by |
|---|---|
| `ExtraBody` | every dialect |
| `ChatTemplateKwargs` | openai-completions |
| `ChatTemplateArgs` | openai-completions |

`ExtraBody` is the general form: a `map[string]json.RawMessage` merged verbatim over the built body at marshal time, so a colliding key replaces what the builder emitted. The two kwargs maps are the named convenience for vLLM, LM Studio and Qwen-template servers.

Two per-request escapes layer above those config-level ones. `Request.Headers` stacks provider < model (`Model.Headers`) < `Request.Headers`, so the per-request map wins everywhere, including over an adapter-computed value such as `anthropic-beta`. `Request.ExtraBody` stacks builder defaults < model `Caps.ExtraBody` < the request map. Both are caller-owned, merged per call and never mutated, and neither is prompt content: the token estimator does not count them, so a counted field belongs in `System`, `Messages` or `Tools`.

A third is `Request.Retry`: a `*RetryPolicy` overriding the transport retry policy for this call alone. The kernel pins it to one attempt on every request it sends (see [Timeouts and retries](#timeouts-and-retries)). Set `Request.Retry` only when driving `Stream` yourself.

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

`Report.Has(kind)` answers one question, and the `Changes` slice drives diagnostics. The `ChangeKind` constants name every edit the pass can make: a leading system lift, the fold of later system messages into the leading prompt, an image downgrade, orphan repair, placeholders, and the synthetic user turns injected for template servers. Three of those are gated on a capability rather than a dialect: `SupportsMidConvoSystemMessages` keeps later system messages in place where the default folds them, `RequiresUserOpener` leads an assistant-first history with one synthetic user turn, and `RequiresUserTail` closes a history ending on tool results with one. Template-rendering servers need the last two (qwen-class chat templates and llama.cpp raise on such histories), and all three are declared per compat model.

The fixed text the pass may add: `Continue.` as the user opener or tail, `I have processed the tool results.` as the assistant bridge, `No result provided` as the synthetic error result, `(no tool output)` or `(see attached image)` padding an empty result, `Attached image(s) from tool result:` leading images split out of a result, and `(image omitted: model does not support images)` for an image the model cannot read.

The report is deterministic, and idempotence becomes assertable:

```go
once, _ := llm.PrepareWithReport(req)
twice, report := llm.PrepareWithReport(once)
require.True(t, report.Empty()) // a settled pass changes nothing
```

It has no JSON tags and `Reason` is log text, so treat the report as a debug artifact rather than a persistence contract. It covers only `Prepare`'s passes: adapter body changes happen later and are not edits to messages.

## Streaming

A `Stream` is a synchronous pull: `Next` blocks until the next `Event` and returns false at end of stream, `Err` reports the failure that ended it, and `Close` is safe from another goroutine and unblocks a blocked `Next`. Drive one yourself when you want the events as they land, and fold them into a message at the end with an `Accumulator`:

```go
st, err := client.Stream(ctx, req)
if err != nil {
	return err // never opened, nothing was billed
}
defer st.Close()
stop := llm.CloseOnDone(ctx, st) // closes the read when ctx ends
defer stop()

var acc llm.Accumulator
for ev, ok := st.Next(); ok; ev, ok = st.Next() {
	acc.Add(ev)
	switch ev.Type {
	case llm.EventTextDelta:
		fmt.Print(ev.Text)
	case llm.EventToolCallStart:
		fmt.Println("calling", ev.ToolName)
	}
}
if err := st.Err(); err != nil {
	return err
}
if err := acc.Err(); err != nil { // then the contract: stop reason error with no error frame
	return err
}
msg := acc.MessageFor(client.Model())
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

An `Accumulator` folds the events back into the assistant `Message`, with `Usage`, `StopReason`, `StopRaw`, `Meta` and `CallErrors` alongside. `MessageFor(model)` returns that message with its origin stamped, ready to append. Content assembles in stream order, so parallel tool calls stay in the order the model emitted them even when their end events arrive out of order. A block whose end event never arrived still yields what was received, which is what you want from an aborted stream.

A stream that ends without its terminal frame is truncated, not clean: `st.Err()` reports `ErrStreamTruncated`. Never commit the partial answer. It is classified retryable by `llm.Recoverable`, so a harness that retries recoverable failures re-requests the whole call. A deliberate `Close` or a cancelled context stays clean (`Err` returns nil), so read `ctx.Err()` to tell a cancel from a real end, and interruption and truncation never blur together. A provider that ends with stop reason error but no error frame broke its contract: `Complete` returns `llm.ErrStopError` (with whatever usage was billed) and `Accumulator.Err` returns the sentinel after such a stream. `Recoverable` reports false for it, so never add it to a retry set. If you drain manually instead of through `Complete`, check `st.Err()` before `acc.Err()`.

## Token estimation

[`llm/tokens`](tokens/) counts what a request would cost. `EstimateFor` and `EstimateRequest` run `llm.Prepare` before counting, so the number covers the request shape the provider will receive. `EstimatePrepared` is the pass-free twin for callers already holding a prepared request, `EstimateMessages` and `EstimateFixed` count what they are given raw, and the remaining `Estimate*` helpers size text, blocks and tool pairs directly. `EstimateFixed` sizes the message-independent part, system blocks and tool schemas, so a caller holding messages separately adds it back itself.

The ratio is a heuristic, not a tokenizer. `Calibrator` closes the gap: feed each `(predicted, reported)` prompt pair and it maintains a per-model EWMA multiplier applied at read time. `Snapshot`/`Restore` move the factors across runs, so a harness that persists them keeps its own format. A pair must share a basis, whole request on both sides or messages only on both sides, because a factor learned on one basis never applies to the other.

```go
predicted := tokens.EstimateRequest(req) // before the call
cal.Feed(m.Key(), predicted, out.Usage.Prompt()) // after it
next := int(float64(tokens.EstimateRequest(nextReq)) * cal.Factor(m.Key()))
if next > m.ContextWindow-m.Reserve() {
	// fold history before sending
}
```

Where a provider offers an exact count, its `Provider` implements `llm.Counter`. Prefer it over any estimate when sizing a request. `CountTokens` counts a request before it is sent, so billed tokens come from `Usage`. `registry.Client.CountTokens` runs it over the bound model and reports `ErrNoTokenizer` when the endpoint has none. What to do when the number grows is the harness's decision, the module reports sizes and never acts on them.

## Invariants

What every path above relies on:

1. Retry happens only before the first body byte, so no code path re-emits deltas mid-stream.
2. A `Stream` is a synchronous pull, not a goroutine and a channel, so abandoning one leaks nothing. `Close` unblocks a blocked `Next`, abandons whatever is buffered, and is never an error.
3. `Prepare` never writes through its input: retention and repair edit the request, never the transcript you stored.
4. A malformed tool call fails that one call with `ErrMalformedToolArgs`, never the turn. `Completion.CallErrors` reports it.
5. A declared model is always visible, whatever discovery reports. Discovery never blocks startup and never fails the run: a failed provider keeps its cache, and starting offline with no cache still resolves declared models.
6. Credentials are redacted before any log, error or returned body.
7. A `Provider` and a `registry.Client` are safe for concurrent `Stream` calls. A `Stream` itself is not: `Next` and `Err` belong to the draining goroutine, and `Close` is the only method safe from another.

## Testing with ajent/llm

No network and no sleeps. `ScriptedProvider` replays canned turns in order and records every `Request` it was given, `SliceStream` is a `Stream` over a fixed event slice, and the `Accumulator` runs over a hand-built event slice the same way it runs over a live one. It is an `llm.Provider`, so it drops into `Complete`, `Stream` or `loop.Run` wherever a real one goes:

```go
p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: []llm.Event{
	{Type: llm.EventTextStart, Index: 0},
	{Type: llm.EventTextDelta, Index: 0, Text: "go1.26.5"},
	{Type: llm.EventTextEnd, Index: 0},
	{Type: llm.EventDone, StopReason: llm.StopEndTurn},
}}}}
out, err := llm.Complete(ctx, p, req)
```

`ScriptedProvider.Stream` reports `ErrScriptExhausted` once out of turns, so a test that expected a reply cannot silently pass without one. `Requests()` returns what the provider was asked, so a test asserts on the exact `Request` the harness built.
