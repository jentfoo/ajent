package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/httputil"
	llmtokens "github.com/jentfoo/ajent/llm/tokens"
)

// maxArgsEvidence caps the raw malformed arguments quoted in an error result.
const maxArgsEvidence = 120

// defaultCompactAt is the built-in compaction trigger when CompactAt is unset.
const defaultCompactAt = 0.8

// Step advances one round: it sends one model call built from the transcript's
// Messages and, when the reply carries tool calls, runs them and appends their
// results. It appends nothing on a provider error or cancel before the stream
// opened. A PlanBatch failure fills the batch with error results instead. Err
// is non-nil only on EndError.
func Step(ctx context.Context, t Transcript, opts Options) (StepResult, error) {
	var res StepResult
	if err := ctx.Err(); err != nil {
		res.end, res.done = EndCanceled, true
		return res, nil
	}
	if opts.Provider == nil {
		res.end, res.done = EndError, true
		return res, errors.New("loop: Options.Provider is nil")
	}

	var overflowRetried bool
	var occasion Occasion
	if opts.firstStep {
		occasion = OccasionTurn
	} else {
		occasion = OccasionStep
	}
	for {
		if opts.BeforeStep != nil {
			opts.BeforeStep(ctx, t)
		}
		provider, model, err := opts.Provider(ctx)
		if err != nil {
			if ctx.Err() != nil { // a cancel during BeforeStep reads as canceled, not failed
				res.end, res.done = EndCanceled, true
				return res, nil
			}
			res.end, res.done = EndError, true
			return res, err
		}
		tools, byName, noTools, err := resolveTools(ctx, opts)
		if err != nil {
			if ctx.Err() != nil {
				res.end, res.done = EndCanceled, true
				return res, nil
			}
			res.end, res.done = EndError, true
			return res, err
		}

		var msgs []llm.Message
		var req llm.Request
		for {
			msgs = t.Messages()
			req = buildRequest(model, opts.System, msgs, tools)
			if opts.Decorate != nil {
				opts.Decorate(ctx, &req)
			}
			// the kernel is the only retry ladder: a transport-level ladder here would
			// stack with Retries and cap Retry-After twice
			req.Retry = &llm.RetryPolicy{Attempts: 1}
			req = llm.Prepare(req)
			res.Request = req
			if opts.Compact == nil {
				break
			}
			if !shouldCompact(ctx, t, opts, req, occasion) {
				break
			}
			did, cerr := opts.Compact(ctx, t, occasion)
			if cerr != nil {
				if ctx.Err() != nil {
					res.end, res.done = EndCanceled, true
					return res, nil
				}
				res.end, res.done = EndError, true
				return res, cerr
			}
			if !did {
				break
			}
			// a changed view rebuilds from a fresh Messages()
		}

		sent := send(ctx, provider, model, req, opts)
		// from here the turn's first model call is behind us, so a retry is a step
		occasion = OccasionStep
		res.Usage.Add(sent.usage)
		res.RetryUsage.Add(sent.retried)
		res.Stop = sent.stop
		res.StopRaw = sent.stopRaw
		res.CallErrors = sent.callErrs
		if sent.opened {
			res.sent = true
		}
		if sent.err != nil {
			if llm.IsOverflow(sent.err) && !overflowRetried && opts.Compact != nil {
				did, cerr := opts.Compact(ctx, t, OccasionOverflow)
				if cerr != nil {
					if ctx.Err() != nil {
						res.end, res.done = EndCanceled, true
						return res, nil
					}
					res.end, res.done = EndError, true
					return res, cerr
				}
				if did {
					// the abandoned attempt is retry spend, not the final bill, and the
					// branch runs once per step, before any later attempt has booked
					res.Usage, res.RetryUsage = llm.Usage{}, llm.Usage{}
					res.RetryUsage.Add(sent.usage)
					res.RetryUsage.Add(sent.retried)
					overflowRetried = true
					continue // retry from BeforeStep with the reduced view
				}
			}
			if ctx.Err() != nil {
				res.end, res.done = EndCanceled, true
				return res, nil
			}
			res.end, res.done = EndError, true
			return res, sent.err
		}

		msg := sent.msg
		if ctx.Err() != nil {
			msg.Stop = llm.StopAborted
			res.Stop = llm.StopAborted
		}
		if fixed, changed := llm.RepairToolCallIDs(msg, msgs); changed {
			msg = fixed
			res.Notes = append(res.Notes, duplicateNoteText)
		}
		// calls keep the raw arguments so dispatch can answer malformed ones, while
		// the stored message rides the {} RepairToolInputs substitutes
		calls := callsOf(msg)
		msg = llm.RepairToolInputs(msg)
		t.Append(Appended{Message: msg, Usage: sent.usage})
		res.Assistant = msg

		res.Calls = calls

		if ctx.Err() != nil {
			res.Stop = llm.StopAborted
			fill(t, &res, calls, nil, InterruptedText)
			res.end, res.done = EndCanceled, true
			fireStepEnd(ctx, opts, res)
			return res, nil
		}
		if msg.Stop == llm.StopIncomplete {
			raw := sent.stopRaw
			if raw == "" {
				raw = msg.Stop.String()
			}
			err := fmt.Errorf("%w (%s)", ErrIncomplete, raw)
			fill(t, &res, calls, nil, err.Error())
			res.end, res.done = EndError, true
			fireStepEnd(ctx, opts, res)
			return res, err
		}
		if len(calls) == 0 {
			res.end, res.done = EndModelStop, true
			fireStepEnd(ctx, opts, res)
			return res, nil
		}
		if opts.lastStep {
			fill(t, &res, calls, nil, StepLimitText)
			res.end, res.done = EndStepLimit, true
			fireStepEnd(ctx, opts, res)
			return res, nil
		}

		var plan map[string]Planned
		if opts.PlanBatch != nil {
			plan, err = opts.PlanBatch(ctx, calls)
		}
		if cerr := ctx.Err(); cerr != nil && (err == nil || errors.Is(err, cerr) || plan == nil) {
			res.Stop = llm.StopAborted
			fill(t, &res, calls, nil, InterruptedText)
			res.end, res.done = EndCanceled, true
			fireStepEnd(ctx, opts, res)
			return res, nil
		}
		if err != nil {
			fill(t, &res, calls, nil, err.Error())
			res.end, res.done = EndError, true
			fireStepEnd(ctx, opts, res)
			return res, err
		}

		results, endTurn := dispatch(ctx, opts, calls, plan, byName, noTools, sent.callErrs)
		fill(t, &res, calls, results, InterruptedText)
		// the verdict is final before the hook reads it, End zero (EndModelStop)
		// meaning the step continues
		switch {
		case ctx.Err() != nil:
			res.Stop = llm.StopAborted
			res.end, res.done = EndCanceled, true
		case endTurn:
			res.end, res.done = EndTool, true
		}
		fireStepEnd(ctx, opts, res)
		return res, nil
	}
}

