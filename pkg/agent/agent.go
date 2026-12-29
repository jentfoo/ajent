package agent

import (
	"context"
	"sync"
	"time"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/httputil"
	"github.com/jentfoo/ajent/llm/loop"
	llmtokens "github.com/jentfoo/ajent/llm/tokens"
)

// CompactReason tells the compact hook why it was asked to reduce context. It
// aliases the kernel's Occasion, so every value a turn can fire is one enum.
type CompactReason = loop.Occasion

const (
	CompactManual    = loop.OccasionManual   // /compact, the caller asks directly, not via the hook
	CompactThreshold = loop.OccasionTurn     // the turn's first compaction occasion
	CompactOverflow  = loop.OccasionOverflow // a request exceeded the window and must shrink before retry
	CompactStep      = loop.OccasionStep     // a step boundary inside a running turn
)

// Options configures an Agent.
type Options struct {
	Provider            func(llm.Model) (llm.Provider, error) // resolved per request so /model switching works
	Sinks               []Sink                                // fanned out in registration order
	Tools               ToolSet                               // nil disables tool calling entirely
	Env                 Environment                           // OS facts layered into the system prompt
	ProjectInstructions []ProjectInstruction                  // AGENTS.md content; SetProjectInstructions swaps it between turns
	SystemSnippets      []string                              // extra system blocks, appended after project instructions
	SystemPrompt        string                                // replaces the default opening sentence and guidelines when non-empty
	Transforms          []Transform                           // applied in assembly order
	OnMessage           []func(MessageInfo)                   // called per appended message, in registration order
	OnSettled           []func(context.Context)               // agent drained and idle, observers may queue work
	// OnBoundary, when set, is called on the loop goroutine at each step boundary
	// (the point steering drains), just before the next model call. Returned inputs
	// are appended as user messages at this same boundary, so a host can hand over
	// queued prompts with no extra step of latency. It must be cheap and never
	// block, nil disables.
	OnBoundary func() []Input
	// AwaitInput, when set, is called on the loop goroutine at the top of each step,
	// before any input drains, and may block while the user finishes a message. ctx is
	// the turn's, so an interrupt releases it. Nil disables.
	AwaitInput func(ctx context.Context)
	// NormalizeInput, when set, rewrites every input once at its append point so a
	// steered, follow-up or host-supplied input gets the handling a fresh prompt
	// gets. Inputs the host already expanded set Input.Prepared and skip it.
	// It runs on the loop goroutine at a boundary and must stay bounded. nil
	// disables.
	NormalizeInput func(Input) Input
	// OnToolBatch, when set, is called on the loop goroutine with one step's tool
	// calls in message order, before any of them runs. Parallel dispatch races the
	// calls against each other, so this is the only ordered view of a batch a host
	// gets: it is where ordered identity (a sub-agent id) must be reserved and
	// where per-call work such as permission classification can be started ahead.
	// The context is the turn's and cancels on abort, so anything launched here
	// must observe it. It must be cheap and never block, nil disables.
	OnToolBatch func(context.Context, []ToolCall)
	// Compact reduces the live context at a turn or step boundary, or after an
	// overflow, reporting whether anything changed. It never runs mid-stream.
	Compact func(ctx context.Context, t loop.Transcript, r CompactReason) (bool, error)
	// TurnBoundary is called at the turn's first compaction occasion, before the
	// compaction decision, so per-turn trigger state re-arms ahead of the turn's
	// step boundaries. It fires only when Compact is set.
	TurnBoundary func()
	// MaxSteps caps one turn's tool-calling iterations, <= 0 (the zero value)
	// means unlimited, leaving compaction and the context window as the bounds.
	MaxSteps int
	// TurnRetries bounds how often a failed model call within a step is
	// re-requested, <= 0 (the zero value) takes the loop default of 4.
	TurnRetries int
	SessionID   string // session-affinity headers on requests that support them
}

// Agent runs turns against a model provider, streaming deltas to the sink and
// dispatching tool calls until the model stops. Turn state lives here so
// callers can observe turns and inject steering.
type Agent struct {
	opts  Options
	state *State
	sink  Sink // resolved once from opts.Sinks so runTurn reads one field

	ctxLast   int       // last emitted Used, for throttling Context emits
	ctxLastAt time.Time // when that emit happened, drives the interval throttle

	retrySleep func(context.Context, time.Duration) error // stream backoff, test seam
	dones      *headerDones                               // per-turn headers OnDispatch committed

	mu               sync.Mutex
	running          bool
	draining         bool // a runTurns loop owns queue draining, later callers only seed
	settling         int  // depth of OnSettled notification, observers may queue work while >0
	steer            []Input
	follow           []Input
	cancel           context.CancelFunc
	claimed          bool // a popped turn head awaits runTurn's cancel registration
	interruptPending bool // an interrupt landed in the claim window, the claim must abort
}

