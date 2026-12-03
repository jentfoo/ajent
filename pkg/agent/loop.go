package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jentfoo/ajent/pkg/strutil"
	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/jentfoo/ajent/sdk/httputil"
	"github.com/jentfoo/ajent/sdk/llm"
	sdktokens "github.com/jentfoo/ajent/sdk/tokens"
)

// contextThrottle is the minimum Used movement that triggers a Context emit, and
// contextInterval the longest we go without one while a stream moves at all.
const (
	contextThrottle = 32
	contextInterval = 80 * time.Millisecond
)

// runTurns hands inputs to the drain: absent another driver it runs turns until
// both queues are empty or ctx ends, while a batch handed in behind an active
// driver only seeds there and returns at once (see PromptBatch).
func (a *Agent) runTurns(ctx context.Context, first []Input) error {
	a.mu.Lock()
	if a.draining || a.running { // never claim while a turn may own state
		if a.running {
			a.follow = append(a.follow, first...) // the in-flight turn delivers it next
		} else {
			a.steer = slices.Concat(first, a.steer) // between turns: the batch's head leads
		}
		a.mu.Unlock()
		return nil // the active driver owns delivery; waiting would deadlock its callbacks
	}
	a.draining = true
	a.steer = slices.Concat(first, a.steer) // the initial message leads turn one
	a.mu.Unlock()

	// Only a panicking drain reaches this with the claim still held: later callers
	// only seed while draining is set, so nothing else can own it during unwind.
	defer func() {
		if r := recover(); r != nil {
			a.mu.Lock()
			a.draining = false
			a.mu.Unlock()
			panic(r)
		}
	}()

	for {
		err := a.drive(ctx)

		// hand the claim back atomically with the empty check, so work seeded in
		// this window either lands behind the still-claimed drain or starts its own
		a.mu.Lock()
		more := err == nil && (len(a.steer) > 0 || len(a.follow) > 0)
		a.draining = more
		a.mu.Unlock()
		if !more {
			return err
		}
	}
}

// drive drains the steer and follow-up queues, running one turn per
// message-carrying input until nothing is left. Only runTurns may call it: its
// claim makes popping exclusive, so popped inputs are never raced or dropped.
func (a *Agent) drive(ctx context.Context) error {
	for {
		// pop the next turn's inputs: framing-only entries (Before, callbacks)
		// fold into the turn the first message-carrying input starts, never
		// getting one of their own
		var leads []Input
		var head Input
		var have bool
		for {
			var next Input
			var ok bool
			a.mu.Lock()
			switch {
			case len(a.steer) > 0:
				next = a.steer[0]
				a.steer = a.steer[1:]
				ok = true
			case len(a.follow) > 0:
				next = a.follow[0]
				a.follow = a.follow[1:]
				ok = true
			}
			// a turn starts on text, extra blocks or an after-context request;
			// framing-only inputs (Before, delivery callbacks) fold into the next
			// turn. Claim at the pop: until runTurn registers its cancel the input
			// lives only in locals, so an interrupt in that window pends against
			// this claim instead of missing the turn entirely
			if ok && (next.Text != "" || len(next.Blocks) > 0 || next.After != nil) {
				head, have = next, true
				a.claimed = true
			}
			a.mu.Unlock()

			if have || !ok {
				break // a turn is claimed, or both queues drained
			}
			leads = append(leads, next)
		}

		if !have {
			if len(leads) > 0 {
				// framing with no message behind it still lands, so delivery and
				// settled callbacks fire; no turn starts for context alone
				a.appendSteer(ctx, a.normalizeInputs(leads))
				continue
			}
			return nil // both queues drained and no turn in flight
		}
		err := a.runTurn(ctx, head, leads)
		// a real turn boundary: the compact hook decides whether an automatic fold
		// fires. Step boundaries fire it too, mid-turn. The per-turn state reset runs
		// unconditionally so an errored turn cannot leave stalled/warned armed for the
		// next one, but only the summariser call stays gated on a clean end.
		if a.opts.TurnBoundary != nil {
			a.opts.TurnBoundary()
		}
		if err == nil && a.opts.Compact != nil {
			_, _ = a.opts.Compact(ctx, CompactThreshold)
		}
		if err != nil {
			return err // observers are not told about errored turns
		}
		a.mu.Lock()
		drained := len(a.steer) == 0 && len(a.follow) == 0
		a.mu.Unlock()
		if drained {
			// fully settled: notify observers, then re-read in case one queued work.
			// An observer that always queues loops forever, like a self-queueing follow-up.
			a.mu.Lock()
			a.settling++ // Steer/FollowUp accept here though no turn is running
			a.mu.Unlock()

			for _, obs := range a.opts.OnSettled {
				if obs != nil {
					obs(ctx)
				}
			}

			a.mu.Lock()
			a.settling--
			drained = len(a.steer) == 0 && len(a.follow) == 0
			a.mu.Unlock()
			if drained {
				return nil
			}
		}
	}
}