// Run drives one turn: BeforeStep and OccasionTurn before step one, then steps
// until the model asks for no tools, a result carries EndTurn, MaxSteps is
// reached, Compact fails, or ctx ends. The host appends its prompt first,
// multi-turn conversation is repeated calls to Run. Err is nil on a cancel.
func Run(ctx context.Context, t Transcript, opts Options) (TurnSummary, error) {
	var sum TurnSummary
	for step := 1; ; step++ {
		o := opts
		o.firstStep = step == 1
		o.lastStep = opts.MaxSteps > 0 && step >= opts.MaxSteps
		res, err := Step(ctx, t, o)
		sum.Usage.Add(res.Usage)
		sum.RetryUsage.Add(res.RetryUsage)
		if res.sent && res.Assistant.Role == "" && res.end == EndError {
			// a step that appended nothing reports only through the summary
			sum.Unlanded.Add(res.Usage)
		}
		if res.sent {
			sum.Steps = step
		}
		if res.Assistant.Role != "" {
			sum.Stop = res.Stop
		}
		if res.done {
			if res.end == EndCanceled && sum.Stop != 0 {
				sum.Stop = llm.StopAborted // a cancel after an appended reply reads as aborted
			}
			sum.EndBy = res.end
			sum.Err = err
			return sum, err
		}
		if ctx.Err() != nil {
			sum.EndBy = EndCanceled
			return sum, nil
		}
	}
}