// New returns an agent bound to state. Events emit through every sink in
// opts.Sinks in registration order, or nowhere when it is empty.
func New(state *State, opts Options) *Agent {
	a := &Agent{state: state, opts: opts, retrySleep: httputil.SleepContext}
	switch len(opts.Sinks) {
	case 0:
		a.sink = NopSink{}
	case 1:
		a.sink = opts.Sinks[0]
	default:
		a.sink = Fanout(func() []Sink { return opts.Sinks })
	}
	return a
}

// Running reports whether a turn is in flight. It is advisory for steering, not
// a lock, so callers that need ordering use Prompt's completion.
func (a *Agent) Running() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.running
}

// SetProjectInstructions replaces the AGENTS.md content layered into the system
// block, reporting false while a turn runs. The block must stay stable within a
// turn, so /reload applies between them.
func (a *Agent) SetProjectInstructions(p []ProjectInstruction) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return false
	}
	a.opts.ProjectInstructions = p
	return true
}

// BaseEstimate returns the token estimate of what rides with every request: the
// system block, plus the tool schemas when tools is true. It reports 0 while a
// turn is running, since the loop owns State then.
func (a *Agent) BaseEstimate(tools bool) int {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.running {
		return 0
	}
	req := llm.Request{System: buildSystem(a.opts.Env, a.opts.ProjectInstructions, a.opts.SystemSnippets, a.opts.SystemPrompt)}
	if tools {
		if ts := a.opts.Tools; ts != nil {
			req.Tools = ts.Schemas() // registry-cached
		}
	}
	return llmtokens.EstimateFixed(req)
}

// Steer queues input to be injected into the running turn at its next step
// boundary, or reports false when idle. It does not cancel the in-flight model
// call, FollowUp is for the impatient case.
func (a *Agent) Steer(in Input) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.running && a.settling == 0 { // an OnSettled observer may queue work
		return false
	}
	a.steer = append(a.steer, in)
	return true
}

// FollowUp queues input as the next turn once the running one settles, or
// reports false when idle (call Prompt instead).
func (a *Agent) FollowUp(in Input) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.running && a.settling == 0 { // an OnSettled observer may queue work
		return false
	}
	a.follow = append(a.follow, in)
	return true
}

// Interrupt cancels the running turn and drops anything queued, firing each
// dropped input's Dropped callback unlocked after the cancel. Safe at any
// time: an idle agent ignores it, and one landing after the claim but before
// the turn starts aborts that turn before anything streams.
func (a *Agent) Interrupt() {
	a.mu.Lock()
	cancel := a.cancel
	steer := a.steer
	follow := a.follow
	a.steer = nil
	a.follow = nil
	if cancel == nil && a.claimed {
		a.interruptPending = true // the head is in flight unregistered: pend the abort
	}
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// callbacks fire unlocked and after the cancel, matching the loop goroutine's
	// drop paths. Queue removal is atomic, so each input drops exactly once
	dropInputs(steer)
	dropInputs(follow)
}

// Prompt runs input to completion, including any follow-up queued while it ran.
// It returns when both queues are empty or the context ends; handed in behind an
// active driver it queues there instead and returns at once (see PromptBatch).
func (a *Agent) Prompt(ctx context.Context, in Input) error {
	return a.PromptBatch(ctx, []Input{in})
}

// PromptBatch hands inputs to the turn loop: with the agent idle the first
// becomes the prompt and the rest land behind it as pre-start steering, while a
// turn runs each input queues as its own follow-up turn. A batch handed in
// behind an active driver queues there for that driver to deliver and returns
// at once, so re-entrant calls from inside the running turn cannot deadlock.
// The driving caller returns when every queue is empty or the context ends.
func (a *Agent) PromptBatch(ctx context.Context, inputs []Input) error {
	if len(inputs) == 0 {
		return nil
	}
	return a.runTurns(ctx, inputs)
}

// WithState runs fn against the live state, reporting false when a turn is running. Rewind and
// compaction both rewrite context this way, so every holder of *State observes the change.
func (a *Agent) WithState(fn func(*State)) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.running {
		return false
	}
	fn(a.state)
	return true
}

// recount replaces the ledger's estimate with the provider tokenizer's exact count
// of what req would send, via the provider's llm.Counter endpoint. It returns
// llm.ErrNoTokenizer when the provider has no usable counting endpoint. The turn loop
// calls it while running (so it must not take the agent lock).
func (a *Agent) recount(ctx context.Context, req llm.Request) (int, error) {
	p, err := a.opts.Provider(a.state.Model)
	if err != nil {
		return 0, err
	}
	counter, ok := p.(llm.Counter)
	if !ok {
		return 0, llm.ErrNoTokenizer
	}
	n, err := counter.CountTokens(ctx, req)
	if err != nil {
		return 0, err
	}
	a.state.Tokens.Rebase(n)
	return n, nil
}
