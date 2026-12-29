package agent

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/loop"
)

// ExecutionMode is whether a tool may run alongside others in one batch.
type ExecutionMode uint8

const (
	ModeSerial ExecutionMode = iota
	ModeParallel
)

// Tool is one thing the model may ask for. The interface keeps the loop
// decoupled from any concrete tool implementation, so it stays fully testable.
type Tool interface {
	Name() string
	Label(call ToolCall) string // header line text, falls back to Name on bad input
	Description() string
	Schema() llm.ToolSchema
	Mode() ExecutionMode
	// Execute runs one model-requested call. Stream display output to out while
	// the call runs or return it in ToolResult.Display, never both. ctx cancels on
	// interrupt and tools should stop promptly when it fires. A failure returns as
	// err, a result with IsError set, or both.
	Execute(ctx context.Context, call ToolCall, out Output) (ToolResult, error)
	Close() // release process-level resources at teardown; no-op for most tools
}

// Output is a running tool's display channel. Writes stream to the UI as they
// arrive, Diff commits a rendered file change.
type Output interface {
	io.Writer
	Diff(path, before, after string)
}

// ToolSet is a read-only view of the tools declared for a turn. A set that may
// change mid-turn is read through Snapshot, once per step, so the handlers a
// step resolves and the schemas it advertises come from one read.
type ToolSet interface {
	Get(name string) (Tool, bool)
	Schemas() []llm.ToolSchema
	Names() []string // enabled names in declaration order
	// Snapshot returns an immutable view whose Get, Schemas and Names are backed
	// by data captured once. A set that never changes returns itself.
	Snapshot() ToolSet
}

// Serializer optionally reports whether a batch must run one at a time because
// one or more calls would open an approval dialog. Parallel dispatch races the
// dialogs against each other, so prompt order could differ from submission
// order. A ToolSet whose guard chain may ask implements this to keep them in lockstep.
type Serializer interface {
	MustSerialize(calls []ToolCall) bool
}

// LoopTools adapts a step's ToolSet snapshot into loop.Tools, each Handler
// running its tool's Execute with display streamed to sink. The kernel builds the
// advertised tool block from what is returned here, so the schemas come from
// the snapshot in one read rather than each tool reflecting its own again.
// dones holds the tool headers PlanBatch committed and is safe for concurrent use.
func LoopTools(ts ToolSet, sink Sink, dones *headerDones) []loop.Tool {
	if ts == nil {
		return nil
	}
	schemas := ts.Schemas()
	out := make([]loop.Tool, 0, len(schemas))
	for _, schema := range schemas {
		tool, ok := ts.Get(schema.Name)
		if !ok {
			continue
		}
		out = append(out, loop.Tool{
			Name:        schema.Name,
			Description: schema.Description,
			Parameters:  schema.Parameters,
			Deferred:    schema.Deferred,
			Grammar:     schema.Grammar,
			Parallel:    tool.Mode() == ModeParallel,
			Handler: func(ctx context.Context, call loop.Call) (loop.Result, error) {
				return runLoopTool(ctx, sink, dones, tool, call)
			},
		})
	}
	return out
}

// runLoopTool executes one model-requested call through the tool set.
func runLoopTool(ctx context.Context, sink Sink, dones *headerDones, tool Tool, tc loop.Call) (loop.Result, error) {
	out := NewOutput(sink, tc.ID)
	done := dones.take(tc.ID) // nil for a serial batch or a synthetic
	if done == nil {
		done = sink.ToolStart(tc, tool.Label(tc), false)
	}
	res, err, fault := RecoverTool(ctx, done, sink, tc, func() (ToolResult, error) {
		return tool.Execute(ctx, tc, out)
	})
	if fault {
		return loop.Result{
			Content: res.Content, Display: res.Display, IsError: true,
			AddedToolNames: res.AddedToolNames,
		}, nil
	}
	if err != nil && !res.IsError {
		res.IsError = true
	}
	// a tool that only propagates the abort reads as the interrupt, not transport noise;
	// other empty error content rides to the kernel, which fills it with err.Error()
	canceled := ctx.Err() != nil && errors.Is(err, context.Canceled)
	if canceled && res.IsError {
		mark := llm.TextBlock{Text: InterruptedText}
		switch {
		case len(res.Content) == 0:
			res.Content = llm.BlockList{mark}
		case len(res.Content) == 1:
			if tb, ok := res.Content[0].(llm.TextBlock); ok && tb.Text == "" {
				res.Content[0] = mark
			}
		}
	} else if res.IsError && err != nil && len(res.Content) == 1 {
		// a single empty TextBlock is ajent's ToolResult shape for nothing to say
		if tb, ok := res.Content[0].(llm.TextBlock); ok && tb.Text == "" {
			tb.Text = err.Error()
			res.Content[0] = tb
		}
	}
	done(res)
	return loop.Result{
		Content: res.Content, Display: res.Display, IsError: res.IsError,
		EndTurn: res.EndTurn, AddedToolNames: res.AddedToolNames,
	}, err
}

// headerDones holds the tool headers committed before a concurrent batch
// launched, keyed by call id. Workers take theirs, Append closes the leftovers
// for synthetic results, and a missed close would strand a TUI row. A committed
// header always closes: the Handler that took it returns before the step does.
type headerDones struct {
	mu sync.Mutex
	m  map[string]func(ToolResult)
}

func newHeaderDones() *headerDones {
	return &headerDones{m: make(map[string]func(ToolResult))}
}

// put records the header hook opened for id.
func (h *headerDones) put(id string, done func(ToolResult)) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.m == nil {
		h.m = make(map[string]func(ToolResult))
	}
	h.m[id] = done
}

// take removes and returns the header hook for id, nil when none is open.
func (h *headerDones) take(id string) func(ToolResult) {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	done, ok := h.m[id]
	if ok {
		delete(h.m, id)
	}
	return done
}

// closeFor closes every header a results message answers synthetically, with the
// block's own content so the row reads like the transcript.
func (h *headerDones) closeFor(msg llm.Message) {
	if h == nil {
		return
	}
	for _, b := range msg.Content {
		tr, ok := b.(llm.ToolResultBlock)
		if !ok {
			continue
		}
		if done := h.take(tr.CallID); done != nil {
			done(ToolResult{Content: tr.Content, Display: tr.Display, IsError: tr.IsError})
		}
	}
}
