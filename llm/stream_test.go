package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Accumulate drains s and returns the assembled assistant message. Test helper:
// production drives an Accumulator directly when it also needs each event.
func Accumulate(s Stream) (Message, Usage, error) {
	var a Accumulator
	for ev, ok := s.Next(); ok; ev, ok = s.Next() {
		a.Add(ev)
	}
	err := s.Err()
	if err == nil {
		err = a.Err()
	}
	return a.Message(), a.Usage(), err
}

// textTurn is a complete assistant turn with thinking, text and one tool call.
func textTurn() []Event {
	return []Event{
		{Type: EventMessageStart, Meta: &StreamMeta{Model: "m1", RequestID: "req1"}},
		{Type: EventThinkingStart, Index: 0},
		{Type: EventThinkingDelta, Index: 0, Text: "pon"},
		{Type: EventThinkingDelta, Index: 0, Text: "dering"},
		{Type: EventThinkingEnd, Index: 0, Block: ThinkingBlock{Text: "pondering", Signature: "sig"}},
		{Type: EventTextStart, Index: 1},
		{Type: EventTextDelta, Index: 1, Text: "Chec"},
		{Type: EventTextDelta, Index: 1, Text: "king"},
		{Type: EventTextEnd, Index: 1, Block: TextBlock{Text: "Checking"}},
		{Type: EventToolCallStart, Index: 2, ToolCallID: "c1", ToolName: "read"},
		{Type: EventToolCallDelta, Index: 2, Text: `{"pa`},
		{Type: EventToolCallDelta, Index: 2, Text: `th":"main.go"}`},
		{Type: EventToolCallEnd, Index: 2, ToolCallID: "c1", ToolName: "read",
			Block: ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"main.go"}`)}},
		{Type: EventUsage, Usage: Usage{Input: 100, Output: 5}},
		{Type: EventUsage, Usage: Usage{Input: 412, Output: 37, CacheRead: 8}},
		{Type: EventDone, StopReason: StopToolUse},
	}
}

func TestAccumulate(t *testing.T) {
	t.Parallel()

	t.Run("full_turn", func(t *testing.T) {
		msg, usage, err := Accumulate(&SliceStream{Events: textTurn()})
		require.NoError(t, err)

		assert.Equal(t, RoleAssistant, msg.Role)
		assert.Equal(t, BlockList{
			ThinkingBlock{Text: "pondering", Signature: "sig"},
			TextBlock{Text: "Checking"},
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"main.go"}`)},
		}, msg.Content)
		assert.Equal(t, Usage{Input: 412, Output: 37, CacheRead: 8}, usage) // last wins
	})

	t.Run("empty_stream", func(t *testing.T) {
		msg, usage, err := Accumulate(&SliceStream{})
		require.NoError(t, err)
		assert.Equal(t, Message{Role: RoleAssistant}, msg)
		assert.Zero(t, usage)
	})

	t.Run("stream_error_surfaces", func(t *testing.T) {
		want := errors.New("boom")
		_, _, err := Accumulate(&SliceStream{Events: textTurn(), Error: want})
		assert.ErrorIs(t, err, want)
	})

	t.Run("done_error_surfaces", func(t *testing.T) {
		want := errors.New("mid stream")
		_, _, err := Accumulate(&SliceStream{Events: []Event{
			{Type: EventTextStart, Index: 0},
			{Type: EventDone, StopReason: StopError, Err: want},
		}})
		assert.ErrorIs(t, err, want)
	})

	t.Run("aborted_keeps_partial_blocks", func(t *testing.T) {
		evs := textTurn()[:8] // cut before the text end event
		msg, _, err := Accumulate(&SliceStream{Events: evs})
		require.NoError(t, err)

		assert.Equal(t, BlockList{
			ThinkingBlock{Text: "pondering", Signature: "sig"},
			TextBlock{Text: "Checking"},
		}, msg.Content)
	})

	t.Run("aborted_tool_args_normalize", func(t *testing.T) {
		msg, _, err := Accumulate(&SliceStream{Events: []Event{
			{Type: EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "read"},
			{Type: EventToolCallDelta, Index: 0, Text: `{"pa`},
		}})
		require.NoError(t, err)

		require.Len(t, msg.Content, 1)
		call, ok := msg.Content[0].(ToolCallBlock)
		require.True(t, ok)
		assert.JSONEq(t, `{}`, string(call.Input)) // unparseable partial is not passed on
	})

	t.Run("scrambled_ends_keep_stream_order", func(t *testing.T) {
		// parallel tool calls can finish streaming out of order; the message must
		// still read as the model emitted it, or dispatch pairs results by race
		msg, _, err := Accumulate(&SliceStream{Events: []Event{
			{Type: EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "a"},
			{Type: EventToolCallStart, Index: 1, ToolCallID: "c2", ToolName: "b"},
			{Type: EventToolCallEnd, Index: 1,
				Block: ToolCallBlock{ID: "c2", Name: "b", Input: json.RawMessage(`{}`)}},
			{Type: EventToolCallEnd, Index: 0,
				Block: ToolCallBlock{ID: "c1", Name: "a", Input: json.RawMessage(`{}`)}},
		}})
		require.NoError(t, err)

		assert.Equal(t, BlockList{
			ToolCallBlock{ID: "c1", Name: "a", Input: json.RawMessage(`{}`)},
			ToolCallBlock{ID: "c2", Name: "b", Input: json.RawMessage(`{}`)},
		}, msg.Content)
	})

	t.Run("pending_block_joins_stream_order", func(t *testing.T) {
		// a never-closed block slots by its own index, not after every closed one
		msg, _, err := Accumulate(&SliceStream{Events: []Event{
			{Type: EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "a"},
			{Type: EventTextStart, Index: 1},
			{Type: EventTextDelta, Index: 1, Text: "late"},
			{Type: EventToolCallEnd, Index: 0,
				Block: ToolCallBlock{ID: "c1", Name: "a", Input: json.RawMessage(`{}`)}},
		}})
		require.NoError(t, err)

		assert.Equal(t, BlockList{
			ToolCallBlock{ID: "c1", Name: "a", Input: json.RawMessage(`{}`)},
			TextBlock{Text: "late"},
		}, msg.Content)
	})
}

