package mcp

import (
	"context"
	"time"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
)

// defaultCallTimeout bounds a single MCP tool call when the server sets none.
const defaultCallTimeout = 60 * time.Second

// maxCallTimeout clamps an over-large configured timeout, mirroring bash.go.
const maxCallTimeout = 10 * time.Minute

// BridgeOptions configures how one bridged tool behaves.
type BridgeOptions struct {
	ReadOnly bool          // from annotations or config globs
	Timeout  time.Duration // per-call cap, zero uses defaultCallTimeout
	Diag     func(string)  // call-failure sink into the server's /mcp logs
}

// bridgeTool adapts a remote MCP tool to agent.Tool. Names are namespaced
// server__tool so separate servers cannot collide, the name the model sees.
type bridgeTool struct {
	name     string  // server__tool, stable in the transcript
	label    string  // bare tool name for the UI when unambiguous
	def      ToolDef // description + schema from discovery
	c        *Client // to call through (never nil once registered)
	readOnly bool
	timeout  time.Duration
	diag     func(string)
}

// Bridge returns an agent.Tool named server__def.Name that executes by calling
// c with def's name and input schema. opts tune read-only parallelism, the
// per-call timeout and where call failures are logged.
func Bridge(server string, def ToolDef, c *Client, opts BridgeOptions) agent.Tool {
	return &bridgeTool{
		name:     server + "__" + def.Name,
		label:    def.Name,
		def:      def,
		c:        c,
		readOnly: opts.ReadOnly || def.ReadOnly,
		timeout:  opts.Timeout,
		diag:     opts.Diag,
	}
}

func (b *bridgeTool) Name() string { return b.name }

// Label returns the server's own tool name for UI display, falling back to
// the namespaced one when unset.
func (b *bridgeTool) Label(_ agent.ToolCall) string {
	if b.label != "" {
		return b.label
	}
	return b.name
}

func (b *bridgeTool) Description() string { return b.def.Description }

// Schema returns the server's own JSON schema, name and description filled by
// the registry when it builds the tool block.
func (b *bridgeTool) Schema() llm.ToolSchema {
	return llm.ToolSchema{Parameters: b.def.InputSchema}
}

// Mode is serial unless read-only, which may run parallel with other reads.
func (b *bridgeTool) Mode() agent.ExecutionMode {
	if b.readOnly {
		return agent.ModeParallel
	}
	return agent.ModeSerial
}

func (b *bridgeTool) Close() {}

// Execute calls the remote tool, mapping progress to out and a transport failure
// to an error result so the turn continues rather than aborting.
func (b *bridgeTool) Execute(ctx context.Context, call agent.ToolCall, out agent.Output) (agent.ToolResult, error) {
	timeout := b.timeout
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}
	if timeout > maxCallTimeout {
		timeout = maxCallTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c := b.c
	res, err := c.Call(runCtx, b.def.Name, call.Input, out)
	if err != nil {
		// Display carries what history renders, so an errored call still shows a line;
		// client errors are bare, so the bridge names the server once
		msg := "mcp " + c.name + ": " + err.Error()
		if b.diag != nil { // zero-value options run without a /mcp log sink
			b.diag("call failed: " + err.Error())
		}
		return agent.ToolResult{
			Content: llm.BlockList{llm.TextBlock{Text: msg}},
			Display: msg,
			IsError: true,
		}, nil
	}
	r := res.Blocks
	if len(r) == 0 {
		r = llm.BlockList{llm.TextBlock{Text: "(no content)"}}
	}
	return agent.ToolResult{
		Content: r,
		Display: displayOf(res),
		IsError: res.IsError,
	}, nil
}
