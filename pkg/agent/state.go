package agent

import (
	"context"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/loop"
	"github.com/jentfoo/ajent/pkg/tokens"
)

// Input is one user turn: free text, extra content blocks, and the synthetic
// messages that frame it. Before is context that predates the message (staged
// shell results, a project survey), After is context the message asked for, so
// it is resolved when the message lands and a rewind past it drops both.
type Input struct {
	Text      string
	Blocks    llm.BlockList                       // extra content, appended after Text when non-empty
	Before    []MessageInfo                       // appended ahead of this input, in transcript order
	After     func(context.Context) []llm.Message // appended behind it once it lands, nil is the normal case
	Delivered func()                              // called once the message lands, ahead of After, nil is the normal case
	Settled   func()                              // called once After has landed too, nil is the normal case
	Dropped   func()                              // called when an interrupt drops the input before landing, nil is the normal case
	Injected  bool                                // system-injected context (not a typed prompt), excluded from recall
	Echo      string                              // injected-only live echo, drawn as the message lands; empty stays silent
	Prepared  bool                                // already expanded or host-authored, Options.NormalizeInput skips it
	Origin    string                              // submitter of a non-typed prompt, recorded on the transcript
	// QueueIDs are the queue-row correlations this input landed for, recorded on
	// the committed entry so pending rows resolve by id; empty carries none.
	QueueIDs []string
}

// dropInputs resolves inputs an interrupt discarded before they landed, so host
// state held for them releases. Callers must not hold the agent lock, a Dropped
// callback may re-enter the agent.
func dropInputs(inputs []Input) {
	for _, in := range inputs {
		if in.Dropped != nil {
			in.Dropped()
		}
	}
}

// State is the in-memory projection of a session. It is owned by the loop
// goroutine. Only Agent.mu guards the queue and running flag, never this.
// Tokens carries the spend ledger; hosts construct it before binding an Agent.
type State struct {
	Messages  []llm.Message
	Model     llm.Model
	Reasoning llm.ReasoningConfig
	// HideThinking gates whether thinking streams to the UI. It is presentation
	// policy owned by the harness: it never shapes a request, so it lives outside
	// ReasoningConfig, which rides one.
	HideThinking bool
	Tools        []string           // active tool names, in declaration order
	Tokens       *tokens.Accounting // spend ledger, constructed by the host before New
}

// Transform rewrites an assembled message list before it is sent, never by mutating State.
type Transform func([]llm.Message) []llm.Message

// TurnInfo describes one turn to the sink when it starts.
type TurnInfo struct {
	Model llm.Model
	Input Input
}

// TurnResult reports how a turn ended, for the sink and the session log.
type TurnResult struct {
	Stop  llm.StopReason
	Usage llm.Usage
	Steps int
	Err   error // transport or context failure, tool errors are results not this
}

// MessageInfo is one appended message and what the stream reported with it.
type MessageInfo struct {
	Message  llm.Message
	Stop     llm.StopReason // assistant messages only
	Usage    llm.Usage
	Injected bool     // system-injected context, excluded from prompt recall
	Replayed bool     // injected context that still belongs in restored scrollback
	Origin   string   // submitter of a non-typed prompt, empty when typed locally
	QueueIDs []string // queue-row correlations the message landed for
}

// BeforeMessages returns the bare messages of infos, in order.
func BeforeMessages(infos []MessageInfo) []llm.Message {
	out := make([]llm.Message, 0, len(infos))
	for _, mi := range infos {
		out = append(out, mi.Message)
	}
	return out
}

// ToolCall is one model-requested invocation handed to a Tool. It aliases the
// kernel's Call, so batches cross the seam without conversion.
type ToolCall = loop.Call

// ToolResult is what the loop feeds back to the model for one call. An erroring
// tool still returns here with IsError set, so the turn continues rather than aborting.
type ToolResult struct {
	Content llm.BlockList // what the model sees
	// Display is what history shows. A tool either streams to agent.Output or sets
	// this, never both, otherwise its head renders twice.
	Display string
	Details any // structured detail for extensions and the transcript
	IsError bool
	// EndTurn stops the turn once this call's results are appended, with no
	// further model call. Control tools set it to hand a phase over.
	EndTurn bool
	// AddedToolNames are the tools this result loads into the conversation from
	// here on. Deferred-tool providers materialize their schemas at this point,
	// others ignore it.
	AddedToolNames []string
}

// ErrorToolResult wraps msg as the model-facing result of a failed call. An
// erroring tool still returns a result so the turn continues rather than aborting.
func ErrorToolResult(msg string) ToolResult {
	return ToolResult{Content: llm.BlockList{llm.TextBlock{Text: msg}}, IsError: true}
}
