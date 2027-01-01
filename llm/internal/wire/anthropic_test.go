package wire

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/go-analyze/bulk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// anthropicModel returns a Messages API model with optional capability tweaks.
func anthropicModel(fn func(*llm.Capabilities)) llm.Model {
	caps := anthropicCaps()
	if fn != nil {
		fn(&caps)
	}
	if caps.Reasoning && len(caps.Budgets) == 0 {
		caps.Budgets = llm.DefaultBudgets(64000)
	}
	return llm.Model{Provider: "anthropic", ID: "claude-opus-4-5",
		ContextWindow: 200000, MaxOutput: 64000, Caps: caps}
}

// buildAnthropicBody marshals a request into a Messages API body.
func buildAnthropicBody(req llm.Request) ([]byte, error) {
	body, _, err := buildAnthropicRequest(req)
	if err != nil {
		return nil, err
	}
	return marshalAnthropic(body, req)
}

// buildBody marshals an anthropic request, failing the test on error.
func buildBody(t *testing.T, req llm.Request) []byte {
	t.Helper()

	body, err := buildAnthropicBody(req)
	require.NoError(t, err)
	return body
}

// anthropicMessagesFor converts req's messages with fresh per-request options.
func anthropicMessagesFor(t *testing.T, req llm.Request) []antMessage {
	t.Helper()

	req = llm.Prepare(req)
	opts := anthropicOptions(req, llm.EffectiveLevel(req.Model, req.Reasoning.Level))
	msgs, err := anthropicMessages(req.Messages, opts)
	require.NoError(t, err)
	return msgs
}

// anthropicHeadersFor returns the headers a request for req sends.
func anthropicHeadersFor(t *testing.T, req llm.Request) map[string]string {
	t.Helper()

	_, opts, err := buildAnthropicRequest(req)
	require.NoError(t, err)
	return anthropicHeaders(req, anthropicBetas(req, opts))
}

func newAnthropicTestProvider(t *testing.T, url string) *anthropicProvider {
	t.Helper()

	c, err := newHTTPClient(clientOptions{provider: "anthropic", baseURL: url})
	require.NoError(t, err)
	return newAnthropicProvider("anthropic", c)
}

func TestAnthropicProviderStream(t *testing.T) {
	t.Parallel()

	t.Run("text_only", func(t *testing.T) {
		srv, _ := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)
		events := collect(t, s)

		assert.Equal(t, "Hello there", textOf(events))
		assert.Equal(t, []string{
			"message_start", "usage", "text_start", "text_delta", "text_delta",
			"text_end", "usage", "done",
		}, eventKinds(events))
	})

	t.Run("reports_model_and_request_id", func(t *testing.T) {
		srv, _ := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)
		events := collect(t, s)

		require.NotNil(t, events[0].Meta)
		assert.Equal(t, "claude-opus-4-5", events[0].Meta.Model)
		assert.Equal(t, "msg_01", events[0].Meta.RequestID)
	})

	t.Run("usage_merges_input_and_output", func(t *testing.T) {
		srv, _ := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		_, usage, err := Accumulate(s)
		require.NoError(t, err)
		assert.Equal(t, llm.Usage{Input: 412, Output: 7}, usage)
	})

	t.Run("delta_reports_reasoning_and_cache", func(t *testing.T) {
		srv, _ := sseServer(t, "anthropic/thinking_usage.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)

		events := collect(t, s)
		want := llm.Usage{Input: 120, Output: 320, CacheRead: 4096, CacheWrite: 800, Reasoning: 250}

		// every frame carries the whole response so far, since consumers read it directly
		frames := bulk.SliceFilter(func(ev llm.Event) bool { return ev.Type == llm.EventUsage }, events)
		require.Len(t, frames, 2)
		assert.Equal(t, llm.Usage{Input: 120, Output: 3, CacheRead: 4096, CacheWrite: 800}, frames[0].Usage)
		assert.Equal(t, want, frames[1].Usage)

		done := events[len(events)-1]
		require.Equal(t, llm.EventDone, done.Type)
		assert.Equal(t, want, done.Usage)
	})

	t.Run("delta_without_usage_keeps_the_start", func(t *testing.T) {
		srv, _ := sseServer(t, "anthropic/delta_without_usage.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)

		events := collect(t, s)
		assert.Equal(t, []string{
			"message_start", "usage", "text_start", "text_delta", "text_end", "done",
		}, eventKinds(events))

		done := events[len(events)-1]
		assert.Equal(t, llm.StopEndTurn, done.StopReason)
		assert.Equal(t, llm.Usage{Input: 120, Output: 3, CacheRead: 4096}, done.Usage)
	})

	t.Run("refusal_keeps_end_turn_with_the_raw_string", func(t *testing.T) {
		// refusal is a clean end for this dialect; the raw spelling rides beside it
		srv, _ := sseServer(t, "anthropic/refusal.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)

		events := collect(t, s)
		done := events[len(events)-1]
		assert.Equal(t, llm.StopEndTurn, done.StopReason)
		assert.Equal(t, "refusal", done.StopRaw)
	})

	t.Run("thinking_accumulates_its_signature", func(t *testing.T) {
		srv, _ := sseServer(t, "anthropic/thinking_text.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		require.Len(t, msg.Content, 2)

		think, ok := msg.Content[0].(llm.ThinkingBlock)
		require.True(t, ok)
		assert.Equal(t, "let me consider", think.Text)
		assert.Equal(t, "sig-part-1sig-part-2", think.Signature) // joined across deltas
		assert.Equal(t, llm.TextBlock{Text: "the answer"}, msg.Content[1])
	})

	t.Run("block_start_seeds_merge", func(t *testing.T) {
		// interleaved thinking seeds a signature (and may seed text) at block start
		srv, _ := sseServer(t, "anthropic/thinking_seeded_start.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)

		events := collect(t, s)
		assert.Equal(t, []string{
			"message_start", "usage", "thinking_start", "thinking_delta", "thinking_delta", "thinking_end", "done",
		}, eventKinds(events))

		end := events[len(events)-2]
		think, ok := end.Block.(llm.ThinkingBlock)
		require.True(t, ok)
		assert.Equal(t, "seeded text plus delta", think.Text)
		assert.Equal(t, "sig-seed-more", think.Signature) // start seed joined with the delta
	})

	t.Run("redacted_thinking_kept_verbatim", func(t *testing.T) {
		srv, _ := sseServer(t, "anthropic/redacted_thinking.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		msg, _, err := Accumulate(s)
		require.NoError(t, err)
		require.Len(t, msg.Content, 1)

		think, ok := msg.Content[0].(llm.ThinkingBlock)
		require.True(t, ok)
		assert.Equal(t, "cmVkYWN0ZWQtcGF5bG9hZA==", think.Redacted) // base64 untouched
	})

	t.Run("tool_arguments_split_mid_token", func(t *testing.T) {
		srv, _ := sseServerChunked(t, "anthropic/tool_args_split.sse", 17)
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)

		events := collect(t, s)
		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}
		require.NoError(t, acc.Err())

		msg, usage := acc.Message(), acc.Usage()
		require.Len(t, msg.Content, 2)

		call, ok := msg.Content[1].(llm.ToolCallBlock)
		require.True(t, ok)
		assert.Equal(t, "toolu_01", call.ID)
		assert.Equal(t, "read", call.Name)
		assert.JSONEq(t, `{"path":"main.go"}`, string(call.Input))
		assert.Equal(t, llm.Usage{Input: 412, Output: 37, CacheRead: 8}, usage)

		done := events[len(events)-1]
		assert.Equal(t, llm.EventDone, done.Type)
		assert.Equal(t, llm.StopToolUse, done.StopReason)
	})

	t.Run("mid_stream_error_surfaces_the_partial", func(t *testing.T) {
		srv, _ := sseServer(t, "anthropic/error_midstream.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		var events []llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			events = append(events, ev)
		}
		require.Error(t, s.Err())
		assert.Equal(t, "partial", textOf(events))
		assert.Equal(t, llm.StopError, events[len(events)-1].StopReason)
		ok, _ := llm.Recoverable(s.Err())
		assert.True(t, ok) // mid-stream overload retries like a pre-stream 529
	})

	t.Run("close_mid_stream_is_not_an_error", func(t *testing.T) {
		srv, _ := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)

		_, ok := s.Next()
		require.True(t, ok)
		require.NoError(t, s.Close())

		_, ok = s.Next()
		assert.False(t, ok)
		assert.NoError(t, s.Err())
	})
}

func TestAntUsageToUsage(t *testing.T) {
	t.Parallel()

	decode := func(raw string) llm.Usage {
		var u antUsage
		require.NoError(t, json.Unmarshal([]byte(raw), &u))
		return u.toUsage()
	}

	tests := []struct {
		name string
		raw  string
		want llm.Usage
	}{
		{
			name: "message_start_side",
			raw:  `{"input_tokens":120,"output_tokens":3,"cache_read_input_tokens":4096,"cache_creation_input_tokens":800}`,
			want: llm.Usage{Input: 120, Output: 3, CacheRead: 4096, CacheWrite: 800},
		},
		{
			name: "thinking_tokens",
			raw:  `{"output_tokens":320,"output_tokens_details":{"thinking_tokens":250}}`,
			want: llm.Usage{Output: 320, Reasoning: 250},
		},
		{
			name: "nested_creation_five_minute",
			raw:  `{"output_tokens":9,"cache_creation":{"ephemeral_5m_input_tokens":40}}`,
			want: llm.Usage{Output: 9, CacheWrite: 40},
		},
		{
			name: "nested_creation_one_hour",
			raw:  `{"output_tokens":9,"cache_creation":{"ephemeral_1h_input_tokens":70}}`,
			want: llm.Usage{Output: 9, CacheWrite: 70},
		},
		{
			name: "flat_creation_wins",
			raw:  `{"output_tokens":9,"cache_creation_input_tokens":12,"cache_creation":{"ephemeral_5m_input_tokens":40}}`,
			want: llm.Usage{Output: 9, CacheWrite: 12},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, decode(tc.raw))
		})
	}

	t.Run("nil_report", func(t *testing.T) {
		var none *antUsage
		assert.Equal(t, llm.Usage{}, none.toUsage())
	})
}