func TestAccumulatorAdd(t *testing.T) {
	t.Parallel()

	t.Run("reports_meta_and_stop", func(t *testing.T) {
		var a Accumulator
		for _, ev := range textTurn() {
			a.Add(ev)
		}
		assert.Equal(t, StreamMeta{Model: "m1", RequestID: "req1"}, a.Meta())
		assert.Equal(t, StopToolUse, a.StopReason())
		assert.NoError(t, a.Err())
	})

	t.Run("message_is_repeatable", func(t *testing.T) {
		var a Accumulator
		for _, ev := range textTurn()[:8] {
			a.Add(ev)
		}
		first := a.Message()
		second := a.Message()
		assert.Equal(t, first, second)
	})

	t.Run("message_sets_stop_repeatably", func(t *testing.T) {
		var a Accumulator
		for _, ev := range textTurn() {
			a.Add(ev)
		}
		first, second := a.Message(), a.Message()
		assert.Equal(t, StopToolUse, first.Stop)
		assert.Equal(t, first, second) // repeatability includes the stop reason
	})

	t.Run("message_for_stamps_origin", func(t *testing.T) {
		var a Accumulator
		for _, ev := range textTurn() {
			a.Add(ev)
		}
		m := Model{Provider: "p", ID: "m1", Caps: Capabilities{Dialect: DialectAnthropic}}

		msg := a.MessageFor(m)
		assert.Equal(t, &Origin{Provider: "p", Dialect: DialectAnthropic, Model: "m1"}, msg.Origin)
		assert.Equal(t, StopToolUse, msg.Stop)

		zero := a.MessageFor(Model{})
		assert.Nil(t, zero.Origin) // a zero model leaves Origin nil
	})

	t.Run("message_carries_the_effort", func(t *testing.T) {
		// a dialect that replays effort changes reads it off the reply
		var a Accumulator
		a.Add(Event{Type: EventMessageStart, Meta: &StreamMeta{Model: "m1", Effort: "high"}})
		a.Add(Event{Type: EventTextStart, Index: 0})
		a.Add(Event{Type: EventTextEnd, Index: 0, Block: TextBlock{Text: "done"}})
		assert.Equal(t, "high", a.Message().Effort)

		var plain Accumulator
		plain.Add(Event{Type: EventMessageStart, Meta: &StreamMeta{Model: "m1"}})
		assert.Empty(t, plain.Message().Effort)
	})

	t.Run("delta_for_unopened_index_ignored", func(t *testing.T) {
		var a Accumulator
		a.Add(Event{Type: EventTextDelta, Index: 9, Text: "orphan"})
		assert.Empty(t, a.Message().Content)
	})

	t.Run("tool_error_recorded", func(t *testing.T) {
		var a Accumulator
		a.Add(Event{Type: EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "read"})
		a.Add(Event{Type: EventToolCallEnd, Index: 0, ToolCallID: "c1", ToolName: "read",
			Block: ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"pa`)},
			Err:   fmt.Errorf("%w: unexpected end of JSON input", ErrMalformedToolArgs)})

		callErrs := a.CallErrors()
		require.Len(t, callErrs, 1)
		assert.Equal(t, "c1", callErrs[0].CallID)
		assert.Equal(t, "read", callErrs[0].Name)
		require.ErrorIs(t, callErrs[0].Err, ErrMalformedToolArgs) // fails the call, not the turn
		assert.NoError(t, a.Err())
	})

	t.Run("reemitted_end_replaces_error", func(t *testing.T) {
		// a re-emitted end replaces its block by id, and the error beside it follows
		var a Accumulator
		a.Add(Event{Type: EventToolCallEnd, Index: 0, ToolCallID: "c1", ToolName: "read",
			Err: fmt.Errorf("%w: first", ErrMalformedToolArgs)})
		a.Add(Event{Type: EventToolCallEnd, Index: 0, ToolCallID: "c1", ToolName: "read",
			Block: ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"main.go"}`)}})

		assert.Empty(t, a.CallErrors()) // the replacement closed clean
	})

	t.Run("clean_stream_yields_no_call_errors", func(t *testing.T) {
		var a Accumulator
		for _, ev := range textTurn() {
			a.Add(ev)
		}
		assert.Empty(t, a.CallErrors())
	})

	t.Run("call_errors_follow_call_order", func(t *testing.T) {
		// parallel calls can end out of order; the report matches the message
		var a Accumulator
		a.Add(Event{Type: EventToolCallStart, Index: 0, ToolCallID: "c0", ToolName: "read"})
		a.Add(Event{Type: EventToolCallStart, Index: 1, ToolCallID: "c1", ToolName: "write"})
		a.Add(Event{Type: EventToolCallEnd, Index: 1, ToolCallID: "c1", ToolName: "write",
			Err: fmt.Errorf("%w: first", ErrMalformedToolArgs)})
		a.Add(Event{Type: EventToolCallEnd, Index: 0, ToolCallID: "c0", ToolName: "read",
			Err: fmt.Errorf("%w: second", ErrMalformedToolArgs)})

		callErrs := a.CallErrors()
		require.Len(t, callErrs, 2)
		assert.Equal(t, "c0", callErrs[0].CallID)
		assert.Equal(t, "c1", callErrs[1].CallID)
	})

	t.Run("duplicate_ids_keep_both_errors", func(t *testing.T) {
		// the stream index is the identity, as it is for the block replacement
		var a Accumulator
		a.Add(Event{Type: EventToolCallStart, Index: 0, ToolCallID: "c1", ToolName: "read"})
		a.Add(Event{Type: EventToolCallStart, Index: 1, ToolCallID: "c1", ToolName: "write"})
		a.Add(Event{Type: EventToolCallEnd, Index: 0, ToolCallID: "c1", ToolName: "read",
			Err: fmt.Errorf("%w: first", ErrMalformedToolArgs)})
		a.Add(Event{Type: EventToolCallEnd, Index: 1, ToolCallID: "c1", ToolName: "write",
			Err: fmt.Errorf("%w: second", ErrMalformedToolArgs)})

		callErrs := a.CallErrors()
		require.Len(t, callErrs, 2)
		assert.Equal(t, "read", callErrs[0].Name)
		assert.Equal(t, "write", callErrs[1].Name)
	})

	t.Run("ordinal_pairs_with_tool_calls", func(t *testing.T) {
		// a text block ahead of the calls and an out-of-order end both leave the
		// ordinal pointing at the same slot as Message.ToolCalls()
		var a Accumulator
		a.Add(Event{Type: EventTextStart, Index: 0})
		a.Add(Event{Type: EventTextEnd, Index: 0, Block: TextBlock{Text: "thinking out loud"}})
		a.Add(Event{Type: EventToolCallStart, Index: 1, ToolCallID: "c1", ToolName: "read"})
		a.Add(Event{Type: EventToolCallStart, Index: 2, ToolCallID: "c2", ToolName: "write"})
		a.Add(Event{Type: EventToolCallEnd, Index: 2, ToolCallID: "c2", ToolName: "write",
			Block: ToolCallBlock{ID: "c2", Name: "write", Input: json.RawMessage(`{"a":1}`)}})
		a.Add(Event{Type: EventToolCallEnd, Index: 1, ToolCallID: "", ToolName: "read",
			Block: ToolCallBlock{ID: "", Name: "read", Input: json.RawMessage(`{"a":2}`)},
			Err:   fmt.Errorf("%w: index 1 reused", ErrReusedToolIndex)})

		callErrs := a.CallErrors()
		require.Len(t, callErrs, 1)
		assert.Equal(t, 0, callErrs[0].Ordinal) // the nameless call, which an id match would miss
		assert.Equal(t, "read", a.Message().ToolCalls()[callErrs[0].Ordinal].Name)
	})

	t.Run("ordinal_absent_block", func(t *testing.T) {
		// an end whose block is not a tool call pairs with no call
		var a Accumulator
		a.Add(Event{Type: EventToolCallEnd, Index: 0, Err: fmt.Errorf("%w: odd", ErrReusedToolIndex)})
		callErrs := a.CallErrors()
		require.Len(t, callErrs, 1)
		assert.Equal(t, -1, callErrs[0].Ordinal)
	})

	t.Run("stop_raw_stored", func(t *testing.T) {
		var a Accumulator
		a.Add(Event{Type: EventDone, StopReason: StopEndTurn, StopRaw: "end_turn"})
		assert.Equal(t, "end_turn", a.StopRaw())
	})
}

func TestAccumulatorErr(t *testing.T) {
	t.Parallel()

	t.Run("bare_stop_error_is_sentinel", func(t *testing.T) {
		// a provider that ends with stop reason error but no error frame broke its
		// contract, and the accumulator reports it so streaming callers see it too
		var a Accumulator
		a.Add(Event{Type: EventDone, StopReason: StopError})
		assert.ErrorIs(t, a.Err(), ErrStopError)
	})

	t.Run("done_error_wins_over_sentinel", func(t *testing.T) {
		want := errors.New("mid stream")
		var a Accumulator
		a.Add(Event{Type: EventDone, StopReason: StopError, Err: want})
		assert.ErrorIs(t, a.Err(), want)
	})

	t.Run("no_done_is_nil", func(t *testing.T) {
		var a Accumulator
		a.Add(Event{Type: EventTextStart, Index: 0})
		assert.NoError(t, a.Err())
	})

	t.Run("deliberate_close_is_nil", func(t *testing.T) {
		// a closed stream abandons its buffered events, so no Done ever lands
		s := &SliceStream{Events: textTurn()}
		var a Accumulator
		_, ok := s.Next()
		require.True(t, ok)
		require.NoError(t, s.Close())
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			a.Add(ev)
		}
		assert.NoError(t, a.Err())
	})
}

func TestSliceStream(t *testing.T) {
	t.Parallel()

	t.Run("drains_in_order", func(t *testing.T) {
		s := &SliceStream{Events: []Event{{Type: EventTextDelta, Text: "a"}, {Type: EventDone}}}
		var got []EventType
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			got = append(got, ev.Type)
		}
		assert.Equal(t, []EventType{EventTextDelta, EventDone}, got)
		assert.NoError(t, s.Err())
	})

	t.Run("close_stops_iteration", func(t *testing.T) {
		s := &SliceStream{Events: textTurn()}
		_, ok := s.Next()
		require.True(t, ok)
		require.NoError(t, s.Close())

		_, ok = s.Next()
		assert.False(t, ok)
	})

	t.Run("configured_error_surfaces", func(t *testing.T) {
		want := errors.New("boom")
		s := &SliceStream{Events: textTurn(), Error: want}
		_, ok := s.Next()
		require.True(t, ok)

		assert.ErrorIs(t, s.Err(), want)
	})

	t.Run("err_nil_after_close", func(t *testing.T) {
		s := &SliceStream{Events: textTurn(), Error: errors.New("boom")}
		_, ok := s.Next()
		require.True(t, ok)
		require.NoError(t, s.Close())

		assert.NoError(t, s.Err()) // deliberate close is not a stream failure
	})
}
