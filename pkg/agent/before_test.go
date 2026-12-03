package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/jentfoo/ajent/sdk/llm"
	sdktokens "github.com/jentfoo/ajent/sdk/tokens"
)

func TestInputBeforeAppendedAheadOfText(t *testing.T) {
	t.Parallel()

	var seen []llm.Message
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
	a := newTestAgent(nil, p, nil)
	a.opts.OnMessage = []func(MessageInfo){func(info MessageInfo) { seen = append(seen, info.Message) }}

	before := []MessageInfo{
		{Message: llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{llm.ToolCallBlock{
			ID: "c1", Name: "bash", Input: json.RawMessage(`{"command":"echo hi"}`),
		}}}},
		{Message: llm.Message{Role: llm.RoleUser, Content: llm.BlockList{llm.ToolResultBlock{
			CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "hi"}},
		}}}},
	}
	err := a.Prompt(t.Context(), Input{Before: before, Text: "what was that?"})
	require.NoError(t, err)

	// before pair, then the user text, then the assistant reply
	require.Len(t, seen, 4)
	assert.Equal(t, llm.RoleAssistant, seen[0].Role) // staged tool call
	assert.Equal(t, llm.RoleUser, seen[1].Role)      // staged tool result
	assert.Equal(t, llm.RoleUser, seen[2].Role)      // the user's actual text
	tb, ok := seen[2].Content[0].(llm.TextBlock)
	require.True(t, ok)
	assert.Equal(t, "what was that?", tb.Text)
}

func TestInputAfter(t *testing.T) {
	t.Parallel()

	// after messages land behind the typed text and stay injected
	t.Run("appended_behind_text", func(t *testing.T) {
		var seen []MessageInfo
		var order []string
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)
		a.opts.OnMessage = []func(MessageInfo){func(info MessageInfo) { seen = append(seen, info) }}

		after := func(context.Context) []llm.Message {
			order = append(order, "after")
			return []llm.Message{
				{Role: llm.RoleAssistant, Content: llm.BlockList{llm.ToolCallBlock{
					ID: "ref-1-a.go", Name: "read", Input: json.RawMessage(`{"path":"a.go"}`),
				}}},
				{Role: llm.RoleUser, Content: llm.BlockList{llm.ToolResultBlock{
					CallID: "ref-1-a.go", Content: llm.BlockList{llm.TextBlock{Text: "package a"}},
				}}},
			}
		}
		err := a.Prompt(t.Context(), Input{
			Text:      "explain @a.go",
			After:     after,
			Delivered: func() { order = append(order, "delivered") },
			Settled:   func() { order = append(order, "settled") },
		})
		require.NoError(t, err)

		// the user text, then its reads, then the assistant reply
		require.Len(t, seen, 4)
		tb, ok := seen[0].Message.Content[0].(llm.TextBlock)
		require.True(t, ok)
		assert.Equal(t, "explain @a.go", tb.Text)
		assert.False(t, seen[0].Injected)
		assert.Equal(t, llm.RoleAssistant, seen[1].Message.Role)
		assert.Equal(t, llm.RoleUser, seen[2].Message.Role)
		assert.True(t, seen[1].Injected)
		assert.True(t, seen[2].Injected)
		// the echo lands with the message so the reads render under it, and the
		// reserve is released only once they have been accounted
		assert.Equal(t, []string{"delivered", "after", "settled"}, order)
	})

	// an After-only input still lands its messages without any typed text
	t.Run("only_still_lands", func(t *testing.T) {
		var seen []llm.Message
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)
		a.opts.OnMessage = []func(MessageInfo){func(info MessageInfo) { seen = append(seen, info.Message) }}

		err := a.Prompt(t.Context(), Input{After: func(context.Context) []llm.Message {
			return []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{llm.TextBlock{Text: "ctx"}}}}
		}})
		require.NoError(t, err)

		require.Len(t, seen, 2)
		tb, ok := seen[0].Content[0].(llm.TextBlock)
		require.True(t, ok)
		assert.Equal(t, "ctx", tb.Text)
	})
}

func TestInputBeforeMarkedInjected(t *testing.T) {
	t.Parallel()

	var infos []MessageInfo
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
	a := newTestAgent(nil, p, nil)
	a.opts.OnMessage = []func(MessageInfo){func(info MessageInfo) { infos = append(infos, info) }}

	before := []MessageInfo{
		{Message: llm.Message{Role: llm.RoleUser,
			Content: llm.BlockList{llm.TextBlock{Text: "User Ran: echo hi"}}}, Replayed: true},
	}
	err := a.Prompt(t.Context(), Input{Before: before, Text: "next?"})
	require.NoError(t, err)

	// the Before message and the typed prompt both land, only the former is injected
	var gotInjected *MessageInfo
	for i := range infos {
		tb, ok := infos[i].Message.Content[0].(llm.TextBlock)
		if ok && strings.Contains(tb.Text, "User Ran: echo hi") {
			gotInjected = &infos[i]
		}
	}
	require.NotNil(t, gotInjected)
	assert.True(t, gotInjected.Injected)
	assert.True(t, gotInjected.Replayed) // the mark survives appendSteer stamping Injected
}