func TestBuildAnthropicBody(t *testing.T) {
	t.Parallel()

	baseReq := func() llm.Request {
		return llm.Request{
			Model:     anthropicModel(nil),
			System:    llm.BlockList{llm.TextBlock{Text: "be terse"}},
			Messages:  []llm.Message{llm.Text(llm.RoleUser, "hi")},
			MaxTokens: 16000,
			// the zero level is unset now and sends no directive, so the off-shape
			// assertions below pin it explicitly
			Reasoning: llm.ReasoningConfig{Level: llm.LevelOff},
		}
	}

	t.Run("mid_list_system_folds", func(t *testing.T) {
		// the regression the fold exists for: this used to fail the request
		req := baseReq()
		req.Messages = append(req.Messages, llm.Text(llm.RoleSystem, "mid list"), llm.Text(llm.RoleUser, "more"))
		raw, err := buildAnthropicBody(req)
		require.NoError(t, err)

		body := decodeBody(t, raw)
		assert.Equal(t, []any{map[string]any{"type": "text", "text": "be terse\nmid list"}}, body["system"])
		msgs := body["messages"].([]any)
		require.Len(t, msgs, 1) // the folded message leaves the list, and the user turns merge
		assert.Equal(t, []any{
			map[string]any{"type": "text", "text": "hi"},
			map[string]any{"type": "text", "text": "more"},
		}, msgs[0].(map[string]any)["content"])
		assert.Equal(t, roleUser, msgs[0].(map[string]any)["role"])
	})

	t.Run("mid_list_system_kept", func(t *testing.T) {
		// a kept message waits for its user run to end, per the API's placement rule
		req := baseReq()
		req.Model.Caps.SupportsMidConvoSystemMessages = true
		req.Messages = append(req.Messages, llm.Text(llm.RoleSystem, "mid list"), llm.Text(llm.RoleUser, "more"))
		raw, err := buildAnthropicBody(req)
		require.NoError(t, err)

		body := decodeBody(t, raw)
		msgs := body["messages"].([]any)
		require.Len(t, msgs, 2)
		assert.Equal(t, roleUser, msgs[0].(map[string]any)["role"])
		assert.Equal(t, roleSystem, msgs[1].(map[string]any)["role"])
	})

	t.Run("supports_system_role_errors", func(t *testing.T) {
		// the compat knob switches the lift off, but this dialect has no system
		// role, so the builder refuses rather than dropping the prompt silently
		req := baseReq()
		req.Model = anthropicModel(func(c *llm.Capabilities) { c.SystemAsRole = true })
		req.Messages = []llm.Message{llm.Text(llm.RoleSystem, "be terse"), llm.Text(llm.RoleUser, "hi")}
		_, err := buildAnthropicBody(req)
		require.ErrorContains(t, err, "system message at index 0")
	})

	t.Run("leading_system_lifts_into_system", func(t *testing.T) {
		req := baseReq()
		req.Messages = append([]llm.Message{
			llm.Text(llm.RoleSystem, "first"),
			{Role: llm.RoleSystem, Content: llm.BlockList{llm.TextBlock{Text: "second"}, llm.TextBlock{Text: "third"}}},
		}, req.Messages...)
		raw, err := buildAnthropicBody(req)
		require.NoError(t, err)

		var body struct {
			System []struct {
				Text string `json:"text"`
			} `json:"system"`
			Messages []antMessage `json:"messages"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		// the existing System blocks lead, the lifted run follows in list order, and
		// the builder joins them into its one system text block
		require.Len(t, body.System, 1)
		assert.Equal(t, "be terse\nfirst\nsecond\nthird", body.System[0].Text)
		require.Len(t, body.Messages, 1) // no system message survives in messages
		assert.Equal(t, roleUser, body.Messages[0].Role)
	})

	t.Run("shape", func(t *testing.T) {
		t.Run("system_is_a_top_level_field", func(t *testing.T) {
			body, err := buildAnthropicBody(baseReq())
			require.NoError(t, err)
			assert.JSONEq(t, `{
				"model": "claude-opus-4-5",
				"max_tokens": 16000,
				"stream": true,
				"system": [{"type": "text", "text": "be terse"}],
				"thinking": {"type": "disabled"},
				"messages": [{"role": "user", "content": [{"type": "text", "text": "hi"}]}]
			}`, string(body))
		})

		t.Run("max_tokens_falls_back_to_the_model", func(t *testing.T) {
			req := baseReq()
			req.MaxTokens = 0

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)
			assert.InDelta(t, 64000, decodeBody(t, body)["max_tokens"], 0.001)
		})

		t.Run("thinking_budget_from_the_level", func(t *testing.T) {
			req := baseReq()
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelMedium}

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			thinking := decodeBody(t, body)["thinking"].(map[string]any)
			assert.Equal(t, "enabled", thinking["type"])
			assert.InDelta(t, 8192, thinking["budget_tokens"], 0.001)
		})

		t.Run("explicit_budget_overrides_the_level", func(t *testing.T) {
			req := baseReq()
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelLow, Budget: 5000}

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			thinking := decodeBody(t, body)["thinking"].(map[string]any)
			assert.InDelta(t, 5000, thinking["budget_tokens"], 0.001)
		})

		t.Run("temperature_dropped_when_thinking", func(t *testing.T) {
			// the API rejects any temperature but the default alongside thinking
			req := baseReq()
			temp := 0.7
			req.Temperature = &temp
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh}

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			m := decodeBody(t, body)
			assert.NotContains(t, m, "temperature")
			assert.Contains(t, m, "thinking")
		})

		t.Run("temperature_kept_without_thinking", func(t *testing.T) {
			req := baseReq()
			temp := 0.7
			req.Temperature = &temp

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)
			assert.InDelta(t, 0.7, decodeBody(t, body)["temperature"], 0.001)
		})

		t.Run("small_max_tokens_is_inflated_for_thinking", func(t *testing.T) {
			req := baseReq()
			req.MaxTokens = 1000
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelMedium}

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			m := decodeBody(t, body)
			thinking := m["thinking"].(map[string]any)
			assert.Equal(t, "enabled", thinking["type"])
		})

		t.Run("off_emits_the_disabled_shape", func(t *testing.T) {
			req := baseReq()
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelOff}

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			m := decodeBody(t, body)
			assert.Contains(t, m, "thinking")
			assert.Equal(t, "disabled", m["thinking"].(map[string]any)["type"])
		})

		t.Run("tool_results_ride_on_a_user_message", func(t *testing.T) {
			req := baseReq()
			req.Messages = []llm.Message{
				llm.Text(llm.RoleUser, "read it"),
				{Role: llm.RoleAssistant, Content: llm.BlockList{
					llm.ToolCallBlock{ID: "toolu_1", Name: "read", Input: json.RawMessage(`{"p":1}`)},
				}},
				{Role: llm.RoleTool, Content: llm.BlockList{
					llm.ToolResultBlock{CallID: "toolu_1", Content: llm.BlockList{llm.TextBlock{Text: "body"}}},
				}},
			}
			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			msgs := decodeBody(t, body)["messages"].([]any)
			require.Len(t, msgs, 3)
			last := msgs[2].(map[string]any)
			assert.Equal(t, "user", last["role"]) // never a tool role

			blocks := last["content"].([]any)
			assert.Equal(t, "tool_result", blocks[0].(map[string]any)["type"])
			assert.Equal(t, "toolu_1", blocks[0].(map[string]any)["tool_use_id"])
		})

		t.Run("consecutive_same_role_messages_merge", func(t *testing.T) {
			req := baseReq()
			req.Messages = []llm.Message{
				llm.Text(llm.RoleUser, "one"),
				llm.Text(llm.RoleUser, "two"),
			}
			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			msgs := decodeBody(t, body)["messages"].([]any)
			require.Len(t, msgs, 1)
			assert.Len(t, msgs[0].(map[string]any)["content"].([]any), 2)
		})

		t.Run("thinking_replayed_with_its_signature", func(t *testing.T) {
			req := baseReq()
			req.Reasoning.Retain = llm.RetainAll
			req.Messages = sameOrigin(req.Model, []llm.Message{
				llm.Text(llm.RoleUser, "q"),
				{Role: llm.RoleAssistant, Content: llm.BlockList{
					llm.ThinkingBlock{Text: "because", Signature: "sig"},
					llm.TextBlock{Text: "answer"},
				}},
			})
			body, err := buildAnthropicBody(req)
			require.NoError(t, err)
			assert.Contains(t, string(body), `"signature":"sig"`)
			assert.Contains(t, string(body), `"thinking":"because"`)
		})

		t.Run("cache_breakpoints_on_system_and_tools", func(t *testing.T) {
			req := baseReq()
			req.Cache = llm.CachePolicy{Enabled: true}
			req.Tools = []llm.ToolSchema{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			m := decodeBody(t, body)
			system := m["system"].([]any)[0].(map[string]any)
			assert.Equal(t, "ephemeral", system["cache_control"].(map[string]any)["type"])

			tools := m["tools"].([]any)
			last := tools[len(tools)-1].(map[string]any)
			assert.Equal(t, "ephemeral", last["cache_control"].(map[string]any)["type"])
		})

		t.Run("cache_breakpoints_mark_the_newest_message", func(t *testing.T) {
			req := baseReq()
			req.Cache = llm.CachePolicy{Enabled: true, KeepLast: 1}
			req.Messages = []llm.Message{llm.Text(llm.RoleUser, "one"), llm.Text(llm.RoleAssistant, "two"), llm.Text(llm.RoleUser, "three")}

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			msgs := decodeBody(t, body)["messages"].([]any)
			newest := msgs[len(msgs)-1].(map[string]any)["content"].([]any)[0].(map[string]any)
			assert.Equal(t, "ephemeral", newest["cache_control"].(map[string]any)["type"])
		})

		t.Run("cache_breakpoint_skips_a_thinking_tail", func(t *testing.T) {
			// a lone thinking block cannot carry a marker, so it lands one message back
			req := baseReq()
			req.Cache = llm.CachePolicy{Enabled: true, KeepLast: 1}
			req.Reasoning.Retain = llm.RetainAll
			req.Messages = sameOrigin(req.Model, []llm.Message{
				llm.Text(llm.RoleUser, "q"),
				{Role: llm.RoleAssistant, Content: llm.BlockList{llm.ThinkingBlock{Text: "hmm", Signature: "sig"}}},
			})

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			msgs := decodeBody(t, body)["messages"].([]any)
			thinking := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)
			require.Equal(t, "thinking", thinking["type"])
			assert.NotContains(t, thinking, "cache_control")
			user := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)
			assert.Equal(t, "ephemeral", user["cache_control"].(map[string]any)["type"])
		})

		t.Run("long_retention_tier_when_supported", func(t *testing.T) {
			req := baseReq()
			req.Cache = llm.CachePolicy{Enabled: true}
			req.Model.Caps.LongCache = true

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			system := decodeBody(t, body)["system"].([]any)[0].(map[string]any)
			assert.Equal(t, "1h", system["cache_control"].(map[string]any)["ttl"])
		})

		t.Run("default_tier_omits_the_ttl", func(t *testing.T) {
			req := baseReq()
			req.Cache = llm.CachePolicy{Enabled: true}

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)

			system := decodeBody(t, body)["system"].([]any)[0].(map[string]any)
			assert.NotContains(t, system["cache_control"].(map[string]any), "ttl")
		})

		t.Run("extra_body_merged", func(t *testing.T) {
			// request keys win over the model's, as on the openai dialects
			req := baseReq()
			req.Model.Caps.ExtraBody = map[string]json.RawMessage{
				"top_p": json.RawMessage(`0.5`), "metadata": json.RawMessage(`{"user_id":"a"}`)}
			req.ExtraBody = map[string]json.RawMessage{"top_p": json.RawMessage(`0.9`)}
			body, err := buildAnthropicBody(req)
			require.NoError(t, err)
			sent := decodeBody(t, body)
			assert.InDelta(t, 0.9, sent["top_p"], 0.001)
			assert.Equal(t, map[string]any{"user_id": "a"}, sent["metadata"])
		})

		t.Run("no_cache_control_when_disabled", func(t *testing.T) {
			body, err := buildAnthropicBody(baseReq())
			require.NoError(t, err)
			assert.NotContains(t, string(body), "cache_control")
		})

		t.Run("tool_choice_modes", func(t *testing.T) {
			tests := []struct {
				name     string
				choice   llm.ToolChoice
				expected string
			}{
				{"auto_is_omitted", llm.ToolChoice{Mode: llm.ToolChoiceAuto}, ""},
				{"required_is_any", llm.ToolChoice{Mode: llm.ToolChoiceRequired}, "any"},
				{"none", llm.ToolChoice{Mode: llm.ToolChoiceNone}, "none"},
				{"specific", llm.ToolChoice{Mode: llm.ToolChoiceSpecific, Name: "read"}, "tool"},
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					req := baseReq()
					req.Tools = []llm.ToolSchema{{Name: "read"}}
					req.ToolChoice = tc.choice

					body, err := buildAnthropicBody(req)
					require.NoError(t, err)

					m := decodeBody(t, body)
					if tc.expected == "" {
						assert.NotContains(t, m, "tool_choice")
						return
					}
					assert.Equal(t, tc.expected, m["tool_choice"].(map[string]any)["type"])
				})
			}
		})

		t.Run("image_becomes_a_base64_source", func(t *testing.T) {
			req := baseReq()
			req.Messages = []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ImageBlock{MediaType: "image/png", Data: []byte{1, 2, 3}},
			}}}
			body, err := buildAnthropicBody(req)
			require.NoError(t, err)
			assert.Contains(t, string(body), `"media_type":"image/png"`)
			assert.Contains(t, string(body), `"data":"AQID"`)
		})
	})

	t.Run("inflation", func(t *testing.T) {
		t.Run("max_tokens_inflates_by_the_budget", func(t *testing.T) {
			// medium costs 8192, so a 16000 request asks for 24192 and the budget
			// fits within the inflated ceiling
			req := baseReq()
			req.MaxTokens = 16000
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelMedium}

			m := decodeBody(t, buildBody(t, req))
			assert.InDelta(t, 16000+8192, m["max_tokens"], 0.001)
			assert.InDelta(t, 8192, m["thinking"].(map[string]any)["budget_tokens"], 0.001)
		})

		t.Run("inflation_clamps_at_the_model_cap", func(t *testing.T) {
			// near the full window the cap bites, and the budget still leaves the floor
			req := baseReq()
			req.MaxTokens = 60000
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelMedium}

			m := decodeBody(t, buildBody(t, req))
			assert.InDelta(t, 64000, m["max_tokens"], 0.001)
			assert.InDelta(t, 8192, m["thinking"].(map[string]any)["budget_tokens"], 0.001)
		})

		t.Run("budget_keeps_the_answer_floor", func(t *testing.T) {
			// a budget bigger than the remaining window clamps so the answer floor stays
			req := baseReq()
			req.MaxTokens = 60000
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelMax, Budget: 65000}

			m := decodeBody(t, buildBody(t, req))
			assert.InDelta(t, 64000-minAnswerTokens,
				m["thinking"].(map[string]any)["budget_tokens"], 0.001)
		})

		t.Run("floor_drops_thinking_and_restores_temperature", func(t *testing.T) {
			// a model cap too small to leave any room drops thinking entirely and
			// temperature, rejected while thinking is on, comes back
			req := baseReq()
			temp := 0.7
			req.Temperature = &temp
			req.Model.MaxOutput = minAnswerTokens + minThinkingBudget - 1
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh}

			m := decodeBody(t, buildBody(t, req))
			assert.NotContains(t, m, "thinking")
			assert.InDelta(t, temp, m["temperature"], 0.001)
		})

		t.Run("no_inflation_on_adaptive_models", func(t *testing.T) {
			req := baseReq()
			req.MaxTokens = 16000
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelMedium}
			req.Model.Caps.ForceAdaptiveThinking = true

			m := decodeBody(t, buildBody(t, req))
			assert.InDelta(t, 16000, m["max_tokens"], 0.001)
		})

		t.Run("budget_stable_across_a_growing_session", func(t *testing.T) {
			// MaxTokens tracks the live ledger, budget_tokens is a cache key and
			// must not move with it
			m := anthropicModel(nil)
			m.ContextWindow = 128000
			m.MaxOutput = 64000
			build := func(maxTokens int) map[string]any {
				return decodeBody(t, buildBody(t, llm.Request{
					Model: m, Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")},
					MaxTokens: maxTokens, Reasoning: llm.ReasoningConfig{Level: llm.LevelMedium},
				}))
			}
			assert.Equal(t, build(22000)["thinking"], build(3000)["thinking"])
			assert.InDelta(t, 8192,
				build(3000)["thinking"].(map[string]any)["budget_tokens"], 0.001)
		})

		t.Run("tiny_budget_keeps_max_tokens_above_the_budget", func(t *testing.T) {
			// a sub-minimum budget is raised, and inflation keeps the request valid
			// even near a full window
			req := baseReq()
			req.MaxTokens = 3000
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelHigh, Budget: 512}

			m := decodeBody(t, buildBody(t, req))
			thinking := m["thinking"].(map[string]any)
			assert.InDelta(t, minThinkingBudget, thinking["budget_tokens"], 0.001)
			assert.Greater(t, m["max_tokens"], thinking["budget_tokens"])
		})
	})

	t.Run("thinking_shape", func(t *testing.T) {
		t.Run("adaptive_shape_per_level", func(t *testing.T) {
			tests := []struct {
				level  llm.Level
				effort string
			}{
				{llm.LevelMinimal, "low"},
				{llm.LevelLow, "low"},
				{llm.LevelMedium, "medium"},
				{llm.LevelHigh, "high"},
				{llm.LevelXHigh, "high"},
				{llm.LevelMax, "high"},
			}
			for _, tc := range tests {
				t.Run(tc.level.String(), func(t *testing.T) {
					req := baseReq()
					req.Reasoning = llm.ReasoningConfig{Level: tc.level}
					req.Model.Caps.ForceAdaptiveThinking = true
					if tc.level >= llm.LevelXHigh { // xhigh and max are opt-in levels
						high := "high"
						req.Model.Caps.LevelMap = map[llm.Level]*string{tc.level: &high}
					}

					m := decodeBody(t, buildBody(t, req))
					think := m["thinking"].(map[string]any)
					assert.Equal(t, "adaptive", think["type"])
					assert.NotContains(t, think, "budget_tokens")
					assert.Equal(t, "summarized", think["display"])
					assert.Equal(t, tc.effort, m["output_config"].(map[string]any)["effort"])
				})
			}
		})

		t.Run("level_map_overrides_the_default_effort", func(t *testing.T) {
			req := baseReq()
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelMedium}
			req.Model.Caps.ForceAdaptiveThinking = true
			max := "max"
			req.Model.Caps.LevelMap = map[llm.Level]*string{llm.LevelMedium: &max}

			m := decodeBody(t, buildBody(t, req))
			assert.Equal(t, "max", m["output_config"].(map[string]any)["effort"])
		})

		t.Run("temperature_dropped_on_adaptive", func(t *testing.T) {
			req := baseReq()
			temp := 0.7
			req.Temperature = &temp
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelMedium}
			req.Model.Caps.ForceAdaptiveThinking = true

			m := decodeBody(t, buildBody(t, req))
			assert.NotContains(t, m, "temperature")
			think := m["thinking"].(map[string]any)
			assert.Equal(t, "adaptive", think["type"])
			assert.Equal(t, "summarized", think["display"])
		})

		t.Run("off_null_sends_the_lowest_budget", func(t *testing.T) {
			// a model that cannot stop thinking gets the budget shape at the
			// minimal rung rather than a disabled marker
			req := baseReq()
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelOff}
			req.Model.Caps.LevelMap = map[llm.Level]*string{llm.LevelOff: nil}

			m := decodeBody(t, buildBody(t, req))
			think := m["thinking"].(map[string]any)
			assert.Equal(t, "enabled", think["type"])
			assert.InDelta(t, 1024, think["budget_tokens"], 0.001)
		})

		t.Run("unset_writes_no_thinking_field", func(t *testing.T) {
			// the same request at off still names its disabled marker (the shape
			// case above); unset writes nothing and the budget never inflates
			req := baseReq()
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelUnset, Budget: 4096}

			m := decodeBody(t, buildBody(t, req))
			assert.NotContains(t, m, "thinking")
			assert.NotContains(t, m, "output_config")
			assert.EqualValues(t, req.MaxTokens, m["max_tokens"])
		})

		t.Run("budget_shape_sends_summarized_display", func(t *testing.T) {
			req := baseReq()
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelMedium}

			m := decodeBody(t, buildBody(t, req))
			think := m["thinking"].(map[string]any)
			assert.Equal(t, "enabled", think["type"])
			assert.Equal(t, "summarized", think["display"])
		})

		t.Run("non_reasoning_models_emit_no_thinking", func(t *testing.T) {
			req := baseReq()
			req.Reasoning = llm.ReasoningConfig{Level: llm.LevelOff}
			req.Model.Caps.Reasoning = false

			m := decodeBody(t, buildBody(t, req))
			assert.NotContains(t, m, "thinking")
		})
	})

	t.Run("tools_and_cache", func(t *testing.T) {
		toolReq := func() llm.Request {
			r := baseReq()
			r.Tools = []llm.ToolSchema{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
			return r
		}
		// toolExchange is one answered call: a result no call in the request answers
		// is dropped by llm.Prepare, so every result-bearing case pairs it
		toolExchange := func(result llm.ToolResultBlock) []llm.Message {
			return []llm.Message{
				{Role: llm.RoleAssistant, Content: llm.BlockList{llm.ToolCallBlock{ID: "call_1", Name: "read"}}},
				{Role: llm.RoleUser, Content: llm.BlockList{result}},
			}
		}

		t.Run("eager_streaming_emitted_by_default", func(t *testing.T) {
			tools := decodeBody(t, buildBody(t, toolReq()))["tools"].([]any)
			assert.Equal(t, true, tools[0].(map[string]any)["eager_input_streaming"])
		})

		t.Run("eager_streaming_absent_when_cleared", func(t *testing.T) {
			req := toolReq()
			req.Model.Caps.EagerToolInputStreaming = false

			tools := decodeBody(t, buildBody(t, req))["tools"].([]any)
			assert.NotContains(t, tools[0].(map[string]any), "eager_input_streaming")
		})

		t.Run("tool_cache_marker_gated_on_capability", func(t *testing.T) {
			req := toolReq()
			req.Cache = llm.CachePolicy{Enabled: true}
			req.Model.Caps.CacheControlOnTools = false

			m := decodeBody(t, buildBody(t, req))
			tools := m["tools"].([]any)
			assert.NotContains(t, tools[0].(map[string]any), "cache_control")
			// the system breakpoint still lands
			system := m["system"].([]any)[0].(map[string]any)
			assert.Equal(t, "ephemeral", system["cache_control"].(map[string]any)["type"])
		})

		t.Run("strict_schema_when_capable", func(t *testing.T) {
			req := toolReq()
			schema := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)
			req.Model.Caps.SupportsStrictTools = true
			req.Tools[0].Parameters = schema

			tool := decodeBody(t, buildBody(t, req))["tools"].([]any)[0].(map[string]any)
			assert.Equal(t, true, tool["strict"])
			// the rewrite makes every property required and closes the object
			input := tool["input_schema"].(map[string]any)
			assert.Equal(t, []any{"path"}, input["required"])
			assert.Equal(t, false, input["additionalProperties"])
		})

		t.Run("strict_zero_arg_tool_required_array", func(t *testing.T) {
			// the property-less shape must stay a valid schema: required [] not null
			req := toolReq()
			req.Model.Caps.SupportsStrictTools = true
			req.Tools[0].Parameters = json.RawMessage(`{"type":"object","properties":{}}`)

			tool := decodeBody(t, buildBody(t, req))["tools"].([]any)[0].(map[string]any)
			assert.Equal(t, true, tool["strict"])
			input := tool["input_schema"].(map[string]any)
			assert.Equal(t, []any{}, input["required"])
			assert.Equal(t, false, input["additionalProperties"])
		})

		t.Run("strict_flag_absent_without_capability", func(t *testing.T) {
			// the default caps leave SupportsStrictTools off and schemas untouched
			tool := decodeBody(t, buildBody(t, toolReq()))["tools"].([]any)[0].(map[string]any)
			assert.NotContains(t, tool, "strict")
		})

		t.Run("deferred_tool_offers_defer_loading", func(t *testing.T) {
			req := toolReq()
			req.Model.Caps.ToolReferences = true
			req.Tools = append(req.Tools, llm.ToolSchema{Name: "read2", Deferred: true})

			var immediate, deferred map[string]any
			for _, tool := range decodeBody(t, buildBody(t, req))["tools"].([]any) {
				switch m := tool.(map[string]any); m["name"] {
				case "read":
					immediate = m
				case "read2":
					deferred = m
				}
			}
			assert.NotContains(t, immediate, "defer_loading")
			assert.Equal(t, true, deferred["defer_loading"])
		})

		t.Run("all_deferred_promotes_to_immediate", func(t *testing.T) {
			req := toolReq()
			req.Model.Caps.ToolReferences = true
			req.Tools[0].Deferred = true // the only tool, so nothing to reference later

			tool := decodeBody(t, buildBody(t, req))["tools"].([]any)[0].(map[string]any)
			assert.NotContains(t, tool, "defer_loading")
		})

		t.Run("no_defer_loading_without_references", func(t *testing.T) {
			req := toolReq()
			req.Tools[0].Deferred = true // capable flag off, so nothing is offered deferred

			tool := decodeBody(t, buildBody(t, req))["tools"].([]any)[0].(map[string]any)
			assert.NotContains(t, tool, "defer_loading")
		})

		t.Run("added_tools_become_message_references", func(t *testing.T) {
			req := toolReq()
			req.Model.Caps.ToolReferences = true
			req.Tools = append(req.Tools, llm.ToolSchema{Name: "read2", Deferred: true})
			req.Messages = toolExchange(llm.ToolResultBlock{
				CallID: "call_1", ToolName: "read2",
				Content:        llm.BlockList{llm.TextBlock{Text: "ok"}},
				AddedToolNames: []string{"read2"},
			})

			body := string(buildBody(t, req))
			assert.Contains(t, body, `"type":"tool_reference","tool_name":"read2"`)
		})

		t.Run("non_deferred_tool_not_referenced", func(t *testing.T) {
			req := toolReq()
			req.Model.Caps.ToolReferences = true
			req.Messages = toolExchange(llm.ToolResultBlock{
				CallID: "call_1", ToolName: "read", // read is not offered defer_loading
				Content:        llm.BlockList{llm.TextBlock{Text: "ok"}},
				AddedToolNames: []string{"read"},
			})

			body := string(buildBody(t, req))
			assert.NotContains(t, body, "tool_reference")
		})

		t.Run("displaced_content_follows_references", func(t *testing.T) {
			req := toolReq()
			req.Model.Caps.ToolReferences = true
			req.Tools = append(req.Tools, llm.ToolSchema{Name: "read2", Deferred: true})
			req.Messages = toolExchange(llm.ToolResultBlock{
				CallID: "call_1", ToolName: "read2",
				Content:        llm.BlockList{llm.TextBlock{Text: "payload"}},
				AddedToolNames: []string{"read2"},
			})

			msgs := anthropicMessagesFor(t, req)
			require.Len(t, msgs, 2) // the assistant call, then the user result turn
			order := make([]string, 0, len(msgs[1].Content))
			for _, b := range msgs[1].Content {
				order = append(order, b.Type)
			}
			assert.Equal(t, []string{"tool_result", "text"}, order) // references in result, content after
		})

		t.Run("malformed_tool_input_still_builds", func(t *testing.T) {
			// a local model's never-valid argument JSON failed the whole body marshal,
			// breaking every later request of the live session
			req := toolReq()
			req.Messages = []llm.Message{
				{Role: llm.RoleAssistant, Content: llm.BlockList{
					llm.ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"pa`)},
				}},
				{Role: llm.RoleUser, Content: llm.BlockList{
					llm.ToolResultBlock{CallID: "c1", IsError: true,
						Content: llm.BlockList{llm.TextBlock{Text: "malformed tool arguments"}}},
				}},
			}

			body, err := buildAnthropicBody(req)
			require.NoError(t, err)
			msgs := decodeBody(t, body)["messages"].([]any)
			block := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)
			assert.Equal(t, map[string]any{}, block["input"])
		})
	})
}

