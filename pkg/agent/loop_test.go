package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-analyze/bulk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/loop"
	"github.com/jentfoo/ajent/pkg/tokens"
)

// testEnv is a fixed environment so system prompt tests are deterministic.
var testEnv = Environment{Cwd: "/repo", OS: "linux/amd64", Date: "2024-01-02"}

func newTestAgent(state *State, p llm.Provider, sink Sink) *Agent {
	var sinks []Sink
	if sink != nil {
		sinks = []Sink{sink}
	}
	opts := Options{
		Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
		Sinks:    sinks,
		Env:      testEnv,
	}
	if state == nil {
		state = &State{Model: llm.Model{ID: "test"}, Reasoning: llm.ReasoningConfig{}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}
	}
	return New(state, opts)
}

// textEvents frames a reply the way providers do: start, deltas, end.
func textEvents(parts ...string) []llm.Event {
	var b strings.Builder
	out := make([]llm.Event, 1, len(parts)+2)
	out[0] = llm.Event{Type: llm.EventTextStart, Index: 0}
	for _, p := range parts {
		b.WriteString(p)
		out = append(out, llm.Event{Type: llm.EventTextDelta, Index: 0, Text: p})
	}
	out = append(out, llm.Event{Type: llm.EventTextEnd, Index: 0, Block: llm.TextBlock{Text: b.String()}})
	return out
}

func textOnly(parts ...string) []llm.Event {
	ev := textEvents(parts...)
	ev = append(ev, doneEvent())
	return ev
}

func doneEvent() llm.Event { return llm.Event{Type: llm.EventDone, StopReason: llm.StopEndTurn} }

// toolCallEvents builds a scripted turn that ends with one tool call.
func toolCallEvents(id, name string) []llm.Event {
	return []llm.Event{
		{Type: llm.EventToolCallStart, Index: 0, ToolCallID: id, ToolName: name},
		{Type: llm.EventToolCallDelta, Index: 0, Text: `{"a":1}`},
		{Type: llm.EventToolCallEnd, Index: 0, Block: llm.ToolCallBlock{
			ID: id, Name: name, Input: json.RawMessage(`{"a":1}`)}},
		doneEvent(),
	}
}

// twoToolCalls frames two parallel calls as distinct blocks in one message.
func twoToolCalls(aID, aName, bID, bName string) []llm.Event {
	return []llm.Event{
		{Type: llm.EventToolCallStart, Index: 0, ToolCallID: aID, ToolName: aName},
		{Type: llm.EventToolCallDelta, Index: 0, Text: `{"a":1}`},
		{Type: llm.EventToolCallEnd, Index: 0, Block: llm.ToolCallBlock{
			ID: aID, Name: aName, Input: json.RawMessage(`{"a":1}`)}},
		{Type: llm.EventToolCallStart, Index: 1, ToolCallID: bID, ToolName: bName},
		{Type: llm.EventToolCallDelta, Index: 1, Text: `{"b":2}`},
		{Type: llm.EventToolCallEnd, Index: 1, Block: llm.ToolCallBlock{
			ID: bID, Name: bName, Input: json.RawMessage(`{"b":2}`)}},
	}
}

// stubTool returns canned results and records executions, block pins the turn in flight.
type stubTool struct {
	name     string
	result   string
	err      error
	parallel bool
	block    chan struct{}
	deferred bool     // schema advertises defer_loading
	added    []string // AddedToolNames its result loads

	mu    sync.Mutex
	calls []ToolCall
}

// callCount reports how many times the tool was executed, safely.
func (t *stubTool) callCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.calls)
}

func (t *stubTool) Name() string { return t.name }

func (t *stubTool) Label(ToolCall) string {
	if t.name != "" {
		return t.name + ": ..."
	}
	return t.name
}
func (t *stubTool) Description() string { return "test tool" }

func (t *stubTool) Schema() llm.ToolSchema {
	return llm.ToolSchema{Name: t.name, Deferred: t.deferred}
}

func (t *stubTool) Mode() ExecutionMode {
	if t.parallel {
		return ModeParallel
	}
	return ModeSerial
}

func (t *stubTool) Close() {}

func (t *stubTool) Execute(ctx context.Context, call ToolCall, _ Output) (ToolResult, error) {
	t.mu.Lock()
	t.calls = append(t.calls, call)
	block := t.block
	err := t.err
	result := t.result
	t.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done(): // an interrupt cancels in-flight tools too
			return ToolResult{}, ctx.Err()
		}
	}
	if err != nil {
		return ToolResult{}, err
	}
	return ToolResult{Content: llm.BlockList{llm.TextBlock{Text: result}}, AddedToolNames: t.added}, nil
}

// mapSet is a simple in-memory tool set.
type mapSet struct {
	tools map[string]Tool
}

func (s *mapSet) Get(name string) (Tool, bool) { t, ok := s.tools[name]; return t, ok }

func (s *mapSet) Schemas() []llm.ToolSchema {
	names := bulk.MapKeysSlice(s.tools)
	slices.Sort(names)
	out := make([]llm.ToolSchema, 0, len(names))
	for _, name := range names {
		out = append(out, s.tools[name].Schema())
	}
	return out
}

func (s *mapSet) Names() []string {
	names := bulk.MapKeysSlice(s.tools)
	slices.Sort(names)
	return names
}

// Snapshot returns s: tests reshape the set between steps, so the live set
// stands in for a capture.
func (s *mapSet) Snapshot() ToolSet { return s }

// toolResults returns the message's tool result blocks in order.
func toolResults(m llm.Message) []llm.ToolResultBlock {
	var out []llm.ToolResultBlock
	for _, blk := range m.Content {
		if trb, ok := blk.(llm.ToolResultBlock); ok {
			out = append(out, trb)
		}
	}
	return out
}

func TestLoopTextOnly(t *testing.T) {
	t.Parallel()

	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: textOnly("hello ", "world")},
	}}
	catch := &resultCatcher{}
	a := newTestAgent(nil, p, catch)

	err := a.Prompt(t.Context(), Input{Text: "hi"})
	require.NoError(t, err)

	assert.Equal(t, llm.StopEndTurn, catch.result.Stop)
	require.Len(t, a.state.Messages, 2) // user echo + assistant reply
	assistant := a.state.Messages[1]
	assert.Equal(t, llm.RoleAssistant, assistant.Role)
	var b strings.Builder
	for _, blk := range assistant.Content {
		if tb, ok := blk.(llm.TextBlock); ok {
			b.WriteString(tb.Text)
		}
	}
	assert.Equal(t, "hello world", b.String())
}

func TestLoopOneToolCall(t *testing.T) {
	t.Parallel()

	tool := &stubTool{name: "bash", result: "ok"}
	set := &mapSet{tools: map[string]Tool{"bash": tool}}
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: toolCallEvents("c1", "bash")},
		{Events: textOnly("done")},
	}}
	catch := &resultCatcher{}
	a := newTestAgent(nil, p, catch)
	a.opts.Tools = set

	err := a.Prompt(t.Context(), Input{Text: "run it"})
	require.NoError(t, err)

	assert.Equal(t, llm.StopEndTurn, catch.result.Stop)
	require.Len(t, tool.calls, 1)
	assert.Equal(t, "bash", tool.calls[0].Name)

	// user echo, assistant tool call, user result, assistant reply
	require.Len(t, a.state.Messages, 4)

	// the streamed assistant turn is stamped with its producing model and stop reason
	turn := a.state.Messages[1]
	assert.Equal(t, llm.RoleAssistant, turn.Role)
	if assert.NotNil(t, turn.Origin) {
		assert.Equal(t, "test", turn.Origin.Model)
	}
	assert.Equal(t, llm.StopEndTurn, turn.Stop) // the fixture's done event carries no tool stop

	resultMsg := a.state.Messages[2]
	assert.Equal(t, llm.RoleUser, resultMsg.Role)
	tb, ok := resultMsg.Content[0].(llm.ToolResultBlock)
	require.True(t, ok)
	assert.Equal(t, "c1", tb.CallID)
	assert.Equal(t, "bash", tb.ToolName) // set at the source for result-name providers
	assert.False(t, tb.IsError)
}