// runTurn drives one user turn: stream, dispatch tools, repeat until the model
// stops, the context ends, or the step limit is hit. head is the turn's
// prompt, leads are framing-only inputs that land ahead of it.
func (a *Agent) runTurn(ctx context.Context, head Input, leads []Input) error {
	a.mu.Lock()
	a.running = true
	turnCtx, cancel := context.WithCancel(ctx)
	a.cancel = cancel
	a.claimed = false // the registered cancel takes over from the pop claim
	if a.interruptPending {
		// an interrupt landed between the head's pop and this claim: the turn
		// aborts before anything appends or streams
		a.interruptPending = false
		cancel()
	}
	// fold pre-start steer in atomically with claiming the turn, so input Steer'd
	// after Running() lands at a step boundary (drainSteer), not with the prompt.
	promptInputs := append(append(slices.Clone(leads), head), a.steer...)
	a.steer = nil
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.running = false
		a.cancel = nil
		a.mu.Unlock()
		cancel()
	}()

	sink := a.sink
	// mirror the enabled set into state so the transcript records what this turn
	// could call and resume can restore it.
	if ts := a.opts.Tools; ts != nil {
		a.state.Tools = ts.Names()
	} else {
		a.state.Tools = nil
	}
	maxSteps := a.opts.MaxSteps

	var overflowRetried bool // at most one compaction retry per turn
	result := TurnResult{Stop: llm.StopUnknown}

	// normalize before TurnStart so the sink sees the input as it will land
	promptInputs = a.normalizeInputs(promptInputs)

	// the head is the prompt, leads only frame it
	sink.TurnStart(TurnInfo{Model: a.state.Model, Input: promptInputs[len(leads)]})

	// the increment lives at the body's end so a recovery retry reruns the same step
	for step := 1; ; {
		// AwaitInput may hold this boundary while the user finishes a message, so input
		// arriving during the wait lands at this same step.
		if a.opts.AwaitInput != nil {
			a.opts.AwaitInput(turnCtx)
		}
		if turnCtx.Err() != nil {
			// interrupt released the hold: nothing appends, so dropped inputs resolve
			// their own pending rows instead of waiting on a boundary that never comes
			for _, in := range promptInputs {
				if in.Dropped != nil {
					in.Dropped()
				}
			}
			sink.Notice(InterruptedText, LevelInfo)
			result.Stop = llm.StopAborted
			break
		}
		// the turn's own prompt lands once, before any stream
		if len(promptInputs) > 0 {
			a.appendSteer(turnCtx, promptInputs)
			promptInputs = nil
		}
		// steering submitted while running drains here at this step boundary
		a.drainSteer(turnCtx)

		// the turn's own context, so an interrupt stops the summariser call
		if a.opts.Compact != nil {
			_, _ = a.opts.Compact(turnCtx, CompactStep)
		}
		if turnCtx.Err() != nil {
			// interrupt during the summariser hold: abort before the stream instead
			// of appending a reply to a boundary that never ran
			sink.Notice(InterruptedText, LevelInfo)
			result.Stop = llm.StopAborted
			break
		}

		msg, usage, stop, err := a.stream(turnCtx, sink)
		result.Usage.Add(usage)

		if err != nil {
			// an oversized request: compact aggressively and retry the same step once,
			// without consuming it. Nothing was appended for the failed call, so state
			// stays in agreement. The turn's own context drives the retry so an interrupt
			// stops its model call.
			if turnCtx.Err() == nil && llm.IsOverflow(err) && !overflowRetried && a.opts.Compact != nil {
				did, cerr := a.opts.Compact(turnCtx, CompactOverflow)
				if did && cerr == nil {
					overflowRetried = true
					continue // retry with the reduced context
				}
			}
			if turnCtx.Err() != nil {
				// interrupted mid-call or during the overflow retry: a clean abort, not a failure
				sink.Notice(InterruptedText, LevelInfo)
				result.Stop = llm.StopAborted
				break
			}
			sink.Notice("turn failed: "+err.Error(), LevelError)
			result.Err = err
			break
		}
		// a provider that sent duplicate or absent ids, or reused one an earlier
		// turn already spent, gets them repaired before the message lands, so the
		// transcript, dispatch, the abort fill and every later request pair by id
		if fixed, changed := llm.RepairToolCallIDs(msg, a.state.Messages); changed {
			msg = fixed
			sink.Notice("repaired duplicate, missing or reused tool-call ids from the stream", LevelWarn)
		}
		// usage rides with the assistant message it came from so a session records
		// per-message token accounting (user echoes and tool results carry none).
		recount := needsRecount(a.state.Model.Caps, usage)
		a.append(MessageInfo{Message: msg, Stop: stop, Usage: usage})
		if recount {
			// a provider that reported no usage snaps to the local tokenizer's exact
			// count of what the next request (including this message) will send. A
			// failure falls back to the estimate append already recorded.
			_, _ = a.recount(turnCtx)
			// record the turn even though there is no provider report, so /usage's
			// count and estimated-footnote reflect what actually ran.
			a.state.Tokens.EstimatedTurn(a.state.Model.Key())
		}
		a.syncContext(true)
		result.Steps = step

		if turnCtx.Err() != nil {
			// interrupted mid-stream: the partial assistant message stands,
			// and any partially-built tool_use is answered with a synthetic result
			a.appendToolResults(msg, nil, InterruptedText)
			sink.Notice(InterruptedText, LevelInfo)
			result.Stop = llm.StopAborted
			break
		}

		calls := toolCalls(msg)
		if len(calls) == 0 {
			result.Stop = stop
			break
		}

		if maxSteps > 0 && step >= maxSteps {
			sink.Notice("turn hit the "+strconv.Itoa(maxSteps)+" step limit", LevelWarn)
			result.Stop = llm.StopMaxTokens // loop ran out, treat as a hard stop
			// answer this message's tool_use so the next request stays well formed,
			// the cap is not an interrupt, so it gets its own marker text
			a.appendToolResults(msg, nil, StepLimitText)
			break
		}

		results, endTurn := a.dispatch(turnCtx, sink, calls)
		a.appendToolResults(msg, results, InterruptedText)

		if turnCtx.Err() != nil {
			// interrupted during tool execution, the fill marked the gaps
			sink.Notice(InterruptedText, LevelInfo)
			result.Stop = llm.StopAborted
			break
		}
		if endTurn {
			// a control tool handed the turn over, nothing more streams after its result
			result.Stop = llm.StopEndTurn
			break
		}
		step++
	}

	sink.TurnEnd(result)
	return result.Err
}