func TestAnthropicHeaders(t *testing.T) {
	t.Parallel()

	baseReq := func() llm.Request {
		return llm.Request{
			Model:     anthropicModel(nil),
			Messages:  []llm.Message{llm.Text(llm.RoleUser, "hi")},
			MaxTokens: 16000,
		}
	}

	t.Run("interleaved_by_default", func(t *testing.T) {
		headers := anthropicHeadersFor(t, baseReq())
		assert.Equal(t, betaInterleavedThinking, headers["anthropic-beta"])
	})

	t.Run("absent_on_adaptive_models", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.ForceAdaptiveThinking = true
		assert.NotContains(t, anthropicHeadersFor(t, req), "anthropic-beta")
	})

	t.Run("absent_on_non_reasoning_models", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Reasoning = false
		assert.NotContains(t, anthropicHeadersFor(t, req), "anthropic-beta")
	})

	t.Run("fine_grained_only_without_eager_streaming", func(t *testing.T) {
		req := baseReq()
		req.Tools = []llm.ToolSchema{{Name: "read"}}
		req.Model.Caps.EagerToolInputStreaming = false
		assert.Equal(t, betaFineGrainedTools+","+betaInterleavedThinking,
			anthropicHeadersFor(t, req)["anthropic-beta"])
	})

	t.Run("fine_grained_needs_tools", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.EagerToolInputStreaming = false
		assert.Equal(t, betaInterleavedThinking, anthropicHeadersFor(t, req)["anthropic-beta"])
	})

	t.Run("model_declared_beta_is_overridden", func(t *testing.T) {
		req := baseReq()
		req.Model.Headers = map[string]string{"anthropic-beta": "stale"}
		assert.Equal(t, betaInterleavedThinking, anthropicHeadersFor(t, req)["anthropic-beta"])
	})

	t.Run("model_headers_are_not_mutated", func(t *testing.T) {
		req := baseReq()
		req.Model.Headers = map[string]string{"X-Org": "acme"}
		headers := anthropicHeadersFor(t, req)
		assert.Equal(t, "acme", headers["X-Org"])
		assert.NotContains(t, req.Model.Headers, "anthropic-beta")
	})

	t.Run("request_headers_win_over_model_and_beta", func(t *testing.T) {
		req := baseReq()
		req.Model.Headers = map[string]string{"X-Org": "acme"}
		req.Headers = map[string]string{"X-Org": "tenant", "anthropic-beta": "mine"}
		headers := anthropicHeadersFor(t, req)

		assert.Equal(t, "tenant", headers["X-Org"])
		assert.Equal(t, "mine", headers["anthropic-beta"]) // the caller owns the override
	})

	t.Run("request_headers_leave_their_maps_alone", func(t *testing.T) {
		req := baseReq()
		req.Model.Headers = map[string]string{"X-Org": "acme"}
		req.Headers = map[string]string{"X-Extra": "1"}

		headers := anthropicHeadersFor(t, req)
		assert.Equal(t, "1", headers["X-Extra"])
		assert.Equal(t, map[string]string{"X-Org": "acme"}, req.Model.Headers)
		assert.Equal(t, map[string]string{"X-Extra": "1"}, req.Headers)
	})

	t.Run("beta_header_reaches_the_wire", func(t *testing.T) {
		srv, req := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)
		events := collect(t, s)
		require.NotEmpty(t, events)
		assert.Equal(t, betaInterleavedThinking, req.Header.Get("anthropic-beta"))
	})
}