func TestLoopAddedToolNames(t *testing.T) {
	t.Parallel()

	search := &stubTool{name: "search", result: "found", added: []string{"deep"}}
	deep := &stubTool{name: "deep", deferred: true}
	set := &mapSet{tools: map[string]Tool{"search": search, "deep": deep}}
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: toolCallEvents("c1", "search")},
		{Events: textOnly("done")},
	}}
	catch := &resultCatcher{}
	a := newTestAgent(nil, p, catch)
	a.opts.Tools = set

	err := a.Prompt(t.Context(), Input{Text: "load it"})
	require.NoError(t, err)

	// the appended result carries the load point
	resultMsg := a.state.Messages[2]
	tr, ok := resultMsg.Content[0].(llm.ToolResultBlock)
	require.True(t, ok)
	assert.Equal(t, []string{"deep"}, tr.AddedToolNames)

	// the follow-up request offers deep with its deferred flag intact
	reqs := p.Requests()
	require.Len(t, reqs, 2)
	idx := slices.IndexFunc(reqs[1].Tools, func(s llm.ToolSchema) bool { return s.Name == "deep" })
	require.GreaterOrEqual(t, idx, 0)
	assert.True(t, reqs[1].Tools[idx].Deferred)
}

// recordingSet counts live reads and Snapshots separately, so a test can show
// the loop reached the set only through snapshots, beside the one turn-start
// mirror read.
type recordingSet struct {
	ToolSet
	live  atomic.Int32
	snaps atomic.Int32
}

func (r *recordingSet) Get(name string) (Tool, bool)  { r.live.Add(1); return r.ToolSet.Get(name) }
func (r *recordingSet) Schemas() []llm.ToolSchema     { r.live.Add(1); return r.ToolSet.Schemas() }
func (r *recordingSet) Names() []string               { r.live.Add(1); return r.ToolSet.Names() }
func (r *recordingSet) MustSerialize([]ToolCall) bool { r.live.Add(1); return false }
func (r *recordingSet) Snapshot() ToolSet             { r.snaps.Add(1); return r.ToolSet.Snapshot() }

// reshapeTool runs a hook inside Execute, standing in for a mid-turn
// registry reshape.
type reshapeTool struct {
	stubTool
	after func()
}

func (t *reshapeTool) Execute(ctx context.Context, call ToolCall, out Output) (ToolResult, error) {
	t.after()
	return t.stubTool.Execute(ctx, call, out)
}

// advertisedNames returns the tool names req offers, in order.
func advertisedNames(req llm.Request) []string {
	out := make([]string, len(req.Tools))
	for i, s := range req.Tools {
		out[i] = s.Name
	}
	return out
}

func TestLoopOptions(t *testing.T) {
	t.Parallel()

	// every read a step makes goes through Snapshot: the handlers, the header
	// paint and the serial verdict per step. Only the transcript mirror at turn
	// start reads the live set, once.
	t.Run("snapshot_per_step", func(t *testing.T) {
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", parallel: true}}}
		rec := &recordingSet{ToolSet: set}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
			{Events: textOnly("done")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = rec
		a.state.Model.Caps.ParallelTools = true // the batch takes the concurrent path

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))

		assert.Equal(t, int32(1), rec.live.Load())  // the turn-start mirror, nothing else
		assert.Equal(t, int32(2), rec.snaps.Load()) // one per step
		reqs := p.Requests()
		require.Len(t, reqs, 2)
		for _, req := range reqs {
			assert.Equal(t, []string{"bash"}, advertisedNames(req)) // advertised exactly what the step resolved
		}
		assert.Equal(t, []string{"bash"}, a.state.Tools)
	})

	// resolution stays per step: a tool the live set gains mid-turn is offered
	// on the next step's request
	t.Run("registered_midturn_offered_next_step", func(t *testing.T) {
		deep := &stubTool{name: "deep", result: "deep"}
		set := &mapSet{tools: map[string]Tool{}}
		set.tools["search"] = &reshapeTool{stubTool: stubTool{name: "search", result: "found"},
			after: func() { set.tools["deep"] = deep }}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "search")},
			{Events: textOnly("done")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))

		reqs := p.Requests()
		require.Len(t, reqs, 2)
		assert.Equal(t, []string{"search"}, advertisedNames(reqs[0]))
		assert.Equal(t, []string{"deep", "search"}, advertisedNames(reqs[1]))
	})

	// a tool the live set loses still answers its step through the captured
	// handler, since the model was shown it when it called
	t.Run("unregistered_still_executes", func(t *testing.T) {
		set := &mapSet{tools: map[string]Tool{}}
		set.tools["search"] = &reshapeTool{stubTool: stubTool{name: "search", result: "found"},
			after: func() { delete(set.tools, "search") }}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "search")},
			{Events: textOnly("done")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))

		tr, ok := a.state.Messages[2].Content[0].(llm.ToolResultBlock)
		require.True(t, ok)
		assert.False(t, tr.IsError)
		assert.Equal(t, "search", tr.ToolName)
		reqs := p.Requests()
		require.Len(t, reqs, 2)
		assert.Empty(t, advertisedNames(reqs[1])) // gone from the live set, so gone from the next step
	})
}

func TestLoopParallelCalls(t *testing.T) {
	t.Parallel()

	mk := func(name string) *stubTool { return &stubTool{name: name, result: name + ":r", parallel: true} }
	ta, tb := mk("a"), mk("b")
	set := &mapSet{tools: map[string]Tool{"a": ta, "b": tb}}
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: append(twoToolCalls("c1", "a", "c2", "b"), doneEvent())},
		// second model turn after both results
		{Events: textOnly("both")},
	}}
	a := newTestAgent(nil, p, nil)
	a.opts.Tools = set
	a.state.Model.Caps.ParallelTools = true

	err := a.Prompt(t.Context(), Input{Text: "parallel"})
	require.NoError(t, err)

	// results must appear in call order c1 then c2 regardless of completion
	var ids []string
	for _, m := range a.state.Messages {
		if m.Role != llm.RoleUser {
			continue
		}
		for _, blk := range m.Content {
			if tr, ok := blk.(llm.ToolResultBlock); ok {
				ids = append(ids, tr.CallID)
			}
		}
	}
	assert.Equal(t, []string{"c1", "c2"}, ids)
}

func TestLoopToolFailureContinues(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		set      map[string]Tool
		recovery string
	}{
		{"tool_errors", map[string]Tool{"bash": &stubTool{name: "bash", err: errors.New("boom")}}, "recovered"},
		// model calls a tool that is not in the set, loop must keep going
		{"unknown_tool", map[string]Tool{}, "ok"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
				{Events: toolCallEvents("c1", "bash")},
				{Events: textOnly(tc.recovery)},
			}}
			a := newTestAgent(nil, p, nil)
			a.opts.Tools = &mapSet{tools: tc.set}

			err := a.Prompt(t.Context(), Input{Text: "x"})
			require.NoError(t, err)

			resultMsg := a.state.Messages[2]
			tb := resultMsg.Content[0].(llm.ToolResultBlock)
			assert.True(t, tb.IsError) // an erroring tool is a result, not a failure

			// the loop must continue to a second model step with its recovery reply.
			require.Len(t, a.state.Messages, 4) // echo, call, error result, recovery
			tb2, ok := a.state.Messages[3].Content[0].(llm.TextBlock)
			require.True(t, ok)
			assert.Equal(t, tc.recovery, tb2.Text)
		})
	}

	// a tool_use batch with no tools at all must answer every call, not panic
	// in the parallel gate that dereferences the nil set
	t.Run("no_tools", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: append(threeToolCalls(), doneEvent())},
			{Events: textOnly("ok")},
		}}
		a := newTestAgent(nil, p, nil)
		a.state.Model.Caps.ParallelTools = true // the nil set must not reach the gate

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))

		results := toolResults(a.state.Messages[2])
		require.Len(t, results, 3)
		for i, tr := range results {
			assert.True(t, tr.IsError)
			assert.Equal(t, string(rune('1'+i)), tr.CallID) // call order preserved
			tb, ok := tr.Content[0].(llm.TextBlock)
			require.True(t, ok)
			assert.Equal(t, "no tools configured", tb.Text)
		}
	})
}