// resolveTools runs the Tools closure and indexes the result by name. A duplicate
// name fails the step. noTools reports that no tool was offered at all.
func resolveTools(ctx context.Context, opts Options) (tools []Tool, byName map[string]Tool, noTools bool, err error) {
	if opts.Tools == nil {
		return nil, nil, true, nil
	}
	tools = opts.Tools(ctx)
	if len(tools) == 0 {
		return nil, nil, true, nil
	}
	byName = make(map[string]Tool, len(tools))
	for _, tl := range tools {
		if _, dup := byName[tl.Name]; dup {
			return nil, nil, false, ErrDuplicateTool
		}
		byName[tl.Name] = tl
	}
	return tools, byName, false, nil
}

// buildRequest assembles the request the kernel sends, before Decorate.
func buildRequest(model llm.Model, system llm.BlockList, msgs []llm.Message, tools []Tool) llm.Request {
	req := llm.Request{Model: model, System: system, Messages: msgs}
	if len(tools) == 0 {
		return req
	}
	schemas := make([]llm.ToolSchema, 0, len(tools))
	for _, tl := range tools {
		schemas = append(schemas, llm.ToolSchema{
			Name: tl.Name, Description: tl.Description, Parameters: tl.Parameters,
			Deferred: tl.Deferred, Grammar: tl.Grammar,
		})
	}
	req.Tools = schemas
	return req
}

// shouldCompact applies the host predicate, or the built-in threshold rule over
// CompactAt against the prepared request's estimate.
func shouldCompact(ctx context.Context, t Transcript, opts Options, req llm.Request, o Occasion) bool {
	if opts.ShouldCompact != nil {
		return opts.ShouldCompact(ctx, t, o)
	}
	if req.Model.ContextWindow <= 0 {
		return false // unknown window, nothing to compare against
	}
	at := opts.CompactAt
	if at <= 0 {
		at = defaultCompactAt
	}
	return float64(llmtokens.EstimatePrepared(req)) >= at*float64(req.Model.ContextWindow)
}

// fill answers every call with gap where results carries none for its id,
// appends the results turn and reports the blocks on res.
func fill(t Transcript, res *StepResult,
	calls []Call, results []llm.ToolResultBlock, gap string) {
	m, notes, _ := resolveNoted(calls, results, gap)
	res.Notes = append(res.Notes, notes...)
	if len(m.Content) == 0 {
		return
	}
	t.Append(Appended{Message: m})
	res.Results = resultsOf(m)
}

// fireStepEnd runs the host hook when set.
func fireStepEnd(ctx context.Context, opts Options, res StepResult) {
	if opts.OnStepEnd != nil {
		opts.OnStepEnd(ctx, res)
	}
}

