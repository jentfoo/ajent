package wire

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// responsesModel returns an OpenAI model with optional capability tweaks.
func responsesModel(fn func(*llm.Capabilities)) llm.Model {
	caps := responsesCaps()
	if fn != nil {
		fn(&caps)
	}
	return llm.Model{Provider: "openai", ID: "gpt-5", ContextWindow: 400000, MaxOutput: 100000, Caps: caps}
}

func newResponsesTestProvider(t *testing.T, url string) *responsesProvider {
	t.Helper()

	c, err := newHTTPClient(clientOptions{provider: "openai", baseURL: url})
	require.NoError(t, err)
	return newResponsesProvider("openai", c)
}

func TestResponsesProviderStream(t *testing.T) {
	t.Parallel()

	t.Run("text_only", func(t *testing.T) {
		srv, req := sseServer(t, "openai/text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		events := collect(t, s)

		assert.Equal(t, "/responses", req.Path)
		assert.Equal(t, "Hello there", textOf(events))
		assert.Equal(t, []string{
			"message_start", "text_start", "text_delta", "text_delta",
			"text_end", "usage", "done",
		}, eventKinds(events))
	})

	t.Run("refusal_delta_only", func(t *testing.T) {
		srv, _ := sseServer(t, "openai/refusal.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		events := collect(t, s)
		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}

		// refusal deltas stream like output text, so a refusal-only reply has the
		// shape any answer has
		assert.Equal(t, "I cannot help with that.", textOf(events))
		assert.Equal(t, []string{
			"message_start", "text_start", "text_delta", "text_delta",
			"text_end", "usage", "done",
		}, eventKinds(events))
		assert.Equal(t, llm.StopEndTurn, events[len(events)-1].StopReason)

		msg := acc.Message()
		require.Len(t, msg.Content, 1) // the completed refusal does not duplicate the streamed one
		assert.Equal(t, llm.TextBlock{Text: "I cannot help with that.",
			Signature: encodeTextSignature("msg_rf", "")}, msg.Content[0])
	})

	t.Run("completed_refusal", func(t *testing.T) {
		// a terminal response can carry refusal content with no deltas behind it,
		// so the output re-surfaces it instead of dropping the turn
		srv, _ := sseServer(t, "openai/refusal_completed.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		events := collect(t, s)
		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}

		assert.Equal(t, "Sorry, I cannot assist with that.", textOf(events))
		assert.Equal(t, []string{
			"message_start", "text_start", "text_delta", "text_end", "usage", "done",
		}, eventKinds(events))

		msg := acc.Message()
		require.Len(t, msg.Content, 1)
		assert.Equal(t, llm.TextBlock{Text: "Sorry, I cannot assist with that.",
			Signature: encodeTextSignature("msg_rc", "")}, msg.Content[0])
		assert.Equal(t, llm.StopEndTurn, events[len(events)-1].StopReason)
	})

	t.Run("output_text_control", func(t *testing.T) {
		// only refusal content backfills: completed output text without deltas
		// stays an empty turn, the shape normal text streaming already covers
		srv, _ := sseServer(t, "openai/completed_text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		events := collect(t, s)
		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}

		assert.Empty(t, textOf(events))
		assert.Empty(t, acc.Message().Content)
		assert.Equal(t, []string{"message_start", "usage", "done"}, eventKinds(events))
	})

	t.Run("refusal_replaces_empty_stream", func(t *testing.T) {
		// a server can emit the message item frames while swallowing every refusal
		// delta, so the backfill replaces the empty block the done event left
		srv, _ := sseServer(t, "openai/refusal_silent_item.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		events := collect(t, s)
		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}

		msg := acc.Message()
		require.Len(t, msg.Content, 1)
		assert.Equal(t, llm.TextBlock{Text: "I cannot do that.",
			Signature: encodeTextSignature("msg_re", "")}, msg.Content[0])
	})

	t.Run("usage_splits_cached_input", func(t *testing.T) {
		srv, _ := sseServer(t, "openai/text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		_, usage, err := Accumulate(s)
		require.NoError(t, err)
		assert.Equal(t, llm.Usage{Input: 40, Output: 7, CacheRead: 10}, usage)
	})

	t.Run("reasoning_carries_its_replay_tokens", func(t *testing.T) {
		srv, _ := sseServer(t, "openai/encrypted_reasoning.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, usage, err := Accumulate(s)
		require.NoError(t, err)
		require.Len(t, msg.Content, 2)

		think, ok := msg.Content[0].(llm.ThinkingBlock)
		require.True(t, ok)
		assert.Equal(t, "weighing options", think.Text)
		assert.Equal(t, "rs_abc", think.ItemID)
		assert.Equal(t, "ENCRYPTED-PAYLOAD", think.Encrypted)
		assert.JSONEq(t, `{"type":"reasoning","id":"rs_abc","encrypted_content":"ENCRYPTED-PAYLOAD","summary":[]}`,
			string(think.Item))
		assert.Equal(t, llm.TextBlock{Text: "the answer", Signature: encodeTextSignature("msg_02", "")}, msg.Content[1])
		assert.Equal(t, 25, usage.Reasoning)

		// without the item id and encrypted payload a stateless replay is
		// rejected, which is what breaks multi turn reasoning
		m := responsesModel(nil)
		body, err := buildResponsesBody(llm.Request{
			Model:     m,
			Messages:  sameOrigin(m, []llm.Message{llm.Text(llm.RoleUser, "q"), msg}),
			Reasoning: llm.ReasoningConfig{Retain: llm.RetainAll},
		})
		require.NoError(t, err)
		assert.Contains(t, string(body), `"id":"rs_abc"`)
		assert.Contains(t, string(body), `"encrypted_content":"ENCRYPTED-PAYLOAD"`)
	})

	t.Run("tool_call_arguments_split", func(t *testing.T) {
		srv, _ := sseServerChunked(t, "openai/tool_call.sse", 19)
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)

		events := collect(t, s)
		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}
		require.NoError(t, acc.Err())

		msg := acc.Message()
		require.Len(t, msg.Content, 1)

		call, ok := msg.Content[0].(llm.ToolCallBlock)
		require.True(t, ok)
		assert.Equal(t, "call_abc|fc_1", call.ID) // call id piped with the item id
		assert.Equal(t, "read", call.Name)
		assert.JSONEq(t, `{"path":"main.go"}`, string(call.Input))

		assert.Equal(t, llm.StopToolUse, events[len(events)-1].StopReason)
	})

	t.Run("failure_surfaces_the_partial", func(t *testing.T) {
		srv, _ := sseServer(t, "openai/failed.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		var events []llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			events = append(events, ev)
		}
		require.Error(t, s.Err())
		assert.Equal(t, "partial", textOf(events))
		assert.Equal(t, llm.StopError, events[len(events)-1].StopReason)
		require.ErrorContains(t, s.Err(), "upstream exploded")
		ok, _ := llm.Recoverable(s.Err())
		assert.True(t, ok) // server_error retries like a pre-stream 500
	})

	t.Run("close_mid_stream_is_not_an_error", func(t *testing.T) {
		srv, _ := sseServer(t, "openai/text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)

		_, ok := s.Next()
		require.True(t, ok)
		require.NoError(t, s.Close())

		_, ok = s.Next()
		assert.False(t, ok)
		assert.NoError(t, s.Err())
	})

	t.Run("reasoning_text_and_summary_separator", func(t *testing.T) {
		srv, _ := sseServer(t, "openai/reasoning_text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		require.Len(t, msg.Content, 1)
		think, ok := msg.Content[0].(llm.ThinkingBlock)
		require.True(t, ok)
		// inline reasoning_text deltas feed the thinking block, and summary_part.done
		// inserts a separator between them
		assert.Equal(t, "step one \n\nstep two", think.Text)
	})

	t.Run("summary_parts_no_trailing_sep", func(t *testing.T) {
		srv, _ := sseServer(t, "openai/summary_parts.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		events := collect(t, s)
		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}
		msg := acc.Message()
		require.Len(t, msg.Content, 1)

		// the final part.done emits nothing, leaving no trailing separator
		assert.Equal(t, "checking \n\nthe diff", thinkingOf(events))
		think, ok := msg.Content[0].(llm.ThinkingBlock)
		require.True(t, ok)
		assert.Equal(t, "checking \n\nthe diff", think.Text)
		assert.Equal(t, "rs_parts", think.ItemID)
	})

	t.Run("encrypted_payload_backfilled_from_completed", func(t *testing.T) {
		srv, _ := sseServer(t, "openai/encrypted_backfill.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		require.Len(t, msg.Content, 1)
		think, ok := msg.Content[0].(llm.ThinkingBlock)
		require.True(t, ok)
		assert.Equal(t, "pondering ", think.Text)
		// the done event carried no payload. response.completed supplied it and
		// the accumulator replaced the earlier block in place
		assert.Equal(t, "ENC-LATE", think.Encrypted)
		assert.Contains(t, string(think.Item), `"encrypted_content":"ENC-LATE"`)
	})

	t.Run("falls_back_to_chat_completions", func(t *testing.T) {
		// the dialect is chosen per model from the resolved capabilities
		srv, req := sseServer(t, "compat/text.sse")
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{
			Model: responsesModel(func(c *llm.Capabilities) { c.MaxTokensField = llm.FieldMaxCompletion }),
		})
		require.NoError(t, err)
		events := collect(t, s)

		// the fallback appends the provider default like any other endpoint
		assert.Equal(t, "/chat/completions", req.Path)
		assert.Equal(t, "Hello world", textOf(events))
	})
}

func TestResponsesFallbackToolResultImages(t *testing.T) {
	t.Parallel()

	// a responses-dialect model riding the compat fallback must carry its
	// tool-result images onto the wire, not drop them while estimating them
	srv, req := sseServer(t, "compat/text.sse")
	p := newResponsesTestProvider(t, srv.URL)
	m := responsesModel(func(c *llm.Capabilities) {
		c.MaxTokensField = llm.FieldMaxCompletion
		c.Images = true
	})

	s, err := p.Stream(t.Context(), llm.Request{Model: m, Messages: []llm.Message{
		{Role: llm.RoleAssistant, Content: llm.BlockList{llm.ToolCallBlock{ID: "c1", Name: "read"}}},
		{Role: llm.RoleUser, Content: llm.BlockList{llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{
			llm.ImageBlock{MediaType: "image/png", Data: []byte{1}},
		}}}},
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	assert.Equal(t, "/chat/completions", req.Path)
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(req.Body, &body))
	require.Len(t, body.Messages, 3)

	tool := body.Messages[1]
	assert.Equal(t, "tool", tool.Role)
	assert.Equal(t, "(see attached image)", tool.Content)

	attach := body.Messages[2]
	assert.Equal(t, "user", attach.Role)
	parts, ok := attach.Content.([]any)
	require.True(t, ok)
	require.Len(t, parts, 2)
	assert.Equal(t, "Attached image(s) from tool result:", parts[0].(map[string]any)["text"])
	img := parts[1].(map[string]any)["image_url"].(map[string]any)
	assert.Contains(t, img["url"], "data:image/png;base64,")
}

func TestResponsesStreamTruncated(t *testing.T) {
	t.Parallel()

	collectStop := func(t *testing.T, fixture string) (string, llm.StopReason, error) {
		t.Helper()

		srv, _ := sseServer(t, fixture)
		p := newResponsesTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		var events []llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			events = append(events, ev)
		}
		require.Error(t, s.Err())
		last := events[len(events)-1]
		return textOf(events), last.StopReason, last.Err
	}

	t.Run("eof_without_terminal_flags_truncation", func(t *testing.T) {
		text, stop, err := collectStop(t, "openai/truncated.sse")
		assert.Equal(t, "Hello there", text) // the partial is still delivered
		require.ErrorIs(t, err, llm.ErrStreamTruncated)
		assert.Equal(t, llm.StopError, stop)
	})

	t.Run("eof_tool_call_is_still_truncation", func(t *testing.T) {
		_, stop, err := collectStop(t, "openai/truncated_tool.sse")
		require.ErrorIs(t, err, llm.ErrStreamTruncated) // sawTool must not mask the drop
		assert.Equal(t, llm.StopError, stop)
	})

	t.Run("incomplete_max_output_is_truncation", func(t *testing.T) {
		stop := collectIncompleteStop(t, "openai/incomplete_max_tokens.sse")
		assert.Equal(t, llm.StopMaxTokens, stop)
	})

	t.Run("incomplete_content_filter_is_not_truncation", func(t *testing.T) {
		// a non-token incompletion must not be retried as output truncation
		stop := collectIncompleteStop(t, "openai/incomplete_content_filter.sse")
		assert.Equal(t, llm.StopIncomplete, stop)
	})
}

func TestResponsesStreamFinish(t *testing.T) {
	t.Parallel()

	// bareStream returns a stream over an empty body, so finish can be driven
	// directly without a server.
	bareStream := func(t *testing.T) *responsesStream {
		t.Helper()

		return newResponsesStream(t.Context(),
			&http.Response{Body: io.NopCloser(strings.NewReader(""))}, "openai", nil)
	}

	t.Run("terminal_frame_is_clean", func(t *testing.T) {
		s := bareStream(t)
		s.status = "completed"

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
		assert.Equal(t, llm.StopEndTurn, done.StopReason)
	})

	t.Run("clean_eof_without_terminal_is_truncation", func(t *testing.T) {
		s := bareStream(t)

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.ErrorIs(t, done.Err, llm.ErrStreamTruncated)
		assert.Equal(t, llm.StopError, done.StopReason)
	})

	t.Run("deliberate_close_stays_clean", func(t *testing.T) {
		s := bareStream(t)
		require.NoError(t, s.Close())

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
		assert.Equal(t, llm.StopEndTurn, done.StopReason) // absent status infers end turn
	})

	t.Run("cancelled_context_stays_clean", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s := newResponsesStream(ctx,
			&http.Response{Body: io.NopCloser(strings.NewReader(""))}, "openai", nil)

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
	})
}

// collectIncompleteStop drives an incomplete fixture to llm.EventDone and returns its stop reason.
func collectIncompleteStop(t *testing.T, fixture string) llm.StopReason {
	t.Helper()

	srv, _ := sseServer(t, fixture)
	p := newResponsesTestProvider(t, srv.URL)

	s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	var events []llm.Event
	for ev, ok := s.Next(); ok; ev, ok = s.Next() {
		events = append(events, ev)
	}
	require.NoError(t, s.Err())
	return events[len(events)-1].StopReason
}

func TestBuildResponsesBody(t *testing.T) {
	t.Parallel()

	baseReq := func() llm.Request {
		return llm.Request{
			Model:     responsesModel(nil),
			System:    llm.BlockList{llm.TextBlock{Text: "be terse"}},
			Messages:  []llm.Message{llm.Text(llm.RoleUser, "hi")},
			MaxTokens: 1000,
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
	// answered pairs a result with the assistant call it answers: llm.Prepare drops a
	// result no call in the request answers
	answered := func(result llm.Message) []llm.Message {
		return []llm.Message{{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ToolCallBlock{ID: "call_1|fc_1", Name: "read", Input: json.RawMessage(`{}`)},
		}}, result}
	}

	t.Run("system_message_in_messages_stays_an_item", func(t *testing.T) {
		req := baseReq()
		req.Messages = []llm.Message{llm.Text(llm.RoleSystem, "head"), llm.Text(llm.RoleUser, "hi")}
		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		// not wire-neutral with llm.Request.System: instructions stay top level while
		// the message ships as a developer-role item, so the lift leaves it alone
		assert.Contains(t, string(body), `"instructions":"be terse"`)
		input := decode(t, body)["input"].([]any)
		require.Len(t, input, 2)
		assert.Equal(t, "developer", input[0].(map[string]any)["role"])
		assert.Equal(t, "head", input[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"])
		assert.Equal(t, "user", input[1].(map[string]any)["role"])
	})

	t.Run("system_becomes_instructions", func(t *testing.T) {
		body, err := buildResponsesBody(baseReq())
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"model": "gpt-5",
			"stream": true,
			"store": false,
			"max_output_tokens": 1000,
			"reasoning": {"effort": "none"},
			"instructions": "be terse",
			"input": [
				{"type": "message", "role": "user", "status": "completed", "id": "msg_pi_0",
					"content": [{"type": "input_text", "text": "hi"}]}
			]
		}`, string(body))
	})

	t.Run("prompt_cache_key_from_session", func(t *testing.T) {
		req := baseReq() // openai flavor defaults SupportsExplicitPromptCache on
		req.SessionID = "sess-1"
		req.Cache = llm.CachePolicy{Enabled: true}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		assert.Contains(t, string(body), `"prompt_cache_key":"sess-1"`)
	})

	t.Run("prompt_cache_key_clamped", func(t *testing.T) {
		req := baseReq()
		req.SessionID = strings.Repeat("k", 100)
		req.Cache = llm.CachePolicy{Enabled: true}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		// trimmed to the api cap, not truncated at an arbitrary byte
		assert.Contains(t, string(body), `"prompt_cache_key":"`+strings.Repeat("k", openaiPromptCacheKeyLimit)+`"`)
	})

	t.Run("no_prompt_cache_key_without_policy", func(t *testing.T) {
		req := baseReq()
		req.SessionID = "sess-1" // capable but llm.CachePolicy not requested

		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "prompt_cache_key")
	})

	t.Run("no_prompt_cache_key_without_session", func(t *testing.T) {
		req := baseReq()
		req.Cache = llm.CachePolicy{Enabled: true} // requested but no key to send

		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "prompt_cache_key")
	})

	t.Run("prompt_cache_key_mode_decides", func(t *testing.T) {
		// the openai flavor defaults the key on, so the mode has to override both ways
		cached := func(t *testing.T, mode llm.PromptCacheKeyMode, capable bool) bool {
			t.Helper()
			req := baseReq()
			req.SessionID = t.Name()
			req.Cache = llm.CachePolicy{Enabled: true}
			req.Model.Caps.PromptCacheKeyMode = mode
			req.Model.Caps.SupportsExplicitPromptCache = capable
			body, err := buildResponsesBody(req)
			require.NoError(t, err)
			return strings.Contains(string(body), `"prompt_cache_key"`)
		}
		assert.False(t, cached(t, llm.PromptCacheKeyDisabled, true))
		assert.True(t, cached(t, llm.PromptCacheKeyEnabled, false))
		assert.True(t, cached(t, llm.PromptCacheKeyAuto, true))
		assert.False(t, cached(t, llm.PromptCacheKeyAuto, false))
	})

	t.Run("assistant_text_uses_the_output_type", func(t *testing.T) {
		req := baseReq()
		req.Messages = []llm.Message{llm.Text(llm.RoleUser, "q"), llm.Text(llm.RoleAssistant, "a")}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		assert.Contains(t, string(body), `"type":"output_text"`)
	})

	t.Run("tools_are_flat_not_nested", func(t *testing.T) {
		req := baseReq()
		req.Tools = []llm.ToolSchema{{Name: "read", Description: "read a file",
			Parameters: json.RawMessage(`{"type":"object"}`)}}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		tools := decode(t, body)["tools"].([]any)
		require.Len(t, tools, 1)
		tool := tools[0].(map[string]any)
		assert.Equal(t, "function", tool["type"])
		assert.Equal(t, "read", tool["name"]) // not under a "function" key
		assert.NotContains(t, tool, "function")
	})

	t.Run("reasoning_effort_and_encrypted_include", func(t *testing.T) {
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		m := decode(t, body)
		reasoning := m["reasoning"].(map[string]any)
		assert.Equal(t, "high", reasoning["effort"])
		assert.Equal(t, "auto", reasoning["summary"])
		assert.Equal(t, []any{respEncryptedInclude}, m["include"])
		assert.Equal(t, false, m["store"])
	})

	t.Run("no_include_without_reasoning", func(t *testing.T) {
		body, err := buildResponsesBody(baseReq())
		require.NoError(t, err)
		assert.NotContains(t, decode(t, body), "include")
	})

	t.Run("extra_body_folds_in_sampling_params", func(t *testing.T) {
		// sampling params ride ExtraBody. On the Responses dialect they are the only
		// temperature/top_p channel since the agent never sets llm.Request.Temperature.
		req := baseReq()
		req.Model.Caps.ExtraBody = map[string]json.RawMessage{"top_k": json.RawMessage(`40`)}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		assert.InDelta(t, 40, decode(t, body)["top_k"], 0.001)
	})

	t.Run("request_extra_body_wins_over_model", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.ExtraBody = map[string]json.RawMessage{
			"top_p": json.RawMessage(`0.9`), "seed": json.RawMessage(`1`),
		}
		req.ExtraBody = map[string]json.RawMessage{"top_p": json.RawMessage(`0.5`)}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		m := decode(t, body)
		assert.InDelta(t, 0.5, m["top_p"], 0.001) // the request layer wins
		assert.InDelta(t, 1, m["seed"], 0.001)    // model keys still merge through
	})

	t.Run("extra_body_maps_are_not_mutated", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.ExtraBody = map[string]json.RawMessage{"top_p": json.RawMessage(`0.9`)}
		req.ExtraBody = map[string]json.RawMessage{"seed": json.RawMessage(`1`)}

		_, err := buildResponsesBody(req)
		require.NoError(t, err)

		assert.Equal(t, map[string]json.RawMessage{"top_p": json.RawMessage(`0.9`)}, req.Model.Caps.ExtraBody)
		assert.Equal(t, map[string]json.RawMessage{"seed": json.RawMessage(`1`)}, req.ExtraBody)
	})

	t.Run("store_false_without_reasoning", func(t *testing.T) {
		// replay rides the encrypted payload so storage is always opted out
		body, err := buildResponsesBody(baseReq())
		require.NoError(t, err)
		assert.Equal(t, false, decode(t, body)["store"])
	})

	t.Run("level_off_names_the_none_effort", func(t *testing.T) {
		// reasoning:{effort:"none"} is sent for off so the model stops
		// thinking. A model that cannot stop resolves off to its lowest depth.
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelOff}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		reasoning := decode(t, body)["reasoning"].(map[string]any)
		assert.Equal(t, "none", reasoning["effort"])
	})

	t.Run("unset_writes_no_reasoning_field", func(t *testing.T) {
		// unset writes neither an effort nor the off spelling, and never asks for
		// the encrypted include; the same request at off still names none above
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelUnset}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		m := decode(t, body)
		assert.NotContains(t, m, "reasoning")
		assert.NotContains(t, m, "include")
	})

	t.Run("off_null_uses_lowest_effort", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.LevelMap = map[llm.Level]*string{llm.LevelOff: nil}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		reasoning := decode(t, body)["reasoning"].(map[string]any)
		assert.Equal(t, "minimal", reasoning["effort"])
	})

	t.Run("unsupported_level_clamps_internally", func(t *testing.T) {
		// xhigh is opt-in. A bare build clamps to high so the encoder never sends
		// an unmapped level even when no agent pre-clamped it.
		req := baseReq()
		req.Reasoning = llm.ReasoningConfig{Level: llm.LevelXHigh}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		reasoning := decode(t, body)["reasoning"].(map[string]any)
		assert.Equal(t, "high", reasoning["effort"])
	})

	t.Run("tool_calls_and_results_become_items", func(t *testing.T) {
		req := baseReq()
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "read it"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_1", Name: "read", Input: json.RawMessage(`{"p":1}`)},
			}},
			{Role: llm.RoleTool, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_1", Content: llm.BlockList{llm.TextBlock{Text: "body"}}},
			}},
		}
		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		input := decode(t, body)["input"].([]any)
		require.Len(t, input, 3)

		call := input[1].(map[string]any)
		assert.Equal(t, "function_call", call["type"])
		assert.Equal(t, "call_1", call["call_id"])

		result := input[2].(map[string]any)
		assert.Equal(t, "function_call_output", result["type"])
		assert.Equal(t, "body", result["output"])
	})

	t.Run("max_output_tokens_clamped_to_the_floor", func(t *testing.T) {
		req := baseReq()
		req.MaxTokens = 5 // below openai's floor of 16

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		m := decode(t, body)
		assert.Equal(t, respMinOutputTokens, int(m["max_output_tokens"].(float64)))
	})

	t.Run("tool_result_images_become_parts", func(t *testing.T) {
		req := baseReq()
		req.Messages = []llm.Message{
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_1|fc_9", Name: "read", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleTool, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_1|fc_9", Content: llm.BlockList{
					llm.TextBlock{Text: "body"},
					llm.ImageBlock{MediaType: "image/png", Data: []byte{1}},
				}},
			}},
		}
		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		input := decode(t, body)["input"].([]any)
		result := input[len(input)-1].(map[string]any)
		assert.Equal(t, "function_call_output", result["type"])
		parts := result["output"].([]any)
		require.Len(t, parts, 2)
		assert.Equal(t, map[string]any{"type": "input_text", "text": "body"}, parts[0])
		img := parts[1].(map[string]any)
		assert.Equal(t, "input_image", img["type"])
		assert.Contains(t, img["image_url"], "data:image/png;base64,AQ==")
	})

	t.Run("tool_result_images_stay_text_when_unsupported", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Images = false
		req.Messages = []llm.Message{
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_1|fc_9", Name: "read", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleTool, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_1|fc_9", Content: llm.BlockList{
					llm.ImageBlock{MediaType: "image/png", Data: []byte{1}},
				}},
			}},
		}
		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		input := decode(t, body)["input"].([]any)
		result := input[len(input)-1].(map[string]any)
		// the image is dropped to a text placeholder rather than emitted as a parts array
		assert.Equal(t, "(tool image omitted: model does not support images)", result["output"])
	})

	t.Run("mid_conversation_system_folds", func(t *testing.T) {
		// without the opt-in, Prepare folds the instruction into the leading prompt
		req := baseReq()
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "hi"),
			{Role: llm.RoleSystem, Content: llm.BlockList{llm.TextBlock{Text: "stay on topic"}}},
		}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		assert.Equal(t, "be terse\nstay on topic", decode(t, body)["instructions"])
		input := decode(t, body)["input"].([]any)
		require.Len(t, input, 1)
		assert.Equal(t, "user", input[0].(map[string]any)["role"])
	})

	t.Run("mid_conversation_system_becomes_developer", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.SupportsMidConvoSystemMessages = true
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "hi"),
			{Role: llm.RoleSystem, Content: llm.BlockList{llm.TextBlock{Text: "stay on topic"}}},
		}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		assert.Equal(t, "be terse", decode(t, body)["instructions"])
		input := decode(t, body)["input"].([]any)
		sys := input[len(input)-1].(map[string]any)
		assert.Equal(t, "message", sys["type"])
		assert.Equal(t, "developer", sys["role"])
	})

	t.Run("mid_conversation_system_stays_system_without_dev_role", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.DeveloperRole = false
		req.Messages = []llm.Message{
			{Role: llm.RoleSystem, Content: llm.BlockList{llm.TextBlock{Text: "behave"}}},
		}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		input := decode(t, body)["input"].([]any)
		sys := input[0].(map[string]any)
		assert.Equal(t, "system", sys["role"])
	})

	t.Run("image_becomes_an_input_image", func(t *testing.T) {
		req := baseReq()
		req.Messages = []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{
			llm.ImageBlock{MediaType: "image/png", Data: []byte{1, 2, 3}},
		}}}
		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		assert.Contains(t, string(body), `"type":"input_image"`)
		assert.Contains(t, string(body), "data:image/png;base64,AQID")
	})

	t.Run("image_downgraded_when_unsupported", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Images = false
		req.Messages = []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{
			llm.ImageBlock{MediaType: "image/png", Data: []byte{1}},
		}}}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)
		assert.Contains(t, string(body), "(image omitted: model does not support images)")
	})

	t.Run("tool_choice_modes", func(t *testing.T) {
		tests := []struct {
			name     string
			choice   llm.ToolChoice
			expected any
		}{
			{"auto_is_omitted", llm.ToolChoice{Mode: llm.ToolChoiceAuto}, nil},
			{"none", llm.ToolChoice{Mode: llm.ToolChoiceNone}, "none"},
			{"required", llm.ToolChoice{Mode: llm.ToolChoiceRequired}, "required"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				req := baseReq()
				req.Tools = []llm.ToolSchema{{Name: "read"}}
				req.ToolChoice = tc.choice

				body, err := buildResponsesBody(req)
				require.NoError(t, err)

				m := decode(t, body)
				if tc.expected == nil {
					assert.NotContains(t, m, "tool_choice")
					return
				}
				assert.Equal(t, tc.expected, m["tool_choice"])
			})
		}
	})

	t.Run("grammar_tool_when_capable", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.SupportsGrammarTools = true
		schema, ok := makeStrictAnthropicSchema(json.RawMessage(`{"type":"object",` +
			`"properties":{"input":{"type":"string"}},"required":["input"]}`))
		require.True(t, ok)
		req.Tools = []llm.ToolSchema{{
			Name: "apply", Parameters: schema,
			Grammar: &llm.ToolGrammar{Syntax: "regex", Definition: `start`},
		}}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		tools := decode(t, body)["tools"].([]any)
		require.Len(t, tools, 1)
		tool := tools[0].(map[string]any)
		assert.Equal(t, "custom", tool["type"])
		format := tool["format"].(map[string]any)
		assert.Equal(t, "grammar", format["type"])
		assert.Equal(t, "regex", format["syntax"])
	})

	t.Run("grammar_tool_ignored_without_capability", func(t *testing.T) {
		req := baseReq() // SupportsGrammarTools defaults off
		schema, ok := makeStrictAnthropicSchema(json.RawMessage(`{"type":"object",` +
			`"properties":{"input":{"type":"string"}},"required":["input"]}`))
		require.True(t, ok)
		req.Tools = []llm.ToolSchema{{
			Name: "apply", Parameters: schema,
			Grammar: &llm.ToolGrammar{Syntax: "regex", Definition: `start`},
		}}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		tools := decode(t, body)["tools"].([]any)
		tool := tools[0].(map[string]any)
		assert.Equal(t, "function", tool["type"]) // falls back to a plain function
	})

	t.Run("strict_false_when_capable", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.SupportsStrict = true
		req.Tools = []llm.ToolSchema{{Name: "read1"}}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		tools := decode(t, body)["tools"].([]any)
		require.Len(t, tools, 1)
		assert.Equal(t, false, tools[0].(map[string]any)["strict"])
	})

	t.Run("strict_absent_by_default", func(t *testing.T) {
		req := baseReq() // responses flavor defaults leave the strict gate off
		req.Tools = []llm.ToolSchema{{Name: "read1"}}

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		tools := decode(t, body)["tools"].([]any)
		assert.NotContains(t, tools[0].(map[string]any), "strict")
	})

	t.Run("added_tools_as_additional_items", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.SupportsAdditionalTools = true
		schema, ok := makeStrictAnthropicSchema(json.RawMessage(`{"type":"object",` +
			`"properties":{}}`))
		require.True(t, ok)
		req.Tools = []llm.ToolSchema{{Name: "read2", Description: "reads a file", Parameters: schema, Deferred: true}}
		req.Messages = append(req.Messages, answered(llm.Message{Role: llm.RoleUser, Content: llm.BlockList{
			llm.ToolResultBlock{CallID: "call_1|fc_1", ToolName: "read2",
				Content: llm.BlockList{llm.TextBlock{Text: "ok"}}, AddedToolNames: []string{"read2"}},
		}})...)

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		// deferred tools stay out of the top-level list, so only the injected item carries them
		_, hasTools := decode(t, body)["tools"]
		assert.False(t, hasTools)

		input := decode(t, body)["input"].([]any)
		last := input[len(input)-1].(map[string]any)
		assert.Equal(t, "additional_tools", last["type"])
		addedTools := last["tools"].([]any)
		require.Len(t, addedTools, 1)
		assert.Equal(t, "read2", addedTools[0].(map[string]any)["name"])
	})

	t.Run("immediate_tool_not_reinjected", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.SupportsAdditionalTools = true
		schema, ok := makeStrictAnthropicSchema(json.RawMessage(`{"type":"object",` +
			`"properties":{}}`))
		require.True(t, ok)
		req.Tools = []llm.ToolSchema{{Name: "read2", Description: "reads a file", Parameters: schema, Deferred: false}}
		req.Messages = append(req.Messages, answered(llm.Message{Role: llm.RoleUser, Content: llm.BlockList{
			llm.ToolResultBlock{CallID: "call_1|fc_1", ToolName: "read2",
				Content: llm.BlockList{llm.TextBlock{Text: "ok"}}, AddedToolNames: []string{"read2"}},
		}})...)

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		// an immediate tool is already top-level and must not be injected again
		tools := decode(t, body)["tools"].([]any)
		assert.Equal(t, "read2", tools[0].(map[string]any)["name"])
		input := decode(t, body)["input"].([]any)
		assert.Equal(t, "function_call_output", input[len(input)-1].(map[string]any)["type"])
	})

	t.Run("added_tools_use_client_search_when_capable", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.SupportsToolSearch = true
		schema, ok := makeStrictAnthropicSchema(json.RawMessage(`{"type":"object",` +
			`"properties":{}}`))
		require.True(t, ok)
		req.Tools = []llm.ToolSchema{{Name: "find2", Description: "finds a file", Parameters: schema, Deferred: true}}
		req.Messages = append(req.Messages, answered(llm.Message{Role: llm.RoleUser, Content: llm.BlockList{
			llm.ToolResultBlock{CallID: "call_1|fc_1", ToolName: "find2",
				Content: llm.BlockList{llm.TextBlock{Text: "ok"}}, AddedToolNames: []string{"find2"}},
		}})...)

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		input := decode(t, body)["input"].([]any)
		callItem := input[len(input)-2].(map[string]any)
		outItem := input[len(input)-1].(map[string]any)
		assert.Equal(t, "tool_search_call", callItem["type"])
		assert.Equal(t, "client", callItem["execution"].(map[string]any)["type"])
		assert.Equal(t, "tool_search_output", outItem["type"])
	})

	t.Run("added_tools_ignored_without_capability", func(t *testing.T) {
		req := baseReq() // both deferred-tool caps default off
		schema, ok := makeStrictAnthropicSchema(json.RawMessage(`{"type":"object",` +
			`"properties":{}}`))
		require.True(t, ok)
		req.Tools = []llm.ToolSchema{{Name: "read3", Description: "reads a file", Parameters: schema, Deferred: false}}
		req.Messages = append(req.Messages, answered(llm.Message{Role: llm.RoleUser, Content: llm.BlockList{
			llm.ToolResultBlock{CallID: "call_1|fc_1", ToolName: "read3",
				Content: llm.BlockList{llm.TextBlock{Text: "ok"}}, AddedToolNames: []string{"read3"}},
		}})...)

		body, err := buildResponsesBody(req)
		require.NoError(t, err)

		// only the function_call_output is emitted, no tool payload follows
		input := decode(t, body)["input"].([]any)
		assert.Equal(t, "function_call_output", input[len(input)-1].(map[string]any)["type"])
	})
}

func TestResponsesReplayRoundTrip(t *testing.T) {
	t.Parallel()

	srv, _ := sseServer(t, "openai/replay_multiturn.sse")
	p := newResponsesTestProvider(t, srv.URL)

	s, err := p.Stream(t.Context(), llm.Request{Model: responsesModel(nil)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	msg, _, err := Accumulate(s)
	require.NoError(t, err)
	require.Len(t, msg.Content, 3)

	rm := responsesModel(nil)
	body, err := buildResponsesBody(llm.Request{
		Model:     rm,
		Messages:  sameOrigin(rm, []llm.Message{llm.Text(llm.RoleUser, "q"), msg}),
		Reasoning: llm.ReasoningConfig{Retain: llm.RetainAll},
	})
	require.NoError(t, err)

	var m map[string]any
	require.NoError(t, json.Unmarshal(body, &m))
	input := m["input"].([]any)
	// the trailing tool call is answered by a synthetic result (orphan synthesis)
	require.Len(t, input, 5)

	// the reasoning item replays byte-identical, summary included
	reasoning, err := json.Marshal(input[1])
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"reasoning","id":"rs_replay","encrypted_content":"ENC-REPLAY","summary":[{"type":"summary_text","text":"checking files"}]}`,
		string(reasoning))

	// the message item keeps its original id and phase, in block order before the call
	message := input[2].(map[string]any)
	assert.Equal(t, "message", message["type"])
	assert.Equal(t, "msg_02", message["id"])
	assert.Equal(t, "final_answer", message["phase"])
	assert.Equal(t, "completed", message["status"])

	call := input[3].(map[string]any)
	assert.Equal(t, "function_call", call["type"])
	assert.Equal(t, "fc_replay", call["id"])
	assert.Equal(t, "call_replay", call["call_id"])
}

func TestResponsesItemsReplay(t *testing.T) {
	t.Parallel()

	decode := func(t *testing.T, body []byte) []any {
		t.Helper()

		var m map[string]any
		require.NoError(t, json.Unmarshal(body, &m))
		return m["input"].([]any)
	}
	build := func(t *testing.T, msgs ...llm.Message) []any {
		t.Helper()

		m := responsesModel(nil)
		body, err := buildResponsesBody(llm.Request{
			Model:     m,
			Messages:  sameOrigin(m, msgs),
			Reasoning: llm.ReasoningConfig{Retain: llm.RetainAll},
		})
		require.NoError(t, err)
		return decode(t, body)
	}

	t.Run("unsigned_text_gets_fallback_ids", func(t *testing.T) {
		input := build(t,
			llm.Text(llm.RoleUser, "one"),
			llm.Text(llm.RoleUser, "two"),
		)
		require.Len(t, input, 2)
		assert.Equal(t, "msg_pi_0", input[0].(map[string]any)["id"])
		assert.Equal(t, "msg_pi_1", input[1].(map[string]any)["id"])
	})

	t.Run("later_text_blocks_index_the_fallback", func(t *testing.T) {
		// a tool call interrupts the text run, so the second message needs its own
		// fallback id rather than reusing the first
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.TextBlock{Text: "first"},
			llm.ToolCallBlock{ID: "call_1", Name: "read", Input: json.RawMessage(`{}`)},
			llm.TextBlock{Text: "second"},
		}})
		// the unanswered call is answered by a synthetic result (orphan synthesis)
		require.Len(t, input, 4)
		assert.Equal(t, "msg_pi_0", input[0].(map[string]any)["id"])
		assert.Equal(t, "msg_pi_0_1", input[2].(map[string]any)["id"])
	})

	t.Run("adjacent_text_blocks_merge", func(t *testing.T) {
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ThinkingBlock{ItemID: "rs_1", Encrypted: "enc"},
			llm.TextBlock{Text: "first"},
			llm.TextBlock{Text: "second"},
		}})
		require.Len(t, input, 2)
		message := input[1].(map[string]any)
		assert.Equal(t, "msg_pi_0", message["id"])
		assert.Len(t, message["content"].([]any), 2)
	})

	t.Run("distinct_signed_texts_stay_separate", func(t *testing.T) {
		// commentary and final answer are separate output items, each keeping its own
		// id and phase across the replay rather than collapsing into one message
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.TextBlock{Text: "commentary", Signature: encodeTextSignature("msg_c", "commentary")},
			llm.TextBlock{Text: "final answer", Signature: encodeTextSignature("msg_f", "final_answer")},
		}})
		require.Len(t, input, 2)

		first := input[0].(map[string]any)
		assert.Equal(t, "message", first["type"])
		assert.Equal(t, "msg_c", first["id"])
		assert.Equal(t, "commentary", first["phase"])

		second := input[1].(map[string]any)
		assert.Equal(t, "message", second["type"])
		assert.Equal(t, "msg_f", second["id"])
		assert.Equal(t, "final_answer", second["phase"])
	})

	t.Run("overlong_id_hashes_to_a_msg_id", func(t *testing.T) {
		longID := strings.Repeat("x", 100)
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.TextBlock{Text: "a", Signature: encodeTextSignature(longID, "")},
		}})
		require.Len(t, input, 1)
		id := input[0].(map[string]any)["id"].(string)
		assert.True(t, strings.HasPrefix(id, "msg_"))
		assert.NotEqual(t, longID, id)
	})

	t.Run("legacy_bare_signature_is_the_id", func(t *testing.T) {
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.TextBlock{Text: "a", Signature: "msg_legacy"},
		}})
		require.Len(t, input, 1)
		assert.Equal(t, "msg_legacy", input[0].(map[string]any)["id"])
	})

	t.Run("non_fc_item_id_is_dropped", func(t *testing.T) {
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ToolCallBlock{ID: "call_1|rs_9", Name: "read", Input: json.RawMessage(`{}`)},
		}})
		// the non-fc item is dropped and the orphaned call gets a synthetic result
		require.Len(t, input, 2)
		call := input[0].(map[string]any)
		assert.Equal(t, "call_1", call["call_id"])
		assert.NotContains(t, call, "id")
	})

	t.Run("thinking_without_a_replay_token_is_dropped", func(t *testing.T) {
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ThinkingBlock{Text: "unreferencable"},
			llm.TextBlock{Text: "answer"},
		}})
		require.Len(t, input, 1)
		assert.Equal(t, "message", input[0].(map[string]any)["type"])
	})

	t.Run("item_only_reasoning_replays_verbatim", func(t *testing.T) {
		raw := json.RawMessage(`{"type":"reasoning","id":"rs_full","summary":[{"type":"summary_text","text":"s"}]}`)
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ThinkingBlock{Item: raw},
		}})
		require.Len(t, input, 1)
		got, err := json.Marshal(input[0])
		require.NoError(t, err)
		assert.JSONEq(t, string(raw), string(got))
	})

	t.Run("id_only_reasoning_is_dropped", func(t *testing.T) {
		// store stays false, so an id with no encrypted payload can never resolve
		// server-side and the item is not emitted at all
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ThinkingBlock{ItemID: "rs_1", Text: "orphaned"},
			llm.TextBlock{Text: "answer"},
		}})
		require.Len(t, input, 1)
		assert.Equal(t, "message", input[0].(map[string]any)["type"])
	})

	t.Run("encrypted_stub_carries_an_empty_summary", func(t *testing.T) {
		// transcripts written before verbatim capture replay as a stub whose shape
		// matches captured items, summary key included
		input := build(t, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ThinkingBlock{ItemID: "rs_1", Encrypted: "ENC"},
		}})
		require.Len(t, input, 1)
		got, err := json.Marshal(input[0])
		require.NoError(t, err)
		assert.JSONEq(t, `{"type":"reasoning","id":"rs_1","encrypted_content":"ENC","summary":[]}`, string(got))
	})

	t.Run("tool_result_uses_the_bare_call_id", func(t *testing.T) {
		input := build(t,
			llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_1|fc_9", Name: "read", Input: json.RawMessage(`{}`)},
			}},
			llm.Message{Role: llm.RoleTool, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_1|fc_9", Content: llm.BlockList{llm.TextBlock{Text: "out"}}},
			}},
		)
		require.Len(t, input, 2)
		assert.Equal(t, "fc_9", input[0].(map[string]any)["id"])
		assert.Equal(t, "call_1", input[1].(map[string]any)["call_id"])
	})
}

