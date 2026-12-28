package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/loop"
	llmtokens "github.com/jentfoo/ajent/llm/tokens"
	"github.com/jentfoo/ajent/pkg/tokens"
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

// runTurn drives one user turn: BeforeStep and OccasionTurn before step one, then
// steps until the model stops, the context ends, or the step limit is hit. head is
// the turn's prompt, leads are framing-only inputs that land ahead of it.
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
	// could call and resume can restore it. The loop reads the set only through
	// snapshots, never live.
	if ts := a.opts.Tools; ts != nil {
		a.state.Tools = ts.Snapshot().Names()
	} else {
		a.state.Tools = nil
	}

	// normalize before TurnStart so the sink sees the input as it will land
	promptInputs = a.normalizeInputs(promptInputs)

	// the head is the prompt, leads only frame it
	sink.TurnStart(TurnInfo{Model: a.state.Model, Input: promptInputs[len(leads)]})

	if turnCtx.Err() != nil {
		// interrupt released the hold: nothing appends, so dropped inputs resolve
		// their own pending rows instead of waiting on a boundary that never comes
		dropInputs(promptInputs)
		sink.Notice(interruptNotice, LevelInfo)
		sink.TurnEnd(TurnResult{Stop: llm.StopAborted})
		return nil
	}

	var open openBlocks
	var prog toolProgress
	var keepThink bool
	dones := newHeaderDones()
	a.dones = dones
	defer func() { a.dones = nil }()
	opts := a.loopOptions(sink, &open, &prog, &keepThink, dones, promptInputs)

	summary, _ := loop.Run(turnCtx, a.transcript(), opts)
	// spend-only folds: these tokens were billed but nothing they produced entered
	// the context. A step whose reply never landed reports only through the
	// summary, and its retried-away attempts ride only TurnSummary.RetryUsage.
	a.state.Tokens.Wasted(a.state.Model.Key(), summary.Unlanded)
	a.state.Tokens.Wasted(a.state.Model.Key(), summary.RetryUsage)
	// a failed or aborted stream may end without EventDone, so clear any row the
	// event path left open before the turn reports its outcome
	a.clearProgress(sink, &prog)
	result := a.turnResult(summary, sink)
	sink.TurnEnd(result)
	return result.Err
}

