package wire

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/go-analyze/bulk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// mistralCaps mirrors what the registry resolves for a bare mistral entry,
// spelled out as a test input like the other flavor baselines above.
func mistralCaps() llm.Capabilities {
	return llm.Capabilities{
		Dialect:                     llm.DialectMistralConversations,
		Reasoning:                   true,
		Tokenizer:                   llm.TokenizerLocalEstimate,
		MaxTokensField:              llm.FieldMaxTokens,
		SystemAsRole:                true,
		Temperature:                 true,
		ToolChoice:                  true,
		ParallelTools:               true,
		SupportsReasoningEffort:     true,
		SupportsFinishReason:        true,
		PromptCache:                 true,
		SupportsExplicitPromptCache: true,
	}
}

// mistralModel is a mistral-conversations model with the given capability overrides.
func mistralModel(fn func(*llm.Capabilities)) llm.Model {
	caps := mistralCaps()
	if fn != nil {
		fn(&caps)
	}
	return llm.Model{Provider: "mistral", ID: "mistral-large-latest",
		ContextWindow: 128000, MaxOutput: 8192, Caps: caps}
}

// newMistralTestProvider builds a mistral provider pointed at a test server.
func newMistralTestProvider(t *testing.T, url string) *mistralProvider {
	t.Helper()

	c, err := newHTTPClient(clientOptions{provider: "mistral", baseURL: url})
	require.NoError(t, err)
	return newMistralProvider("mistral", c)
}

// mistralWireID matches the tool call id form Mistral validates.
var mistralWireID = regexp.MustCompile(`^[a-zA-Z0-9]{9}$`)