// send is one model call with loop-level retry: a recoverable failure re-requests
// the same request up to Retries times, without rebuilding it. The usage the
// retried-away attempts billed is reported beside the final attempt's. Every
// attempt fires OnAttemptStart before its Stream and OnAttemptEnd once settled,
// waits excluded from Elapsed.
func send(ctx context.Context, p llm.Provider, model llm.Model, req llm.Request,
	opts Options) sent {
	policy := retryPolicy(opts)
	var retried llm.Usage
	for attempt := 0; ; attempt++ {
		if opts.OnAttemptStart != nil {
			opts.OnAttemptStart(ctx, AttemptStart{N: attempt, Req: req})
		}
		start := time.Now()
		st, err := p.Stream(ctx, req)
		if err != nil {
			fireAttemptEnd(ctx, opts, attempt, start, llm.Usage{}, "", streamErr(ctx, err))
			if retryWait(ctx, opts, policy, attempt, err) {
				continue
			}
			return sent{err: err, retried: retried}
		}
		res := drain(ctx, model, st, opts.OnEvent)
		fireAttemptEnd(ctx, opts, attempt, start, res.usage, res.stopRaw,
			streamErr(ctx, res.err))
		if res.err != nil && retryWait(ctx, opts, policy, attempt, res.err) {
			retried.Add(res.usage)
			continue
		}
		res.opened = true
		res.retried = retried
		return res
	}
}

// streamErr reports what the kernel acted on: err, or ctx's when a cancel ended
// an otherwise clean attempt.
func streamErr(ctx context.Context, err error) error {
	if err == nil {
		return ctx.Err()
	}
	return err
}

// fireAttemptEnd runs the host hook when set, with the wait-free elapsed time.
func fireAttemptEnd(ctx context.Context, opts Options, n int, start time.Time,
	usage llm.Usage, stopRaw string, err error) {
	if opts.OnAttemptEnd == nil {
		return
	}
	opts.OnAttemptEnd(ctx, AttemptEnd{
		N: n, Elapsed: time.Since(start), Usage: usage, StopRaw: stopRaw, Err: err,
	})
}

// sent is what one model call returned.
type sent struct {
	msg      llm.Message
	usage    llm.Usage
	retried  llm.Usage // what the attempts this one replaced billed
	stop     llm.StopReason
	stopRaw  string
	callErrs []llm.CallError
	opened   bool
	err      error
}

// drain consumes one stream, forwarding every event in order, and reports the
// assembled message stamped with the model's origin. A cancel keeps the partial
// reply and reports StopAborted.
func drain(ctx context.Context, model llm.Model, st llm.Stream,
	onEvent func(context.Context, llm.Event)) sent {
	defer func() { _ = st.Close() }()
	stopWatch := llm.CloseOnDone(ctx, st)
	defer stopWatch()

	var acc llm.Accumulator
	for ev, ok := st.Next(); ok; ev, ok = st.Next() {
		if onEvent != nil {
			onEvent(ctx, ev)
		}
		acc.Add(ev)
		if ctx.Err() != nil {
			break // nothing renders after an interrupt
		}
	}
	usage := acc.Usage()
	stop := acc.StopReason()
	if ctx.Err() != nil {
		stop = llm.StopAborted // a cancel reads as aborted whatever the provider reported
	}
	msg := acc.MessageFor(model)
	msg.Stop = stop
	out := sent{msg: msg, usage: usage, stop: stop, stopRaw: acc.StopRaw(),
		callErrs: acc.CallErrors()}
	if serr := st.Err(); serr != nil {
		out.err = serr
		return out
	}
	out.err = acc.Err()
	return out
}

// retryPolicy sizes the waits between re-requests: RetryPolicy's shape with
// Attempts as the total tries per step, Retries+1 unless the policy names one.
func retryPolicy(opts Options) llm.RetryPolicy {
	p := opts.RetryPolicy
	if p.Attempts <= 0 {
		p.Attempts = opts.Retries + 1
	}
	return p
}

// retryWait reports whether one more attempt follows a recoverable failure with
// attempts left and ctx still live: OnRetry then the wait. False ends the loop.
func retryWait(ctx context.Context, opts Options, policy llm.RetryPolicy,
	attempt int, err error) bool {
	ok, after := llm.Recoverable(err)
	if !ok || attempt >= policy.Attempts-1 || ctx.Err() != nil {
		return false
	}
	delay, more := policy.Delay(attempt+1, after, rand.Float64())
	if !more {
		return false
	}
	if opts.OnRetry != nil {
		opts.OnRetry(ctx, err, delay)
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = httputil.SleepContext
	}
	return sleep(ctx, delay) == nil
}