func TestAnthropicMidConversation(t *testing.T) {
	t.Parallel()

	baseReq := func() llm.Request {
		return llm.Request{
			Model:  anthropicModel(func(c *llm.Capabilities) { c.SupportsMidConvoSystemMessages = true }),
			System: llm.BlockList{llm.TextBlock{Text: "be terse"}},
			Messages: []llm.Message{
				llm.Text(llm.RoleUser, "q"),
				{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "a"}}, Effort: "high"},
				llm.Text(llm.RoleUser, "next"),
			},
			MaxTokens: 16000,
			// the zero level is unset, so the off-shape assertions pin it explicitly
			Reasoning: llm.ReasoningConfig{Level: llm.LevelMedium},
		}
	}
	messages := func(t *testing.T, body []byte) []map[string]any {
		t.Helper()
		decoded := decodeBody(t, body)["messages"].([]any)
		out := make([]map[string]any, len(decoded))
		for i, raw := range decoded {
			out[i] = raw.(map[string]any)
		}
		return out
	}

	t.Run("fallbacks_ride_the_request", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.FallbackModels = []string{"claude-haiku-5-5"}

		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		assert.Equal(t, []any{map[string]any{"model": "claude-haiku-5-5"}}, decodeBody(t, body)["fallbacks"])
		assert.Contains(t, anthropicHeadersFor(t, req)["anthropic-beta"], betaServerFallback)
	})

	t.Run("fallbacks_omitted_when_empty", func(t *testing.T) {
		// anthropic rejects the field for a model with no permitted targets
		req := baseReq()
		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "fallbacks")
		assert.NotContains(t, anthropicHeadersFor(t, req)["anthropic-beta"], betaServerFallback)
	})

	t.Run("effort_markers_shape", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.SupportsMidConvoEffort = true
		temp := 0.7
		req.Temperature = &temp

		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		m := decodeBody(t, body)
		// the top level effort stays fixed and cached, the level rides the markers
		assert.Equal(t, map[string]any{"effort": "low"}, m["output_config"])
		assert.Equal(t, map[string]any{"type": "adaptive", "display": "summarized",
			"block_binding": map[string]any{"prefix_mismatch_behavior": "drop_block"}}, m["thinking"])
		assert.NotContains(t, m, "temperature") // effort mode never sends it
		assert.Equal(t, []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "q"}}},
			// the earlier reply's marker, kept where the request that produced it put it
			map[string]any{"role": "system", "content": []any{}, "output_config": map[string]any{"effort": "high"}},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "a"}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "next"}}},
			map[string]any{"role": "system", "content": []any{}, "output_config": map[string]any{"effort": "medium"}},
		}, m["messages"])
		betas := anthropicHeadersFor(t, req)["anthropic-beta"]
		assert.Contains(t, betas, betaMidConvoOutputConfig)
		assert.Contains(t, betas, betaThinkingBinding)
		assert.NotContains(t, betas, betaInterleavedThinking) // built into the adaptive shape
	})

	t.Run("effort_markers_off_without_thinking", func(t *testing.T) {
		// the API rejects an effort change while thinking is off, and unset sends nothing
		for name, level := range map[string]llm.Level{"off": llm.LevelOff, "unset": llm.LevelUnset} {
			t.Run(name, func(t *testing.T) {
				req := baseReq()
				req.Model.Caps.SupportsMidConvoEffort = true
				req.Reasoning.Level = level

				body, err := buildAnthropicBody(req)
				require.NoError(t, err)
				assert.NotContains(t, string(body), "output_config")
				for _, m := range messages(t, body) {
					assert.NotEqual(t, roleSystem, m["role"])
				}
				assert.NotContains(t, anthropicHeadersFor(t, req)["anthropic-beta"], betaMidConvoOutputConfig)
			})
		}
	})

	t.Run("effort_markers_need_the_knob", func(t *testing.T) {
		// a recorded effort on a reply is inert unless the model replays markers
		body, err := buildAnthropicBody(baseReq())
		require.NoError(t, err)
		assert.Len(t, messages(t, body), 3)
		assert.NotContains(t, string(body), "output_config")
	})

	t.Run("effort_marker_merges_tool_additions", func(t *testing.T) {
		// additions landing on the reply's anchor carry its marker, so the level
		// survives the merge instead of the marker dropping
		req := baseReq()
		req.Model.Caps.SupportsMidConvoEffort = true
		req.Model.Caps.SupportsMidConvoToolChanges = true
		req.Tools = []llm.ToolSchema{{Name: "read"}, {Name: "deep", Deferred: true}}
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "find tools"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_1", ToolName: "read",
					Content: llm.BlockList{llm.TextBlock{Text: "found"}}, AddedToolNames: []string{"deep"}}}},
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "a"}}, Effort: "high"},
			llm.Text(llm.RoleUser, "next"),
		}

		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		msgs := messages(t, body)
		require.Len(t, msgs, 7)
		// one system message holds both the addition and the reply's marker
		assert.Equal(t, []any{map[string]any{"type": "tool_addition",
			"tool": map[string]any{"type": "tool_reference", "name": "deep"}}}, msgs[3]["content"])
		assert.Equal(t, map[string]any{"effort": "high"}, msgs[3]["output_config"])
		assert.Equal(t, roleAssistant, msgs[4]["role"])
		assert.Equal(t, map[string]any{"effort": "medium"}, msgs[6]["output_config"])
	})

	t.Run("effort_marker_merges_tail_additions", func(t *testing.T) {
		// a tool loaded by the final results must not cost the reply its level
		req := baseReq()
		req.Model.Caps.SupportsMidConvoEffort = true
		req.Model.Caps.SupportsMidConvoToolChanges = true
		req.Tools = []llm.ToolSchema{{Name: "read"}, {Name: "deep", Deferred: true}}
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "find tools"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_1", ToolName: "read",
					Content: llm.BlockList{llm.TextBlock{Text: "found"}}, AddedToolNames: []string{"deep"}}}},
		}

		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		msgs := messages(t, body)
		require.Len(t, msgs, 4)
		assert.Equal(t, roleSystem, msgs[3]["role"])
		assert.Equal(t, "tool_addition", msgs[3]["content"].([]any)[0].(map[string]any)["type"])
		assert.Equal(t, map[string]any{"effort": "medium"}, msgs[3]["output_config"])
	})

	t.Run("effort_marker_survives_assistant_tail", func(t *testing.T) {
		// effort-only needs no anchor, so the reply keeps its level
		req := baseReq()
		req.Model.Caps.SupportsMidConvoEffort = true
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "a"}}, Effort: "high"},
		}

		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		msgs := messages(t, body)
		require.Len(t, msgs, 4)
		assert.Equal(t, roleSystem, msgs[3]["role"])
		assert.Equal(t, map[string]any{"effort": "medium"}, msgs[3]["output_config"])
	})

	t.Run("stream_reports_the_effort", func(t *testing.T) {
		// the reply records the level it ran at, so the next request replays its marker
		srv, _ := sseServer(t, "anthropic/text.sse")
		p := newAnthropicTestProvider(t, srv.URL)
		req := baseReq()
		req.Model.Caps.SupportsMidConvoEffort = true

		s, err := p.Stream(t.Context(), req)
		require.NoError(t, err)
		events := collect(t, s)
		require.Equal(t, llm.EventMessageStart, events[0].Type)
		assert.Equal(t, "medium", events[0].Meta.Effort)
		var acc llm.Accumulator
		for _, ev := range events {
			acc.Add(ev)
		}
		assert.Equal(t, "medium", acc.Message().Effort)
	})

	t.Run("tool_additions_ride_system_message", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.SupportsMidConvoToolChanges = true
		req.Tools = []llm.ToolSchema{{Name: "read"}, {Name: "deep", Deferred: true}}
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "find tools"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_1", ToolName: "read",
					Content: llm.BlockList{llm.TextBlock{Text: "found"}}, AddedToolNames: []string{"deep"}}}},
			llm.Text(llm.RoleUser, "and also"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "a"}}},
		}

		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		m := decodeBody(t, body)
		// the definition stays deferred in the top level list; no reference rides the result
		tools := m["tools"].([]any)
		assert.NotContains(t, tools[0], "defer_loading")
		assert.Equal(t, true, tools[1].(map[string]any)["defer_loading"])
		msgs := messages(t, body)
		require.Len(t, msgs, 5)
		result := msgs[2]["content"].([]any)
		assert.Equal(t, "tool_result", result[0].(map[string]any)["type"])
		assert.Equal(t, "and also", result[1].(map[string]any)["text"]) // the user run merged
		// the additions follow the whole user run, since a content-carrying system
		// message must precede an assistant turn and never a user one
		assert.Equal(t, roleSystem, msgs[3]["role"])
		assert.Equal(t, []any{map[string]any{"type": "tool_addition",
			"tool": map[string]any{"type": "tool_reference", "name": "deep"}}}, msgs[3]["content"])
		assert.Equal(t, roleAssistant, msgs[4]["role"])
		assert.Contains(t, anthropicHeadersFor(t, req)["anthropic-beta"], betaInlineTools)
		assert.NotContains(t, anthropicHeadersFor(t, req)["anthropic-beta"], betaTools2025)
	})

	t.Run("tool_additions_need_system_messages", func(t *testing.T) {
		// the knob without its prerequisite leaves the reference protocol alone
		req := baseReq()
		req.Model.Caps.SupportsMidConvoSystemMessages = false
		req.Model.Caps.SupportsMidConvoToolChanges = true
		req.Tools = []llm.ToolSchema{{Name: "read"}, {Name: "deep", Deferred: true}}
		req.Messages = []llm.Message{
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_1", Content: llm.BlockList{llm.TextBlock{Text: "found"}},
					AddedToolNames: []string{"deep"}}}},
		}
		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "tool_addition")
		assert.Len(t, messages(t, body), 2)
		assert.NotContains(t, anthropicHeadersFor(t, req)["anthropic-beta"], betaInlineTools)
	})

	t.Run("cache_marker_skips_deferred_tools", func(t *testing.T) {
		// a deferred definition cannot carry cache_control, so the last immediate
		// tool takes the breakpoint
		req := baseReq()
		req.Tools = []llm.ToolSchema{{Name: "read"}, {Name: "deep", Deferred: true}}
		req.Model.Caps.ToolReferences = true
		req.Cache = llm.CachePolicy{Enabled: true, KeepLast: 1}

		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		tools := decodeBody(t, body)["tools"].([]any)
		assert.NotNil(t, tools[0].(map[string]any)["cache_control"])
		assert.NotContains(t, tools[1], "cache_control")
	})

	t.Run("system_after_assistant_waits_for_user", func(t *testing.T) {
		// a system after an assistant turn rides at the next user anchor
		req := baseReq()
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			llm.Text(llm.RoleAssistant, "a"),
			llm.Text(llm.RoleSystem, "new rule"),
			llm.Text(llm.RoleUser, "next"),
		}
		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		msgs := messages(t, body)
		require.Len(t, msgs, 4)
		assert.Equal(t, roleUser, msgs[2]["role"])
		assert.Equal(t, roleSystem, msgs[3]["role"])
		assert.Equal(t, "new rule", msgs[3]["content"].([]any)[0].(map[string]any)["text"])
	})

	t.Run("system_after_assistant_sits_out", func(t *testing.T) {
		// nothing anchors it, so it waits for a later request
		req := baseReq()
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			llm.Text(llm.RoleAssistant, "a"),
			llm.Text(llm.RoleSystem, "unplaceable"),
		}
		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		msgs := messages(t, body)
		require.Len(t, msgs, 2)
		assert.NotContains(t, string(body), "unplaceable")
	})

	t.Run("pending_systems_merge_into_one", func(t *testing.T) {
		// one anchor carries one system message: waiting ones merge
		req := baseReq()
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			llm.Text(llm.RoleSystem, "first rule"),
			llm.Text(llm.RoleSystem, "second rule"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "a"}}},
		}
		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		msgs := messages(t, body)
		require.Len(t, msgs, 3)
		assert.Equal(t, roleSystem, msgs[1]["role"])
		content := msgs[1]["content"].([]any)
		require.Len(t, content, 2)
		assert.Equal(t, "first rule", content[0].(map[string]any)["text"])
		assert.Equal(t, "second rule", content[1].(map[string]any)["text"])
	})
}