// drainSteer moves any new steering into the context as user messages, called
// at each step boundary so mid-turn input lands before the next stream.
func (a *Agent) drainSteer(ctx context.Context) {
	a.mu.Lock()
	in := a.steer
	a.steer = nil
	a.mu.Unlock()

	// host-queued prompts land after push-steers: they are the user's next
	// direction, read after this step's injected context
	if a.opts.OnBoundary != nil {
		in = append(in, a.opts.OnBoundary()...)
	}
	if len(in) > 0 {
		a.appendSteer(ctx, a.normalizeInputs(in))
	}
}

// normalizeInputs returns every input with Options.NormalizeInput applied, so
// steering and follow-ups share the handling a fresh prompt gets. Inputs
// already expanded by the host (Input.Prepared) and unset hooks pass through
// unchanged.
func (a *Agent) normalizeInputs(inputs []Input) []Input {
	if a.opts.NormalizeInput == nil {
		return inputs
	}
	out := make([]Input, len(inputs))
	for i, in := range inputs {
		if in.Prepared {
			out[i] = in
			continue
		}
		out[i] = a.opts.NormalizeInput(in)
	}
	return out
}

// appendSteer adds queued steering inputs as user messages at a step boundary.
// Input.Before lands ahead of the user's text and Input.After behind it, so a
// rewind onto that text drops the context it asked for along with it. It is the
// only append path for turn input, and its callers (runTurn and drainSteer) run the
// Options.NormalizeInput seam before handing inputs over.
func (a *Agent) appendSteer(ctx context.Context, inputs []Input) {
	for _, in := range inputs {
		for _, mi := range in.Before {
			mi.Injected = true
			a.append(mi)
		}
		var blocks llm.BlockList
		if in.Text != "" {
			blocks = append(blocks, llm.TextBlock{Text: in.Text})
		}
		// extra content rides after the text when both are present (Input contract)
		blocks = append(blocks, in.Blocks...)
		if len(blocks) == 0 && len(in.Before) == 0 && in.After == nil {
			continue // a fully-empty input carries nothing to deliver
		}
		if len(blocks) > 0 {
			// injected text is marked for replay redraw and echoes live only when
			// the producer named one. Tool-result-only content rides the tool path
			// on both ends and stays unmarked
			visible := in.Injected && !llm.OnlyToolResults(blocks)
			a.append(MessageInfo{
				Message:  llm.Message{Role: llm.RoleUser, Content: blocks},
				Injected: in.Injected, Replayed: visible, Origin: in.Origin,
				QueueIDs: in.QueueIDs,
			})
			if visible && in.Echo != "" {
				// echo rides InjectContext so a note's live shape matches replay
				a.sink.InjectContext(in.Echo)
			}
		}
		// delivery is confirmed only when the message actually lands, and fires
		// ahead of After because a queued batch echoes here: its reads must render
		// under that echo, as replay draws them.
		if in.Delivered != nil {
			in.Delivered()
		}
		if in.After != nil {
			for _, m := range in.After(ctx) {
				a.append(MessageInfo{Message: m, Injected: true})
			}
		}
		// everything this input carries is now accounted, which is when a host may
		// release the reserve it held from submit. Releasing it on Delivered instead
		// would drop the reads for the repaint between the two.
		if in.Settled != nil {
			in.Settled()
		}
	}
}