func TestLoopMalformedArgsFailsCall(t *testing.T) {
	t.Parallel()

	tool := &stubTool{name: "bash", result: "ok"}
	set := &mapSet{tools: map[string]Tool{"bash": tool}}
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: []llm.Event{
			{Type: llm.EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "bash"},
			{Type: llm.EventToolCallDelta, Index: 0, Text: `{"pa`},
			{Type: llm.EventToolCallEnd, Index: 0, Block: llm.ToolCallBlock{
				ID: "c1", Name: "bash", Input: json.RawMessage(`{"pa`)},
				Err: llm.ErrMalformedToolArgs},
			{Type: llm.EventToolCallStart, Index: 1, ToolCallID: "c2", ToolName: "bash"},
			{Type: llm.EventToolCallDelta, Index: 1, Text: `{}`},
			{Type: llm.EventToolCallEnd, Index: 1, Block: llm.ToolCallBlock{
				ID: "c2", Name: "bash", Input: json.RawMessage(`{}`)}},
			doneEvent(),
		}},
		{Events: textOnly("recovered")},
	}}
	a := newTestAgent(nil, p, nil)
	a.opts.Tools = set
	var recorded []llm.Message // OnMessage sees what a session recorder would persist
	a.opts.OnMessage = append(a.opts.OnMessage, func(info MessageInfo) {
		recorded = append(recorded, info.Message)
	})

	require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))
	require.Len(t, tool.calls, 1) // only the valid sibling ran
	assert.Equal(t, "c2", tool.calls[0].ID)

	results := toolResults(a.state.Messages[2])
	require.Len(t, results, 2) // in call order
	assert.True(t, results[0].IsError)
	assert.False(t, results[1].IsError)

	// the failed call's raw bytes ride its error result as evidence, since they
	// cannot persist anywhere else
	tb, ok := results[0].Content[0].(llm.TextBlock)
	require.True(t, ok)
	assert.Contains(t, tb.Text, `{"pa`)

	// the stored call carries {} instead of the raw bytes, so the message marshals
	// and its tool result never orphans on rebuild
	call, ok := a.state.Messages[1].Content[0].(llm.ToolCallBlock)
	require.True(t, ok)
	assert.JSONEq(t, "{}", string(call.Input))
	for _, m := range recorded {
		_, err := json.Marshal(m)
		require.NoError(t, err)
	}

	// the loop continues to the recovery step: the call failed, not the turn
	require.Len(t, a.state.Messages, 4)
	tb, ok = a.state.Messages[3].Content[0].(llm.TextBlock)
	require.True(t, ok)
	assert.Equal(t, "recovered", tb.Text)
}

func TestLoopReusedIndexFailsCall(t *testing.T) {
	t.Parallel()

	// strayEnd frames the boundary's reused-index report: a valid-looking block
	// and valid arguments beside the failure, so the block alone rules nothing out
	strayEnd := func(id, name string) llm.Event {
		return llm.Event{
			Type: llm.EventToolCallEnd, Index: 1, ToolCallID: id, ToolName: name,
			Block: llm.ToolCallBlock{ID: id, Name: name, Input: json.RawMessage(`{"path":"b.go"}`)},
			Err: fmt.Errorf("%w: arguments arrived on index 0 after its call closed, "+
				"with no id or name to attribute them by", llm.ErrReusedToolIndex),
		}
	}

	for _, tc := range []struct {
		name  string
		stray llm.Event
	}{
		// real accumulator shape: fragments no id or name could attribute
		// open an unnamed call, empty id and all
		{"unnamed_stray_call", strayEnd("", "")},
		// contract shape: the failure rides a call the model did name
		{"named_stray_call", strayEnd("call_2", "read")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &stubTool{name: "read", result: "ok"}
			set := &mapSet{tools: map[string]Tool{"read": tool}}
			p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
				{Events: []llm.Event{
					{Type: llm.EventToolCallStart, Index: 0, ToolCallID: "call_1", ToolName: "read"},
					{Type: llm.EventToolCallDelta, Index: 0, Text: `{"path":"a.go"}`},
					{Type: llm.EventToolCallEnd, Index: 0, Block: llm.ToolCallBlock{
						ID: "call_1", Name: "read", Input: json.RawMessage(`{"path":"a.go"}`)}},
					tc.stray,
					doneEvent(),
				}},
				{Events: textOnly("recovered")},
			}}
			a := newTestAgent(nil, p, nil)
			a.opts.Tools = set

			require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))

			require.Len(t, tool.calls, 1) // the failed call never invoked the tool
			assert.Equal(t, "call_1", tool.calls[0].ID)

			results := toolResults(a.state.Messages[2])
			require.Len(t, results, 2) // in call order

			// the valid sibling keeps its normal behavior
			assert.False(t, results[0].IsError)
			assert.Equal(t, "call_1", results[0].CallID)
			sb, ok := results[0].Content[0].(llm.TextBlock)
			require.True(t, ok)
			assert.Equal(t, "ok", sb.Text)

			// answered, never lost: an id still pairs it with its result, and the
			// error names the reuse rather than the arguments
			assert.True(t, results[1].IsError)
			assert.NotEmpty(t, results[1].CallID)
			fb, ok := results[1].Content[0].(llm.TextBlock)
			require.True(t, ok)
			assert.Contains(t, fb.Text, "tool call index reused")
			assert.NotContains(t, fb.Text, "malformed")

			assert.True(t, wellFormed(a.state.Messages))

			// the call failed, not the turn: the loop continues to the recovery step
			require.Len(t, a.state.Messages, 4)
			rb, ok := a.state.Messages[3].Content[0].(llm.TextBlock)
			require.True(t, ok)
			assert.Equal(t, "recovered", rb.Text)
		})
	}
}