func TestMistralProviderStream(t *testing.T) {
	t.Parallel()

	// replay drains a fixture through the provider, tolerating the stream
	// errors the failure fixtures are meant to produce.
	replay := func(t *testing.T, fixture string, m llm.Model) ([]llm.Event, llm.Accumulator) {
		t.Helper()

		srv, _ := sseServer(t, fixture)
		p := newMistralTestProvider(t, srv.URL)
		s, err := p.Stream(t.Context(), llm.Request{Model: m})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		var acc llm.Accumulator
		var events []llm.Event
		for ev, ok := s.Next(); ok; ev, ok = s.Next() {
			events = append(events, ev)
			acc.Add(ev)
		}
		return events, acc
	}
	toolKinds := func(events []llm.Event) []string {
		return eventKinds(bulk.SliceFilter(func(ev llm.Event) bool {
			return ev.Type >= llm.EventToolCallStart && ev.Type <= llm.EventToolCallEnd
		}, events))
	}

	t.Run("text_only", func(t *testing.T) {
		events, acc := replay(t, "mistral/text.sse", mistralModel(nil))
		assert.Equal(t, []string{
			"message_start", "text_start", "text_delta", "text_delta", "usage", "text_end", "done",
		}, eventKinds(events))
		assert.Equal(t, "Hello world", textOf(events))
		assert.Equal(t, llm.Usage{Input: 4, Output: 3, CacheRead: 8}, acc.Usage())
		assert.Equal(t, llm.StopEndTurn, acc.StopReason())
		assert.Equal(t, "cmpl-1", acc.Meta().RequestID)
	})

	t.Run("thinking_across_empty_deltas", func(t *testing.T) {
		events, acc := replay(t, "mistral/thinking_empty_deltas.sse", mistralModel(nil))
		assert.Equal(t, "let me consider", thinkingOf(events))
		assert.Equal(t, "the answer", textOf(events))
		// the empty content deltas around the thinking items open nothing, so one
		// thinking block replays as one chunk, the shape Mistral accepts back
		assert.Equal(t, llm.BlockList{
			llm.ThinkingBlock{Text: "let me consider"},
			llm.TextBlock{Text: "the answer"},
		}, acc.Message().Content)
		assert.Equal(t, llm.Usage{Input: 100, Output: 20, Reasoning: 12}, acc.Usage())
	})

	t.Run("tool_call_arguments", func(t *testing.T) {
		events, acc := replay(t, "mistral/tool_call.sse", mistralModel(nil))
		assert.Equal(t, []string{"tool_call_start", "tool_call_delta", "tool_call_delta", "tool_call_end"},
			toolKinds(events))
		assert.Equal(t, llm.BlockList{
			llm.TextBlock{Text: "Checking"},
			llm.ToolCallBlock{ID: "4wp65FJdM", Name: "read", Input: json.RawMessage(`{"path":"main.go"}`)},
		}, acc.Message().Content)
		assert.Equal(t, llm.StopToolUse, acc.StopReason())
		assert.Equal(t, "tool_calls", acc.StopRaw())
		assert.Equal(t, llm.Usage{Input: 36, Output: 37, CacheRead: 64}, acc.Usage())
	})

	t.Run("object_arguments_and_null_id", func(t *testing.T) {
		_, acc := replay(t, "mistral/tool_call_object_args.sse", mistralModel(nil))
		// a whole arguments object is its own fragment, and the literal null id
		// is no id: the caller synthesizes one, and replay rewrites it anyway
		assert.Equal(t, llm.BlockList{
			llm.ToolCallBlock{ID: "", Name: "read", Input: json.RawMessage(`{"path":"a.go"}`)},
		}, acc.Message().Content)
	})

	t.Run("model_length_stops_at_max_tokens", func(t *testing.T) {
		_, acc := replay(t, "mistral/model_length.sse", mistralModel(nil))
		assert.Equal(t, llm.StopMaxTokens, acc.StopReason())
		assert.Equal(t, "model_length", acc.StopRaw())
		assert.NoError(t, acc.Err())
	})

	t.Run("finish_error_fails_the_turn", func(t *testing.T) {
		events, acc := replay(t, "mistral/finish_error.sse", mistralModel(nil))
		assert.Equal(t, "partial", textOf(events)) // what streamed still lands
		assert.Equal(t, llm.StopError, acc.StopReason())
		assert.Equal(t, "error", acc.StopRaw())
		require.ErrorContains(t, acc.Err(), `finish_reason "error"`)
		// Mistral reports transient server failures this way, so the turn retries
		retry, _ := llm.Recoverable(acc.Err())
		assert.True(t, retry)
	})

	t.Run("flat_error_frame_mid_stream", func(t *testing.T) {
		events, acc := replay(t, "mistral/error_midstream.sse", mistralModel(nil))
		assert.Equal(t, "partial", textOf(events))
		require.ErrorContains(t, acc.Err(), "upstream exploded")
		var ae *llm.APIError
		require.ErrorAs(t, acc.Err(), &ae)
		assert.Equal(t, "server_error", ae.Code)
		retry, _ := llm.Recoverable(acc.Err())
		assert.True(t, retry) // a 500 the frame named by type
	})

	t.Run("missing_finish_reason_truncates", func(t *testing.T) {
		_, acc := replay(t, "mistral/truncated.sse", mistralModel(nil))
		require.ErrorIs(t, acc.Err(), llm.ErrStreamTruncated)
	})

	t.Run("inline_tags_split_like_compat", func(t *testing.T) {
		// a proxy serving a tag-emitting model still gets its reasoning separated
		// by the shared splitter, and the thinking stays replayable
		m := mistralModel(func(c *llm.Capabilities) { c.ThinkOpen, c.ThinkClose = llm.ThinkOpenTag, llm.ThinkCloseTag })
		events, acc := replay(t, "mistral/think_tags.sse", m)
		assert.Equal(t, "pondering", thinkingOf(events))
		assert.Equal(t, "the answer", textOf(events))
		assert.Equal(t, llm.BlockList{
			llm.ThinkingBlock{Text: "pondering"},
			llm.TextBlock{Text: "the answer"},
		}, acc.Message().Content)
	})

	t.Run("usage_spellings", func(t *testing.T) {
		tests := []struct {
			name    string
			fixture string
			want    llm.Usage
		}{
			{"prompt_tokens_details", "mistral/text.sse", llm.Usage{Input: 4, Output: 3, CacheRead: 8}},
			{"num_cached_tokens", "mistral/tool_call.sse", llm.Usage{Input: 36, Output: 37, CacheRead: 64}},
			{"prompt_tokens_details_camel", "mistral/usage_details.sse", llm.Usage{Input: 10, CacheRead: 40}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, acc := replay(t, tc.fixture, mistralModel(nil))
				assert.Equal(t, tc.want, acc.Usage())
			})
		}
	})
}