// defaultTurnRetries bounds a step's re-requests of a failed model call.
const defaultTurnRetries = 4

// stream runs one model call, re-requesting a failed call up to Options.TurnRetries times.
func (a *Agent) stream(ctx context.Context, sink Sink) (llm.Message, llm.Usage, llm.StopReason, error) {
	provider, err := a.opts.Provider(a.state.Model)
	if err != nil {
		return llm.Message{}, llm.Usage{}, 0, err
	}
	req := llm.Prepare(a.buildRequest()) // prepare once, providers re-run it as a no-op
	// the request is already normalized, so estimate the prepared messages directly.
	// fixed also seeds the ledger base below; EstimateFixed tokenizes the whole
	// system block plus every tool schema, so it runs once per call.
	fixed := sdktokens.EstimateFixed(req)
	predicted := fixed + sdktokens.EstimateMessages(req.Messages)
	// the system prompt and tool schemas are built into every request, so they
	// must occupy context from the very first turn, not just after an exact report.
	a.state.Tokens.SetBase(fixed) // replaced, so it self-corrects any seeded floor
	keepThink := llm.ResolveRetain(a.state.Reasoning.Retain, a.state.Model.Caps) != llm.RetainNone
	// report the ledger only for the outcome the caller sees, a retried attempt's
	// partial usage never lands, its streamed output already moved the bar
	report := func(usage llm.Usage) {
		if !needsRecount(a.state.Model.Caps, usage) {
			a.state.Tokens.Response(a.state.Model.Key(), usage, predicted, keepThink)
		}
	}
	retries := a.opts.TurnRetries
	if retries <= 0 {
		retries = defaultTurnRetries
	}

	for retry := 0; ; retry++ {
		msg, usage, stop, open, serr := a.streamOnce(ctx, sink, provider, req, keepThink)
		var retrying bool
		var delay time.Duration
		if serr != nil && ctx.Err() == nil && retry < retries {
			if ok, after := llm.Recoverable(serr); ok {
				delay, retrying = httputil.BackoffDelay(
					llm.DefaultPromptPolicy(retries+1), retry+1, after, rand.Float64())
			}
		}
		if !retrying {
			report(usage)
			return msg, usage, stop, serr
		}
		if open.thinking {
			sink.EndThinking()
		}
		if open.text {
			sink.EndText()
		}
		sink.Notice(fmt.Sprintf("stream failed, retrying in %s: %s",
			delay.Round(100*time.Millisecond), serr), LevelWarn)
		if waitErr := a.retrySleep(ctx, delay); waitErr != nil {
			report(usage)
			return msg, usage, stop, serr
		}
	}
}