func TestLoopRepairsDegenerateCallIDs(t *testing.T) {
	t.Parallel()

	// two calls sharing one id: the second is rewritten before anything sees
	// the message, so both pair with their own result instead of the last one's
	t.Run("duplicate_ids", func(t *testing.T) {
		set := &mapSet{tools: map[string]Tool{
			"a": &stubTool{name: "a", result: "ra"},
			"b": &stubTool{name: "b", result: "rb"},
		}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: append(twoToolCalls("c1", "a", "c1", "b"), doneEvent())},
			{Events: textOnly("done")},
		}}
		rec := &recordingSink{}
		a := newTestAgent(nil, p, rec)
		a.opts.Tools = set

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))
		assert.True(t, wellFormed(a.state.Messages))

		blocks := a.state.Messages[2].Content
		ids := make([]string, 0, len(blocks))
		texts := make([]string, 0, len(blocks))
		for _, blk := range blocks {
			tr, ok := blk.(llm.ToolResultBlock)
			require.True(t, ok)
			ids = append(ids, tr.CallID)
			texts = append(texts, tr.Content[0].(llm.TextBlock).Text)
		}
		require.Len(t, ids, 2)
		assert.Equal(t, "c1", ids[0]) // the first occurrence keeps its id
		assert.NotEqual(t, "c1", ids[1])
		assert.NotEmpty(t, ids[1])
		assert.Equal(t, []string{"ra", "rb"}, texts) // each call keeps its own output

		call, ok := a.state.Messages[1].Content[1].(llm.ToolCallBlock)
		require.True(t, ok)
		assert.Equal(t, ids[1], call.ID) // transcript call matches its result

		assert.Contains(t, rec.calls, "notice:repaired duplicate, missing or reused tool-call ids from the stream")
	})

	// a provider reusing one id on each step: every exchange is distinct
	// history, so the second is renamed before persist and nothing drops out
	// of later requests
	t.Run("reused_across_turns", func(t *testing.T) {
		set := &mapSet{tools: map[string]Tool{"a": &stubTool{name: "a", result: "ra"}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "a")},
			{Events: toolCallEvents("c1", "a")},
			{Events: textOnly("done")},
		}}
		rec := &recordingSink{}
		a := newTestAgent(nil, p, rec)
		a.opts.Tools = set

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))
		assert.True(t, wellFormed(a.state.Messages))

		var callIDs []string
		for _, msg := range a.state.Messages {
			for _, b := range msg.Content {
				if tc, ok := b.(llm.ToolCallBlock); ok {
					callIDs = append(callIDs, tc.ID)
				}
			}
		}
		require.Len(t, callIDs, 2)
		assert.Equal(t, "c1", callIDs[0])   // the first exchange keeps the provider id
		assert.Equal(t, "c1_2", callIDs[1]) // the reuse renamed before anything persisted
		assert.Contains(t, rec.calls, "notice:repaired duplicate, missing or reused tool-call ids from the stream")
	})

	// a call whose id never arrives still executes and gets answered under a
	// synthesized id, instead of running with side effects and vanishing
	t.Run("empty_id", func(t *testing.T) {
		tool := &stubTool{name: "bash", result: "ok"}
		set := &mapSet{tools: map[string]Tool{"bash": tool}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("", "bash")},
			{Events: textOnly("done")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))
		assert.True(t, wellFormed(a.state.Messages))
		require.Len(t, tool.calls, 1)

		call, ok := a.state.Messages[1].Content[0].(llm.ToolCallBlock)
		require.True(t, ok)
		assert.NotEmpty(t, call.ID) // synthesized before the call landed
		tr, ok := a.state.Messages[2].Content[0].(llm.ToolResultBlock)
		require.True(t, ok)
		assert.Equal(t, call.ID, tr.CallID)
		assert.False(t, tr.IsError)
	})
}

func TestLoopMaxSteps(t *testing.T) {
	t.Parallel()

	// a finite cap trips the loop, ending cleanly rather than as an error
	t.Run("step_limit_trips", func(t *testing.T) {
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash"}}}
		// every turn ends with a tool call that produces no text, the loop spins
		var turns []llm.ScriptedTurn
		for i := 0; i < 5; i++ {
			turns = append(turns, llm.ScriptedTurn{Events: toolCallEvents("c", "bash")})
		}
		p := &llm.ScriptedProvider{Turns: turns}
		catch := &resultCatcher{}
		a := newTestAgent(nil, p, catch)
		a.opts.Tools = set
		a.opts.MaxSteps = 3 // small limit for the test

		err := a.Prompt(t.Context(), Input{Text: "x"})
		require.NoError(t, err) // hitting the limit ends cleanly, not as an error
		assert.Equal(t, llm.StopMaxTokens, catch.result.Stop)
		assert.Equal(t, 3, catch.result.Steps)
		assert.True(t, wellFormed(a.state.Messages)) // capped tool_use still answered

		// the cap fills unanswered calls with its own marker, not an interrupt claim
		last := a.state.Messages[len(a.state.Messages)-1]
		trb, ok := last.Content[0].(llm.ToolResultBlock)
		require.True(t, ok)
		assert.True(t, trb.IsError)
		tb := trb.Content[0].(llm.TextBlock)
		assert.Equal(t, StepLimitText, tb.Text)
	})

	// an overflow retry reruns the step without spending any of the cap
	t.Run("overflow_retry_keeps_budget", func(t *testing.T) {
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash"}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Err: llm.ErrContextOverflow},          // retried at step 1
			{Events: toolCallEvents("c1", "bash")}, // step 1's reply
			{Events: textOnly("done")},             // step 2, inside a cap of 2
		}}
		catch := &resultCatcher{}
		a := newTestAgent(nil, p, catch)
		a.opts.Tools = set
		a.opts.MaxSteps = 2
		a.opts.Compact = func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
			return r == CompactOverflow, nil
		}

		err := a.Prompt(t.Context(), Input{Text: "x"})
		require.NoError(t, err)
		assert.Equal(t, llm.StopEndTurn, catch.result.Stop) // never tripped the cap
		assert.Equal(t, 2, catch.result.Steps)
	})

	// a zero MaxSteps (the default) never trips: the loop runs as many steps as the model keeps calling tools
	t.Run("unlimited_by_default", func(t *testing.T) {
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash"}}}
		turns := make([]llm.ScriptedTurn, 0, 6)
		for i := 0; i < 5; i++ { // five tool-call steps would trip any small cap
			turns = append(turns, llm.ScriptedTurn{Events: toolCallEvents("c", "bash")})
		}
		turns = append(turns, llm.ScriptedTurn{Events: textOnly("done")})
		p := &llm.ScriptedProvider{Turns: turns}
		catch := &resultCatcher{}
		a := newTestAgent(nil, p, catch)
		a.opts.Tools = set // MaxSteps stays 0: unlimited

		err := a.Prompt(t.Context(), Input{Text: "x"})
		require.NoError(t, err)
		assert.Equal(t, llm.StopEndTurn, catch.result.Stop) // ran to the natural end
		assert.Equal(t, 6, catch.result.Steps)
	})
}

func TestLoopProviderErrorPropagates(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		turn func(error) llm.ScriptedTurn
	}{
		{"error_mid_stream", func(sentinel error) llm.ScriptedTurn {
			return llm.ScriptedTurn{Events: append(textEvents("partial"),
				llm.Event{Type: llm.EventDone, Err: sentinel})}
		}},
		{"error_before_events", func(sentinel error) llm.ScriptedTurn {
			return llm.ScriptedTurn{Err: sentinel}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sentinel := errors.New("wire failure")
			catch := &resultCatcher{}
			a := newTestAgent(nil,
				&llm.ScriptedProvider{Turns: []llm.ScriptedTurn{tc.turn(sentinel)}}, catch)

			err := a.Prompt(t.Context(), Input{Text: "x"})
			require.ErrorIs(t, err, sentinel)
			assert.Equal(t, sentinel, catch.result.Err)
		})
	}
}

func TestSinkOrderThinkingPrecedesText(t *testing.T) {
	t.Parallel()

	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: []llm.Event{
			{Type: llm.EventThinkingStart, Index: 0},
			{Type: llm.EventThinkingDelta, Text: "hmm"},
			{Type: llm.EventThinkingEnd, Index: 0, Block: llm.ThinkingBlock{Text: "hmm"}},
			// answer text
			{Type: llm.EventTextStart, Index: 1},
			{Type: llm.EventTextDelta, Index: 1, Text: "answer"},
			{Type: llm.EventTextEnd, Index: 1, Block: llm.TextBlock{Text: "answer"}},
			doneEvent(),
		}},
	}}
	sink := &recordingSink{}
	a := newTestAgent(nil, p, sink)

	err := a.Prompt(t.Context(), Input{Text: "x"})
	require.NoError(t, err)

	// EndThinking must precede the first Text delta
	tIdx, endTIdx, textIdx := -1, -1, -1
	for i, c := range sink.calls {
		switch c {
		case "thinking":
			if tIdx < 0 {
				tIdx = i
			}
		case "end_thinking":
			endTIdx = i
		case "text":
			if textIdx < 0 {
				textIdx = i
			}
		}
	}
	assert.Greater(t, endTIdx, tIdx)
	assert.Greater(t, textIdx, endTIdx)
}

