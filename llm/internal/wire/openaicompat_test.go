package wire

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-analyze/bulk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// compatModel is a chat-completions model with the given capability overrides.
func compatModel(fn func(*llm.Capabilities)) llm.Model {
	caps := lmStudioCaps()
	// deepseek is the common detection pairing
	caps.Thinking = llm.ThinkingDeepSeek
	caps.ReplayReasoning = true // drives the empty reasoning_content echo on replies
	if fn != nil {
		fn(&caps)
	}
	return llm.Model{Provider: "lmstudio", ID: "m1", ContextWindow: 8192, MaxOutput: 512, Caps: caps}
}

// newCompatTestProvider builds a compat provider pointed at a test server.
func newCompatTestProvider(t *testing.T, url string) *compatProvider {
	t.Helper()

	c, err := newHTTPClient(clientOptions{provider: "lmstudio", baseURL: url})
	require.NoError(t, err)
	return &compatProvider{client: c, profile: compatProfile{
		name:     "lmstudio",
		classify: compatClassifier("lmstudio", llm.FlavorLMStudio),
	}}
}

// thinkModel is a compat model parsing inline think tags.
func thinkModel() llm.Model {
	return compatModel(func(c *llm.Capabilities) {
		c.ThinkOpen, c.ThinkClose = llm.ThinkOpenTag, llm.ThinkCloseTag
	})
}