// openBlocks records the content blocks a failed stream left unterminated.
type openBlocks struct{ thinking, text bool }

// streamOnce runs one model call attempt, forwarding every delta to the sink.
// The returned message holds what streamed before failure or interruption, and
// openBlocks names block types left unterminated for a retry to close.
func (a *Agent) streamOnce(ctx context.Context, sink Sink, provider llm.Provider, req llm.Request, keepThink bool) (llm.Message, llm.Usage, llm.StopReason, openBlocks, error) {
	var open openBlocks
	st, err := provider.Stream(ctx, req)
	if err != nil {
		return llm.Message{}, llm.Usage{}, 0, open, err
	}
	defer func() { _ = st.Close() }()

	// watch for cancellation and close the stream so a blocked Next unblocks.
	// Close abandons buffered events rather than draining them, which is what
	// stops in-flight tokens after an interrupt instead of flushing them out.
	stopWatch := llm.CloseOnDone(ctx, st)
	defer stopWatch()

	var acc llm.Accumulator
	var prog toolProgress
	for ev, ok := st.Next(); ok; ev, ok = st.Next() {
		switch ev.Type {
		case llm.EventThinkingStart:
			// hidden reasoning never reaches the sink, so it is not an open block
			open.thinking = !a.state.Reasoning.Hide
		case llm.EventThinkingEnd:
			open.thinking = false
		case llm.EventTextStart:
			open.text = true
		case llm.EventTextEnd:
			open.text = false
		}
		a.forward(sink, keepThink, &prog, ev)
		acc.Add(ev)
		if ctx.Err() != nil {
			break // nothing renders after an interrupt
		}
	}
	for _, p := range prog.clear() { // an aborted stream must not strand a row
		sink.ToolProgress(p)
	}

	msg := acc.Message()
	stop := acc.StopReason()
	usage := acc.Usage()
	if ctx.Err() != nil {
		// interrupted mid-stream: the partial message records its real reason
		stop = llm.StopAborted
	}
	if serr := st.Err(); serr != nil {
		return msg, usage, stop, open, serr
	}
	return msg, usage, stop, open, acc.Err()
}

// buildRequest assembles the llm.Request the next provider call will receive,
// shared by the estimator, the recount hook and streaming.
func (a *Agent) buildRequest() llm.Request {
	messages := assemble(a.state, a.opts.Transforms)
	var tools []llm.ToolSchema
	if ts := a.opts.Tools; ts != nil {
		tools = ts.Schemas() // cached by the registry, so cheap per step
	}
	reasoning := a.state.Reasoning
	reasoning.Level = llm.ClampLevel(a.state.Model, reasoning.Level)
	used := a.state.Tokens.Context().Used // 0 when the ledger is empty
	return llm.Request{
		Model:     a.state.Model,
		System:    buildSystem(a.opts.Env, a.opts.ProjectInstructions, a.opts.SystemSnippets, a.opts.SystemPrompt),
		Messages:  messages,
		Tools:     tools,
		Reasoning: reasoning,
		MaxTokens: llm.MaxOutputFor(a.state.Model, used),
		SessionID: a.opts.SessionID,
		// anthropic breakpoints: system (1) + tools (1) + KeepLast messages fill
		// the API's four-marker budget exactly
		Cache: llm.CachePolicy{Enabled: true, KeepLast: 2},
	}
}