func TestInputBeforeOnlyFiresDelivery(t *testing.T) {
	t.Parallel()

	before := []MessageInfo{
		{Message: llm.Message{Role: llm.RoleUser,
			Content: llm.BlockList{llm.TextBlock{Text: "User Ran: echo hi"}}}},
	}

	t.Run("prompt_batch_tail", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)
		var delivered, settled bool
		err := a.PromptBatch(t.Context(), []Input{
			{Text: "go"},
			{Before: before, Delivered: func() { delivered = true }, Settled: func() { settled = true }},
		})
		require.NoError(t, err)
		assert.True(t, delivered)
		assert.True(t, settled)

		// the Before lands and no blank user turn rides along for the bare input
		require.Len(t, a.state.Messages, 3)
		for _, m := range a.state.Messages {
			assert.NotEmpty(t, m.Content)
		}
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

		errCh := make(chan error, 1)
		go func() { errCh <- a.Prompt(t.Context(), Input{Text: "start"}) }()
		require.Eventually(t, func() bool { return a.Running() }, defaultTimeout, pollInterval)
		// wait past the pre-start steer fold so the steer drains at the boundary
		require.Eventually(t, func() bool { return len(p.Requests()) == 1 }, defaultTimeout, pollInterval)

		var delivered, settled bool
		assert.True(t, a.Steer(Input{
			Before:    before,
			Delivered: func() { delivered = true },
			Settled:   func() { settled = true },
		}))
		close(block)
		require.NoError(t, <-errCh)
		assert.True(t, delivered)
		assert.True(t, settled)

		// echo, tool call, tool result, the Before message, then the reply
		require.Len(t, a.state.Messages, 5)
		tb, ok := a.state.Messages[3].Content[0].(llm.TextBlock)
		require.True(t, ok)
		assert.Equal(t, "User Ran: echo hi", tb.Text)
	})

	// a Before-only batch head pops first, so it must fold into the turn the
	// following text starts rather than streaming one over staged context alone
	t.Run("batch_head_folds_not_starts", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)
		var delivered, settled bool
		err := a.PromptBatch(t.Context(), []Input{
			{Before: before, Delivered: func() { delivered = true }, Settled: func() { settled = true }},
			{Text: "next"},
		})
		require.NoError(t, err)
		assert.True(t, delivered)
		assert.True(t, settled)

		// one turn: the Before lands, then the typed prompt, then the reply
		reqs := p.Requests()
		require.Len(t, reqs, 1)
		var texts []string
		for _, m := range reqs[0].Messages {
			if m.Role != llm.RoleUser {
				continue
			}
			for _, b := range m.Content {
				if tb, ok := b.(llm.TextBlock); ok {
					texts = append(texts, tb.Text)
				}
			}
		}
		assert.Equal(t, []string{"User Ran: echo hi", "next"}, texts)
	})

	// framing with no message behind it still lands, no turn streams over it
	t.Run("framing_alone_needs_no_turn", func(t *testing.T) {
		p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
		a := newTestAgent(nil, p, nil)
		var delivered, settled bool
		err := a.Prompt(t.Context(), Input{
			Before: before, Delivered: func() { delivered = true }, Settled: func() { settled = true },
		})
		require.NoError(t, err)
		assert.True(t, delivered)
		assert.True(t, settled)

		assert.Empty(t, p.Requests())
		require.Len(t, a.state.Messages, 1)
		tb, ok := a.state.Messages[0].Content[0].(llm.TextBlock)
		require.True(t, ok)
		assert.Equal(t, "User Ran: echo hi", tb.Text)
	})
}

func TestNewOutputForwardsToSink(t *testing.T) {
	t.Parallel()

	sink := &recordingSink{}
	out := NewOutput(sink, "c1")

	_, err := out.Write([]byte("hello"))
	require.NoError(t, err)
	out.Diff("a.go", "before", "after")

	// writes stream as tool output, then the diff lands after it.
	assert.Equal(t, []string{"tool_output", "diff"}, sink.calls)
}

// the submit reserve must outlive Delivered so pending reads never dip the token bar
func TestInputSettledSeesReadsAccounted(t *testing.T) {
	t.Parallel()

	model := llm.Model{ID: "test", ContextWindow: 100000}
	ledger := tokens.New(model)
	p := &llm.ScriptedProvider{Turns: []llm.ScriptedTurn{{Events: textOnly("ok")}}}
	a := newTestAgent(&State{Model: model, Tokens: ledger}, p, nil)

	read := llm.Message{Role: llm.RoleUser, Content: llm.BlockList{llm.ToolResultBlock{
		CallID: "ref-1-a.go", Content: llm.BlockList{llm.TextBlock{Text: strings.Repeat("x", 8000)}},
	}}}
	reserve := sdktokens.EstimateMessages([]llm.Message{read})
	ledger.SetSubmit(reserve) // the host holds the reads' tokens from submit

	var atDelivered, afterRelease int
	err := a.Prompt(t.Context(), Input{
		Text:      "explain @a.go",
		After:     func(context.Context) []llm.Message { return []llm.Message{read} },
		Delivered: func() { atDelivered = ledger.Context().Used },
		Settled: func() {
			ledger.SetSubmit(0)
			afterRelease = ledger.Context().Used
		},
	})
	require.NoError(t, err)

	require.NotZero(t, atDelivered)
	// releasing the reserve must not take the bar below where delivery left it:
	// pending has to have grown to cover the reads first
	assert.GreaterOrEqual(t, afterRelease, atDelivered)
}