func TestReasoningHiddenWhenHideTrue(t *testing.T) {
	t.Parallel()

	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: []llm.Event{
			{Type: llm.EventThinkingStart, Index: 0},
			{Type: llm.EventThinkingDelta, Text: "hmm"},
			{Type: llm.EventThinkingEnd, Index: 0, Block: llm.ThinkingBlock{Text: "hmm"}},
			doneEvent(),
		}},
	}}
	sink := &recordingSink{}
	a := newTestAgent(&State{
		Model:        llm.Model{ID: "test"},
		HideThinking: true,
		Tokens:       tokens.New(llm.Model{ID: "test"}, 0),
	}, p, sink)

	err := a.Prompt(t.Context(), Input{Text: "x"})
	require.NoError(t, err)

	for _, c := range sink.calls {
		assert.NotEqual(t, "thinking", c)
		assert.NotEqual(t, "end_thinking", c)
	}
}

func TestLoopFollowUpRunsAfterTurn(t *testing.T) {
	t.Parallel()

	block := make(chan struct{})
	set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: toolCallEvents("c1", "bash")}, // turn one, blocked on the tool
		{Events: textOnly("after tool")},       // finishes turn one
		{Events: textOnly("reply two")},        // the follow-up's own reply
	}}
	a := newTestAgent(nil, p, nil)
	a.opts.Tools = set

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.Prompt(t.Context(), Input{Text: "one"})
	}()
	require.Eventually(t, func() bool { return a.Running() }, defaultTimeout, pollInterval)

	assert.True(t, a.FollowUp(Input{Text: "two"}))
	close(block) // let turn one finish, the loop then drains the follow-up

	require.NoError(t, <-errCh)
	// turn one: the tool-call assistant message and its closing reply
	// turn two: the follow-up's own reply
	assert.Equal(t, []string{"after tool", "reply two"}, assistantTexts(a.state.Messages))
}

func TestLoopSteerInjectsAtBoundary(t *testing.T) {
	t.Parallel()

	block := make(chan struct{})
	set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: toolCallEvents("c1", "bash")}, // first step calls a tool, blocked
		// the second model call sees the steered message injected at the boundary
		{Events: textOnly("after steer")},
	}}
	sink := &recordingSink{}
	a := newTestAgent(nil, p, sink)
	a.opts.Tools = set

	errCh := make(chan error, 1)
	go func() { errCh <- a.Prompt(t.Context(), Input{Text: "start"}) }()
	require.Eventually(t, func() bool { return a.Running() }, defaultTimeout, pollInterval)

	assert.True(t, a.Steer(Input{Text: "steered!"}))
	// an injected steer with an echo surfaces live (no submission echo) while the typed one stays silent
	assert.True(t, a.Steer(Input{Text: "Allowed with note: keep it", Echo: "Allowed with note: keep it", Injected: true}))
	close(block) // release the tool, the next step boundary drains the steers

	require.NoError(t, <-errCh)
	var foundSteer bool
	for _, m := range a.state.Messages {
		if m.Role == llm.RoleUser && len(m.Content) > 0 {
			if tb, ok := m.Content[0].(llm.TextBlock); ok && strings.Contains(tb.Text, "steered!") {
				foundSteer = true
			}
		}
	}
	assert.True(t, foundSteer)
	live := bulk.SliceFilter(func(c string) bool { return strings.HasPrefix(c, "user:") }, sink.calls)
	assert.Empty(t, live) // no prompt-row echo: injected context paints in its block shape
}

func TestLoopSteerReplayMarkAndEcho(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		in         Input
		wantEcho   []string
		wantMarked bool
	}{
		{"typed_stays_silent_unmarked", Input{Text: "typed"}, []string{}, false},
		{"injected_marked_no_echo", Input{Text: "kickoff", Injected: true}, []string{}, true},
		{"injected_echoes_and_marks", Input{Text: "note", Echo: "note", Injected: true}, []string{"inject:note"}, true},
		{"tool_results_silent_unmarked", Input{Injected: true, Blocks: llm.BlockList{
			llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "out"}}},
		}}, []string{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var infos []MessageInfo
			sink := &recordingSink{}
			p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
			a := newTestAgent(nil, p, sink)
			a.opts.OnMessage = []func(MessageInfo){func(info MessageInfo) { infos = append(infos, info) }}

			err := a.Prompt(t.Context(), tc.in)
			require.NoError(t, err)

			var marked bool
			for _, info := range infos {
				if info.Injected {
					marked = info.Replayed
				}
			}
			assert.Equal(t, tc.wantMarked, marked)
			live := bulk.SliceFilter(func(c string) bool {
				return strings.HasPrefix(c, "user:") || strings.HasPrefix(c, "inject:")
			}, sink.calls)
			assert.Equal(t, tc.wantEcho, live)
		})
	}
}

const (
	defaultTimeout = 2 * time.Second
	pollInterval   = time.Millisecond
)

// userTexts returns the text blocks of every user message in order.
func userTexts(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role != llm.RoleUser {
			continue
		}
		for _, b := range m.Content {
			if tb, ok := b.(llm.TextBlock); ok {
				out = append(out, tb.Text)
			}
		}
	}
	return out
}

// assistantTexts returns the non-empty text blocks of every assistant message.
func assistantTexts(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role != llm.RoleAssistant {
			continue
		}
		for _, b := range m.Content {
			if tb, ok := b.(llm.TextBlock); ok && tb.Text != "" {
				out = append(out, tb.Text)
			}
		}
	}
	return out
}

func TestSteerLeftoverSurvivesErroredTurn(t *testing.T) {
	t.Parallel()

	inStep := make(chan struct{})
	release := make(chan struct{})
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Err: errors.New("wire down")}, // turn one fails once the boundary passed
		{Events: textOnly("recovered")},
	}}
	a := newTestAgent(nil, p, nil)
	held := true // the loop goroutine is the only caller, no lock needed
	a.opts.Compact = func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
		if r != CompactThreshold || !held {
			return false, nil
		}
		held = false
		inStep <- struct{}{}
		<-release
		return false, nil
	}

	errCh := make(chan error, 1)
	go func() { errCh <- a.Prompt(t.Context(), Input{Text: "first"}) }()
	<-inStep // the boundary drain ran, a Steer now outlives the turn

	var delivered bool
	require.True(t, a.Steer(Input{Text: "note", Delivered: func() { delivered = true }}))
	close(release)
	require.Error(t, <-errCh)
	assert.False(t, delivered) // the errored turn never lands it

	// the next prompt leads, the leftover folds in behind it
	require.NoError(t, a.Prompt(t.Context(), Input{Text: "second"}))
	assert.True(t, delivered)
	reqs := p.Requests()
	require.Len(t, reqs, 2)
	// turn one's echo persists, then the new prompt leads and the leftover folds
	// in behind it
	assert.Equal(t, []string{"first", "second", "note"}, userTexts(reqs[1].Messages))
}

func TestLoopHoldInterrupt(t *testing.T) {
	t.Parallel()

	t.Run("lands_nothing", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("late")}}}
		catch := &resultCatcher{}
		a := newTestAgent(nil, p, catch)
		a.opts.AwaitInput = func(context.Context) {
			close(entered)
			<-release
		}

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "held"}) }()
		<-entered

		a.Interrupt()
		close(release)

		require.NoError(t, <-errCh) // an interrupted hold is a clean abort, not a failure
		assert.Equal(t, llm.StopAborted, catch.result.Stop)
		assert.Empty(t, p.Requests())
		assert.Empty(t, a.state.Messages)
	})

	t.Run("delivers_accepted_steer", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("after")}}}
		a := newTestAgent(nil, p, nil)
		a.opts.AwaitInput = func(context.Context) {
			// the follow-up turn the delivered steer starts holds too, but entered
			// already fired for the aborted one
			once.Do(func() { close(entered) })
			<-release
		}

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "held"}) }()
		<-entered

		a.Interrupt() // drops what was queued, running stays true during the unwind
		var delivered bool
		require.True(t, a.Steer(Input{Text: "note", Delivered: func() { delivered = true }}))
		close(release)

		require.NoError(t, <-errCh)
		assert.True(t, delivered)
		reqs := p.Requests()
		require.Len(t, reqs, 1)
		assert.Equal(t, []string{"note"}, userTexts(reqs[0].Messages))
	})
}