func TestCompatProviderStream(t *testing.T) {
	t.Parallel()

	t.Run("text_only", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/text.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		events := collect(t, s)

		assert.Equal(t, []string{
			"message_start", "text_start", "text_delta", "text_delta", "usage", "text_end", "done",
		}, eventKinds(events))
		assert.Equal(t, "Hello world", textOf(events))
	})

	t.Run("accumulates_to_a_message", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/text.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, usage, err := Accumulate(s)
		require.NoError(t, err)
		assert.Equal(t, llm.BlockList{llm.TextBlock{Text: "Hello world"}}, msg.Content)
		assert.Equal(t, llm.Usage{Input: 12, Output: 3}, usage)
	})

	t.Run("reasoning_field_records_source", func(t *testing.T) {
		tests := []struct {
			name      string
			fixture   string
			think     string
			wantField string
		}{
			{"reasoning_content", "compat/reasoning_content.sse", "let me think", "reasoning_content"},
			{"reasoning_text", "compat/reasoning_text.sse", "chutes thinks", "reasoning_text"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv, _ := sseServer(t, tc.fixture)
				p := newCompatTestProvider(t, srv.URL)

				s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
				require.NoError(t, err)
				events := collect(t, s)

				assert.Equal(t, tc.think, thinkingOf(events))
				assert.Equal(t, "answer", textOf(events))
				// the originating delta field rides onto the block for replay
				var tb llm.ThinkingBlock
				for _, ev := range events {
					if b, ok := ev.Block.(llm.ThinkingBlock); ok {
						tb = b
					}
				}
				assert.Equal(t, tc.wantField, tb.Field)
			})
		}
	})

	t.Run("reasoning_content_precedes_reasoning", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/reasoning_precedence.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		events := collect(t, s)

		// reasoning_content is read before reasoning, since chutes sends both fields
		assert.Equal(t, "preferred", thinkingOf(events))
	})

	t.Run("separated_reasoning_regions_stay_clean", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/second_thinking.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		// interleaved regions become distinct blocks in stream order, each with its
		// own text and field. Nothing duplicates or inherits the other's metadata.
		assert.Equal(t, llm.BlockList{
			llm.ThinkingBlock{Text: "first region", Field: "reasoning_content"},
			llm.TextBlock{Text: "visible answer"},
			llm.ThinkingBlock{Text: "second region", Field: "reasoning_content"},
			llm.TextBlock{Text: "more text"},
		}, msg.Content)
	})

	t.Run("think_tags_split_across_deltas", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/think_tags.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: thinkModel()})
		require.NoError(t, err)
		events := collect(t, s)

		assert.Equal(t, "pondering", thinkingOf(events))
		assert.Equal(t, "the answer", textOf(events)) // no leaked tag fragment
	})

	t.Run("text_tail_flush_commits", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/think_tail_text.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: thinkModel()})
		require.NoError(t, err)
		events := collect(t, s)

		assert.Equal(t, "Hello<", textOf(events)) // the withheld "<" still streams

		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}
		// the end block must carry the tail too, or the transcript loses it
		assert.Equal(t, llm.BlockList{llm.TextBlock{Text: "Hello<"}}, acc.Message().Content)
	})

	t.Run("thinking_tail_flush_commits", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/think_tail_thinking.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: thinkModel()})
		require.NoError(t, err)

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		// an unclosed region keeps its partial close tag verbatim
		assert.Equal(t, llm.BlockList{llm.ThinkingBlock{Text: "pondering</th",
			Field: "reasoning_content"}}, msg.Content)
	})

	t.Run("flush_tail_opens_block", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/think_tail_lone_angle.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: thinkModel()})
		require.NoError(t, err)
		events := collect(t, s)

		// no block ever opened: the tail opens one instead of vanishing
		assert.Equal(t, []string{
			"message_start", "text_start", "text_delta", "text_end", "done",
		}, eventKinds(events))

		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}
		assert.Equal(t, llm.BlockList{llm.TextBlock{Text: "<"}}, acc.Message().Content)
	})

	t.Run("tail_keeps_block_order", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/think_tail_after_text.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: thinkModel()})
		require.NoError(t, err)

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		// a thinking tail closes the open text block first, keeping stream order
		assert.Equal(t, llm.BlockList{
			llm.TextBlock{Text: "hi"},
			llm.ThinkingBlock{Text: "<", Field: "reasoning_content"},
		}, msg.Content)
	})

	t.Run("tool_arguments_split_mid_token", func(t *testing.T) {
		// 17 bytes is coprime with the frame lengths, so a write boundary lands
		// inside a JSON escape and proves reassembly happens before decoding
		srv, _ := sseServerChunked(t, "compat/tool_args_split.sse", 17)
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, usage, err := Accumulate(s)
		require.NoError(t, err)
		require.Len(t, msg.Content, 1)

		call, ok := msg.Content[0].(llm.ToolCallBlock)
		require.True(t, ok)
		assert.Equal(t, "call_1", call.ID)
		assert.Equal(t, "read", call.Name)
		assert.JSONEq(t, `{"path": "main.go"}`, string(call.Input))
		assert.Equal(t, llm.Usage{Input: 120, Output: 18}, usage)
	})

	t.Run("parallel_tool_calls", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/parallel_tools.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)

		events := collect(t, s)
		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}
		require.NoError(t, acc.Err())

		msg := acc.Message()
		require.Len(t, msg.Content, 2)
		assert.Equal(t, "call_1", msg.Content[0].(llm.ToolCallBlock).ID)
		assert.Equal(t, "call_2", msg.Content[1].(llm.ToolCallBlock).ID)

		done := events[len(events)-1]
		assert.Equal(t, llm.EventDone, done.Type)
		assert.Equal(t, llm.StopToolUse, done.StopReason)
	})

	t.Run("regions_opening_after_tool_calls", func(t *testing.T) {
		// GLM/Kimi/DeepSeek-style vendors keep interleaving reasoning after
		// tool_calls deltas began, so both sides must claim distinct indexes
		srv, _ := sseServer(t, "compat/reasoning_after_tools.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		// a reused index would make one end event replace the other's block,
		// silently losing tool arguments or text. Content reads in stream order:
		// each block slots by its own index however the ends drained.
		require.Len(t, msg.Content, 6)
		assert.Equal(t, llm.ThinkingBlock{Text: "first", Field: "reasoning_content"}, msg.Content[0])
		assert.Equal(t, llm.TextBlock{Text: "answer"}, msg.Content[1])
		assert.Equal(t, "call_1", msg.Content[2].(llm.ToolCallBlock).ID)
		assert.Equal(t, "call_2", msg.Content[3].(llm.ToolCallBlock).ID)
		assert.Equal(t, llm.ThinkingBlock{Text: "reconsidering", Field: "reasoning_content"}, msg.Content[4])
		assert.Equal(t, llm.TextBlock{Text: "final"}, msg.Content[5])
	})

	t.Run("think_tags_after_tool_calls", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/think_after_tools.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: thinkModel()})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		// stream order: the tagged reasoning opened after the call's fragments, so
		// it slots after the call however the drain ordered the end events
		assert.Equal(t, llm.BlockList{
			llm.TextBlock{Text: "visible"},
			llm.ToolCallBlock{ID: "call_1", Name: "read", Input: json.RawMessage(`{"path":"main.go"}`)},
			llm.ThinkingBlock{Text: "reconsidering", Field: "reasoning_content"},
		}, msg.Content)
	})

	t.Run("malformed_args_fail_the_call", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/malformed_tool_args.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		var acc llm.Accumulator
		var events []llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			acc.Add(ev)
			events = append(events, ev)
		}
		require.NoError(t, s.Err()) // a malformed call must not fail the stream
		assert.NoError(t, acc.Err())

		ends := bulk.SliceFilter(func(ev llm.Event) bool { return ev.Type == llm.EventToolCallEnd }, events)
		require.Len(t, ends, 2)
		require.ErrorIs(t, ends[0].Err, llm.ErrMalformedToolArgs) // the one call failed
		require.NoError(t, ends[1].Err)                           // its sibling stayed valid

		done := events[len(events)-1]
		assert.Equal(t, llm.EventDone, done.Type)
		assert.Equal(t, llm.StopToolUse, done.StopReason)
		require.NoError(t, done.Err)

		require.Len(t, acc.Message().Content, 2) // both calls reach the agent for dispatch
	})

	t.Run("tool_index_restart_keeps_both", func(t *testing.T) {
		// a proxy emitting one batch of calls, then a fresh sequential batch
		// restarting at index 0 within the same response
		srv, _ := sseServer(t, "compat/tool_index_restart.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		require.Len(t, msg.Content, 2)
		first := msg.Content[0].(llm.ToolCallBlock)
		second := msg.Content[1].(llm.ToolCallBlock)
		assert.Equal(t, "call_1", first.ID)
		assert.JSONEq(t, `{"path":"a.go"}`, string(first.Input))
		assert.Equal(t, "call_2", second.ID)
		assert.JSONEq(t, `{"path":"b.go"}`, string(second.Input))
	})

	t.Run("unnamed_reuse_fails_that_call", func(t *testing.T) {
		// fragments arriving on the reused index with no id or name cannot be
		// attributed: the closed call stays intact and the stray call fails by name
		srv, _ := sseServer(t, "compat/tool_index_restart_unnamed.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		var acc llm.Accumulator
		var events []llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			acc.Add(ev)
			events = append(events, ev)
		}
		require.NoError(t, s.Err()) // the failure is recorded, not a stream error
		assert.NoError(t, acc.Err())

		ends := bulk.SliceFilter(func(ev llm.Event) bool { return ev.Type == llm.EventToolCallEnd }, events)
		require.Len(t, ends, 2)
		require.NoError(t, ends[0].Err) // the first call was never merged into
		assert.JSONEq(t, `{"path":"a.go"}`, string(ends[0].Block.(llm.ToolCallBlock).Input))
		require.ErrorIs(t, ends[1].Err, llm.ErrReusedToolIndex)
		assert.Contains(t, ends[1].Err.Error(), `{"pa`) // the evidence is named

		done := events[len(events)-1]
		assert.Equal(t, llm.EventDone, done.Type)
		assert.Equal(t, llm.StopToolUse, done.StopReason)

		msg := acc.Message()
		require.Len(t, msg.Content, 2) // both reach the agent for dispatch
	})

	t.Run("usage_only_final_frame", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/usage_only.sse")
		p := newCompatTestProvider(t, srv.URL)

		// the fixture never sends a finish_reason. That is fine for providers which
		// declare they do not support one (the cache fields are what this tests)
		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(func(c *llm.Capabilities) {
			c.SupportsFinishReason = false
		})})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		_, usage, err := Accumulate(s)
		require.NoError(t, err)
		assert.Equal(t, llm.Usage{Input: 10, CacheRead: 40}, usage)
	})

	t.Run("mid_stream_error_surfaces_partial", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/error_midstream.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		var events []llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			events = append(events, ev)
		}
		require.Error(t, s.Err())

		assert.Equal(t, "partial", textOf(events)) // what arrived is still delivered
		last := events[len(events)-1]
		assert.Equal(t, llm.EventDone, last.Type)
		assert.Equal(t, llm.StopError, last.StopReason)
		require.Error(t, last.Err)
		ok, _ := llm.Recoverable(s.Err())
		assert.False(t, ok) // an opaque code keeps the fail-safe default
	})

	t.Run("mid_stream_numeric_recovers", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/error_midstream_numeric.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		for {
			if _, ok := s.Next(); !ok {
				break
			}
		}
		require.Error(t, s.Err())
		ok, _ := llm.Recoverable(s.Err())
		assert.True(t, ok) // numeric codes ride the same status ladder
	})

	t.Run("close_mid_stream_not_error", func(t *testing.T) {
		srv, _ := sseServer(t, "compat/text.sse")
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)

		_, ok := s.Next()
		require.True(t, ok)
		require.NoError(t, s.Close())

		_, ok = s.Next()
		assert.False(t, ok)
		assert.NoError(t, s.Err()) // a deliberate close is not a failure
	})
}

