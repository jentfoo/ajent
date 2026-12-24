package loop

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jentfoo/ajent/llm"
)

// ErrDuplicateTool fails a step whose Tools closure returns two tools with the
// same name.
var ErrDuplicateTool = errors.New("loop: duplicate tool name")

// ErrIncomplete marks a reply the provider blocked rather than finished: openai's
// content filter, or a responses incomplete whose reason names no truncation.
// Never recoverable, so Retries never re-asks one.
var ErrIncomplete = errors.New("loop: incomplete stop")

// Tool is one model-callable verb: a schema and the function that runs it.
type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage // JSON Schema object
	// Deferred marks a load-on-demand tool: offered but inert until a result's
	// AddedToolNames loads it.
	Deferred bool
	// Grammar constrains sampling of Parameters, nil when unconstrained.
	Grammar *llm.ToolGrammar
	// Parallel marks the tool safe to run beside other calls in one batch.
	Parallel bool
	// Handler runs one call. An erroring tool is still a result: return err and
	// the kernel marks IsError on an otherwise normal turn, filling empty content
	// with err.Error(). A panic is recovered into an error result. The step does
	// not return until every launched Handler has returned, so one that ignores
	// ctx holds the turn open.
	Handler func(ctx context.Context, call Call) (Result, error)
}

// Call is one tool call the model made.
type Call struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// Result is what the kernel feeds back to the model for one call.
type Result struct {
	// Content reaches the model. On a returned error with empty content it is
	// filled with err.Error(); return non-empty Content to control the text.
	Content llm.BlockList
	// Display is what a history shows when it differs from Content.
	Display string
	IsError bool
	// EndTurn stops the run once this call's results are appended, with no
	// further model call. Honored only when IsError is false.
	EndTurn bool
	// AddedToolNames are tools this result loads into the conversation from here
	// on. The kernel records them on the result block, a host with deferred
	// tools enables them in its Tools closure.
	AddedToolNames []string
}

// Planned is a host's per-call decision from PlanBatch.
type Planned struct {
	// Handler replaces what runs for this call. Nil runs the tool's own.
	Handler func(ctx context.Context, call Call) (Result, error)
	// Rename dispatches under this tool name. The result block still records the
	// name the model emitted.
	Rename string
	// Args substitutes the input the kernel validates and the handler receives
	// for this call, so a host may repair raw bytes before the malformed-args
	// check. Nil keeps Call.Input. An invalid Args is answered as malformed like
	// raw invalid input, quoting the model's bytes rather than the host's. The
	// stored reply is unaffected either way: an input the model emitted invalid
	// rides as {} there, as before, and the evidence survives in the raw bytes
	// PlanBatch saw.
	Args json.RawMessage
}

// Answer builds a Handler that records r without running anything.
func Answer(r Result) func(context.Context, Call) (Result, error) {
	return func(context.Context, Call) (Result, error) { return r, nil }
}

// TextResult returns a Result whose only content is the text block text.
func TextResult(text string) Result {
	return Result{Content: llm.BlockList{llm.TextBlock{Text: text}}}
}

// resultBlock maps a Result onto the wire block for call, keeping the name the
// model emitted. Details is left for the host's Transcript.Append.
func resultBlock(call Call, r Result) llm.ToolResultBlock {
	content := r.Content
	if content == nil {
		content = llm.BlockList{}
	}
	return llm.ToolResultBlock{
		CallID: call.ID, ToolName: call.Name,
		Content: content, Display: r.Display, IsError: r.IsError,
		AddedToolNames: r.AddedToolNames,
	}
}

// finish maps r onto the wire block for call and reports whether it ends the
// turn, which only a clean result may do.
func finish(call Call, r Result) (llm.ToolResultBlock, bool) {
	return resultBlock(call, r), r.EndTurn && !r.IsError
}

// errorBlock is the synthetic error result answering call with text.
func errorBlock(call Call, text string) llm.ToolResultBlock {
	return llm.ToolResultBlock{
		CallID: call.ID, ToolName: call.Name, IsError: true,
		Content: llm.BlockList{llm.TextBlock{Text: text}},
	}
}