func TestLoopStepCompactInterruptAppendsNothing(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("late")}}}
	catch := &resultCatcher{}
	a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
		Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
		Sinks:    []Sink{catch},
		Env:      testEnv,
		Compact: func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
			if r != CompactThreshold {
				return false, nil
			}
			entered <- struct{}{}
			<-release
			return false, nil
		},
	})

	errCh := make(chan error, 1)
	go func() { errCh <- a.Prompt(t.Context(), Input{Text: "x"}) }()
	<-entered

	a.Interrupt()
	close(release)

	require.NoError(t, <-errCh)
	assert.Equal(t, llm.StopAborted, catch.result.Stop)
	// the prompt echo stands, no partial assistant message joins it
	require.Len(t, a.state.Messages, 1)
	assert.Equal(t, llm.RoleUser, a.state.Messages[0].Role)
	assert.Empty(t, p.Requests())
}

func TestLoopAwaitInput(t *testing.T) {
	t.Parallel()

	newAgent := func(p *llm.ScriptedProvider, hold bool, release <-chan struct{}) (*Agent, chan error, <-chan struct{}) {
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok"}}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set
		var entered <-chan struct{}
		if hold {
			started := make(chan struct{})
			entered = started
			// block only at the boundary between the two model calls (after turn one)
			a.opts.AwaitInput = func(ctx context.Context) {
				if len(p.Requests()) != 1 { // step one has no second call to wait behind
					return
				}
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		}
		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "start"}) }()
		return a, errCh, entered
	}

	t.Run("holds_between_calls", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
			{Events: textOnly("after hold")},
		}}
		release := make(chan struct{})
		_, errCh, entered := newAgent(p, true, release)

		// the second model call must not be sent while AwaitInput is held
		<-entered
		assert.Len(t, p.Requests(), 1)

		close(release)
		require.NoError(t, <-errCh)
		require.Len(t, p.Requests(), 2)
	})

	t.Run("cancel_releases", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
			{Events: textOnly("after hold")},
		}}
		release := make(chan struct{})
		a, errCh, entered := newAgent(p, true, release)

		<-entered
		assert.Len(t, p.Requests(), 1)

		a.Interrupt() // cancels the turn context, a held wait releases via ctx.Done
		err := <-errCh
		require.NoError(t, err) // an interrupted hold is a clean abort, not a failure
		assert.Len(t, p.Requests(), 1)
	})
}

func TestInterruptDuringCompaction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		reason CompactReason
		turn   llm.ScriptedTurn
	}{
		{"overflow", CompactOverflow, llm.ScriptedTurn{Err: llm.ErrContextOverflow}},
		{"turn", CompactThreshold, llm.ScriptedTurn{Events: textOnly("hi")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{tc.turn}}
			catch := &resultCatcher{}

			entered := make(chan struct{}, 1)
			a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
				Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
				Sinks:    []Sink{catch},
				Env:      testEnv,
				Compact: func(ctx context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
					if r != tc.reason {
						return false, nil
					}
					entered <- struct{}{}
					<-ctx.Done() // the summariser call blocks until the interrupt
					return false, ctx.Err()
				},
			})

			errCh := make(chan error, 1)
			go func() { errCh <- a.Prompt(t.Context(), Input{Text: "x"}) }()
			require.Eventually(t, func() bool {
				select {
				case <-entered:
					return true
				default:
					return false
				}
			}, defaultTimeout, pollInterval)

			a.Interrupt()

			// an interrupted retry is a clean abort, not a failure
			require.Eventually(t, func() bool {
				select {
				case err := <-errCh:
					return err == nil
				default:
					return false
				}
			}, defaultTimeout, pollInterval)
			assert.Equal(t, llm.StopAborted, catch.result.Stop)
		})
	}
}

func TestBuildRequest(t *testing.T) {
	t.Parallel()

	// a reasoning model with a full context window and an unsupported level
	m := llm.Model{ID: "test", Provider: "p",
		ContextWindow: 200000, MaxOutput: 8000,
		Caps: llm.Capabilities{Dialect: llm.DialectOpenAICompletions, Reasoning: true}}
	st := &State{
		Model:     m,
		Reasoning: llm.ReasoningConfig{Level: llm.LevelMax}, // xhigh/max opt-in -> clamps
		Tokens:    tokens.New(m, 0),
	}
	a := newTestAgent(st, nil, NopSink{})

	t.Run("clamps_level_caps_output", func(t *testing.T) {
		req := a.buildRequest()
		assert.Equal(t, llm.LevelHigh, req.Reasoning.Level) // max clamps down to high
		assert.Positive(t, req.MaxTokens)
	})

	t.Run("max_tokens_respects_the_window", func(t *testing.T) {
		st2 := &State{
			Model:     m,
			Reasoning: llm.ReasoningConfig{Level: llm.LevelHigh},
			Tokens:    tokens.New(m, 0),
		}
		a2 := newTestAgent(st2, nil, NopSink{})
		req := a2.buildRequest()
		assert.LessOrEqual(t, req.MaxTokens, 200000) // never exceeds the window
	})

	t.Run("empty_ledger_full_cap", func(t *testing.T) {
		st3 := &State{
			Model:     m,
			Reasoning: llm.ReasoningConfig{Level: llm.LevelHigh},
			Tokens:    tokens.New(m, 0), // nothing recorded yet
		}
		a3 := newTestAgent(st3, nil, NopSink{})
		req := a3.buildRequest()
		assert.Equal(t, llm.MaxOutputFor(m, 0), req.MaxTokens) // no used tokens -> full window cap
	})

	t.Run("requests_prompt_caching", func(t *testing.T) {
		req := a.buildRequest()
		assert.True(t, req.Cache.Enabled) // providers gate on caps and ignore it when unsupported
	})
}

func TestLoopToolProgressReachesSink(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("line\\n", 200) // escaped newlines, as JSON carries them
	args := `{"path":"notes.go","content":"` + body + `"}`
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: []llm.Event{
			{Type: llm.EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "write"},
			{Type: llm.EventToolCallDelta, Index: 0, Text: args},
			{Type: llm.EventToolCallEnd, Index: 0, ToolCallID: "c1", ToolName: "write",
				Block: llm.ToolCallBlock{ID: "c1", Name: "write", Input: json.RawMessage(args)}},
			doneEvent(),
		}},
		{Events: textOnly("done")},
	}}
	rec := &recordingSink{}
	a := newTestAgent(nil, p, rec)
	a.opts.Tools = &mapSet{tools: map[string]Tool{"write": &stubTool{name: "write", result: "ok"}}}

	require.NoError(t, a.Prompt(t.Context(), Input{Text: "hi"}))

	require.NotEmpty(t, rec.progress)
	first := rec.progress[0]
	assert.Equal(t, "write", first.Name)
	assert.False(t, first.Done)

	last := rec.progress[len(rec.progress)-1]
	assert.True(t, last.Done) // the row is closed when the call completes
	assert.Equal(t, "notes.go", last.Path)
	assert.Equal(t, 200, last.Lines)
	assert.Equal(t, len(args), last.Bytes)
}

