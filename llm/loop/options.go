package loop

import (
	"context"
	"time"

	"github.com/jentfoo/ajent/llm"
)

// Occasion is why the kernel asked the host to compact.
type Occasion uint8

const (
	OccasionTurn     Occasion = iota // Run, before the turn's first step
	OccasionStep                     // before every later model call, and every Step call
	OccasionOverflow                 // the request was rejected as oversized
	OccasionManual                   // host-fired. Run and Step never produce it.
)

// EndBy is how a step or run ended.
type EndBy uint8

const (
	EndModelStop EndBy = iota // no tool calls requested
	EndTool                   // a result carried EndTurn
	EndStepLimit              // MaxSteps hit, remaining calls answered synthetically
	EndCanceled               // ctx ended mid-step
	EndError                  // provider or compaction failure, Err carries it
)

// DispatchMode is how a step's tool calls are scheduled around Tool.Parallel.
type DispatchMode uint8

const (
	// DispatchInOrderBackground walks the batch in call order. A Parallel call
	// launches on a worker and the walk continues. A non-Parallel call waits for
	// every in-flight call, then runs on the step goroutine. The batch ends by
	// joining the rest.
	DispatchInOrderBackground DispatchMode = iota
	// DispatchAllOrNothing runs every call at once when every call is Parallel,
	// otherwise the whole batch serial.
	DispatchAllOrNothing
	// DispatchParallelAtEnd runs the non-Parallel calls first, in order and each
	// blocking, then every Parallel call at once.
	DispatchParallelAtEnd
)

var (
	endByNames = map[EndBy]string{
		EndModelStop: "model_stop", EndTool: "tool", EndStepLimit: "step_limit",
		EndCanceled: "canceled", EndError: "error",
	}
	occasionNames = map[Occasion]string{
		OccasionTurn: "turn", OccasionStep: "step", OccasionOverflow: "overflow", OccasionManual: "manual",
	}
	dispatchModeNames = map[DispatchMode]string{
		DispatchInOrderBackground: "in_order_background",
		DispatchAllOrNothing:      "all_or_nothing",
		DispatchParallelAtEnd:     "parallel_at_end",
	}
)

// String returns the name used in logs.
func (e EndBy) String() string { return enumName(endByNames, e) }

// String returns the name used in logs.
func (o Occasion) String() string { return enumName(occasionNames, o) }

// String returns the name used in logs.
func (d DispatchMode) String() string { return enumName(dispatchModeNames, d) }

// enumName returns v's name, "unknown" when it has none.
func enumName[T ~uint8](names map[T]string, v T) string {
	if s, ok := names[v]; ok {
		return s
	}
	return "unknown"
}

// Kernel-owned result text. InterruptedText fills calls abandoned by a cancel or
// a failed plan. The wording is neutral because a cancel is not always the
// user's. StepLimitText fills calls never run because the run hit MaxSteps.
const (
	InterruptedText     = "interrupted before completion"
	StepLimitText       = "not run: the turn hit its step limit"
	NoToolsText         = "no tools configured"
	UnknownToolText     = "unknown tool"
	MalformedArgsText   = "malformed tool arguments"
	duplicateNoteText   = "repaired duplicate, missing or reused tool-call ids from the stream"
	unmatchedNotePrefix = "dropped unmatched tool result "
)