// loopOptions builds the kernel Options for one turn, mapping every agent hook
// onto its kernel seam.
func (a *Agent) loopOptions(sink Sink, open *openBlocks, prog *toolProgress,
	keepThink *bool, dones *headerDones, promptInputs []Input) loop.Options {
	opts := loop.Options{
		Provider: func(context.Context) (llm.Provider, llm.Model, error) {
			p, err := a.opts.Provider(a.state.Model)
			return p, a.state.Model, err
		},
		System:         buildSystem(a.opts.Env, a.opts.ProjectInstructions, a.opts.SystemSnippets, a.opts.SystemPrompt),
		MaxSteps:       a.opts.MaxSteps,
		Retries:        turnRetries(a.opts.TurnRetries),
		Dispatch:       loop.DispatchAllOrNothing,
		MaxConcurrency: runtime.NumCPU(),
		Sleep:          a.retrySleep,
	}
	// step is the snapshot the current step resolves through. Tools sets it on the
	// turn goroutine before the kernel calls Serialize or OnDispatch, so every read
	// a step makes sees the one set its handlers came from.
	var step ToolSet
	if a.opts.Tools != nil {
		// one snapshot per step: a reshape landing mid-turn (an MCP re-scan, /tools)
		// never advertises a name this step cannot answer. A tool that leaves after
		// the read still executes through its captured handler; the next step
		// resolves the live set again.
		opts.Tools = func(context.Context) []loop.Tool {
			step = a.opts.Tools.Snapshot()
			return LoopTools(step, sink, dones)
		}
		opts.OnDispatch = func(_ context.Context, s loop.Schedule) {
			// every call that will race paints its header here, in message order and
			// before any launch; serial calls paint at execution time inside the Handler
			for i := 0; i < s.Len(); i++ {
				if s.Concurrent(i) {
					paintHeader(step, sink, s.Call(i), dones)
				}
			}
		}
	}
	opts.Serialize = func(calls []loop.Call) bool {
		return !a.state.Model.Caps.ParallelTools || mustSerialize(step, calls)
	}
	opts.Decorate = func(_ context.Context, req *llm.Request) {
		a.decorateRequest(req)
		// the system prompt and tool schemas are built into every request, so they
		// must occupy context from the very first turn, not just after an exact report
		a.state.Tokens.SetBase(llmtokens.EstimateFixed(*req))
	}
	opts.BeforeStep = func(ctx context.Context, _ loop.Transcript) {
		// AwaitInput may hold this boundary while the user finishes a message, so
		// input arriving during the wait lands at this same step.
		if a.opts.AwaitInput != nil {
			a.opts.AwaitInput(ctx)
		}
		if ctx.Err() != nil {
			// interrupt released the hold: nothing appends, so dropped inputs resolve
			// their own pending rows instead of waiting on a boundary that never comes
			dropInputs(promptInputs)
			return
		}
		// the turn's own prompt lands once, before any stream
		if len(promptInputs) > 0 {
			a.appendSteer(ctx, promptInputs)
			promptInputs = nil
		}
		// steering submitted while running drains here at this step boundary
		a.drainSteer(ctx)
		*prog = toolProgress{}
		*keepThink = llm.ResolveRetain(a.state.Reasoning.Retain, a.state.Model.Caps) != llm.RetainNone
	}
	opts.PlanBatch = func(ctx context.Context, batch []loop.Call) (map[string]loop.Planned, error) {
		if fn := a.opts.OnToolBatch; fn != nil {
			// the last point the batch is still in message order, the parallel path
			// below scrambles the order the calls reach any shared state in. ctx
			// cancels on abort, so anything launched here stops with the turn.
			fn(ctx, batch)
		}
		return nil, nil
	}
	if a.opts.Compact != nil {
		opts.ShouldCompact = func(_ context.Context, _ loop.Transcript, o loop.Occasion) bool {
			if o == loop.OccasionTurn && a.opts.TurnBoundary != nil {
				a.opts.TurnBoundary() // per-turn trigger state re-arms before the gate
			}
			return true // ajent's compactor keeps its own gate inside run
		}
		opts.Compact = func(ctx context.Context, t loop.Transcript, o loop.Occasion) (bool, error) {
			return a.opts.Compact(ctx, t, o)
		}
	}
	opts.OnEvent = func(_ context.Context, ev llm.Event) {
		switch ev.Type {
		case llm.EventThinkingStart:
			// hidden reasoning never reaches the sink, so it is not an open block
			open.thinking = !a.state.HideThinking
		case llm.EventThinkingEnd:
			open.thinking = false
		case llm.EventTextStart:
			open.text = true
		case llm.EventTextEnd:
			open.text = false
		case llm.EventDone:
			a.clearProgress(sink, prog)
		}
		a.forward(sink, *keepThink, prog, ev)
	}
	opts.OnRetry = func(_ context.Context, err error, delay time.Duration) {
		if open.thinking {
			sink.EndThinking()
		}
		if open.text {
			sink.EndText()
		}
		a.clearProgress(sink, prog)
		sink.Notice(fmt.Sprintf("stream failed, retrying in %s: %s",
			delay.Round(100*time.Millisecond), err), LevelWarn)
	}
	opts.OnStepEnd = func(ctx context.Context, s loop.StepResult) {
		a.clearProgress(sink, prog)
		if needsRecount(a.state.Model.Caps, s.Usage) {
			// a provider that reported no usage snaps to the local tokenizer's exact
			// count of what the next request will send. A failure falls back to the
			// estimate append already recorded.
			_, _ = a.recount(ctx, s.Request)
			// record the turn even though there is no provider report, so /usage's
			// count and estimated-footnote reflect what actually ran.
			a.state.Tokens.EstimatedTurn(a.state.Model.Key())
		} else {
			// a reported response folds its spend in and makes the context bar exact
			a.state.Tokens.Response(a.state.Model.Key(), s.Usage,
				llmtokens.EstimateRequest(s.Request), *keepThink)
		}
		a.syncContext(true)
		for _, note := range s.Notes {
			sink.Notice(note, LevelWarn)
		}
	}
	return opts
}