func TestCompatStreamFinishReason(t *testing.T) {
	t.Parallel()

	collectStop := func(t *testing.T, fixture string, caps llm.Capabilities) (llm.StopReason, error) {
		t.Helper()

		srv, _ := sseServer(t, fixture)
		p := newCompatTestProvider(t, srv.URL)
		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(func(c *llm.Capabilities) { *c = caps })})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		var events []llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			events = append(events, ev)
		}
		last := events[len(events)-1]
		return last.StopReason, last.Err
	}

	t.Run("no_finish_infers_stop_tools", func(t *testing.T) {
		caps := lmStudioCaps()
		caps.SupportsFinishReason = false
		stop, err := collectStop(t, "compat/no_finish_tool.sse", caps)
		require.NoError(t, err)
		assert.Equal(t, llm.StopToolUse, stop)
	})

	t.Run("no_finish_infers_end_turn", func(t *testing.T) {
		caps := lmStudioCaps()
		caps.SupportsFinishReason = false
		stop, err := collectStop(t, "compat/no_finish_text.sse", caps)
		require.NoError(t, err)
		assert.Equal(t, llm.StopEndTurn, stop)
	})

	t.Run("no_finish_support_is_truncation", func(t *testing.T) {
		caps := lmStudioCaps()
		caps.SupportsFinishReason = true
		_, err := collectStop(t, "compat/no_finish_text.sse", caps)
		assert.ErrorContains(t, err, "stream ended without finish_reason")
	})

	t.Run("content_filter_stops_incomplete", func(t *testing.T) {
		stop, err := collectStop(t, "compat/content_filter.sse", lmStudioCaps())
		require.NoError(t, err)
		assert.Equal(t, llm.StopIncomplete, stop)
	})
}

func TestCompatStreamStopRaw(t *testing.T) {
	t.Parallel()

	// doneStopRaw replays a fixture and returns the terminal event's raw stop
	// string beside its normalized enum.
	doneStopRaw := func(t *testing.T, fixture string) (llm.StopReason, string, error) {
		t.Helper()

		srv, _ := sseServer(t, fixture)
		p := newCompatTestProvider(t, srv.URL)
		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		var last llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			last = ev
		}
		return last.StopReason, last.StopRaw, last.Err
	}

	t.Run("known_reason_keeps_enum_and_string", func(t *testing.T) {
		stop, raw, err := doneStopRaw(t, "compat/text.sse")
		require.NoError(t, err)
		assert.Equal(t, llm.StopEndTurn, stop)
		assert.Equal(t, "stop", raw)
	})

	t.Run("unknown_reason_infers_from_blocks", func(t *testing.T) {
		// an unrecognized spelling resolves like an absent one, from the blocks;
		// StopRaw keeps it for logs
		stop, raw, err := doneStopRaw(t, "compat/unknown_finish.sse")
		require.NoError(t, err)
		assert.Equal(t, llm.StopEndTurn, stop)
		assert.Equal(t, "server_compiling", raw)
	})

	t.Run("with_tools_infers_tool_use", func(t *testing.T) {
		stop, raw, err := doneStopRaw(t, "compat/unknown_finish_tool.sse")
		require.NoError(t, err)
		assert.Equal(t, llm.StopToolUse, stop)
		assert.Equal(t, "server_compiling", raw)
	})
}

func TestCompatStreamFinish(t *testing.T) {
	t.Parallel()

	// bareStream returns a stream over an empty body, so finish can be driven
	// directly without a server.
	bareStream := func(t *testing.T, caps llm.Capabilities) *compatStream {
		t.Helper()

		return newCompatStream(t.Context(),
			&http.Response{Body: io.NopCloser(strings.NewReader(""))}, caps, compatProfile{}, nil)
	}

	// caps builds lmstudio defaults with an explicit finish-reason declaration,
	// since the truncated case hinges on the provider claiming to send one
	caps := func(finish bool) llm.Capabilities {
		c := lmStudioCaps()
		c.SupportsFinishReason = finish
		return c
	}

	t.Run("terminal_frame_is_clean", func(t *testing.T) {
		s := bareStream(t, caps(true))
		s.st.stop = llm.StopEndTurn
		s.st.sawFinish = true // a finish_reason frame arrived and mapped to stop

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
		assert.Equal(t, llm.StopEndTurn, done.StopReason)
	})

	t.Run("clean_eof_no_finish_truncates", func(t *testing.T) {
		s := bareStream(t, caps(true))

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.ErrorIs(t, done.Err, llm.ErrStreamTruncated)
		assert.Equal(t, llm.StopError, done.StopReason)
	})

	t.Run("deliberate_close_stays_clean", func(t *testing.T) {
		s := bareStream(t, caps(true))
		require.NoError(t, s.Close())

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
		assert.Equal(t, llm.StopEndTurn, done.StopReason) // unknown stop infers end turn
	})

	t.Run("cancelled_context_stays_clean", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s := newCompatStream(ctx,
			&http.Response{Body: io.NopCloser(strings.NewReader(""))}, caps(true), compatProfile{}, nil)

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
	})

	t.Run("no_finish_support_infers_clean", func(t *testing.T) {
		s := bareStream(t, caps(false))

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
		assert.Equal(t, llm.StopEndTurn, done.StopReason)
	})
}