// decodeBody decodes a request body.
func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(body, &m))
	return m
}

func TestAnthropicEmptySignatureReplay(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T, blocks llm.BlockList, caps llm.Capabilities) string {
		t.Helper()

		req := llm.Request{
			Model:     anthropicModel(func(c *llm.Capabilities) { *c = caps }),
			MaxTokens: 16000,
			Reasoning: llm.ReasoningConfig{Retain: llm.RetainAll},
		}
		req.Messages = sameOrigin(req.Model, []llm.Message{
			llm.Text(llm.RoleUser, "q"), {Role: llm.RoleAssistant, Content: blocks},
		})
		body, err := buildAnthropicBody(req)
		require.NoError(t, err)
		return string(body)
	}
	anthropic := func() llm.Capabilities {
		caps := anthropicCaps()
		caps.Budgets = llm.DefaultBudgets(64000)
		return caps
	}

	t.Run("dropped_by_retention_by_default", func(t *testing.T) {
		body := build(t, llm.BlockList{llm.ThinkingBlock{Text: "orphaned"}}, anthropic())
		assert.NotContains(t, body, `"orphaned"`)
	})

	t.Run("demoted_to_text_when_it_reaches_blocks", func(t *testing.T) {
		// retention normally strips it first. If a block gets through it demotes
		// to visible text rather than vanishing
		blocks, err := anthropicBlocks(llm.BlockList{llm.ThinkingBlock{Text: "orphaned"}}, anthropic(), nil, make(map[string]bool))
		require.NoError(t, err)
		require.Len(t, blocks, 1)
		assert.Equal(t, antTypeText, blocks[0].Type)
		assert.Equal(t, "orphaned", blocks[0].Text)
	})

	t.Run("kept_with_empty_signature_when_allowed", func(t *testing.T) {
		caps := anthropic()
		caps.AllowEmptySignature = true
		body := build(t, llm.BlockList{llm.ThinkingBlock{Text: "orphaned"}}, caps)
		assert.Contains(t, body, `"thinking":"orphaned"`)
		assert.Contains(t, body, `"signature":""`)
	})

	t.Run("blank_text_and_signature_dropped", func(t *testing.T) {
		caps := anthropic()
		caps.AllowEmptySignature = true
		body := build(t, llm.BlockList{
			llm.ThinkingBlock{Text: "", Signature: ""},
			llm.TextBlock{Text: "answer"},
		}, caps)
		assert.NotContains(t, body, `"type":"thinking"`)
		assert.Contains(t, body, `"answer"`)
	})

	t.Run("signed_block_replays_even_without_text", func(t *testing.T) {
		body := build(t, llm.BlockList{llm.ThinkingBlock{Signature: "sig"}}, anthropic())
		assert.Contains(t, body, `"signature":"sig"`)
	})
}

