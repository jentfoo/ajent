package wire

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

// thinkingModel builds a chat-completions model with the given caps, used by
// encoder tests to assert exact wire shape without a server.
func thinkingModel(caps llm.Capabilities) llm.Model {
	if caps.Reasoning && len(caps.Budgets) == 0 {
		caps.Budgets = llm.DefaultBudgets(64000)
	}
	return llm.Model{Provider: "p", ID: "m1",
		ContextWindow: 200000, MaxOutput: 8000, Caps: caps}
}

// encodeThinking runs buildCompatBody for a request against the given model and
// reasoning choice, returning the decoded body map.
func encodeThinking(t *testing.T, m llm.Model, level llm.Level) map[string]any {
	t.Helper()

	body, err := buildCompatBody(llm.Request{
		Model:     m,
		System:    llm.BlockList{llm.TextBlock{Text: "sys"}},
		Messages:  []llm.Message{llm.Text(llm.RoleUser, "hi")},
		MaxTokens: 4000,
		Reasoning: llm.ReasoningConfig{Level: level},
	}, compatProfile{})
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(body, &out))
	return out
}

// reasoningFragment keeps only the thinking-related keys of a body for shape asserts.
func reasoningFragment(m map[string]any) string {
	out := make(map[string]any)
	for _, k := range []string{"reasoning", "thinking", "enable_thinking",
		"chat_template_kwargs", "chat_template_args", "reasoning_effort",
		"thinking_token_budget"} {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(b)
}

func TestApplyThinking(t *testing.T) {
	t.Parallel()

	// every format at a reasoning-on and reasoning-off level asserts the exact wire
	// shape emitted. effort controls whether top-level reasoning_effort is gated on,
	// mirroring each provider's detection default.
	cases := []struct {
		name        string
		format      llm.ThinkingFormat
		effort      bool
		wantOnJSON  string // level high
		wantOffJSON string // llm.LevelOff
	}{
		{"zai", llm.ThinkingZAI, false,
			`{"thinking":{"type":"enabled","clear_thinking":false}}`, `{"thinking":{"type":"disabled"}}`},
		{"qwen", llm.ThinkingQwen, true,
			`{"enable_thinking":true,"reasoning_effort":"high"}`, `{"enable_thinking":false}`},
		{"qwen_chat_template", llm.ThinkingQwenChatTemplate, false,
			`{"chat_template_kwargs":{"enable_thinking":true,"preserve_thinking":true}}`,
			`{"chat_template_kwargs":{"enable_thinking":false,"preserve_thinking":true}}`},
		{"deepseek", llm.ThinkingDeepSeek, true,
			`{"thinking":{"type":"enabled"},"reasoning_effort":"high"}`, `{"thinking":{"type":"disabled"}}`},
		{"openrouter", llm.ThinkingOpenRouter, false,
			`{"reasoning":{"effort":"high"}}`, `{"reasoning":{"effort":"none"}}`},
		{"together", llm.ThinkingTogether, false,
			`{"reasoning":{"enabled":true}}`, `{"reasoning":{"enabled":false}}`},
		{"string_thinking", llm.ThinkingStringThinking, false,
			`{"thinking":"high"}`, `{"thinking":"none"}`},
		// the default case covers none and openai via top-level reasoning_effort
		{"openai_default", llm.ThinkingOpenAI, true,
			`{"reasoning_effort":"high"}`, `{}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caps := llm.Capabilities{Reasoning: true, Thinking: tc.format,
				SupportsReasoningEffort: tc.effort}
			m := thinkingModel(caps)

			assert.JSONEq(t, tc.wantOnJSON, reasoningFragment(encodeThinking(t, m, llm.LevelHigh)))
			assert.JSONEq(t, tc.wantOffJSON, reasoningFragment(encodeThinking(t, m, llm.LevelOff)))
		})
	}

	t.Run("mandatory_off_renders_as_lowest_depth", func(t *testing.T) {
		// a model that cannot stop thinking resolves off to its lowest depth, so
		// every format emits its on shape and never a disable marker
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				caps := llm.Capabilities{Reasoning: true, Thinking: tc.format,
					SupportsReasoningEffort: tc.effort}
				want := reasoningFragment(encodeThinking(t, thinkingModel(caps), llm.LevelMinimal))

				caps.LevelMap = map[llm.Level]*string{llm.LevelOff: nil}
				got := reasoningFragment(encodeThinking(t, thinkingModel(caps), llm.LevelOff))
				assert.JSONEq(t, want, got)
				assert.NotContains(t, got, "disabled") // never a disable marker
			})
		}
	})

	// an unset level rides no directive on any format: no effort, no off marker,
	// no budget. The same body at LevelOff still writes the model's off spelling.
	t.Run("unset_sends_no_directive", func(t *testing.T) {
		for _, tc := range cases {
			caps := llm.Capabilities{Reasoning: true, Thinking: tc.format,
				SupportsReasoningEffort: tc.effort}
			assert.JSONEq(t, `{}`,
				reasoningFragment(encodeThinking(t, thinkingModel(caps), llm.LevelUnset)), tc.name)
		}
	})

	t.Run("regression_pins", func(t *testing.T) {
		t.Run("off_null_sends_the_enabled_shape", func(t *testing.T) {
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingDeepSeek}
			v := "on"
			caps.LevelMap = map[llm.Level]*string{llm.LevelHigh: &v, llm.LevelOff: nil}
			m := thinkingModel(caps)
			got := reasoningFragment(encodeThinking(t, m, llm.LevelOff))
			assert.JSONEq(t, `{"thinking":{"type":"enabled"}}`, got)
		})

		t.Run("empty_reasoning_content_when_level_on", func(t *testing.T) {
			// detection sets ReplayReasoning for deepseek, which drives the empty echo
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingDeepSeek, ReplayReasoning: true}
			m := thinkingModel(caps)
			body, err := buildCompatBody(llm.Request{
				Model:     m,
				System:    llm.BlockList{llm.TextBlock{Text: "sys"}},
				Messages:  []llm.Message{llm.Text(llm.RoleUser, "q"), llm.Text(llm.RoleAssistant, "reply")},
				Reasoning: llm.ReasoningConfig{Level: llm.LevelHigh, Retain: llm.RetainAll},
			}, compatProfile{})
			require.NoError(t, err)
			assert.Contains(t, string(body), `"reasoning_content":""`)
		})

		t.Run("no_empty_reasoning_when_level_off", func(t *testing.T) {
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingDeepSeek}
			m := thinkingModel(caps)
			body, err := buildCompatBody(llm.Request{
				Model:     m,
				System:    llm.BlockList{llm.TextBlock{Text: "sys"}},
				Messages:  []llm.Message{llm.Text(llm.RoleUser, "q"), llm.Text(llm.RoleAssistant, "reply")},
				Reasoning: llm.ReasoningConfig{Retain: llm.RetainAll}, // no ReplayReasoning: no echo at any level
			}, compatProfile{})
			require.NoError(t, err)
			assert.NotContains(t, string(body), `reasoning_content`)
		})

		t.Run("no_reasoning_capability_sends_nothing", func(t *testing.T) {
			caps := llm.Capabilities{Thinking: llm.ThinkingDeepSeek} // Reasoning false
			m := thinkingModel(caps)
			assert.JSONEq(t, `{}`, reasoningFragment(encodeThinking(t, m, llm.LevelHigh)))
		})

		t.Run("max_clamps_to_mapped_xhigh_not_bare_high", func(t *testing.T) {
			// a provider that genuinely accepts xhigh gets its mapped value when max
			// is requested, never falling through to an unmapped bare "high"
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingOpenAI,
				SupportsReasoningEffort: true}
			v := "deep"
			caps.LevelMap = map[llm.Level]*string{llm.LevelXHigh: &v}
			m := thinkingModel(caps)
			assert.JSONEq(t, `{"reasoning_effort":"deep"}`,
				reasoningFragment(encodeThinking(t, m, llm.LevelMax)))
		})
	})

	t.Run("budget_gates", func(t *testing.T) {
		t.Run("effort_omitted_without_capability", func(t *testing.T) {
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingZAI}
			m := thinkingModel(caps)
			assert.NotContains(t, encodeThinking(t, m, llm.LevelHigh), "reasoning_effort")
		})

		t.Run("baseten_sends_effort_while_on", func(t *testing.T) {
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingBaseten,
				SupportsReasoningEffort: true}
			m := thinkingModel(caps)
			assert.JSONEq(t, `{"reasoning_effort":"high"}`,
				reasoningFragment(encodeThinking(t, m, llm.LevelHigh)))
		})

		t.Run("baseten_off_sends_no_spurious_effort", func(t *testing.T) {
			// no map entry: off must not emit a bare reasoning_effort:"off"
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingBaseten,
				SupportsReasoningEffort: true}
			m := thinkingModel(caps)
			assert.JSONEq(t, `{}`, reasoningFragment(encodeThinking(t, m, llm.LevelOff)))
		})

		t.Run("explicit_empty_off_value_reaches_wire", func(t *testing.T) {
			// an explicit empty string is sent rather than omitting the key
			var v string
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingOpenAI,
				SupportsReasoningEffort: true}
			caps.LevelMap = map[llm.Level]*string{llm.LevelOff: &v}
			m := thinkingModel(caps)
			assert.JSONEq(t, `{"reasoning_effort":""}`,
				reasoningFragment(encodeThinking(t, m, llm.LevelOff)))
		})
	})
}

func TestChatTemplateValues(t *testing.T) {
	t.Parallel()

	caps := llm.Capabilities{Reasoning: true}
	v := "on"
	caps.LevelMap = map[llm.Level]*string{llm.LevelOff: &v, llm.LevelHigh: ptrOf("high")}

	vals := map[string]json.RawMessage{
		"temperature": json.RawMessage(`0.7`), // literal pass-through
		"thinking_on": json.RawMessage(`{"$var":"thinking.enabled","omitWhenOff":true}`),
		"effort":      json.RawMessage(`{"$var":"thinking.effort"}`),
	}

	t.Run("on_resolves_enabled_and_effort", func(t *testing.T) {
		got := chatTemplateValues(vals, caps, llm.LevelHigh)
		assert.Equal(t, map[string]any{
			"temperature": json.RawMessage(`0.7`),
			"thinking_on": true,
			"effort":      "high",
		}, got)
	})

	t.Run("off_drops_omit_when_off", func(t *testing.T) {
		got := chatTemplateValues(vals, caps, llm.LevelOff)
		assert.NotContains(t, got, "thinking_on")
		// off routes the effort object through the map's off entry
		assert.Equal(t, "on", got["effort"])
		assert.JSONEq(t, `0.7`, string(got["temperature"].(json.RawMessage)))
	})

	t.Run("nil_when_no_values", func(t *testing.T) {
		assert.Nil(t, chatTemplateValues(nil, caps, llm.LevelHigh))
	})

	t.Run("unknown_var_falls_through_to_effort_map", func(t *testing.T) {
		// any object that is not thinking.enabled routes through the effort map
		got := chatTemplateValues(map[string]json.RawMessage{
			"custom": json.RawMessage(`{"$var":"reasoning_depth"}`),
		}, caps, llm.LevelHigh)
		assert.Equal(t, map[string]any{"custom": "high"}, got)
	})

	t.Run("object_without_var_falls_through_to_effort_map", func(t *testing.T) {
		got := chatTemplateValues(map[string]json.RawMessage{
			"plain": json.RawMessage(`{"depth": 2}`),
		}, caps, llm.LevelHigh)
		assert.Equal(t, map[string]any{"plain": "high"}, got)
	})

	t.Run("off_without_map_entry_drops_object", func(t *testing.T) {
		// off has no explicit entry here (caps maps Off to a value), so it resolves
		caps := llm.Capabilities{Reasoning: true}
		got := chatTemplateValues(map[string]json.RawMessage{
			"plain": json.RawMessage(`{"depth": 2}`),
		}, caps, llm.LevelOff)
		assert.NotContains(t, got, "plain")
	})

	t.Run("unset_keeps_omit_when_off_and_drops_effort", func(t *testing.T) {
		// unset is not off, so a configured object stays; but it names no effort,
		// so an object resolving through the level map drops rather than sending
		// the word "default"
		got := chatTemplateValues(vals, caps, llm.LevelUnset)
		assert.Contains(t, got, "thinking_on")
		assert.NotContains(t, got, "effort")
	})
}

func TestChatTemplateKwargsUnderAnyFormat(t *testing.T) {
	t.Parallel()

	kwargs := func(v string) map[string]json.RawMessage {
		return map[string]json.RawMessage{"enable_thinking": json.RawMessage(`` + v + ``)}
	}

	t.Run("generic_model_without_reasoning_carries_the_map", func(t *testing.T) {
		caps := llm.Capabilities{ChatTemplateKwargs: kwargs("false")} // no reasoning, no format
		out := encodeThinking(t, thinkingModel(caps), llm.LevelOff)
		assert.Contains(t, out["chat_template_kwargs"], "enable_thinking")
	})

	t.Run("var_resolves_against_the_request_level", func(t *testing.T) {
		caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingZAI,
			ChatTemplateKwargs: map[string]json.RawMessage{
				"thinking_on": json.RawMessage(`{"$var":"thinking.enabled"}`),
			}}
		m := thinkingModel(caps)

		on := reasoningFragment(encodeThinking(t, m, llm.LevelHigh))
		assert.JSONEq(t,
			`{"chat_template_kwargs":{"thinking_on":true},"thinking":{"type":"enabled","clear_thinking":false}}`, on)
	})

	t.Run("omit_when_off_drops_at_off", func(t *testing.T) {
		caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingZAI,
			ChatTemplateKwargs: map[string]json.RawMessage{
				"thinking_on": json.RawMessage(`{"$var":"thinking.enabled","omitWhenOff":true}`),
			}}
		m := thinkingModel(caps)

		// the kwargs key drops at off; zai's own off marker still rides
		assert.JSONEq(t, `{"thinking":{"type":"disabled"}}`,
			reasoningFragment(encodeThinking(t, m, llm.LevelOff)))
	})

	t.Run("qwen_chat_template_keeps_core_keys_winning", func(t *testing.T) {
		// a configured enable_thinking must not override the resolved level toggle
		caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingQwenChatTemplate,
			ChatTemplateKwargs: kwargs("false")}
		on := reasoningFragment(encodeThinking(t, thinkingModel(caps), llm.LevelHigh))
		assert.JSONEq(t,
			`{"chat_template_kwargs":{"enable_thinking":true,"preserve_thinking":true}}`, on)
	})

	// under an unset level the format's own switch never runs, so both configured
	// maps merge early: the literal values ride, the core keys do not
	t.Run("unset_keeps_configured_additions", func(t *testing.T) {
		t.Run("qwen_chat_template_kwargs", func(t *testing.T) {
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingQwenChatTemplate,
				ChatTemplateKwargs: kwargs("false")}
			assert.JSONEq(t, `{"chat_template_kwargs":{"enable_thinking":false}}`,
				reasoningFragment(encodeThinking(t, thinkingModel(caps), llm.LevelUnset)))
		})

		t.Run("baseten_args", func(t *testing.T) {
			caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingBaseten,
				ChatTemplateArgs: map[string]json.RawMessage{"extra": json.RawMessage(`true`)}}
			assert.JSONEq(t, `{"chat_template_args":{"extra":true}}`,
				reasoningFragment(encodeThinking(t, thinkingModel(caps), llm.LevelUnset)))
		})
	})
}

func TestQwenChatTemplateConfiguredKwargs(t *testing.T) {
	t.Parallel()

	t.Run("merges_configured_kwargs", func(t *testing.T) {
		caps := llm.Capabilities{Reasoning: true, Thinking: llm.ThinkingQwenChatTemplate,
			ChatTemplateKwargs: map[string]json.RawMessage{
				"extra": json.RawMessage(`true`),
			}}
		m := thinkingModel(caps)

		on := reasoningFragment(encodeThinking(t, m, llm.LevelHigh))
		off := reasoningFragment(encodeThinking(t, m, llm.LevelOff))
		assert.JSONEq(t,
			`{"chat_template_kwargs":{"enable_thinking":true,"preserve_thinking":true,"extra":true}}`, on)
		assert.JSONEq(t,
			`{"chat_template_kwargs":{"enable_thinking":false,"preserve_thinking":true,"extra":true}}`, off)
	})
}

func TestThinkingTokenBudget(t *testing.T) {
	t.Parallel()

	base := func() llm.Request {
		m := compatModel(func(c *llm.Capabilities) {
			c.Reasoning = true
			c.Thinking = llm.ThinkingOpenAI
			c.SupportsReasoningEffort = true
			c.ThinkingBudgetField = llm.FieldThinkingTokenBudget
			c.Budgets = map[llm.Level]int{llm.LevelHigh: 30000, llm.LevelMedium: 8000}
		})
		// a larger cap than the shared helper's 512, the window reserve is what
		// the clamp answers to now that MaxTokens no longer feeds it
		m.MaxOutput = 40000
		return llm.Request{
			Model:     m,
			System:    llm.BlockList{llm.TextBlock{Text: "sys"}},
			Messages:  []llm.Message{llm.Text(llm.RoleUser, "hi")},
			MaxTokens: 20000,
			Reasoning: llm.ReasoningConfig{Level: llm.LevelHigh},
		}
	}

	t.Run("clamped_to_the_answer_ceiling", func(t *testing.T) {
		body, err := buildCompatBody(base(), compatProfile{})
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal(body, &m))
		// min(30000, window 8192 - reserve 1638 - floor 1024)
		assert.InDelta(t, 5530, m["thinking_token_budget"], 0.001)
	})

	t.Run("omitted_when_ceiling_too_small", func(t *testing.T) {
		req := base()
		req.Model.MaxOutput = minAnswerTokens // ceiling leaves no room at all
		assert.NotContains(t,
			decodeThinkingBudget(t, req), "thinking_token_budget")
	})

	t.Run("absent_without_the_capability", func(t *testing.T) {
		req := base()
		req.Model.Caps.ThinkingBudgetField = ""
		assert.NotContains(t,
			decodeThinkingBudget(t, req), "thinking_token_budget")
	})

	t.Run("absent_at_level_off", func(t *testing.T) {
		req := base()
		req.Reasoning.Level = llm.LevelOff
		assert.NotContains(t,
			decodeThinkingBudget(t, req), "thinking_token_budget")
	})

	t.Run("budget_stable_across_a_growing_session", func(t *testing.T) {
		// the live cap no longer feeds the clamp, so a drifting MaxTokens cannot
		// move the budget (and with it the whole body) between steps
		other := base()
		other.MaxTokens = 4000
		assert.Equal(t,
			decodeThinkingBudget(t, base())["thinking_token_budget"],
			decodeThinkingBudget(t, other)["thinking_token_budget"])
		assert.Equal(t,
			decodeThinkingBudget(t, base())["messages"],
			decodeThinkingBudget(t, other)["messages"])
	})
}

// decodeThinkingBudget runs buildCompatBody and returns the decoded body map.
func decodeThinkingBudget(t *testing.T, req llm.Request) map[string]any {
	t.Helper()

	body, err := buildCompatBody(req, compatProfile{})
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(body, &m))
	return m
}

func TestLevelValue(t *testing.T) {
	t.Parallel()

	var caps llm.Capabilities

	t.Run("absent_key_uses_level_name", func(t *testing.T) {
		e, ok := levelValue(caps, llm.LevelHigh)
		assert.True(t, ok)
		assert.Equal(t, "high", e)
	})

	t.Run("mapped_value_is_sent", func(t *testing.T) {
		c := caps
		v := "x-high"
		c.LevelMap = map[llm.Level]*string{llm.LevelXHigh: &v}
		e, ok := levelValue(c, llm.LevelXHigh)
		assert.True(t, ok)
		assert.Equal(t, "x-high", e)
	})

	t.Run("null_entry_reports_unsupported", func(t *testing.T) {
		c := caps
		c.LevelMap = map[llm.Level]*string{llm.LevelMax: nil}
		e, ok := levelValue(c, llm.LevelMax)
		assert.False(t, ok)
		assert.Empty(t, e)
	})

	t.Run("never_substitutes_high", func(t *testing.T) {
		// an unmapped xhigh/max must not silently become "high"
		c := caps
		e, _ := levelValue(c, llm.LevelXHigh)
		assert.Equal(t, "xhigh", e)
	})
}

func TestOffValueAndSuppressed(t *testing.T) {
	t.Parallel()

	var caps llm.Capabilities

	t.Run("absent_off_uses_default", func(t *testing.T) {
		e, ok := offValue(caps, "none")
		assert.True(t, ok)
		assert.Equal(t, "none", e)
	})

	t.Run("empty_default_reports_false", func(t *testing.T) {
		_, ok := offValue(caps, "")
		assert.False(t, ok)
	})

	t.Run("null_off_reports_unsupported", func(t *testing.T) {
		c := caps
		c.LevelMap = map[llm.Level]*string{llm.LevelOff: nil}
		e, ok := offValue(c, "none")
		assert.False(t, ok)
		assert.Empty(t, e)
	})

	t.Run("mapped_off_value_sent", func(t *testing.T) {
		c := caps
		v := "disabled"
		c.LevelMap = map[llm.Level]*string{llm.LevelOff: &v}
		e, ok := offValue(c, "none")
		assert.True(t, ok)
		assert.Equal(t, "disabled", e)
	})
}

func TestReasoningOn(t *testing.T) {
	t.Parallel()

	t.Run("on_above_off", func(t *testing.T) {
		caps := llm.Capabilities{Reasoning: true}
		assert.True(t, reasoningOn(thinkingModel(caps), llm.LevelMedium))
		assert.False(t, reasoningOn(thinkingModel(caps), llm.LevelOff))
	})

	t.Run("off_without_capability", func(t *testing.T) {
		assert.False(t, reasoningOn(llm.Model{}, llm.LevelHigh))
	})

	t.Run("clamps_before_deciding", func(t *testing.T) {
		// max is opt-in, so it clamps down to high on a bare model
		caps := llm.Capabilities{Reasoning: true}
		assert.True(t, reasoningOn(thinkingModel(caps), llm.LevelMax))
	})

	t.Run("off_counts_on_when_suppressed", func(t *testing.T) {
		caps := llm.Capabilities{Reasoning: true}
		caps.LevelMap = map[llm.Level]*string{llm.LevelOff: nil}
		assert.True(t, reasoningOn(thinkingModel(caps), llm.LevelOff)) // the wire carries the lowest depth
	})
}