// callsOf returns the tool-call blocks in content order.
func callsOf(m llm.Message) []Call {
	var out []Call
	for _, b := range m.Content {
		if tc, ok := b.(llm.ToolCallBlock); ok {
			out = append(out, Call{ID: tc.ID, Name: tc.Name, Input: tc.Input})
		}
	}
	return out
}

// resultsOf returns the tool-result blocks in content order.
func resultsOf(m llm.Message) []llm.ToolResultBlock {
	var out []llm.ToolResultBlock
	for _, b := range m.Content {
		if tr, ok := b.(llm.ToolResultBlock); ok {
			out = append(out, tr)
		}
	}
	return out
}

// resolveNoted builds the results message and the notes its drop rule produces,
// reporting whether any message resulted.
func resolveNoted(calls []Call, results []llm.ToolResultBlock, gap string) (llm.Message, []string, bool) {
	if len(calls) == 0 {
		return llm.Message{}, nil, false
	}
	// an id-less call still lands in the set. Results without a CallID skip the
	// lookup below, so the extra key is never consulted
	callIDs := bulk.SliceToSetBy(func(c Call) string { return c.ID }, calls)
	byCall := make(map[string]llm.ToolResultBlock, len(results))
	var notes []string
	for _, r := range results {
		if r.CallID == "" {
			continue
		}
		if _, ok := callIDs[r.CallID]; !ok {
			notes = append(notes, unmatchedNotePrefix+r.CallID)
			continue
		}
		byCall[r.CallID] = r
	}
	content := make(llm.BlockList, 0, len(calls))
	for _, c := range calls {
		if c.ID == "" {
			continue
		}
		if r, ok := byCall[c.ID]; ok {
			content = append(content, r)
			continue
		}
		content = append(content, llm.ToolResultBlock{
			CallID: c.ID, ToolName: c.Name, IsError: true,
			Content: llm.BlockList{llm.TextBlock{Text: gap}},
		})
	}
	if len(content) == 0 {
		return llm.Message{}, notes, false
	}
	return llm.Message{Role: llm.RoleUser, Content: content}, notes, true
}

// batch is the per-call state a dispatch reads and writes by index, so results
// stay in call order under every mode and a late worker cannot race the reader.
type batch struct {
	mu   sync.Mutex
	out  []llm.ToolResultBlock
	ends []bool
	// failed is the stream boundary's error per call, nil where it parsed
	failed []error
}

// newBatch sizes the slots for n calls and indexes callErrs onto them.
func newBatch(n int, callErrs []llm.CallError) *batch {
	b := &batch{out: make([]llm.ToolResultBlock, n), ends: make([]bool, n),
		failed: make([]error, n)}
	for _, ce := range callErrs {
		if ce.Ordinal >= 0 && ce.Ordinal < n {
			b.failed[ce.Ordinal] = ce.Err
		}
	}
	return b
}

func (b *batch) set(i int, r llm.ToolResultBlock, end bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.out[i], b.ends[i] = r, end
}

func (b *batch) snapshot() ([]llm.ToolResultBlock, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return slices.Clone(b.out), slices.Contains(b.ends, true)
}

// launch runs c at position i on a worker goroutine: it queues for a slot and
// never begins once ctx is done, so a call queued through a cancel stays a gap
// for fill to answer. The caller joins wg before reading the batch.
func (b *batch) launch(ctx context.Context, wg *sync.WaitGroup, sem chan struct{},
	i int, c Call, plan map[string]Planned, byName map[string]Tool, noTools bool) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		if !acquire(ctx, sem) {
			return
		}
		defer func() { <-sem }()
		if ctx.Err() != nil {
			return // the turn cancelled while queued, the call never starts
		}
		r, end := runCall(ctx, c, plan[c.ID], byName, noTools, b.failed[i])
		b.set(i, r, end)
	}()
}