// forward maps one stream event onto its sink emissions and spend-ledger updates.
func (a *Agent) forward(sink Sink, keepThink bool, prog *toolProgress, ev llm.Event) {
	t := a.state.Tokens
	switch ev.Type {
	case llm.EventToolCallStart:
		sink.ToolProgress(prog.start(ev.ToolCallID, ev.Index, ev.ToolName))
	case llm.EventToolCallDelta:
		// arguments stream as partial JSON, report the size so a long write shows
		// movement rather than nothing until the call is complete
		if p, ok := prog.delta(ev.ToolCallID, ev.Index, ev.Text); ok {
			sink.ToolProgress(p)
		}
		t.Stream(sdktokens.EstimateText(ev.Text, sdktokens.KindProse))
		a.syncContext(false)
	case llm.EventToolCallEnd:
		if p, ok := prog.end(ev.ToolCallID, ev.Index); ok {
			sink.ToolProgress(p)
		}
		a.syncContext(true)
	case llm.EventThinkingDelta:
		if !a.state.Reasoning.Hide {
			sink.Thinking(ev.Text)
		}
		if keepThink {
			t.Stream(sdktokens.EstimateText(ev.Text, sdktokens.KindProse))
		}
		a.syncContext(false) // the live bucket grew, repaint when it moves enough
	case llm.EventTextDelta:
		sink.Text(ev.Text)
		t.Stream(sdktokens.EstimateText(ev.Text, sdktokens.KindProse))
		a.syncContext(false)
	case llm.EventThinkingEnd:
		if !a.state.Reasoning.Hide {
			sink.EndThinking()
		}
		a.syncContext(true) // block end repaints unconditionally
	case llm.EventTextEnd:
		sink.EndText()
		a.syncContext(true)
	case llm.EventUsage:
		sink.Usage(ev.Usage)
		t.Partial(ev.Usage)
	}
}

// dispatch runs tool calls in parallel where every call is Parallel and the
// model supports it, otherwise serially, appending results in call order.
func (a *Agent) dispatch(ctx context.Context, sink Sink, calls []llm.ToolCallBlock) ([]llm.ToolResultBlock, bool) {
	ordered := make([]ToolCall, len(calls))
	for i, c := range calls {
		ordered[i] = ToolCall{ID: c.ID, Name: c.Name, Input: c.Input}
	}
	if fn := a.opts.OnToolBatch; fn != nil {
		// the last point the batch is still in message order, the parallel path below
		// scrambles the order the calls reach any shared state in. ctx cancels on abort,
		// so anything launched here (permission prefetch) stops with the turn.
		fn(ctx, ordered)
	}
	// no tool set: the parallel gate would dereference it, answer via runTool
	if a.opts.Tools == nil {
		out := make([]llm.ToolResultBlock, len(ordered))
		for i, c := range ordered {
			out[i], _ = a.runTool(ctx, sink, c, nil)
		}
		return out, false
	}
	parallel := a.state.Model.Caps.ParallelTools && allParallel(a.opts.Tools, calls)
	if s, ok := a.opts.Tools.(Serializer); ok && parallel {
		// block-all asks even read-only tools, their dialogs must open in submission
		// order, so a batch that would prompt runs serially instead of racing them.
		parallel = !s.MustSerialize(ordered)
	}
	out := make([]llm.ToolResultBlock, len(calls))
	ends := make([]bool, len(calls)) // written by index, like out

	if parallel {
		dones := a.paintHeaders(sink, ordered) // commit headers in message order first
		sem := make(chan struct{}, runtime.NumCPU())
		var wg sync.WaitGroup
		for i := range calls {
			if ctx.Err() != nil {
				// abort fills the skipped results; their committed headers must close
				// with the same marker or the rows hang open past the turn
				for _, d := range dones[i:] {
					if d != nil {
						d(interruptedToolResult())
					}
				}
				break // a cancelled batch leaves the rest unanswered, abort fills them
			}
			wg.Add(1)
			go func(i int, c ToolCall, done func(ToolResult)) {
				defer wg.Done()
				defer func() { // a panicked runTool still releases its slot
					<-sem
				}()
				sem <- struct{}{}
				out[i], ends[i] = a.runTool(ctx, sink, c, done)
			}(i, ordered[i], dones[i])
		}
		wg.Wait()
		return out, slices.Contains(ends, true)
	}

	for i, c := range ordered {
		if ctx.Err() != nil {
			break // a cancelled batch leaves the rest unanswered, abort fills them
		}
		out[i], ends[i] = a.runTool(ctx, sink, c, nil)
	}
	return out, slices.Contains(ends, true)
}