func TestBuildCompatBody(t *testing.T) {
	t.Parallel()

	baseReq := func() llm.Request {
		return llm.Request{
			Model:     compatModel(nil),
			System:    llm.BlockList{llm.TextBlock{Text: "be terse"}},
			Messages:  []llm.Message{llm.Text(llm.RoleUser, "hi")},
			MaxTokens: 100,
			// the zero level is unset now and sends no directive, so the off-shape
			// assertions below pin it explicitly
			Reasoning: llm.ReasoningConfig{Level: llm.LevelOff},
		}
	}
	decode := func(t *testing.T, body []byte) map[string]any {
		t.Helper()

		var m map[string]any
		require.NoError(t, json.Unmarshal(body, &m))
		return m
	}

	t.Run("system_message_in_messages_passes_through", func(t *testing.T) {
		req := baseReq()
		req.Model = compatModel(func(c *llm.Capabilities) { c.RequiresUserOpener = false })
		req.Messages = []llm.Message{llm.Text(llm.RoleSystem, "mid list"), llm.Text(llm.RoleUser, "hi")}
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"content":"mid list","role":"system"`)
	})

	t.Run("thinking_as_text_replays_inside_declared_tags", func(t *testing.T) {
		// a tag-parsing model kept its spans for replay: the reasoning reaches the
		// body as content in the spelling it emitted, never bare answer text
		req := baseReq()
		req.Model = compatModel(func(c *llm.Capabilities) {
			c.ReasoningReplay = true
			c.RequiresThinkingAsText = true
		})
		req.Messages = sameOrigin(req.Model, []llm.Message{
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ThinkingBlock{Field: "reasoning_content", Text: "pondered"},
				llm.TextBlock{Text: "answer"},
			}},
		})
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		m := decode(t, body)
		msgs := m["messages"].([]any)
		assistant := msgs[len(msgs)-1].(map[string]any)
		assert.Equal(t,
			llm.ThinkOpenTag+"pondered"+llm.ThinkCloseTag+"\nanswer", assistant["content"])
	})

	t.Run("basic_shape", func(t *testing.T) {
		body, err := buildCompatBody(baseReq(), compatProfile{})
		require.NoError(t, err)
		// the default level is off, and a deepseek model toggles it explicitly
		assert.JSONEq(t, `{
			"model": "m1",
			"stream": true,
			"stream_options": {"include_usage": true},
			"max_tokens": 100,
			"thinking": {"type": "disabled"},
			"messages": [
				{"role": "system", "content": "be terse"},
				{"role": "user", "content": "hi"}
			]
		}`, string(body))
	})

	t.Run("max_completion_tokens_field", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.MaxTokensField = llm.FieldMaxCompletion

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		m := decode(t, body)
		assert.InDelta(t, 100, m["max_completion_tokens"], 0.001)
		assert.NotContains(t, m, "max_tokens")
	})

	t.Run("developer_role_when_supported", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.DeveloperRole = true

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"role":"developer"`)
	})

	t.Run("prompt_cache_key_when_enabled", func(t *testing.T) {
		req := baseReq()
		req.SessionID = t.Name()
		req.Cache = llm.CachePolicy{Enabled: true}
		req.Model.Caps.SupportsExplicitPromptCache = true

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"prompt_cache_key":"`+t.Name()+`"`)
	})

	t.Run("no_cache_key_when_disabled", func(t *testing.T) {
		req := baseReq()
		req.SessionID = t.Name()
		req.Model.Caps.SupportsExplicitPromptCache = true // capable but not requested

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, string(body), "prompt_cache_key")
	})

	t.Run("no_cache_key_when_uncapable", func(t *testing.T) {
		req := baseReq() // lmstudio flavor: no SupportsExplicitPromptCache
		req.SessionID = t.Name()
		req.Cache = llm.CachePolicy{Enabled: true}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, string(body), "prompt_cache_key")
	})

	t.Run("temperature_omitted_when_unsupported", func(t *testing.T) {
		req := baseReq()
		temp := 0.7
		req.Temperature = &temp
		req.Model.Caps.Temperature = false

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, decode(t, body), "temperature")
	})

	t.Run("temperature_sent_when_supported", func(t *testing.T) {
		req := baseReq()
		temp := 0.7
		req.Temperature = &temp

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.InDelta(t, 0.7, decode(t, body)["temperature"], 0.001)
	})

	t.Run("stream_usage_omitted_when_unsupported", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.StreamUsage = false

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, decode(t, body), "stream_options")
	})

	t.Run("tools_and_choice", func(t *testing.T) {
		req := baseReq()
		req.Tools = []llm.ToolSchema{{Name: "read", Description: "read a file",
			Parameters: json.RawMessage(`{"type":"object"}`)}}
		req.ToolChoice = llm.ToolChoice{Mode: llm.ToolChoiceRequired}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		m := decode(t, body)
		assert.Equal(t, "required", m["tool_choice"])
		tools := m["tools"].([]any)
		require.Len(t, tools, 1)
		assert.Equal(t, "function", tools[0].(map[string]any)["type"])
	})

	t.Run("specific_tool_choice", func(t *testing.T) {
		req := baseReq()
		req.Tools = []llm.ToolSchema{{Name: "read"}}
		req.ToolChoice = llm.ToolChoice{Mode: llm.ToolChoiceSpecific, Name: "read"}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"tool_choice":{"function":{"name":"read"},"type":"function"}`)
	})

	t.Run("tool_results_become_tool_messages", func(t *testing.T) {
		req := baseReq()
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "read it"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "file body"}}},
			}},
		}
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		msgs := decode(t, body)["messages"].([]any)
		last := msgs[len(msgs)-1].(map[string]any)
		assert.Equal(t, "tool", last["role"])
		assert.Equal(t, "c1", last["tool_call_id"])
		assert.Equal(t, "file body", last["content"])
	})

	t.Run("reasoning_effort_for_effort_models", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Reasoning, req.Model.Caps.Thinking = true, llm.ThinkingOpenAI
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Equal(t, "high", decode(t, body)["reasoning_effort"])
	})

	t.Run("level_map_translates_the_effort", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Reasoning, req.Model.Caps.Thinking = true, llm.ThinkingOpenAI
		req.Model.Caps.LevelMap = map[llm.Level]*string{llm.LevelXHigh: ptrOf("high")}
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelXHigh}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Equal(t, "high", decode(t, body)["reasoning_effort"])
	})

	t.Run("null_off_entry_uses_lowest_effort", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Reasoning, req.Model.Caps.Thinking = true, llm.ThinkingOpenAI
		req.Model.Caps.LevelMap = map[llm.Level]*string{llm.LevelOff: nil}
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelOff}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Equal(t, "minimal", decode(t, body)["reasoning_effort"])
	})

	t.Run("extra_body_is_merged", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.ExtraBody = map[string]json.RawMessage{
			"top_k": json.RawMessage(`40`),
		}
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.InDelta(t, 40, decode(t, body)["top_k"], 0.001)
	})

	t.Run("request_extra_body_wins_over_model", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.ExtraBody = map[string]json.RawMessage{
			"top_k": json.RawMessage(`40`), "seed": json.RawMessage(`1`),
		}
		req.ExtraBody = map[string]json.RawMessage{"top_k": json.RawMessage(`7`)}
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		m := decode(t, body)
		assert.InDelta(t, 7, m["top_k"], 0.001) // the request layer wins
		assert.InDelta(t, 1, m["seed"], 0.001)  // model keys still merge through
	})

	t.Run("extra_body_maps_are_not_mutated", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.ExtraBody = map[string]json.RawMessage{"top_k": json.RawMessage(`40`)}
		req.ExtraBody = map[string]json.RawMessage{"seed": json.RawMessage(`1`)}

		_, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		assert.Equal(t, map[string]json.RawMessage{"top_k": json.RawMessage(`40`)}, req.Model.Caps.ExtraBody)
		assert.Equal(t, map[string]json.RawMessage{"seed": json.RawMessage(`1`)}, req.ExtraBody)
	})

	t.Run("store_false_when_capable", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Store = true // endpoint accepts the store param

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Equal(t, false, decode(t, body)["store"])
	})

	t.Run("no_store_when_capability_unset", func(t *testing.T) {
		body, err := buildCompatBody(baseReq(), compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, decode(t, body), "store")
	})

	t.Run("vercel_gateway_emits_provider_options", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.VercelGatewayRouting =
			json.RawMessage(`{"only":["fireworks"],"order":["fireworks","novita"]}`)

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		po, ok := decode(t, body)["provider_options"].(map[string]any)
		require.True(t, ok)
		gateway := po["gateway"].(map[string]any)
		assert.Equal(t, []any{"fireworks"}, gateway["only"])
		assert.Equal(t, []any{"fireworks", "novita"}, gateway["order"])
	})

	t.Run("image_content_becomes_parts", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Images = true
		req.Messages = []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{
			llm.TextBlock{Text: "what is this"},
			llm.ImageBlock{MediaType: "image/png", Data: []byte{1, 2, 3}},
		}}}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"type":"image_url"`)
		assert.Contains(t, string(body), "data:image/png;base64,AQID")
	})

	t.Run("image_downgraded_when_unsupported", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Images = false
		req.Messages = []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{
			llm.ImageBlock{MediaType: "image/png", Data: []byte{1}},
		}}}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), "(image omitted: model does not support images)")
	})

	t.Run("reasoning_replays_to_source_field", func(t *testing.T) {
		req := baseReq()
		req.Reasoning.Retain = llm.RetainAll
		req.Messages = sameOrigin(req.Model, []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ThinkingBlock{Field: "reasoning_content", Text: "because"},
				llm.TextBlock{Text: "answer"},
			}},
		})
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"reasoning_content":"because"`)
	})

	t.Run("replay_targets_block_no_config", func(t *testing.T) {
		// no configured ReasoningField: the block's own source field wins
		req := baseReq()
		req.Model.Caps.ReasoningField = ""
		req.Reasoning.Retain = llm.RetainAll
		req.Messages = sameOrigin(req.Model, []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ThinkingBlock{Field: "reasoning", Text: "pondered"},
				llm.TextBlock{Text: "answer"},
			}},
		})
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"reasoning":"pondered"`)
	})

	t.Run("configured_field_overrides_block_source", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.ReasoningField = "custom_reason"
		req.Reasoning.Retain = llm.RetainAll
		req.Messages = sameOrigin(req.Model, []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ThinkingBlock{Field: "reasoning", Text: "pondered"},
				llm.TextBlock{Text: "answer"},
			}},
		})
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"custom_reason":"pondered"`)
	})

	t.Run("multi_block_thinking_joined", func(t *testing.T) {
		req := baseReq()
		req.Reasoning.Retain = llm.RetainAll
		req.Messages = sameOrigin(req.Model, []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ThinkingBlock{Field: "reasoning_content", Text: "first"},
				llm.ThinkingBlock{Field: "reasoning_content", Text: "second"},
				llm.TextBlock{Text: "answer"},
			}},
		})
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"reasoning_content":"first\nsecond"`)
	})

	t.Run("reasoning_emptied_when_level_on", func(t *testing.T) {
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh, Retain: llm.RetainAll}
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "plain reply"}}},
		}
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"reasoning_content":""`)
	})

	t.Run("reasoning_kept_when_level_off", func(t *testing.T) {
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelOff, Retain: llm.RetainAll}
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "plain reply"}}},
		}
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, string(body), `reasoning_content`)
	})

	t.Run("replay_override_forces_empty", func(t *testing.T) {
		// requiresReplayReasoningOnAssistantMessages drives the empty echo for any
		// model, not just deepseek. Detection supplies it for deepseek by default.
		req := baseReq()
		req.Model.Caps.Thinking = llm.ThinkingOpenAI // a non-deepseek format
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh, Retain: llm.RetainAll}
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "plain reply"}}},
		}
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"reasoning_content":""`)
	})

	t.Run("without_replay_sends_nothing", func(t *testing.T) {
		// the field stays silent when not requested: ReplayReasoning gates it
		req := baseReq()
		req.Model.Caps.Thinking = llm.ThinkingOpenAI // a non-deepseek format
		req.Model.Caps.ReplayReasoning = false
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh, Retain: llm.RetainAll}
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "plain reply"}}},
		}
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, string(body), `reasoning_content`)
	})

	t.Run("empty_assistant_message_skipped", func(t *testing.T) {
		// neither content nor tool calls: dropped regardless of reasoning fields
		req := baseReq()
		req.Model.Caps.ReplayReasoning = true
		req.Reasoning.Retain = llm.RetainAll
		req.Messages = sameOrigin(req.Model, []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.ThinkingBlock{Text: "because"}}},
		})
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, string(body), `reasoning_content`)
	})

	t.Run("profile_decorator_runs", func(t *testing.T) {
		body, err := buildCompatBody(baseReq(), compatProfile{
			decorate: func(b *compatRequest, _ llm.Request) { b.CachePrompt = ptrOf(true) },
		})
		require.NoError(t, err)
		assert.Equal(t, true, decode(t, body)["cache_prompt"])
	})

	// kimiDiscovery frames a turn whose search result loads the named tools.
	kimiDiscovery := func(added ...string) []llm.Message {
		return []llm.Message{
			llm.Text(llm.RoleUser, "find tools"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "c1", Name: "search", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "found"}},
					AddedToolNames: added},
			}},
			llm.Text(llm.RoleUser, "use it"),
		}
	}
	kimiTools := func(names ...string) []llm.ToolSchema {
		out := make([]llm.ToolSchema, len(names))
		for i, n := range names {
			out[i] = llm.ToolSchema{Name: n, Description: "the " + n + " tool",
				Parameters: json.RawMessage(`{"type":"object"}`)}
		}
		return out
	}
	funcName := func(t *testing.T, tool any) string {
		t.Helper()
		fn, ok := tool.(map[string]any)["function"].(map[string]any)
		require.True(t, ok)
		n, ok := fn["name"].(string)
		require.True(t, ok)
		return n
	}

	t.Run("kimi_reoffers_loaded_tool", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.DeferredTools = "kimi"
		req.Tools = kimiTools("read", "deep")
		req.Messages = kimiDiscovery("deep")

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		m := decode(t, body)
		topLevel := m["tools"].([]any)
		require.Len(t, topLevel, 1) // the loaded tool leaves the top level
		assert.Equal(t, "read", funcName(t, topLevel[0]))

		var sys map[string]any
		for _, raw := range m["messages"].([]any) {
			mm := raw.(map[string]any)
			if mm["role"] == "system" && mm["tools"] != nil {
				sys = mm
			}
		}
		require.NotNil(t, sys)
		assert.NotContains(t, sys, "content") // a bare system message with tools
		loaded := sys["tools"].([]any)
		require.Len(t, loaded, 1)
		assert.Equal(t, "deep", funcName(t, loaded[0]))
	})

	t.Run("kimi_off_keeps_all_tools", func(t *testing.T) {
		req := baseReq() // DeferredTools unset
		req.Tools = kimiTools("read", "deep")
		req.Messages = kimiDiscovery("deep")

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		m := decode(t, body)
		assert.Len(t, m["tools"].([]any), 2)
		for _, raw := range m["messages"].([]any) {
			assert.NotContains(t, raw.(map[string]any), "tools")
		}
	})

	t.Run("kimi_batch_shares_load_point", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.DeferredTools = "kimi"
		req.Tools = kimiTools("read", "deep", "deeper")
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "find tools"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "c1", Name: "search", Input: json.RawMessage(`{}`)},
				llm.ToolCallBlock{ID: "c2", Name: "search", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "a"}},
					AddedToolNames: []string{"deeper"}},
				llm.ToolResultBlock{CallID: "c2", Content: llm.BlockList{llm.TextBlock{Text: "b"}},
					AddedToolNames: []string{"deep", "deep"}},
			}},
		}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		msgs := decode(t, body)["messages"].([]any)
		var names []string
		for _, raw := range msgs {
			mm := raw.(map[string]any)
			if tools, ok := mm["tools"].([]any); ok {
				for _, tool := range tools {
					names = append(names, funcName(t, tool))
				}
			}
		}
		assert.Equal(t, []string{"deeper", "deep"}, names) // one message, first-seen order
	})

	t.Run("kimi_unknown_loaded_name_skipped", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.DeferredTools = "kimi"
		req.Tools = kimiTools("read") // "ghost" was never offered
		req.Messages = kimiDiscovery("ghost")

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)

		m := decode(t, body)
		require.Len(t, m["tools"].([]any), 1)
		for _, raw := range m["messages"].([]any) {
			assert.NotContains(t, raw.(map[string]any), "tools")
		}
	})

	t.Run("kimi_all_loaded_empty_tools", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.DeferredTools = "kimi"
		req.Tools = kimiTools("deep")
		req.Messages = kimiDiscovery("deep")

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"tools":[]`)
	})

	t.Run("tools_empty_with_tool_history", func(t *testing.T) {
		// a proxy may reject a dropped tools key once the history carries tool calls
		req := baseReq()
		req.Model.Caps.RequiresToolsWithToolHistory = true
		req.Messages = []llm.Message{
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "a"}}}}},
		}

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"tools":[]`)

		req.Messages = append(req.Messages, llm.Text(llm.RoleUser, "thanks"))
		body, err = buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"tools":[]`) // still history, still the key

		req.Model.Caps.RequiresToolsWithToolHistory = false
		body, err = buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, string(body), `"tools"`)
	})

	t.Run("tools_empty_needs_history", func(t *testing.T) {
		req := baseReq() // a plain turn offers nothing and has no tool history
		req.Model.Caps.RequiresToolsWithToolHistory = true

		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, string(body), `"tools"`)
	})

	t.Run("assistant_content_empty_string", func(t *testing.T) {
		// a tool-call-only replay omits content by default, which some proxies reject
		msgs := func() []llm.Message {
			return []llm.Message{
				{Role: llm.RoleAssistant, Content: llm.BlockList{
					llm.ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
				{Role: llm.RoleUser, Content: llm.BlockList{
					llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "a"}}}}},
			}
		}
		assistant := func(t *testing.T, body []byte) map[string]any {
			t.Helper()
			for _, raw := range decode(t, body)["messages"].([]any) {
				if mm := raw.(map[string]any); mm["role"] == "assistant" {
					return mm
				}
			}
			t.Fatal("no assistant message")
			return nil
		}

		req := baseReq()
		req.Messages = msgs()
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, assistant(t, body), "content")
		assert.NotContains(t, string(body), `"content":null`) // omitted, never null

		req.Model.Caps.RequiresNonNullAssistantContent = true
		body, err = buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Empty(t, assistant(t, body)["content"])
		assert.Contains(t, string(body), `"content":"","role":"assistant"`)
	})

	t.Run("prompt_cache_key_mode_decides", func(t *testing.T) {
		cached := func(t *testing.T, mode llm.PromptCacheKeyMode, capable bool) bool {
			t.Helper()
			req := baseReq()
			req.SessionID = t.Name()
			req.Cache = llm.CachePolicy{Enabled: true}
			req.Model.Caps.PromptCacheKeyMode = mode
			req.Model.Caps.SupportsExplicitPromptCache = capable
			body, err := buildCompatBody(req, compatProfile{})
			require.NoError(t, err)
			return strings.Contains(string(body), `"prompt_cache_key"`)
		}
		// enabled sends without the flavor default, disabled drops it despite the default
		assert.True(t, cached(t, llm.PromptCacheKeyEnabled, false))
		assert.False(t, cached(t, llm.PromptCacheKeyDisabled, true))
		assert.False(t, cached(t, llm.PromptCacheKeyAuto, false))
		assert.True(t, cached(t, llm.PromptCacheKeyAuto, true))
	})

	t.Run("unset_level_writes_no_directive", func(t *testing.T) {
		req := baseReq()
		req.Reasoning.Level = llm.LevelUnset
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.NotContains(t, string(body), "thinking")
		assert.NotContains(t, string(body), "reasoning_effort")
	})

	t.Run("unset_level_keeps_replay_field", func(t *testing.T) {
		req := baseReq()
		req.Reasoning.Level = llm.LevelUnset
		req.Reasoning.Retain = llm.RetainAll
		req.Messages = append(req.Messages, llm.Message{Role: llm.RoleAssistant,
			Content: llm.BlockList{llm.TextBlock{Text: "reply"}}})
		body, err := buildCompatBody(req, compatProfile{})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"reasoning_content":""`)
	})
}

func TestImageDataURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mediaType string
		data      []byte
		want      string
	}{
		{"png_bytes", "image/png", []byte{1, 2, 3}, "data:image/png;base64,AQID"},
		{"empty_media_and_data", "", nil, "data:;base64,"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, imageDataURL(tc.mediaType, tc.data))
		})
	}
}

func TestThinkTagReplayField(t *testing.T) {
	t.Parallel()

	srv, _ := sseServer(t, "compat/think_tags.sse")
	p := newCompatTestProvider(t, srv.URL)
	m := thinkModel()

	s, err := p.Stream(t.Context(), llm.Request{Model: m})
	require.NoError(t, err)

	msg, _, err := Accumulate(s)
	require.NoError(t, err)
	require.Len(t, msg.Content, 2)
	think, ok := msg.Content[0].(llm.ThinkingBlock)
	require.True(t, ok)
	assert.Equal(t, "reasoning_content", think.Field) // stamped at ingest

	req := llm.Request{
		Model:     m,
		System:    llm.BlockList{llm.TextBlock{Text: "be terse"}},
		Reasoning: llm.ReasoningConfig{Level: llm.LevelHigh, Retain: llm.RetainAll},
		Messages: sameOrigin(m, []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: msg.Content},
		}),
	}
	body, err := buildCompatBody(req, compatProfile{})
	require.NoError(t, err)
	assert.Contains(t, string(body), `"reasoning_content":"pondering"`)
}

// usageSSE is a minimal completions stream ending in the usage chunk an
// include_usage server appends after finish_reason.
const usageSSE = "data: {\"id\":\"c1\",\"model\":\"m1\",\"choices\":[{\"index\":0," +
	"\"delta\":{\"content\":\"Hi\"}}]}\n\n" +
	"data: {\"id\":\"c1\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{}," +
	"\"finish_reason\":\"stop\"}]}\n\n" +
	"data: {\"id\":\"c1\",\"model\":\"m1\",\"choices\":[],\"usage\":{\"prompt_tokens\":12," +
	"\"completion_tokens\":3}}\n\n" +
	"data: [DONE]\n\n"

func TestCompatStreamUsageDowngrade(t *testing.T) {
	t.Parallel()

	t.Run("refusal_downgrades_and_latches", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			call := len(bodies)
			bodies = append(bodies, string(body))
			mu.Unlock()
			if call == 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"Unknown parameter: 'stream_options'"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, usageSSE)
		}))
		t.Cleanup(srv.Close)
		p := newCompatTestProvider(t, srv.URL)

		// the refused first attempt retries without the key and still streams
		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		assert.Contains(t, eventKinds(collect(t, s)), "usage")

		mu.Lock()
		require.Len(t, bodies, 2)
		assert.Contains(t, bodies[0], "stream_options")
		assert.NotContains(t, bodies[1], "stream_options")
		mu.Unlock()

		// the downgrade holds: later requests never send the key again
		s, err = p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		collect(t, s)

		mu.Lock()
		require.Len(t, bodies, 3)
		assert.NotContains(t, bodies[2], "stream_options")
		mu.Unlock()
	})

	t.Run("pydantic_refusal_downgrades", func(t *testing.T) {
		// mistral and pydantic-strict gateways answer 422 naming the key inside
		// detail[].loc rather than an error.message string
		var mu sync.Mutex
		var bodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			call := len(bodies)
			bodies = append(bodies, string(body))
			mu.Unlock()
			if call == 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"object":"error","message":{"detail":[{"type":"extra_forbidden",`+
					`"loc":["body","stream_options","include_usage"],"msg":"Extra inputs are not permitted"}]},`+
					`"type":"invalid_request_error","param":null,"code":null}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, usageSSE)
		}))
		t.Cleanup(srv.Close)
		p := newCompatTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.NoError(t, err)
		assert.Contains(t, eventKinds(collect(t, s)), "usage")

		mu.Lock()
		require.Len(t, bodies, 2)
		assert.Contains(t, bodies[0], "stream_options")
		assert.NotContains(t, bodies[1], "stream_options")
		mu.Unlock()
	})

	t.Run("unrelated_rejection_surfaces", func(t *testing.T) {
		var mu sync.Mutex
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			mu.Lock()
			calls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"model not found"}}`)
		}))
		t.Cleanup(srv.Close)
		p := newCompatTestProvider(t, srv.URL)

		_, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil)})
		require.Error(t, err) // a 400 that names no usage key is not ours to eat
		mu.Lock()
		assert.Equal(t, 1, calls)
		mu.Unlock()
	})

	t.Run("opted_out_never_retries", func(t *testing.T) {
		var mu sync.Mutex
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			mu.Lock()
			calls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Unknown parameter: 'stream_options'"}}`)
		}))
		t.Cleanup(srv.Close)
		p := newCompatTestProvider(t, srv.URL)

		// the key was never sent, so even a usage-key refusal is not ours to interpret
		_, err := p.Stream(t.Context(), llm.Request{Model: compatModel(func(c *llm.Capabilities) {
			c.StreamUsage = false
		})})
		require.Error(t, err)
		mu.Lock()
		assert.Equal(t, 1, calls)
		mu.Unlock()
	})
}