func TestLevelBudget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		level     llm.Level
		maxOutput int
		expected  int
	}{
		{"off_is_zero", llm.LevelOff, 64000, 0},
		{"minimal", llm.LevelMinimal, 64000, 1024},
		{"low", llm.LevelLow, 64000, 2048},
		{"medium", llm.LevelMedium, 64000, 8192},
		{"high", llm.LevelHigh, 64000, 16384},
		{"xhigh", llm.LevelXHigh, 64000, 32768},
		{"max", llm.LevelMax, 128000, 64000},
		{"clamped_to_max_output", llm.LevelMax, 8000, 7999},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, llm.DefaultBudgets(tc.maxOutput)[tc.level])
		})
	}
}

func TestThinkingBudget(t *testing.T) {
	t.Parallel()

	req := func(level llm.Level, budget, maxOut int) llm.Request {
		caps := llm.Capabilities{Dialect: llm.DialectAnthropic,
			Thinking: llm.ThinkingAnthropic, Reasoning: true, Budgets: llm.DefaultBudgets(maxOut)}
		return llm.Request{
			Model:     llm.Model{MaxOutput: maxOut, Caps: caps},
			Reasoning: llm.ReasoningConfig{Level: level, Budget: budget},
		}
	}

	t.Run("raises_below_the_api_minimum", func(t *testing.T) {
		r := req(llm.LevelLow, 0, 64)
		assert.Equal(t, minThinkingBudget,
			thinkingBudget(r.Model.Caps, llm.LevelMinimal, r.Reasoning.Budget, 4000))

		r2 := req(llm.LevelLow, 10, 100000)
		assert.Equal(t, minThinkingBudget,
			thinkingBudget(r2.Model.Caps, llm.LevelLow, r2.Reasoning.Budget, 64000))
	})

	t.Run("leaves_room_for_the_reply", func(t *testing.T) {
		// an explicit budget bigger than the ceiling clamps so minAnswerTokens stay
		r := req(llm.LevelHigh, 8000, 100000)
		const maxTok = 4000
		assert.Equal(t, maxTok-minAnswerTokens,
			thinkingBudget(r.Model.Caps, llm.LevelHigh, r.Reasoning.Budget, maxTok))
	})

	t.Run("gives_up_when_max_tokens_is_too_small", func(t *testing.T) {
		// ceiling falls under the API minimum once the answer floor is kept
		r := req(llm.LevelHigh, 8000, 100000)
		assert.Zero(t,
			thinkingBudget(r.Model.Caps, llm.LevelHigh, r.Reasoning.Budget, minAnswerTokens+minThinkingBudget-1))
	})

	t.Run("off_is_zero", func(t *testing.T) {
		r := req(llm.LevelOff, 0, 100000)
		assert.Zero(t,
			thinkingBudget(r.Model.Caps, llm.LevelOff, r.Reasoning.Budget, 64000))
	})

	t.Run("non_budget_styles_are_zero", func(t *testing.T) {
		r := req(llm.LevelHigh, 0, 64)
		r.Model.Caps.Dialect = llm.DialectOpenAICompletions
		assert.Zero(t,
			thinkingBudget(r.Model.Caps, llm.LevelLow, r.Reasoning.Budget, 64000))
	})

	t.Run("unsupported_level_clamps_down", func(t *testing.T) {
		// xhigh is opt-in, without a map entry it clamps to high before the budget lookup
		r := req(llm.LevelXHigh, 0, 8000)
		assert.Equal(t, r.Model.Caps.Budgets[llm.LevelHigh],
			thinkingBudget(r.Model.Caps, llm.LevelHigh, r.Reasoning.Budget, 64000))
	})
}