// resolveSchedule is the per-call concurrency decision the dispatch modes act
// on: which calls run on a worker beside the rest of their batch. AllOrNothing's
// serial fallback and Serialize flatten every call onto the step goroutine.
func resolveSchedule(mode DispatchMode, serial, allParallel bool, parallel []bool) []bool {
	if serial || mode == DispatchAllOrNothing && !allParallel {
		return make([]bool, len(parallel))
	}
	return slices.Clone(parallel)
}

// dispatch runs every call under opts.Dispatch and opts.Serialize, returning the
// results in call order and whether any result asked to end the turn. A call in
// callErrs is answered with its failure instead of running.
func dispatch(ctx context.Context, opts Options, calls []Call, plan map[string]Planned,
	byName map[string]Tool, noTools bool, callErrs []llm.CallError) ([]llm.ToolResultBlock, bool) {
	if len(calls) == 0 {
		return nil, false
	}
	parallel := make([]bool, len(calls))
	allParallel := true
	for i, c := range calls {
		p := plan[c.ID]
		name := c.Name
		if p.Rename != "" {
			name = p.Rename
		}
		tool, known := byName[name]
		parallel[i] = p.Handler != nil || known && tool.Parallel
		allParallel = allParallel && parallel[i]
	}

	b := newBatch(len(calls), callErrs)
	serial := opts.Serialize != nil && opts.Serialize(calls)
	if opts.OnDispatch != nil {
		s := Schedule{calls: calls, concurrent: resolveSchedule(opts.Dispatch, serial, allParallel, parallel)}
		opts.OnDispatch(ctx, s)
	}
	switch {
	case serial:
		runSerial(ctx, opts, calls, plan, byName, noTools, b, indexes(calls))
	case opts.Dispatch == DispatchAllOrNothing && allParallel:
		runConcurrent(ctx, opts, calls, plan, byName, noTools, b, indexes(calls))
	case opts.Dispatch == DispatchAllOrNothing:
		runSerial(ctx, opts, calls, plan, byName, noTools, b, indexes(calls))
	case opts.Dispatch == DispatchParallelAtEnd:
		tail, head := bulk.SliceSplit(func(i int) bool { return parallel[i] }, indexes(calls))
		runSerial(ctx, opts, calls, plan, byName, noTools, b, head)
		runConcurrent(ctx, opts, calls, plan, byName, noTools, b, tail)
	default:
		inOrderBackground(ctx, opts, calls, plan, byName, noTools, b, parallel)
	}
	return b.snapshot()
}

// indexes returns every call position in order.
func indexes(calls []Call) []int {
	out := make([]int, len(calls))
	for i := range calls {
		out[i] = i
	}
	return out
}

// runSerial runs the given positions in order on the step goroutine.
func runSerial(ctx context.Context, opts Options, calls []Call, plan map[string]Planned,
	byName map[string]Tool, noTools bool, b *batch, order []int) {
	for _, i := range order {
		if ctx.Err() != nil {
			return // the rest stay gaps and resolve fills them
		}
		r, end := runCall(ctx, calls[i], plan[calls[i].ID], byName, noTools, b.failed[i])
		b.set(i, r, end)
	}
}

// runConcurrent runs the given positions at once under MaxConcurrency and joins
// every launched handler before returning.
func runConcurrent(ctx context.Context, opts Options, calls []Call, plan map[string]Planned,
	byName map[string]Tool, noTools bool, b *batch, order []int) {
	if len(order) == 0 {
		return
	}
	sem := make(chan struct{}, concurrency(opts))
	var wg sync.WaitGroup
	for _, i := range order {
		if ctx.Err() != nil {
			break // a cancelled batch leaves the rest unanswered
		}
		b.launch(ctx, &wg, sem, i, calls[i], plan, byName, noTools)
	}
	wg.Wait()
}