// mandatoryRefusal is OpenRouter's 400 for a request that disables reasoning on
// an endpoint mandating it.
const mandatoryRefusal = `{"error":{"message":"Reasoning is mandatory for this endpoint and cannot be disabled."}}`

// offReq carries an explicit off level, the shape that provokes the mandate refusal.
func offReq(m llm.Model) llm.Request {
	return llm.Request{Model: m, Reasoning: llm.ReasoningConfig{Level: llm.LevelOff}}
}

func TestCompatMandatoryReasoningLatch(t *testing.T) {
	t.Parallel()

	// refusingServer answers the first request with status+body, then streams,
	// returning every request body seen so far
	refusingServer := func(t *testing.T, status int, refusal string) (*compatProvider, func() []string) {
		t.Helper()

		var mu sync.Mutex
		var bodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			call := len(bodies)
			bodies = append(bodies, string(body))
			mu.Unlock()
			if call == 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, refusal)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, usageSSE)
		}))
		t.Cleanup(srv.Close)
		return newCompatTestProvider(t, srv.URL), func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(bodies)
		}
	}

	t.Run("refusal_retries_and_latches", func(t *testing.T) {
		p, bodies := refusingServer(t, http.StatusBadRequest, mandatoryRefusal)

		// the refused first attempt retries at the lowest depth and still streams
		s, err := p.Stream(t.Context(), offReq(compatModel(nil)))
		require.NoError(t, err)
		assert.Contains(t, eventKinds(collect(t, s)), "usage")

		got := bodies()
		require.Len(t, got, 2)
		assert.Contains(t, got[0], `"thinking":{"type":"disabled"}`)
		assert.Contains(t, got[1], `"thinking":{"type":"enabled"}`)
		assert.Contains(t, got[1], `"reasoning_effort":"minimal"`)

		// the latch holds: the next request to this model starts at the lowest depth
		s, err = p.Stream(t.Context(), offReq(compatModel(nil)))
		require.NoError(t, err)
		collect(t, s)

		got = bodies()
		require.Len(t, got, 3)
		assert.NotContains(t, got[2], "disabled")
		assert.Contains(t, got[2], `"thinking":{"type":"enabled"}`)
	})

	t.Run("thinking_wording_422_retries", func(t *testing.T) {
		// routers word the mandate around thinking too, some as a 422
		p, bodies := refusingServer(t, http.StatusUnprocessableEntity,
			`{"error":{"message":"Thinking is mandatory for this model and cannot be disabled"}}`)

		s, err := p.Stream(t.Context(), offReq(compatModel(nil)))
		require.NoError(t, err)
		collect(t, s)

		got := bodies()
		require.Len(t, got, 2)
		assert.Contains(t, got[1], `"thinking":{"type":"enabled"}`)
	})

	t.Run("latch_is_per_model", func(t *testing.T) {
		// one router serves models on both sides of the mandate
		p, bodies := refusingServer(t, http.StatusBadRequest, mandatoryRefusal)

		s, err := p.Stream(t.Context(), offReq(compatModel(nil)))
		require.NoError(t, err)
		collect(t, s)

		other := compatModel(nil)
		other.ID = "m2"
		s, err = p.Stream(t.Context(), offReq(other))
		require.NoError(t, err)
		collect(t, s)

		got := bodies()
		require.Len(t, got, 3)
		assert.Contains(t, got[2], `"thinking":{"type":"disabled"}`) // m2 still asks for off
	})

	t.Run("unrelated_rejection_surfaces", func(t *testing.T) {
		p, bodies := refusingServer(t, http.StatusBadRequest, `{"error":{"message":"model not found"}}`)

		_, err := p.Stream(t.Context(), offReq(compatModel(nil)))
		require.Error(t, err) // a 400 that names no mandate is not ours to eat
		assert.Len(t, bodies(), 1)
	})

	t.Run("reasoning_on_never_retries", func(t *testing.T) {
		// no disable marker was sent, so even the mandate wording is not ours to act on
		p, bodies := refusingServer(t, http.StatusBadRequest, mandatoryRefusal)

		_, err := p.Stream(t.Context(), llm.Request{Model: compatModel(nil),
			Reasoning: llm.ReasoningConfig{Level: llm.LevelHigh}})
		require.Error(t, err)
		assert.Len(t, bodies(), 1)
	})

	t.Run("declared_mandatory_never_retries", func(t *testing.T) {
		// off:null already resolved the request to the lowest depth
		p, bodies := refusingServer(t, http.StatusBadRequest, mandatoryRefusal)
		m := compatModel(func(c *llm.Capabilities) { c.LevelMap = map[llm.Level]*string{llm.LevelOff: nil} })

		_, err := p.Stream(t.Context(), offReq(m))
		require.Error(t, err)
		got := bodies()
		require.Len(t, got, 1)
		assert.Contains(t, got[0], `"thinking":{"type":"enabled"}`)
	})
}

