package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	// stampedModel is a request target, so MessageFor can stamp its origin.
	stampedModel := Model{Provider: "p", ID: "m1",
		Caps: Capabilities{Dialect: DialectOpenAICompletions}}

	t.Run("text_reply", func(t *testing.T) {
		events := []Event{
			{Type: EventMessageStart, Meta: &StreamMeta{Model: "m1", RequestID: "req1"}},
			{Type: EventTextStart, Index: 0},
			{Type: EventTextDelta, Index: 0, Text: "Hi"},
			{Type: EventTextEnd, Index: 0, Block: TextBlock{Text: "Hi"}},
			{Type: EventUsage, Usage: Usage{Input: 5, Output: 1}},
			{Type: EventDone, StopReason: StopEndTurn},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}},
			Request{Model: stampedModel})
		require.NoError(t, err)

		assert.Equal(t, BlockList{TextBlock{Text: "Hi"}}, c.Message.Content)
		assert.Equal(t, StopEndTurn, c.Message.Stop) // the message agrees with the completion
		assert.Equal(t, c.Stop, c.Message.Stop)
		assert.Equal(t, &Origin{Provider: "p", Dialect: DialectOpenAICompletions, Model: "m1"},
			c.Message.Origin)
		assert.Equal(t, Usage{Input: 5, Output: 1}, c.Usage)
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
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}},
			Request{Model: stampedModel})
		require.NoError(t, err) // the caller decides what a MaxTokens stop means

		assert.Equal(t, BlockList{TextBlock{Text: "partial"}}, c.Message.Content)
		assert.Equal(t, StopMaxTokens, c.Stop)
		assert.Equal(t, StopMaxTokens, c.Message.Stop) // carried on both
	})

	t.Run("malformed_tool_call_fails_the_call_not_the_turn", func(t *testing.T) {
		events := []Event{
			{Type: EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "read"},
			{Type: EventToolCallDelta, Index: 0, Text: `{"pa`},
			{Type: EventToolCallEnd, Index: 0, ToolCallID: "c1", ToolName: "read",
				Block: ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"pa`)},
				Err:   fmt.Errorf("%w: unexpected end of JSON input", ErrMalformedToolArgs)},
			{Type: EventDone, StopReason: StopToolUse},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}}, Request{})
		require.NoError(t, err) // the caller decides what to answer the call with

		assert.Equal(t, BlockList{
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"pa`)},
		}, c.Message.Content) // the raw bytes ride the message
		assert.Equal(t, StopToolUse, c.Message.Stop) // the turn still ended cleanly
		require.Len(t, c.CallErrors, 1)
		ce := c.CallErrors[0]
		assert.Equal(t, "c1", ce.CallID)
		assert.Equal(t, "read", ce.Name)
		assert.ErrorIs(t, ce.Err, ErrMalformedToolArgs)
	})

	t.Run("stop_raw_flows_through", func(t *testing.T) {
		events := []Event{
			{Type: EventTextStart, Index: 0},
			{Type: EventDone, StopReason: StopIncomplete, StopRaw: "content_filter"},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}}, Request{})
		require.NoError(t, err)

		assert.Equal(t, StopIncomplete, c.Stop)
		assert.Equal(t, "content_filter", c.StopRaw)
	})

	t.Run("zero_model_leaves_origin_nil", func(t *testing.T) {
		events := []Event{
			{Type: EventTextStart, Index: 0},
			{Type: EventDone, StopReason: StopEndTurn},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}}, Request{})
		require.NoError(t, err)

		assert.Nil(t, c.Message.Origin)
		assert.Equal(t, StopEndTurn, c.Message.Stop) // the stop reason is independent of the model
	})

	t.Run("stop_error_without_err_fails", func(t *testing.T) {
		// a conforming provider sets both on EventDone; a bare StopError would
		// otherwise return a success whose message Prepare drops wholesale
		events := []Event{
			{Type: EventTextStart, Index: 0},
			{Type: EventUsage, Usage: Usage{Input: 5, Output: 1}},
			{Type: EventDone, StopReason: StopError},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}}, Request{})
		require.ErrorIs(t, err, ErrStopError)

		assert.Equal(t, StopError, c.Stop)
		assert.Equal(t, StopError, c.Message.Stop)           // the message agrees with the completion
		assert.Equal(t, Usage{Input: 5, Output: 1}, c.Usage) // what was billed before the failure
	})

	t.Run("stop_error_with_err_returns_it", func(t *testing.T) {
		want := errors.New("mid stream failure")
		events := []Event{
			{Type: EventTextStart, Index: 0},
			{Type: EventDone, StopReason: StopError, Err: want},
		}
		c, err := Complete(t.Context(), &fixedStreamProvider{st: &SliceStream{Events: events}}, Request{})
		require.ErrorIs(t, err, want)

		assert.Equal(t, StopError, c.Stop)
		assert.Equal(t, StopError, c.Message.Stop)
	})

	t.Run("mid_stream_failure_keeps_partial", func(t *testing.T) {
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

		assert.Equal(t, BlockList{TextBlock{Text: "half"}}, c.Message.Content) // the partial reply survives
		assert.Equal(t, Usage{Input: 7, Output: 2}, c.Usage)                   // what the failed call billed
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
		assert.Equal(t, StopAborted, got.c.Message.Stop) // the cancel reads as aborted
	})
}