func TestAnthropicClassifier(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		status   int
		body     string
		overflow bool
	}{
		{"prompt_too_long", 400,
			`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 250000 tokens"}}`, true},
		{"exceeds_context_limit", 400,
			`{"error":{"type":"invalid_request_error","message":"input exceed context limit"}}`, true},
		{"unrelated_400", 400,
			`{"error":{"type":"invalid_request_error","message":"model not found"}}`, false},
		{"overloaded_is_not_overflow", 529, `{"error":{"type":"overloaded_error","message":"Overloaded"}}`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := anthropicClassifier("anthropic")(tc.status, []byte(tc.body))
			assert.Equal(t, tc.overflow, llm.IsOverflow(err))
		})
	}

	t.Run("extracts_type_as_the_code", func(t *testing.T) {
		err := anthropicClassifier("anthropic")(400,
			[]byte(`{"error":{"type":"invalid_request_error","message":"bad"}}`))

		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		assert.Equal(t, "invalid_request_error", ae.Code)
		assert.Equal(t, "bad", ae.Message)
	})
}

func TestAnthropicProviderCountTokens(t *testing.T) {
	t.Parallel()

	srv, req := jsonServer(t, "anthropic/count_tokens.json")
	p := newAnthropicTestProvider(t, srv.URL)

	got, err := p.CountTokens(t.Context(), llm.Request{
		Model:     anthropicModel(nil),
		Messages:  []llm.Message{llm.Text(llm.RoleUser, "hi")},
		ExtraBody: map[string]json.RawMessage{"top_p": json.RawMessage(`0.9`)},
	})
	require.NoError(t, err)
	assert.Equal(t, 1234, got)
	assert.Equal(t, "/v1/messages/count_tokens", req.Path)

	// the endpoint rejects the streaming, sampling and extra-body fields
	var sent map[string]any
	require.NoError(t, json.Unmarshal(req.Body, &sent))
	assert.NotContains(t, sent, "stream")
	assert.NotContains(t, sent, "max_tokens")
	assert.NotContains(t, sent, "top_p")

	// effort markers ride output_config on messages, which the count also rejects
	srv, req = jsonServer(t, "anthropic/count_tokens.json")
	p = newAnthropicTestProvider(t, srv.URL)
	_, err = p.CountTokens(t.Context(), llm.Request{
		Model: anthropicModel(func(c *llm.Capabilities) {
			c.SupportsMidConvoEffort = true
			c.SupportsMidConvoSystemMessages = true
			c.ForceAdaptiveThinking = true
		}),
		Messages: []llm.Message{
			llm.Text(llm.RoleUser, "q"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "a"}}, Effort: "high"},
			llm.Text(llm.RoleUser, "next"),
		},
		Reasoning: llm.ReasoningConfig{Level: llm.LevelMedium},
	})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(req.Body, &sent))
	assert.NotContains(t, sent, "output_config")
	for _, raw := range sent["messages"].([]any) {
		assert.NotContains(t, raw.(map[string]any), "output_config")
	}
}