// Options configures Step and Run. Provider, System, Tools and MaxSteps are the
// four fields a minimal harness sets. Every other hook is optional and
// nil-defaulted.
type Options struct {
	// Provider resolves before each step, so a host may switch models between
	// steps or turns.
	Provider func(ctx context.Context) (llm.Provider, llm.Model, error)
	// System rides every request as the system block. Stability within a turn is
	// the host's concern, the kernel never edits it.
	System llm.BlockList
	// Tools resolves before each step. The slice is read-only and never retained,
	// so returning a cached slice is the expected pattern. Nil or empty offers no
	// tools.
	Tools func(ctx context.Context) []Tool
	// MaxSteps caps one Run, <= 0 means unlimited.
	MaxSteps int
	// Retries is how many times a step re-requests a recoverable failed call. 0
	// means none, and a positive RetryPolicy.Attempts overrides it as the total
	// tries. Transport retry is separate.
	Retries int
	// RetryPolicy sizes the waits between re-requests, zero fields taking the
	// prompt defaults. A positive Attempts is the total tries per step, else
	// Retries+1.
	RetryPolicy llm.RetryPolicy

	// Dispatch selects the scheduling mode. The zero value is
	// DispatchInOrderBackground.
	Dispatch DispatchMode
	// Serialize forces one batch fully serial whatever Dispatch says. Nil never
	// forces.
	Serialize func(batch []Call) bool
	// MaxConcurrency bounds concurrent handlers in every mode. <= 0 uses
	// runtime.NumCPU.
	MaxConcurrency int

	// Decorate edits the request after assembly and before Prepare: reasoning
	// level, output cap, cache policy, session id, tool choice, headers. It may
	// append to req.Messages, never replace them.
	Decorate func(ctx context.Context, req *llm.Request)
	// BeforeStep runs on the step goroutine before compaction and request build,
	// on every step and again on an overflow retry: the supported steering point.
	// It may block on ctx.
	BeforeStep func(ctx context.Context, t Transcript)
	// PlanBatch sees a step's calls in message order before any runs and may
	// block, so it is where ordered side effects (header painting, identity
	// reservation, approval dialogs) belong. A missing CallID runs normally. An
	// error ends the step without dispatching: the ctx's error, or a nil plan
	// with ctx done, fills the batch with InterruptedText and cancels. Any other
	// error fills every call with the error text and ends EndError.
	PlanBatch func(ctx context.Context, batch []Call) (map[string]Planned, error)
	// OnDispatch runs on the step goroutine after PlanBatch succeeds and before
	// the first launch: the one place for ordered pre-launch effects that depend
	// on the schedule, committing UI headers for launches that will race being
	// the case in point. It fires for a serial batch too, every call reading
	// false, so a host does its pre-launch work in one place. It does not fire
	// when PlanBatch failed, since nothing dispatches.
	OnDispatch func(ctx context.Context, s Schedule)

	// ShouldCompact decides at OccasionTurn and OccasionStep. Nil with Compact
	// set uses the built-in threshold rule over CompactAt. Nil with Compact nil
	// disables compaction.
	ShouldCompact func(ctx context.Context, t Transcript, o Occasion) bool
	// Compact reduces context and reports whether anything changed. At
	// OccasionOverflow it runs without ShouldCompact, and true retries the step
	// once from BeforeStep. A host calls it directly with OccasionManual for a
	// user-requested fold.
	Compact func(ctx context.Context, t Transcript, o Occasion) (bool, error)
	// CompactAt is the default predicate's trigger as a fraction of Window. 0
	// means 0.8.
	CompactAt float64

	// OnEvent receives every stream event in order, on the draining goroutine.
	// Nil blocks until the call completes.
	OnEvent func(ctx context.Context, ev llm.Event)
	// OnAttemptStart runs on the step goroutine before each Stream call, the first
	// attempt included. OnAttemptEnd runs on the step goroutine once each attempt
	// settles, before OnRetry when a retry follows. N counts within one send, so
	// an overflow retry that rebuilds the request starts again at 0. A host logs
	// per request or measures model latency here instead of wrapping Provider.
	OnAttemptStart func(ctx context.Context, a AttemptStart)
	OnAttemptEnd   func(ctx context.Context, a AttemptEnd)
	// OnRetry runs before each retry wait, with the recoverable error and the
	// delay. It is where a UI closes open blocks and reports the wait.
	OnRetry func(ctx context.Context, err error, delay time.Duration)
	// OnStepEnd runs once a step's assistant reply is appended and, when it had
	// calls, their results: on a model stop, a step limit, a cancel after the
	// stream opened, a failed PlanBatch, an incomplete stop and the normal path.
	// The step has settled when it runs: Done and End carry the final verdict,
	// End zero (EndModelStop) while the step continues. It does not fire when
	// the step failed before the reply landed, that usage rides StepResult from
	// Step and TurnSummary.Unlanded from Run.
	OnStepEnd func(ctx context.Context, s StepResult)
	// Sleep waits out a retry backoff. Nil uses llm/httputil.SleepContext, and a
	// host may substitute its own timer or a test seam.
	Sleep func(ctx context.Context, d time.Duration) error

	// firstStep and lastStep are Run's per-iteration state, never set by a host.
	firstStep bool
	lastStep  bool
}