// inOrderBackground walks the batch in call order: a Parallel call launches and
// the walk continues, a serial call first waits for every in-flight call then
// runs on the step goroutine. The batch ends by joining the rest.
func inOrderBackground(ctx context.Context, opts Options, calls []Call, plan map[string]Planned,
	byName map[string]Tool, noTools bool, b *batch, parallel []bool) {
	sem := make(chan struct{}, concurrency(opts))
	var wg sync.WaitGroup
	for i, c := range calls {
		if ctx.Err() != nil {
			break
		}
		if parallel[i] {
			b.launch(ctx, &wg, sem, i, c, plan, byName, noTools)
			continue
		}
		wg.Wait() // a serial call never overlaps another
		if ctx.Err() != nil {
			break
		}
		r, end := runCall(ctx, c, plan[c.ID], byName, noTools, b.failed[i])
		b.set(i, r, end)
	}
	wg.Wait()
}

// concurrency resolves the handler bound for a batch.
func concurrency(opts Options) int {
	if opts.MaxConcurrency > 0 {
		return opts.MaxConcurrency
	}
	return runtime.NumCPU()
}

// acquire takes a semaphore slot, ctx-aware. False leaves the call a gap.
func acquire(ctx context.Context, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// runCall resolves and runs one call: a planned Args substitutes the input, then
// a planned handler wins, and malformed arguments and unknown names are answered
// without reaching a handler, so a repair beats the validity check. A call the
// stream failed past its arguments is answered with that failure as is, any
// plan ignored, since its bytes belong to no call the provider named.
func runCall(ctx context.Context, c Call, p Planned, byName map[string]Tool, noTools bool,
	failed error) (llm.ToolResultBlock, bool) {
	if failed != nil && !errors.Is(failed, llm.ErrMalformedToolArgs) {
		// malformed arguments fall through to the repair path below
		return errorBlock(c, failed.Error()), false
	}
	if len(p.Args) > 0 {
		if !json.Valid(p.Args) {
			return malformed(c), false // quotes the model's own bytes, never the host's
		}
		c.Input = p.Args // Call is a value: the handler's copy carries it, calls stays raw
	}
	if p.Handler != nil {
		return finish(c, invoke(ctx, c, p.Handler))
	}
	if !json.Valid(c.Input) {
		return malformed(c), false
	}
	name := c.Name
	if p.Rename != "" {
		name = p.Rename
	}
	tool, known := byName[name]
	if !known {
		if noTools {
			return errorBlock(c, NoToolsText), false
		}
		return errorBlock(c, UnknownToolText), false
	}
	if tool.Handler == nil {
		return errorBlock(c, "tool has no handler"), false
	}
	return finish(c, invoke(ctx, c, tool.Handler))
}

// malformed is the error result answering call whose input failed json.Valid,
// quoting the raw bytes as evidence up to the cap.
func malformed(c Call) llm.ToolResultBlock {
	text := MalformedArgsText
	if args := strings.TrimSpace(string(c.Input)); args != "" {
		text += ": " + clipArgs(args)
	}
	return errorBlock(c, text)
}

// invoke runs one handler, converting a panic into an error result and marking a
// returned error on an otherwise clean result.
func invoke(ctx context.Context, c Call, h func(context.Context, Call) (Result, error)) (res Result) {
	defer func() {
		if r := recover(); r != nil {
			res = Result{
				Content: llm.BlockList{llm.TextBlock{Text: "tool panicked: " + fmt.Sprint(r)}},
				IsError: true,
			}
		}
	}()
	res, err := h(ctx, c)
	if err != nil && !res.IsError {
		res.IsError = true
	}
	// an empty error result tells the model nothing, and only the kernel still holds err
	if err != nil && len(res.Content) == 0 {
		res.Content = llm.BlockList{llm.TextBlock{Text: err.Error()}}
	}
	return res
}

// clipArgs cuts raw malformed arguments to the evidence cap, dropping a partial
// trailing rune.
func clipArgs(s string) string {
	if len(s) <= maxArgsEvidence {
		return s
	}
	n := maxArgsEvidence
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