// paintHeaders commits, on the loop goroutine and in message order, every
// tool-call header the parallel batch will show: the launches race for the
// sink otherwise and scrollback reads launch order instead of submission
// order. A call that runTool answers without a header (malformed args,
// unknown tool) leaves a nil entry, so nothing paints for it here either.
func (a *Agent) paintHeaders(sink Sink, calls []ToolCall) []func(ToolResult) {
	dones := make([]func(ToolResult), len(calls))
	for i, c := range calls {
		if !json.Valid(c.Input) {
			continue // malformed args are answered without a header
		}
		tool, ok := a.opts.Tools.Get(c.Name)
		if !ok {
			continue // an unknown tool's error result stands alone
		}
		dones[i] = sink.ToolStart(c, tool.Label(c), false)
	}
	return dones
}

// interruptedToolResult closes a header committed but never launched: the turn
// aborted between paint and dispatch, so its row carries the marker abort fills
// into the transcript result.
func interruptedToolResult() ToolResult {
	return ToolResult{Content: llm.BlockList{llm.TextBlock{Text: InterruptedText}}, Display: InterruptedText}
}

// maxArgsEvidence caps the raw malformed arguments quoted in an error result.
const maxArgsEvidence = 120

// runTool executes one tool and streams its output to the sink. A malformed or
// erroring tool is still a result, not a turn failure. done is an already
// committed header hook from paintHeaders; nil paints at execution time, which
// keeps a serial batch's headers in call order.
func (a *Agent) runTool(ctx context.Context, sink Sink, call ToolCall,
	done func(ToolResult)) (llm.ToolResultBlock, bool) {
	if a.opts.Tools == nil {
		return llm.ToolResultBlock{CallID: call.ID, IsError: true,
			Content: llm.BlockList{llm.TextBlock{Text: "no tools configured"}}}, false
	}
	if !json.Valid(call.Input) {
		// answered here so the failure never depends on the tool's own arg tolerance.
		// quoting the clipped bytes keeps the only record of what the model sent,
		// since the stored call rides as {}
		text := "malformed tool arguments: not valid JSON"
		if args := strings.TrimSpace(string(call.Input)); args != "" {
			text += ": " + strutil.Clip(args, maxArgsEvidence)
		}
		return llm.ToolResultBlock{CallID: call.ID, ToolName: call.Name, IsError: true,
			Content: llm.BlockList{llm.TextBlock{Text: text}}}, false
	}
	tool, ok := a.opts.Tools.Get(call.Name)
	if !ok {
		return llm.ToolResultBlock{CallID: call.ID, IsError: true,
			Content: llm.BlockList{llm.TextBlock{Text: "unknown tool"}}}, false
	}

	out := NewOutput(sink, call.ID)
	if done == nil {
		done = sink.ToolStart(call, tool.Label(call), false)
	}
	res, err, fault := RecoverTool(ctx, done, sink, call, func() (ToolResult, error) {
		return tool.Execute(ctx, call, out)
	})
	if res.Content == nil {
		res.Content = llm.BlockList{}
	}
	if fault {
		return llm.ToolResultBlock{
			CallID: call.ID, ToolName: call.Name, Content: res.Content, IsError: true,
		}, false
	}
	if err != nil && !res.IsError {
		res.IsError = true
	}
	// an erroring tool with empty content still hands the model something to see
	if res.IsError && err != nil {
		fill := err.Error()
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			// a tool that only propagates the abort reads as the interrupt, not transport noise
			fill = InterruptedText
		}
		switch {
		case len(res.Content) == 0:
			res.Content = llm.BlockList{llm.TextBlock{Text: fill}}
		case len(res.Content) == 1:
			if tb, ok := res.Content[0].(llm.TextBlock); ok && tb.Text == "" {
				tb.Text = fill
				res.Content[0] = tb
			}
		}
	}
	done(res)
	return llm.ToolResultBlock{
		CallID: call.ID, ToolName: call.Name, Content: res.Content, IsError: res.IsError,
		Display: res.Display, Details: res.Details, AddedToolNames: res.AddedToolNames,
	}, res.EndTurn && !res.IsError
}