// lastUserText returns the newest user text block in the recorded requests.
func lastUserText(p *llm.ScriptedProvider) string {
	reqs := p.Requests()
	if len(reqs) == 0 {
		return ""
	}
	msgs := reqs[len(reqs)-1].Messages
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != llm.RoleUser {
			continue
		}
		for _, b := range msgs[i].Content {
			if tb, ok := b.(llm.TextBlock); ok && tb.Text != "" {
				return tb.Text
			}
		}
	}
	return ""
}

func TestNormalizeInput(t *testing.T) {
	t.Parallel()

	mark := func(in Input) Input {
		if in.Text != "" {
			in.Text = "seen:" + in.Text
		}
		return in
	}

	t.Run("fresh_prompt", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)
		a.opts.NormalizeInput = mark

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "hello"}))
		assert.Equal(t, "seen:hello", lastUserText(p))
	})

	t.Run("steered_midturn", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
			{Events: textOnly("done")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set
		a.opts.NormalizeInput = mark

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "start"}) }()
		require.Eventually(t, func() bool { return a.Running() }, defaultTimeout, pollInterval)

		require.True(t, a.Steer(Input{Text: "hello"}))
		close(block)
		require.NoError(t, <-errCh)
		assert.Equal(t, "seen:hello", lastUserText(p))
	})

	t.Run("follow_up_turn", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
			{Events: textOnly("done")},
			{Events: textOnly("again")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set
		a.opts.NormalizeInput = mark

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "start"}) }()
		require.Eventually(t, func() bool { return a.Running() }, defaultTimeout, pollInterval)

		require.True(t, a.FollowUp(Input{Text: "hello"}))
		close(block)
		require.NoError(t, <-errCh)
		assert.Equal(t, "seen:hello", lastUserText(p))
	})

	t.Run("boundary_hook_input", func(t *testing.T) {
		block := make(chan struct{})
		set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok", block: block}}}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: toolCallEvents("c1", "bash")},
			{Events: textOnly("done")},
		}}
		a := newTestAgent(nil, p, nil)
		a.opts.Tools = set
		a.opts.NormalizeInput = mark

		var mu sync.Mutex
		var pending []Input
		a.opts.OnBoundary = func() []Input {
			mu.Lock()
			defer mu.Unlock()
			out := pending
			pending = nil
			return out
		}

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "x"}) }()
		require.Eventually(t, func() bool { return a.Running() }, defaultTimeout, pollInterval)

		tool := set.tools["bash"].(*stubTool)
		assert.Eventually(t, func() bool { return tool.callCount() >= 1 }, defaultTimeout, pollInterval)
		mu.Lock()
		pending = []Input{{Text: "hello"}}
		mu.Unlock()

		close(block)
		require.NoError(t, <-errCh)
		assert.Equal(t, "seen:hello", lastUserText(p))
	})

	t.Run("prepared_skips", func(t *testing.T) {
		mark := func(in Input) Input {
			in.Text = "seen:" + in.Text
			return in
		}
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)
		a.opts.NormalizeInput = mark

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "hello", Prepared: true}))
		assert.Equal(t, "hello", lastUserText(p))
	})
}

func TestPromptBatch(t *testing.T) {
	t.Parallel()

	t.Run("per_item_provenance", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)
		var marks []bool
		a.opts.OnMessage = append(a.opts.OnMessage, func(mi MessageInfo) {
			if mi.Message.Role == llm.RoleUser && !llm.OnlyToolResults(mi.Message.Content) {
				marks = append(marks, mi.Injected)
			}
		})

		// a mixed batch lands as two rows: the typed prompt and the injected context
		require.NoError(t, a.PromptBatch(t.Context(), []Input{
			{Text: "typed"},
			{Text: "sys", Injected: true},
		}))
		assert.Equal(t, []bool{false, true}, marks)
	})

	t.Run("origin_stamped", func(t *testing.T) {
		// a non-editor origin rides the input onto its appended user message,
		// while injected rows carry none
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)
		var origins []string
		a.opts.OnMessage = append(a.opts.OnMessage, func(mi MessageInfo) {
			if mi.Message.Role == llm.RoleUser && !llm.OnlyToolResults(mi.Message.Content) {
				origins = append(origins, mi.Origin)
			}
		})

		require.NoError(t, a.PromptBatch(t.Context(), []Input{
			{Text: "typed"},
			{Text: "remote", Origin: "controller"},
			{Text: "sys", Injected: true},
		}))
		assert.Equal(t, []string{"", "controller", ""}, origins)
	})
}

func TestStreamBareStopErrorFailsTurn(t *testing.T) {
	t.Parallel()

	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: []llm.Event{
		{Type: llm.EventTextStart, Index: 0},
		{Type: llm.EventTextDelta, Index: 0, Text: "half an answer"},
		{Type: llm.EventDone, StopReason: llm.StopError},
	}}}}
	catch := &resultCatcher{}
	a := newTestAgent(nil, p, catch)

	err := a.Prompt(t.Context(), Input{Text: "x"})
	require.ErrorIs(t, err, llm.ErrStopError)
	assert.Len(t, p.Requests(), 1) // a contract violation never re-requests
	assert.Empty(t, assistantTexts(a.state.Messages))
}

func TestLoopRetriedUsageSpend(t *testing.T) {
	t.Parallel()

	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		failTurn(retryableErr(), []llm.Event{
			{Type: llm.EventUsage, Usage: llm.Usage{Input: 1}}}),
		{Events: append(textOnly("done"),
			llm.Event{Type: llm.EventUsage, Usage: llm.Usage{Input: 10, Output: 2}})},
	}}
	a := newTestAgent(nil, p, nil)
	noWaitAgent(a)

	require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))

	total := a.state.Tokens.Total()
	assert.Equal(t, llm.Usage{Input: 11, Output: 2}, total)
	cs := a.state.Tokens.Context()
	assert.Equal(t, 12, cs.Used)
}

func TestLoopFailedTurnSpendOnly(t *testing.T) {
	t.Parallel()

	boom := errors.New("wire failure")
	usageOnly := []llm.Event{{Type: llm.EventUsage, Usage: llm.Usage{Output: 20}}}
	run := func(turns ...llm.ScriptedTurn) *Agent {
		a := newTestAgent(nil, &llm.ScriptedProvider{Turns: turns}, nil)
		require.Error(t, a.Prompt(t.Context(), Input{Text: "x"}))
		return a
	}

	failed := run(failTurn(boom, usageOnly))
	silent := run(llm.ScriptedTurn{Err: boom}) // same shape, nothing billed

	assert.Equal(t, llm.Usage{Output: 20}, failed.state.Tokens.Total())
	assert.Equal(t, silent.state.Tokens.Context().Used, failed.state.Tokens.Context().Used)
}

func TestLoopFailedStepRetrySpend(t *testing.T) {
	t.Parallel()

	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		failTurn(retryableErr(), []llm.Event{{Type: llm.EventUsage, Usage: llm.Usage{Input: 1}}}),
		failTurn(retryableErr(), []llm.Event{{Type: llm.EventUsage, Usage: llm.Usage{Input: 2}}}),
		failTurn(errors.New("hard stop"), []llm.Event{{Type: llm.EventUsage, Usage: llm.Usage{Output: 4}}}),
	}}
	a := newTestAgent(nil, p, nil)
	a.opts.TurnRetries = 2
	noWaitAgent(a)

	require.Error(t, a.Prompt(t.Context(), Input{Text: "x"}))

	assert.Equal(t, llm.Usage{Input: 3, Output: 4}, a.state.Tokens.Total())
}