// decorateRequest applies the per-turn fields a request carries beyond its
// messages: the reasoning clamp, output cap, cache policy and session id.
func (a *Agent) decorateRequest(req *llm.Request) {
	reasoning := a.state.Reasoning
	reasoning.Level = llm.ClampLevel(a.state.Model, reasoning.Level)
	req.Reasoning = reasoning
	req.MaxTokens = llm.MaxOutputFor(a.state.Model, a.state.Tokens.Context().Used)
	req.Cache = llm.CachePolicy{Enabled: true, KeepLast: 2}
	req.SessionID = a.opts.SessionID
}

// turnResult maps a kernel TurnSummary onto the sink's TurnResult, keeping
// ajent's notices and stop reasons.
func (a *Agent) turnResult(sum loop.TurnSummary, sink Sink) TurnResult {
	result := TurnResult{Stop: sum.Stop, Usage: sum.Usage, Steps: sum.Steps, Err: sum.Err}
	switch sum.EndBy {
	case loop.EndTool:
		result.Stop = llm.StopEndTurn
	case loop.EndStepLimit:
		sink.Notice("turn hit the "+strconv.Itoa(a.opts.MaxSteps)+" step limit", LevelWarn)
		result.Stop = llm.StopMaxTokens // loop ran out, treat as a hard stop
	case loop.EndCanceled:
		sink.Notice(interruptNotice, LevelInfo)
		result.Stop = llm.StopAborted
	case loop.EndError:
		if sum.Err != nil {
			sink.Notice("turn failed: "+sum.Err.Error(), LevelError)
		}
	}
	return result
}

// clearProgress republishes every in-flight tool row as done, so a failed or
// aborted stream never strands one.
func (a *Agent) clearProgress(sink Sink, prog *toolProgress) {
	for _, p := range prog.clear() {
		sink.ToolProgress(p)
	}
}

// paintHeader commits one tool-call header on the turn goroutine before its
// launch, so scrollback reads submission order however the launches race for the
// sink. A call the Handler answers without a header (malformed args, unknown
// tool) leaves no entry, so nothing paints for it here either. ts is the step's
// snapshot, so a tool that left the live set mid-step still paints.
func paintHeader(ts ToolSet, sink Sink, c ToolCall, dones *headerDones) {
	if !json.Valid(c.Input) {
		return // malformed args are answered without a header
	}
	tool, ok := ts.Get(c.Name)
	if !ok {
		return // an unknown tool's error result stands alone
	}
	dones.put(c.ID, sink.ToolStart(c, tool.Label(c), false))
}

// mustSerialize reports whether ts's guard chain would open a dialog in this
// batch, which is the kernel's Serialize gate.
func mustSerialize(ts ToolSet, calls []loop.Call) bool {
	s, ok := ts.(Serializer)
	if !ok {
		return false
	}
	return s.MustSerialize(calls)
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

// turnRetries maps Options.TurnRetries onto the kernel's count: an unset or
// negative value keeps the default.
func turnRetries(n int) int {
	if n <= 0 {
		return defaultTurnRetries
	}
	return n
}

// openBlocks records the content blocks a failed stream left unterminated.
type openBlocks struct{ thinking, text bool }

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
		t.Stream(llmtokens.EstimateText(ev.Text, llmtokens.KindProse))
		a.syncContext(false)
	case llm.EventToolCallEnd:
		if p, ok := prog.end(ev.ToolCallID, ev.Index); ok {
			sink.ToolProgress(p)
		}
		a.syncContext(true)
	case llm.EventThinkingDelta:
		if !a.state.HideThinking {
			sink.Thinking(ev.Text)
		}
		if keepThink {
			t.Stream(llmtokens.EstimateText(ev.Text, llmtokens.KindProse))
		}
		a.syncContext(false) // the live bucket grew, repaint when it moves enough
	case llm.EventTextDelta:
		sink.Text(ev.Text)
		t.Stream(llmtokens.EstimateText(ev.Text, llmtokens.KindProse))
		a.syncContext(false)
	case llm.EventThinkingEnd:
		if !a.state.HideThinking {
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
	// message and orphan its tool results. Host-run appends skip the kernel.
	info.Message = llm.RepairToolInputs(info.Message)
	a.state.Messages = append(a.state.Messages, info.Message)
	for _, h := range a.opts.OnMessage {
		h(info)
	}
	// messages without a provider report occupy context only as an estimate. An
	// assistant response that reported usage is already counted in outputExact.
	if info.Usage == (llm.Usage{}) {
		a.state.Tokens.Add(llmtokens.EstimateMessages([]llm.Message{info.Message}))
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