// appendToolResults appends one user message holding every tool result in the
// order of its calls. Unanswered calls get a synthetic error carrying text.
func (a *Agent) appendToolResults(msg llm.Message, results []llm.ToolResultBlock, text string) {
	results = abortResults(msg, results, text)
	if len(results) == 0 {
		return
	}
	content := make(llm.BlockList, len(results))
	for i, r := range results {
		content[i] = r
	}
	a.append(MessageInfo{Message: llm.Message{Role: llm.RoleUser, Content: content}})
}

// append records one message in state and notifies the OnMessage hook so a
// session can persist it as the loop appends it.
func (a *Agent) append(info MessageInfo) {
	// an assistant response is stamped with its producing model so cross-model history
	// can be degraded correctly on the next request, user and tool messages stay bare.
	if info.Message.Role == llm.RoleAssistant && info.Stop != llm.StopUnknown {
		n := info.Message
		n.Origin = &llm.Origin{
			Provider: a.state.Model.Provider,
			Dialect:  a.state.Model.Caps.Dialect,
			Model:    a.state.Model.ID,
		}
		n.Stop = info.Stop
		info.Message = n
	}
	// invalid args cannot marshal, so storing them would silently drop the
	// message and orphan its tool results. Dispatch already saw the raw bytes
	info.Message = llm.RepairToolInputs(info.Message)
	a.state.Messages = append(a.state.Messages, info.Message)
	for _, h := range a.opts.OnMessage {
		h(info)
	}
	// messages without a provider report occupy context only as an estimate. An
	// assistant response that reported usage is already counted in outputExact.
	if info.Usage == (llm.Usage{}) {
		a.state.Tokens.Add(sdktokens.EstimateMessages([]llm.Message{info.Message}))
	}
}

// syncContext emits the ledger's context to the sink, throttled so a streaming
// response does not repaint on every delta. force bypasses the throttle for block
// ends and turn boundaries.
func (a *Agent) syncContext(force bool) {
	t := a.state.Tokens
	cs := t.Context()
	moved := cs.Used - a.ctxLast
	if moved < 0 {
		moved = -moved
	}
	now := time.Now()
	// emit when forced, when Used moved past the threshold, or when enough wall
	// clock elapsed since the last emit so even slow streams advance regularly.
	if !force && moved < contextThrottle && now.Sub(a.ctxLastAt) < contextInterval {
		return
	}
	a.ctxLast = cs.Used
	a.ctxLastAt = now
	a.sink.Context(cs)
}

// needsRecount reports whether a provider reported no usage and has an exact local tokenizer,
// which is when the loop recounts after appending instead of trusting an estimate.
func needsRecount(caps llm.Capabilities, u llm.Usage) bool {
	return tokens.Zero(u) && caps.Tokenizer == llm.TokenizerRemoteTokenize
}

// allParallel reports whether every requested tool allows parallel execution.
func allParallel(ts ToolSet, calls []llm.ToolCallBlock) bool {
	return len(calls) > 0 && !slices.ContainsFunc(calls, func(c llm.ToolCallBlock) bool {
		t, ok := ts.Get(c.Name)
		return !ok || t.Mode() != ModeParallel
	})
}

// toolCalls returns the tool-call blocks in an assistant message.
func toolCalls(msg llm.Message) []llm.ToolCallBlock {
	// calls share the content list with text and thinking, so len is the worst case
	out := make([]llm.ToolCallBlock, 0, len(msg.Content))
	for _, b := range msg.Content {
		if tc, ok := b.(llm.ToolCallBlock); ok {
			out = append(out, tc)
		}
	}
	return out
}

// NewOutput returns an Output that forwards tool output to sink under callID,
// so a host-run tool (a staged ! command or an injected @ read) streams through
// the same path an agent-run tool uses.
func NewOutput(sink Sink, callID string) Output {
	return &sinkWriter{sink: sink, id: callID}
}

// sinkWriter forwards tool output deltas to the sink as they are written. It is
// safe for concurrent use so a tool can stream stdout and stderr from two goroutines.
type sinkWriter struct {
	sink Sink
	id   string
	mu   sync.Mutex
}

func (w *sinkWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.sink.ToolOutput(w.id, string(p))
	return len(p), nil
}

// Diff forwards a rendered file change to the sink.
func (w *sinkWriter) Diff(path, before, after string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.sink.Diff(path, before, after)
}