func TestCompactionSummaryReachesTheModel(t *testing.T) {
	t.Parallel()

	summary := llm.Text(llm.RoleUser, "The conversation history before this point was compacted:\n<summary>\nthe goal\n</summary>")
	req := llm.Request{Model: anthropicModel(nil), Messages: []llm.Message{summary, llm.Text(llm.RoleUser, "next")}}

	msgs := anthropicMessagesFor(t, req)

	var sb strings.Builder
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == "text" {
				sb.WriteString(b.Text)
			}
		}
	}
	assert.Contains(t, sb.String(), "<summary>") // the summary survives as a user message

	// the same text as a leading system message rides the top level system field
	// instead, so a harness keeping its prompt at history[0] never loses it
	sysReq := llm.Request{Model: anthropicModel(nil), Messages: []llm.Message{llm.Text(llm.RoleSystem, "<summary>lifted</summary>")}}
	sysBody, err := buildAnthropicBody(sysReq)
	require.NoError(t, err)
	assert.Contains(t, string(sysBody), "lifted") // json escapes the angle brackets
	assert.NotContains(t, string(sysBody), `"role":"system"`)
}

func TestParseAnthropicModels(t *testing.T) {
	t.Parallel()

	t.Run("reads_ids_and_display_names", func(t *testing.T) {
		body := []byte(`{"data":[` +
			`{"id":"claude-sonnet-4-5","display_name":"Claude Sonnet 4.5"},` +
			`{"id":"claude-opus-4-1","display_name":"Claude Opus 4.1"}]}`)
		models, err := parseAnthropicModels(body)
		require.NoError(t, err)
		require.Len(t, models, 2)
		assert.Equal(t, "claude-sonnet-4-5", models[0].ID)
		assert.Equal(t, "Claude Sonnet 4.5", models[0].Name)
	})

	t.Run("blank_ids_are_dropped", func(t *testing.T) {
		models, err := parseAnthropicModels([]byte(`{"data":[{"id":"","display_name":"x"},{"id":"m1"}]}`))
		require.NoError(t, err)
		require.Len(t, models, 1)
		assert.Equal(t, "m1", models[0].ID)
	})

	t.Run("malformed_body_errors", func(t *testing.T) {
		_, err := parseAnthropicModels([]byte(`not json`))
		assert.Error(t, err)
	})
}

func TestAntStopReason(t *testing.T) {
	t.Parallel()

	// pins the rows the SSE fixtures cannot reach: alias spellings fold onto
	// the shared reasons, matching ignores case, and an unrecognized spelling
	// resolves to StopUnknown. The 1:1 rows ride the stream tests.
	tests := []struct {
		name string
		in   string
		want llm.StopReason
	}{
		{"stop_sequence_is_end_turn", "stop_sequence", llm.StopEndTurn},
		{"refusal_is_end_turn", "refusal", llm.StopEndTurn},
		{"pause_turn_is_tool_use", "pause_turn", llm.StopToolUse},
		{"case_insensitive", "END_TURN", llm.StopEndTurn},
		{"case_insensitive_max_tokens", "MAX_TOKENS", llm.StopMaxTokens},
		{"unrecognized_is_unknown", "some_future_reason", llm.StopUnknown},
		{"empty_is_unknown", "", llm.StopUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, antStopReason(tc.in))
		})
	}
}

func TestAnthropicProviderStreamTruncation(t *testing.T) {
	t.Parallel()

	// drain replays a fixture to llm.EventDone and returns the partial text, stop
	// reason and terminal error.
	drain := func(t *testing.T, fixture string) (string, llm.StopReason, error) {
		t.Helper()

		srv, _ := sseServer(t, fixture)
		p := newAnthropicTestProvider(t, srv.URL)

		s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		var events []llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			events = append(events, ev)
		}
		done := events[len(events)-1]
		require.Equal(t, llm.EventDone, done.Type)
		return textOf(events), done.StopReason, done.Err
	}

	t.Run("eof_without_message_stop", func(t *testing.T) {
		text, stop, err := drain(t, "anthropic/truncated.sse")
		assert.Equal(t, "Hello there", text) // the partial is still delivered
		require.ErrorIs(t, err, llm.ErrStreamTruncated)
		assert.Equal(t, llm.StopError, stop)
	})

	t.Run("stop_reason_does_not_mask_truncation", func(t *testing.T) {
		_, stop, err := drain(t, "anthropic/truncated_after_delta.sse")
		require.ErrorIs(t, err, llm.ErrStreamTruncated) // a message_delta stop_reason is not a terminal frame
		assert.Equal(t, llm.StopError, stop)
	})
}

func TestAnthropicProviderUnknownStopInfers(t *testing.T) {
	t.Parallel()

	// an unrecognized stop spelling resolves like an absent one: the mapping is
	// StopUnknown and inference promotes it, with the raw spelling kept for logs
	srv, _ := sseServer(t, "anthropic/unknown_stop_tool.sse")
	p := newAnthropicTestProvider(t, srv.URL)

	s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
	require.NoError(t, err)
	events := collect(t, s)

	done := events[len(events)-1]
	require.Equal(t, llm.EventDone, done.Type)
	assert.Equal(t, llm.StopEndTurn, done.StopReason) // promoted, tool call or not
	assert.Equal(t, "some_future_reason", done.StopRaw)
}

func TestAnthropicProviderContextWindowExceeded(t *testing.T) {
	t.Parallel()

	srv, _ := sseServer(t, "anthropic/context_window_exceeded.sse")
	p := newAnthropicTestProvider(t, srv.URL)

	s, err := p.Stream(t.Context(), llm.Request{Model: anthropicModel(nil)})
	require.NoError(t, err)
	events := collect(t, s)

	assert.Equal(t, "partial", textOf(events)) // the partial is still delivered
	done := events[len(events)-1]
	require.Equal(t, llm.EventDone, done.Type)
	// output-side truncation maps to max tokens, not a refusal-class stop
	assert.Equal(t, llm.StopMaxTokens, done.StopReason)
}

func TestAnthropicStreamFinish(t *testing.T) {
	t.Parallel()

	// bareStream returns a stream over an empty body, so finish can be driven
	// directly without a server.
	bareStream := func(t *testing.T) *anthropicStream {
		t.Helper()

		return newAnthropicStream(t.Context(),
			&http.Response{Body: io.NopCloser(strings.NewReader(""))},
			antMsgOptions{}, "anthropic", nil)
	}

	t.Run("terminal_frame_is_clean", func(t *testing.T) {
		s := bareStream(t)
		s.terminated = true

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
		assert.Equal(t, llm.StopEndTurn, done.StopReason) // unknown stop is normalized
	})

	t.Run("cancelled_context_stays_clean", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s := newAnthropicStream(ctx,
			&http.Response{Body: io.NopCloser(strings.NewReader(""))},
			antMsgOptions{}, "anthropic", nil)

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
	})
}