// Schedule is the step's calls with the kernel's concurrency decision per call.
// Only the kernel constructs one, so a copy cannot go stale. Valid during the
// OnDispatch call.
type Schedule struct {
	calls      []Call
	concurrent []bool
}

// AttemptStart is what the kernel knows when one model call begins.
type AttemptStart struct {
	N   int         // 0-based within one send
	Req llm.Request // prepared, as sent
}

// AttemptEnd is how one model call settled.
type AttemptEnd struct {
	N       int
	Elapsed time.Duration // the Stream call to the settled stream, waits excluded
	Usage   llm.Usage     // this attempt's bill, on failure too
	StopRaw string        // the provider's spelling, empty when none arrived
	// Err is why the attempt ended early: the stream's failure, the
	// accumulator's contract violation, or ctx's on a cancel. Nil on success.
	Err error
}

// Len returns the batch size.
func (s Schedule) Len() int { return len(s.calls) }

// Call returns the call at position i, in message order.
func (s Schedule) Call(i int) Call { return s.calls[i] }

// Concurrent reports whether call i runs on a worker beside the rest of its
// batch under the step's Dispatch mode and Serialize.
func (s Schedule) Concurrent(i int) bool { return s.concurrent[i] }

// StepResult is one step's outcome. Request is zero iff the step returned
// before the build (cancel at entry, provider or tools failure). Assistant is
// set only when the reply was appended. Usage is set whenever the stream
// opened, a failed attempt included; together with RetryUsage it is the step's
// full spend.
type StepResult struct {
	Request    llm.Request           // prepared, as sent
	Assistant  llm.Message           // as appended, Origin and Stop stamped
	Stop       llm.StopReason        // the stream's terminal reason, StopAborted on a cancel
	Calls      []Call                // in content order, empty when the turn is over
	CallErrors []llm.CallError       // calls whose arguments failed at the stream boundary
	Results    []llm.ToolResultBlock // in call order, every call answered
	Usage      llm.Usage             // provider-reported for this step's final attempt
	// RetryUsage is what this step's retried-away attempts billed. Zero when no
	// attempt was retried, so Usage + RetryUsage is the step's full spend.
	RetryUsage llm.Usage
	// StopRaw is the provider's own spelling of Stop, empty when none arrived.
	StopRaw string
	// Notes are display-ready diagnostics the host may log: repaired call ids,
	// dropped unmatched results. Wording is not a contract.
	Notes []string

	end  EndBy // how the step ended, meaningful only when done
	done bool  // the turn is over
	sent bool  // the stream opened, so a model call was made
}

// Done reports whether this step ended the turn.
func (r StepResult) Done() bool { return r.done }

// End reports how the step ended. Meaningful only once Done reports true,
// EndModelStop otherwise.
func (r StepResult) End() EndBy { return r.end }

// Spend returns the step's full bill: what the final attempt billed plus what
// its retried-away attempts did. The ledger that wants the parts keeps reading
// Usage and RetryUsage directly.
func (r StepResult) Spend() llm.Usage {
	u := r.Usage
	u.Add(r.RetryUsage)
	return u
}

// TurnSummary is how a Run ended. Usage sums every step that sent a request,
// failed ones included; Unlanded is the subset whose steps appended nothing.
// RetryUsage sums what every step's retried-away attempts billed. Stop is the
// last appended assistant's stop reason: the provider's on a model stop,
// StopAborted on a cancel, zero when nothing appended. A StopMaxTokens reply ends
// EndModelStop with a nil error, so a host that must not act on a truncated
// answer checks Stop. Err is nil unless EndBy is EndError.
type TurnSummary struct {
	Steps      int
	Usage      llm.Usage
	RetryUsage llm.Usage
	// Unlanded is the Usage of steps that appended nothing: their reply never
	// landed, so nothing they billed entered the context. A step that appended
	// and then failed reports through OnStepEnd instead. Always a subset of Usage.
	Unlanded llm.Usage
	Stop     llm.StopReason
	EndBy    EndBy
	Err      error
}

// Spend returns the turn's full bill: Usage plus RetryUsage, every step's
// final attempts folded with what each of their retried-away attempts billed.
func (s TurnSummary) Spend() llm.Usage {
	u := s.Usage
	u.Add(s.RetryUsage)
	return u
}