func TestLoopIncompleteStopErr(t *testing.T) {
	t.Parallel()

	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: append(textEvents("partial"),
			llm.Event{Type: llm.EventDone, StopReason: llm.StopIncomplete, StopRaw: "content_filter"})},
	}}
	sink := &noticeCatcher{recordingSink: recordingSink{}}
	a := newTestAgent(nil, p, sink)

	err := a.Prompt(t.Context(), Input{Text: "x"})
	require.ErrorIs(t, err, loop.ErrIncomplete)
	assert.Equal(t, llm.StopIncomplete, sink.result.Stop)
	// the partial reply stands, the same contract an interrupt uses
	assert.Equal(t, []string{"partial"}, assistantTexts(a.state.Messages))
	var noticed bool
	for _, c := range sink.calls {
		if strings.HasPrefix(c, "notice:turn failed:") && strings.Contains(c, "content_filter") {
			noticed = true
		}
	}
	assert.True(t, noticed)
}

// noticeCatcher adds the final TurnResult to the recording sink's captures.
type noticeCatcher struct {
	recordingSink
	result TurnResult
}

func (c *noticeCatcher) TurnEnd(r TurnResult) {
	c.result = r
	c.calls = append(c.calls, "turn_end")
}

func TestOverflowRetry(t *testing.T) {
	t.Parallel()

	// a first request too big is compacted then retried successfully
	t.Run("retries_after_compact", func(t *testing.T) {
		var reasons []CompactReason
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Err: llm.ErrContextOverflow},   // first request is too big
			{Events: textOnly("recovered")}, // the compacted retry succeeds
		}}
		catch := &resultCatcher{}
		a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
			Sinks:    []Sink{catch},
			Env:      testEnv,
			Compact: func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
				reasons = append(reasons, r)
				return r == CompactOverflow, nil // the overflow retry needs a change
			},
		})

		err := a.Prompt(t.Context(), Input{Text: "big"})
		require.NoError(t, err)
		assert.Equal(t, 1, catch.result.Steps) // the retry did not consume a step
		// the turn's first occasion asks, the overflow retry fires mid-turn, then
		// the rebuilt step asks at its own boundary.
		assert.Equal(t, []CompactReason{
			CompactThreshold, CompactOverflow, CompactStep,
		}, reasons)

		// the retried response landed as the assistant reply
		var sb strings.Builder
		for _, m := range a.state.Messages {
			if m.Role != llm.RoleAssistant {
				continue
			}
			for _, b := range m.Content {
				if tb, ok := b.(llm.TextBlock); ok {
					sb.WriteString(tb.Text)
				}
			}
		}
		assert.Equal(t, "recovered", sb.String())
	})

	// still overflowing after one compaction fails the turn
	t.Run("retries_at_most_once", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Err: llm.ErrContextOverflow},
			{Err: llm.ErrContextOverflow}, // still overflowing after one compaction
		}}
		var calls int
		a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
			Env:      testEnv,
			Compact: func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
				if r == CompactOverflow {
					calls++
				}
				return r == CompactOverflow, nil
			},
		})

		err := a.Prompt(t.Context(), Input{Text: "big"})
		require.ErrorIs(t, err, llm.ErrContextOverflow)
		assert.Equal(t, 1, calls) // one overflow retry per turn, then it fails
	})

	// with no compact hook wired the overflow fails the turn outright
	t.Run("no_hook_fails_turn", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Err: llm.ErrContextOverflow}}}
		a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
			Env:      testEnv,
		})
		err := a.Prompt(t.Context(), Input{Text: "big"})
		require.ErrorIs(t, err, llm.ErrContextOverflow)
	})

	// the abandoned attempt books as retry spend, so the turn's landed usage is
	// the final attempt's bill alone, and the waste rides RetryUsage into the
	// ledger's wasted total
	t.Run("abandoned_attempt_is_retry_spend", func(t *testing.T) {
		overflow := (&llm.APIError{Provider: "test", Status: 400}).Overflow()
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
			{Events: []llm.Event{ // billed, then rejected as oversized
				{Type: llm.EventUsage, Usage: llm.Usage{Input: 111}},
				{Type: llm.EventDone, Err: overflow},
			}},
			{Events: append([]llm.Event{{Type: llm.EventUsage, Usage: llm.Usage{Input: 22}}},
				textOnly("recovered")...)}, // the compacted retry succeeds
		}}
		catch := &resultCatcher{}
		a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
			Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
			Sinks:    []Sink{catch},
			Env:      testEnv,
			Compact: func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
				return r == CompactOverflow, nil
			},
		})

		require.NoError(t, a.Prompt(t.Context(), Input{Text: "big"}))
		assert.Equal(t, llm.Usage{Input: 22}, catch.result.Usage) // the attempt that landed
		// both bills reached the ledger: the landed response plus the retry waste
		assert.Equal(t, llm.Usage{Input: 133}, a.state.Tokens.Total())
	})
}

func TestThresholdHookAtTurnBoundary(t *testing.T) {
	t.Parallel()

	var reasons []CompactReason
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("hi")}}}
	a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
		Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
		Env:      testEnv,
		Compact: func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
			reasons = append(reasons, r)
			return false, nil // below threshold, nothing to do
		},
	})

	require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))
	assert.Equal(t, []CompactReason{CompactThreshold}, reasons)
}

func TestTurnBoundaryFiresOnErroredTurn(t *testing.T) {
	t.Parallel()

	var reasons []CompactReason
	var boundaries int
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Err: llm.ErrContextOverflow}}}
	a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
		Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
		Env:      testEnv,
		Compact: func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
			reasons = append(reasons, r)
			return false, nil
		},
		TurnBoundary: func() { boundaries++ },
	})

	err := a.Prompt(t.Context(), Input{Text: "x"})
	require.ErrorIs(t, err, llm.ErrContextOverflow)
	assert.Equal(t, 1, boundaries) // the boundary re-arms per-turn state before the gate
	assert.Equal(t, []CompactReason{CompactThreshold, CompactOverflow}, reasons)
}

func TestStepHookAtEveryStepBoundary(t *testing.T) {
	t.Parallel()

	var reasons []CompactReason
	set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok"}}}
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: toolCallEvents("c1", "bash")},
		{Events: toolCallEvents("c2", "bash")},
		{Events: textOnly("done")},
	}}
	a := New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
		Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
		Env:      testEnv,
		Tools:    set,
		Compact: func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
			reasons = append(reasons, r)
			return false, nil
		},
	})

	require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))
	assert.Equal(t, []CompactReason{
		CompactThreshold, CompactStep, CompactStep,
	}, reasons)
}

func TestStepHookReducesContextMidTurn(t *testing.T) {
	t.Parallel()

	var a *Agent
	set := &mapSet{tools: map[string]Tool{"bash": &stubTool{name: "bash", result: "ok"}}}
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{
		{Events: toolCallEvents("c1", "bash")},
		{Events: textOnly("done")},
	}}
	var swapped bool
	a = New(&State{Model: llm.Model{ID: "test"}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}, Options{
		Provider: func(llm.Model) (llm.Provider, error) { return p, nil },
		Env:      testEnv,
		Tools:    set,
		Compact: func(_ context.Context, _ loop.Transcript, r CompactReason) (bool, error) {
			if r != CompactStep || swapped || len(a.state.Messages) == 0 {
				return false, nil
			}
			// WithState refuses on the turn goroutine, the compactor writes directly
			assert.False(t, a.WithState(func(*State) {}))
			a.state.Messages = []llm.Message{llm.Text(llm.RoleUser, "<summary>")}
			swapped = true
			return true, nil
		},
	})

	require.NoError(t, a.Prompt(t.Context(), Input{Text: "x"}))
	require.True(t, swapped)
	require.NotEmpty(t, a.state.Messages)
	assert.Equal(t, "<summary>", firstText(a.state.Messages[0]))
}

// firstText returns m's first text block, or "" when it carries none.
func firstText(m llm.Message) string {
	for _, b := range m.Content {
		if tb, ok := b.(llm.TextBlock); ok {
			return tb.Text
		}
	}
	return ""
}