func TestPrepareDropsThinkMarkers(t *testing.T) {
	t.Parallel()

	// the incident shape: a sibling thinking block carries the delta field, the
	// reasoning tail leaked into text still holding its close tag
	poison := []llm.Message{
		llm.Text(llm.RoleUser, "go"),
		{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ThinkingBlock{Text: "head", Field: "reasoning_content"},
			llm.TextBlock{Text: "tail of the reasoning</think>the actual answer"},
			llm.ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
		}},
		{Role: llm.RoleUser, Content: llm.BlockList{
			llm.ToolResultBlock{CallID: "c1", ToolName: "read", Content: llm.BlockList{llm.TextBlock{Text: "file"}}},
		}},
	}

	for name, caps := range map[string]llm.Capabilities{
		"tags_configured": func() llm.Capabilities {
			c := compatModel(nil).Caps
			c.ThinkOpen, c.ThinkClose = llm.ThinkOpenTag, llm.ThinkCloseTag
			return c
		}(),
		"tags_defaulted":  compatModel(func(c *llm.Capabilities) { c.ThinkOpen, c.ThinkClose = "", "" }).Caps,
		"replay_provider": compatModel(func(c *llm.Capabilities) { c.ReasoningReplay = true }).Caps,
	} {
		t.Run(name, func(t *testing.T) {
			m := compatModel(func(c *llm.Capabilities) { *c = caps })
			body, err := buildCompatBody(llm.Request{
				Model: m, Messages: poison,
				Reasoning: llm.ReasoningConfig{Level: llm.LevelHigh, Retain: llm.RetainAll},
			}, compatProfile{})
			require.NoError(t, err)
			assert.NotContains(t, string(body), "<think>")
			assert.NotContains(t, string(body), "</think>")
		})
	}
}