func TestBuildMistralBody(t *testing.T) {
	t.Parallel()

	baseReq := func() llm.Request {
		return llm.Request{
			Model:     mistralModel(nil),
			System:    llm.BlockList{llm.TextBlock{Text: "be terse"}},
			Messages:  []llm.Message{llm.Text(llm.RoleUser, "hi")},
			MaxTokens: 100,
			// the zero level is unset and sends no directive, so the off-shape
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
	build := func(t *testing.T, req llm.Request) []byte {
		t.Helper()

		body, err := buildMistralBody(req)
		require.NoError(t, err)
		return body
	}
	messages := func(t *testing.T, body []byte) []map[string]any {
		t.Helper()

		var m struct {
			Messages []map[string]any `json:"messages"`
		}
		require.NoError(t, json.Unmarshal(body, &m))
		return m.Messages
	}

	t.Run("basic_shape", func(t *testing.T) {
		// Mistral's own keys, no stream_options, and off spelled as its "none"
		assert.JSONEq(t, `{
			"model": "mistral-large-latest",
			"stream": true,
			"max_tokens": 100,
			"reasoning_effort": "none",
			"messages": [
				{"role": "system", "content": "be terse"},
				{"role": "user", "content": "hi"}
			]
		}`, string(build(t, baseReq())))
	})

	t.Run("reasoning_effort_levels", func(t *testing.T) {
		req := baseReq()
		req.Reasoning.Level = llm.LevelHigh
		assert.Equal(t, "high", decode(t, build(t, req))["reasoning_effort"])

		req.Reasoning.Level = llm.LevelUnset
		m := decode(t, build(t, req))
		assert.NotContains(t, m, "reasoning_effort")
		assert.NotContains(t, m, "prompt_mode")
	})

	t.Run("level_map_translates_effort", func(t *testing.T) {
		req := baseReq()
		req.Reasoning.Level = llm.LevelMedium
		req.Model.Caps.LevelMap = map[llm.Level]*string{llm.LevelMedium: ptr("reasoning")}
		assert.Equal(t, "reasoning", decode(t, build(t, req))["reasoning_effort"])
	})

	t.Run("prompt_mode_format", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Thinking = llm.ThinkingMistral
		req.Reasoning.Level = llm.LevelLow
		m := decode(t, build(t, req))
		assert.Equal(t, "reasoning", m["prompt_mode"])
		assert.NotContains(t, m, "reasoning_effort")

		// off under prompt_mode sends nothing: the model's own default applies
		req.Reasoning.Level = llm.LevelOff
		m = decode(t, build(t, req))
		assert.NotContains(t, m, "prompt_mode")
		assert.NotContains(t, m, "reasoning_effort")
	})

	t.Run("no_reasoning_sends_nothing", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Reasoning = false
		req.Reasoning.Level = llm.LevelLow
		m := decode(t, build(t, req))
		assert.NotContains(t, m, "reasoning_effort")
		assert.NotContains(t, m, "prompt_mode")
	})

	t.Run("tools_strict_off_by_default", func(t *testing.T) {
		req := baseReq()
		req.Tools = []llm.ToolSchema{{Name: "read", Description: "read a file",
			Parameters: json.RawMessage(`{"type":"object"}`)}}

		m := decode(t, build(t, req))
		tools := m["tools"].([]any)
		require.Len(t, tools, 1)
		fn := tools[0].(map[string]any)["function"].(map[string]any)
		assert.Equal(t, false, fn["strict"])
		assert.Equal(t, true, m["parallel_tool_calls"]) // the cap's value, spelled out
		assert.NotContains(t, m, "tool_choice")
	})

	t.Run("tools_strict_opt_in", func(t *testing.T) {
		req := baseReq()
		req.Tools = []llm.ToolSchema{{Name: "read"}}
		req.Model.Caps.SupportsStrict = true

		m := decode(t, build(t, req))
		fn := m["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
		assert.Equal(t, true, fn["strict"])
		assert.Equal(t, map[string]any{}, fn["parameters"]) // required on the wire
	})

	t.Run("tool_choice_and_parallel", func(t *testing.T) {
		req := baseReq()
		req.Tools = []llm.ToolSchema{{Name: "read"}}
		req.ToolChoice = llm.ToolChoice{Mode: llm.ToolChoiceRequired}
		req.Model.Caps.ParallelTools = false

		m := decode(t, build(t, req))
		assert.Equal(t, "required", m["tool_choice"])
		assert.Equal(t, false, m["parallel_tool_calls"])
	})

	t.Run("temperature_omitted_when_unsupported", func(t *testing.T) {
		req := baseReq()
		temp := 0.7
		req.Temperature = &temp
		req.Model.Caps.Temperature = false

		assert.NotContains(t, decode(t, build(t, req)), "temperature")
	})

	t.Run("prompt_cache_key_when_enabled", func(t *testing.T) {
		req := baseReq()
		req.SessionID = t.Name()
		req.Cache = llm.CachePolicy{Enabled: true}
		assert.Equal(t, t.Name(), decode(t, build(t, req))["prompt_cache_key"])
	})

	t.Run("no_cache_key_when_disabled", func(t *testing.T) {
		req := baseReq()
		req.SessionID = t.Name()
		assert.NotContains(t, decode(t, build(t, req)), "prompt_cache_key")
	})

	t.Run("assistant_chunks_and_prefix", func(t *testing.T) {
		req := baseReq()
		req.Messages = sameOrigin(req.Model, []llm.Message{
			llm.Text(llm.RoleUser, "read it"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ThinkingBlock{Text: "pondered"},
				llm.TextBlock{Text: "Checking"},
				llm.ToolCallBlock{ID: "4wp65FJdM", Name: "read", Input: json.RawMessage(`{"path":"a.go"}`)},
				llm.ToolCallBlock{ID: "4wp65FJdN", Name: "grep", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "4wp65FJdM", ToolName: "read",
					Content: llm.BlockList{llm.TextBlock{Text: "file body"}}},
				llm.ToolResultBlock{CallID: "4wp65FJdN", ToolName: "grep",
					Content: llm.BlockList{llm.TextBlock{Text: "no match"}}},
			}},
		})

		msgs := messages(t, build(t, req))
		require.Len(t, msgs, 5)
		assistant := msgs[2]
		assert.Equal(t, false, assistant["prefix"])
		assert.Equal(t, []any{
			map[string]any{"type": "thinking", "thinking": []any{map[string]any{"type": "text", "text": "pondered"}}},
			map[string]any{"type": "text", "text": "Checking"},
		}, assistant["content"])
		calls := assistant["tool_calls"].([]any)
		require.Len(t, calls, 2)
		first := calls[0].(map[string]any)
		assert.Equal(t, "4wp65FJdM", first["id"])
		assert.InDelta(t, 0, first["index"], 0)
		assert.Equal(t, "function", first["type"])
		assert.Equal(t, map[string]any{"name": "read", "arguments": `{"path":"a.go"}`}, first["function"])
		assert.InDelta(t, 1, calls[1].(map[string]any)["index"], 0)

		result := msgs[3]
		assert.Equal(t, "tool", result["role"])
		assert.Equal(t, "4wp65FJdM", result["tool_call_id"])
		assert.Equal(t, "read", result["name"])
		assert.Equal(t, "file body", result["content"])
		assert.Equal(t, "4wp65FJdN", msgs[4]["tool_call_id"]) // results follow in call order
	})

	t.Run("call_ids_rewrite_stably", func(t *testing.T) {
		// Mistral rejects a long call_ id, so every id rewrites onto its form,
		// each result in step with its call, and a replayed turn rewrites the
		// same way again
		history := []llm.Message{
			llm.Text(llm.RoleUser, "read it"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_abc123-def", Name: "read", Input: json.RawMessage(`{}`)},
				llm.ToolCallBlock{ID: "toolu_01ABCDEF", Name: "grep", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_abc123-def", ToolName: "read", Content: llm.BlockList{llm.TextBlock{Text: "a"}}},
				llm.ToolResultBlock{CallID: "toolu_01ABCDEF", ToolName: "grep", Content: llm.BlockList{llm.TextBlock{Text: "b"}}},
			}},
		}
		req := baseReq()
		req.Messages = history
		first := build(t, req)

		calls, results := callsAndResults(t, first)
		require.Len(t, calls, 2)
		assert.Equal(t, calls, results)
		assert.NotEqual(t, calls[0], calls[1])
		for _, id := range calls {
			assert.Regexp(t, mistralWireID, id)
		}
		assert.NotContains(t, string(first), "call_abc123")
		assert.NotContains(t, string(first), "toolu_01ABCDEF")

		// the second turn replays the first exchange identically, then its own
		req.Messages = sameOrigin(req.Model, history)
		req.Messages = append(req.Messages,
			llm.Text(llm.RoleUser, "again"),
			llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_second-turn", Name: "read", Input: json.RawMessage(`{}`)},
			}},
			llm.Message{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_second-turn", ToolName: "read", Content: llm.BlockList{llm.TextBlock{Text: "c"}}},
			}},
		)
		second := build(t, req)
		calls2, results2 := callsAndResults(t, second)
		require.Len(t, calls2, 3)
		assert.Equal(t, calls2, results2)
		assert.Equal(t, calls, calls2[:2])
		assert.Regexp(t, mistralWireID, calls2[2])
	})

	t.Run("foreign_ids_rewrite_through_prepare", func(t *testing.T) {
		// a transcript from another provider reaches the builder already in form
		req := baseReq()
		req.Messages = foreignOrigin(req.Model, []llm.Message{
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "call_abc|fc_1", Name: "read", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_abc|fc_1", ToolName: "read", Content: llm.BlockList{llm.TextBlock{Text: "a"}}},
			}},
		})
		calls, results := callsAndResults(t, build(t, req))
		require.Len(t, calls, 1)
		assert.Equal(t, calls, results)
		assert.Regexp(t, mistralWireID, calls[0])
	})

	t.Run("system_messages_fold_unless_supported", func(t *testing.T) {
		req := baseReq()
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "first"),
			llm.Text(llm.RoleSystem, "later rules"),
			llm.Text(llm.RoleUser, "second"),
		}
		msgs := messages(t, build(t, req))
		require.Len(t, msgs, 3)
		assert.Equal(t, map[string]any{"role": "system", "content": "be terse\n\nlater rules"}, msgs[0])
		assert.Equal(t, "user", msgs[1]["role"])

		req.Model.Caps.SupportsMidConvoSystemMessages = true
		msgs = messages(t, build(t, req))
		require.Len(t, msgs, 4)
		assert.Equal(t, "be terse", msgs[0]["content"])
		assert.Equal(t, map[string]any{"role": "system", "content": "later rules"}, msgs[2])
	})

	t.Run("user_images_ride_as_chunks", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Images = true
		req.Messages = []llm.Message{{Role: llm.RoleUser, Content: llm.BlockList{
			llm.TextBlock{Text: "look"},
			llm.ImageBlock{MediaType: "image/png", Data: []byte{1, 2, 3}},
		}}}

		msgs := messages(t, build(t, req))
		assert.Equal(t, []any{
			map[string]any{"type": "text", "text": "look"},
			map[string]any{"type": "image_url", "image_url": "data:image/png;base64,AQID"},
		}, msgs[1]["content"])
	})

	t.Run("tool_result_images_ride_as_chunks", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.Images = true
		req.Messages = []llm.Message{
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "4wp65FJdM", Name: "screenshot", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "4wp65FJdM", ToolName: "screenshot", Content: llm.BlockList{
					llm.TextBlock{Text: "captured"},
					llm.ImageBlock{MediaType: "image/jpeg", Data: []byte{4}},
				}},
			}},
		}
		msgs := messages(t, build(t, req))
		result := msgs[len(msgs)-1]
		assert.Equal(t, []any{
			map[string]any{"type": "text", "text": "captured"},
			map[string]any{"type": "image_url", "image_url": "data:image/jpeg;base64,BA=="},
		}, result["content"])
	})

	t.Run("blank_assistant_dropped", func(t *testing.T) {
		req := baseReq()
		req.Messages = []llm.Message{
			llm.Text(llm.RoleUser, "hi"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{llm.TextBlock{Text: "   "}}},
		}
		msgs := messages(t, build(t, req))
		require.Len(t, msgs, 2) // system and user only
	})

	t.Run("extra_body_wins", func(t *testing.T) {
		req := baseReq()
		req.Model.Caps.ExtraBody = map[string]json.RawMessage{"top_p": json.RawMessage(`0.9`)}
		req.ExtraBody = map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"max"`)}
		m := decode(t, build(t, req))
		assert.InDelta(t, 0.9, m["top_p"], 0.001)
		assert.Equal(t, "max", m["reasoning_effort"])
	})
}

func TestMistralHeaders(t *testing.T) {
	t.Parallel()

	// sent streams one request and returns the headers the server received.
	sent := func(t *testing.T, req llm.Request) http.Header {
		t.Helper()

		srv, got := sseServer(t, "mistral/text.sse")
		p := newMistralTestProvider(t, srv.URL)
		s, err := p.Stream(t.Context(), req)
		require.NoError(t, err)
		collect(t, s)
		return got.Header
	}
	cached := func(m llm.Model) llm.Request {
		return llm.Request{Model: m, SessionID: "sess-1", Cache: llm.CachePolicy{Enabled: true}}
	}

	t.Run("sent_when_caching", func(t *testing.T) {
		h := sent(t, cached(mistralModel(nil)))
		assert.Equal(t, "sess-1", h.Get("x-affinity"))
	})

	t.Run("absent_without_cache", func(t *testing.T) {
		h := sent(t, llm.Request{Model: mistralModel(nil), SessionID: "sess-1"})
		assert.Empty(t, h.Get("x-affinity"))
	})

	t.Run("absent_without_session", func(t *testing.T) {
		h := sent(t, llm.Request{Model: mistralModel(nil), Cache: llm.CachePolicy{Enabled: true}})
		assert.Empty(t, h.Get("x-affinity"))
	})

	t.Run("model_header_wins", func(t *testing.T) {
		m := mistralModel(nil)
		m.Headers = map[string]string{"X-Affinity": "mine"}
		h := sent(t, cached(m))
		assert.Equal(t, "mine", h.Get("x-affinity"))
		assert.Equal(t, map[string]string{"X-Affinity": "mine"}, m.Headers) // never written through
	})

	t.Run("request_header_wins", func(t *testing.T) {
		req := cached(mistralModel(nil))
		req.Headers = map[string]string{"x-affinity": "request"}
		assert.Equal(t, "request", sent(t, req).Get("x-affinity"))
	})

	t.Run("absent_when_cache_gate_off", func(t *testing.T) {
		// the affinity header shares the prompt_cache_key gate, so a model that
		// dropped the explicit key drops the routing header too
		m := mistralModel(func(c *llm.Capabilities) { c.SupportsExplicitPromptCache = false })
		assert.Empty(t, sent(t, cached(m)).Get("x-affinity"))
	})
}

func TestMistralCallIDs(t *testing.T) {
	t.Parallel()

	t.Run("same_source_same_wire", func(t *testing.T) {
		ids := newMistralCallIDs()
		first := ids.rewrite("call_1")
		assert.Equal(t, first, ids.rewrite("call_1"))
	})

	t.Run("collision_forks_the_later_id", func(t *testing.T) {
		// both sources strip to the same alphanumerics, so their natural forms
		// collide and the later one derives another
		ids := newMistralCallIDs()
		a := ids.rewrite("call-1")
		b := ids.rewrite("call_1")
		assert.Regexp(t, mistralWireID, a)
		assert.Regexp(t, mistralWireID, b)
		assert.NotEqual(t, a, b)
		assert.Equal(t, a, ids.rewrite("call-1")) // stable once assigned
	})

	t.Run("mistral_ids_pass_through", func(t *testing.T) {
		ids := newMistralCallIDs()
		assert.Equal(t, "4wp65FJdM", ids.rewrite("4wp65FJdM"))
	})
}

func TestMistralClassifier(t *testing.T) {
	t.Parallel()

	classify := func(t *testing.T, status int, body string) *llm.APIError {
		t.Helper()

		err := mistralClassifier("mistral")(status, []byte(body))
		var ae *llm.APIError
		require.ErrorAs(t, err, &ae)
		return ae
	}

	t.Run("flat_message_and_code", func(t *testing.T) {
		ae := classify(t, http.StatusTooManyRequests,
			`{"object":"error","message":"Rate limit exceeded","type":"rate_limited","param":null,"code":"1300"}`)
		assert.Equal(t, "Rate limit exceeded", ae.Message)
		assert.Equal(t, "1300", ae.Code)
	})

	t.Run("detail_string", func(t *testing.T) {
		ae := classify(t, http.StatusUnauthorized, `{"detail":"Invalid API Key"}`)
		assert.Equal(t, "Invalid API Key", ae.Message)
		assert.Empty(t, ae.Code)
	})

	t.Run("validation_detail_object", func(t *testing.T) {
		// a 422 names the field inside detail[], which rides as its JSON
		body := `{"object":"error","message":{"detail":[{"type":"string_pattern_mismatch",` +
			`"loc":["body","messages",1,"tool_call_id"],"msg":"String should match pattern '^[a-zA-Z0-9]{9}$'"}]},` +
			`"type":"invalid_request_error","param":null,"code":null}`
		ae := classify(t, http.StatusUnprocessableEntity, body)
		assert.Contains(t, ae.Message, "tool_call_id")
		assert.True(t, llm.IsMessageShape(ae)) // the array was rejected, not the content
	})

	t.Run("nested_openai_error", func(t *testing.T) {
		ae := classify(t, http.StatusBadRequest, `{"error":{"message":"bad request","type":"invalid_request_error","code":"3001"}}`)
		assert.Equal(t, "bad request", ae.Message)
		assert.Equal(t, "3001", ae.Code)
	})

	t.Run("prompt_too_long_is_overflow", func(t *testing.T) {
		ae := classify(t, http.StatusBadRequest,
			`{"object":"error","message":"Prompt 200000 > 131072 maximum context length","type":"invalid_request_error","code":"3059"}`)
		assert.True(t, llm.IsOverflow(ae))
		assert.False(t, ae.Retryable)
	})

	t.Run("server_error_sets_no_verdict", func(t *testing.T) {
		// the status table decides retryability once the transport finalizes it
		ae := classify(t, http.StatusServiceUnavailable,
			`{"object":"error","message":"Not enough capacity available for this request, please retry later.","type":"service_unavailable","code":"3505"}`)
		assert.Equal(t, "3505", ae.Code)
		assert.False(t, ae.Retryable)
	})
}

func TestMistralStreamFinish(t *testing.T) {
	t.Parallel()

	// bareStream returns a stream over an empty body, so finish can be driven
	// directly without a server.
	bareStream := func(t *testing.T, caps llm.Capabilities) *mistralStream {
		t.Helper()

		return newMistralStream(t.Context(),
			&http.Response{Body: io.NopCloser(strings.NewReader(""))}, caps, "mistral", nil)
	}

	t.Run("terminal_frame_is_clean", func(t *testing.T) {
		s := bareStream(t, mistralCaps())
		s.st.stop = llm.StopEndTurn
		s.st.sawFinish = true

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
		assert.Equal(t, llm.StopEndTurn, done.StopReason)
	})

	t.Run("clean_eof_no_finish_truncates", func(t *testing.T) {
		s := bareStream(t, mistralCaps())

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.ErrorIs(t, done.Err, llm.ErrStreamTruncated)
		assert.Equal(t, llm.StopError, done.StopReason)
	})

	t.Run("deliberate_close_stays_clean", func(t *testing.T) {
		s := bareStream(t, mistralCaps())
		require.NoError(t, s.Close())

		events := s.finish(io.EOF)
		done := events[len(events)-1]
		require.NoError(t, done.Err)
	})
}
