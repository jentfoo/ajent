package llm

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockingStream blocks in Next until Close, so a test proves cancellation
// unblocks a blocked read rather than draining it.
type blockingStream struct {
	once sync.Once
	done chan struct{}
}

func newBlockingStream() *blockingStream {
	return &blockingStream{done: make(chan struct{})}
}

func (s *blockingStream) Next() (Event, bool) {
	<-s.done
	return Event{}, false
}

func (s *blockingStream) Err() error { return nil }

func (s *blockingStream) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

func TestComplete(t *testing.T) {
	t.Parallel()

	t.Run("text_reply", func(t *testing.T) {
		events := []Event{
			{Type: EventMessageStart, Meta: &StreamMeta{Model: "m1", RequestID: "req1"}},
			{Type: EventTextStart, Index: 0},
			{Type: EventTextDelta, Index: 0, Text: "Hi"},
			{Type: EventTextEnd, Index: 0, Block: TextBlock{Text: "Hi"}},
			{Type: EventUsage, Usage: Usage{Input: 5, Output: 1}},
			{Type: EventDone, StopReason: StopEndTurn},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}}, Request{})
		require.NoError(t, err)

		assert.Equal(t, Message{Role: RoleAssistant, Content: BlockList{TextBlock{Text: "Hi"}}}, c.Message)
		assert.Equal(t, Usage{Input: 5, Output: 1}, c.Usage)
		assert.Equal(t, StopEndTurn, c.Stop)
		assert.Equal(t, StreamMeta{Model: "m1", RequestID: "req1"}, c.Meta)
	})

	t.Run("tool_calls_end_turn", func(t *testing.T) {
		events := []Event{
			{Type: EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "read"},
			{Type: EventToolCallDelta, Index: 0, Text: `{"path":"main.go"}`},
			{Type: EventToolCallEnd, Index: 0, ToolCallID: "c1", ToolName: "read",
				Block: ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"main.go"}`)}},
			{Type: EventUsage, Usage: Usage{Input: 9, Output: 4}},
			{Type: EventDone, StopReason: StopEndTurn},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}}, Request{})
		require.NoError(t, err)

		assert.Equal(t, BlockList{
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"main.go"}`)},
		}, c.Message.Content)
		assert.Equal(t, StopEndTurn, c.Stop)
	})

	t.Run("max_tokens_returns_partial_message", func(t *testing.T) {
		events := []Event{
			{Type: EventTextStart, Index: 0},
			{Type: EventTextDelta, Index: 0, Text: "partial"},
			{Type: EventTextEnd, Index: 0, Block: TextBlock{Text: "partial"}},
			{Type: EventUsage, Usage: Usage{Input: 3, Output: 1}},
			{Type: EventDone, StopReason: StopMaxTokens},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}}, Request{})
		require.NoError(t, err) // the caller decides what a MaxTokens stop means

		assert.Equal(t, BlockList{TextBlock{Text: "partial"}}, c.Message.Content)
		assert.Equal(t, StopMaxTokens, c.Stop)
	})

	t.Run("mid_stream_failure_zeroes_message", func(t *testing.T) {
		drainErr := errors.New("connection reset")
		events := []Event{
			{Type: EventTextStart, Index: 0},
			{Type: EventTextDelta, Index: 0, Text: "half"},
			{Type: EventUsage, Usage: Usage{Input: 7, Output: 2}},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{
			st: &SliceStream{Events: events, Error: drainErr},
		}, Request{})
		require.ErrorIs(t, err, drainErr)

		assert.Zero(t, c.Message)                            // partial text is never returned as an answer
		assert.Equal(t, Usage{Input: 7, Output: 2}, c.Usage) // what the failed call billed
	})

	t.Run("cancelled_context_never_opens", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		p := &ScriptedProvider{Turns: []ScriptedTurn{{}}}

		c, err := Complete(ctx, p, Request{})
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, c.Message)
		assert.Zero(t, c.Usage) // nothing streamed, so nothing was billed
	})

	t.Run("cancel_unblocks_next", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		type outcome struct {
			c   Completion
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			c, err := Complete(ctx, &fixedStreamProvider{st: newBlockingStream()}, Request{})
			done <- outcome{c, err}
		}()
		cancel()

		got := <-done
		require.ErrorIs(t, got.err, context.Canceled)
		assert.Zero(t, got.c.Message)
	})
}