func TestTextSignature(t *testing.T) {
	t.Parallel()

	t.Run("round_trip", func(t *testing.T) {
		sig := encodeTextSignature("msg_02", "final_answer")
		id, phase := parseTextSignature(sig)
		assert.Equal(t, "msg_02", id)
		assert.Equal(t, "final_answer", phase)
	})

	t.Run("phase_omitted_when_empty", func(t *testing.T) {
		assert.JSONEq(t, `{"v":1,"id":"msg_02"}`, encodeTextSignature("msg_02", ""))
	})

	t.Run("commentary_is_accepted", func(t *testing.T) {
		_, phase := parseTextSignature(`{"v":1,"id":"m","phase":"commentary"}`)
		assert.Equal(t, "commentary", phase)
	})

	t.Run("unknown_phase_is_dropped", func(t *testing.T) {
		id, phase := parseTextSignature(`{"v":1,"id":"m","phase":"draft"}`)
		assert.Equal(t, "m", id)
		assert.Empty(t, phase)
	})

	t.Run("bare_id_passes_through", func(t *testing.T) {
		id, phase := parseTextSignature("msg_legacy")
		assert.Equal(t, "msg_legacy", id)
		assert.Empty(t, phase)
	})

	t.Run("bare_id_trims_surrounding_space", func(t *testing.T) {
		id, _ := parseTextSignature("  msg_padded\t")
		assert.Equal(t, "msg_padded", id)
	})

	t.Run("empty_is_empty", func(t *testing.T) {
		id, phase := parseTextSignature("")
		assert.Empty(t, id)
		assert.Empty(t, phase)
	})
}

func TestRespStopReason(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		status   string
		sawTool  bool
		reason   string
		expected llm.StopReason
	}{
		{"completed", "completed", false, "", llm.StopEndTurn},
		{"completed_with_tools", "completed", true, "", llm.StopToolUse},
		{"incomplete_max_output_tokens", "incomplete", false, "max_output_tokens", llm.StopMaxTokens},
		{"incomplete_content_filter", "incomplete", false, "content_filter", llm.StopIncomplete},
		{"incomplete_absent_reason_is_safe", "incomplete", false, "", llm.StopMaxTokens},
		{"failed", "failed", false, "", llm.StopError},
		{"unknown_without_tools_infers_end_turn", "cancelled", false, "", llm.StopEndTurn},
		{"unknown_with_tools_infers_tool_use", "cancelled", true, "", llm.StopToolUse},
		{"empty_defaults_to_end_turn", "", false, "", llm.StopEndTurn},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, respStopReason(tc.status, tc.sawTool, tc.reason))
		})
	}
}
