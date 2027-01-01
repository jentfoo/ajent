package llm

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sameOrigin stamps every message as produced by m so Prepare treats them as
// same-model rather than degrading or flattening their blocks.
func sameOrigin(m Model, msgs []Message) []Message {
	o := &Origin{Provider: m.Provider, Dialect: m.Caps.Dialect, Model: m.ID}
	out := slices.Clone(msgs)
	for i := range out {
		out[i].Origin = o
	}
	return out
}

// foreignOrigin stamps every message as produced by another model (same dialect,
// different id), which is the /model cross-model switch.
func foreignOrigin(m Model, msgs []Message) []Message {
	o := &Origin{Provider: m.Provider, Dialect: m.Caps.Dialect, Model: "other-model"}
	out := slices.Clone(msgs)
	for i := range out {
		out[i].Origin = o
	}
	return out
}

// retentionFixture is one completed turn followed by an in progress tool calling
// turn, which is what makes the wholeTurn boundary observable.
func retentionFixture() []Message {
	return []Message{
		Text(RoleUser, "first question"),
		{Role: RoleAssistant, Content: BlockList{
			ThinkingBlock{Text: "old", Signature: "sig-old", ItemID: "rs-old", Encrypted: "enc-old", ReasoningDetails: []byte(`["old"]`)},
			TextBlock{Text: "first answer"},
		}},
		Text(RoleUser, "second question"), // turn boundary
		{Role: RoleAssistant, Content: BlockList{
			ThinkingBlock{Text: "planning", Signature: "sig-a", ItemID: "rs-a", Encrypted: "enc-a", ReasoningDetails: []byte(`["a"]`)},
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
		}},
		{Role: RoleUser, Content: BlockList{ // tool result, not a turn boundary
			ToolResultBlock{CallID: "c1", ToolName: "read", Content: BlockList{TextBlock{Text: "file"}}},
		}},
		{Role: RoleAssistant, Content: BlockList{
			ThinkingBlock{Text: "concluding", Signature: "sig-b", ItemID: "rs-b", Encrypted: "enc-b", ReasoningDetails: []byte(`["b"]`)},
			TextBlock{Text: "second answer"},
		}},
	}
}

// thinkingTexts returns the thinking text kept on each assistant message.
func thinkingTexts(msgs []Message) []string {
	var out []string
	for _, m := range msgs {
		for _, b := range m.Content {
			if t, ok := b.(ThinkingBlock); ok {
				out = append(out, t.Text)
			}
		}
	}
	return out
}

// preparedRetention runs Prepare on the fixture under policy and caps with all
// messages treated as same-model, returning the thinking kept.
func preparedRetention(policy RetainPolicy, caps Capabilities) []string {
	m := Model{Provider: "p", ID: "m", Caps: caps}
	req := Request{
		Model:     m,
		Messages:  sameOrigin(m, retentionFixture()),
		Reasoning: ReasoningConfig{Retain: policy},
	}
	return thinkingTexts(Prepare(req).Messages)
}

func TestPrepareRetention(t *testing.T) {
	t.Parallel()

	anthropic := Capabilities{Dialect: DialectAnthropic, Reasoning: true,
		Thinking: ThinkingAnthropic, ReasoningReplay: true}
	openai := Capabilities{Dialect: DialectOpenAIResponses, Reasoning: true,
		Thinking: ThinkingOpenAI, ReasoningReplay: true}
	openrouter := Capabilities{Reasoning: true, Thinking: ThinkingOpenRouter}
	inline := Capabilities{Reasoning: true, ThinkOpen: ThinkOpenTag, ThinkClose: ThinkCloseTag}
	none := Capabilities{}

	tests := []struct {
		name     string
		policy   RetainPolicy
		caps     Capabilities
		expected []string
	}{
		// the zero policy follows the flavor default, which for anthropic is unset
		// and so lands on the module default, whole turn
		{"anthropic_unset_whole_turn", RetainUnset, anthropic, []string{"planning", "concluding"}},
		{"anthropic_unset_flavor_default", RetainUnset,
			Capabilities{Dialect: DialectAnthropic, Reasoning: true, RetainDefault: RetainAll},
			[]string{"old", "planning", "concluding"}},
		{"anthropic_none_upgraded", RetainNone, anthropic, []string{"planning", "concluding"}},
		{"anthropic_last_upgraded", RetainLastTurn, anthropic, []string{"planning", "concluding"}},
		{"anthropic_whole_turn", RetainWholeTurn, anthropic, []string{"planning", "concluding"}},
		{"anthropic_all", RetainAll, anthropic, []string{"old", "planning", "concluding"}},

		{"openai_none_upgraded", RetainNone, openai, []string{"planning", "concluding"}},
		{"openai_all", RetainAll, openai, []string{"old", "planning", "concluding"}},

		// openrouter does not require replay, so the policy is honoured as written
		{"openrouter_none", RetainNone, openrouter, nil},
		{"openrouter_last_turn", RetainLastTurn, openrouter, []string{"concluding"}},
		{"openrouter_whole_turn", RetainWholeTurn, openrouter, []string{"planning", "concluding"}},
		{"openrouter_all", RetainAll, openrouter, []string{"old", "planning", "concluding"}},

		// inline tag reasoning is re-parsed from content, never sent back, so it
		// is dropped whatever the policy asks for
		{"inline_none", RetainNone, inline, nil},
		{"inline_whole_turn", RetainWholeTurn, inline, nil},
		{"inline_all", RetainAll, inline, nil},

		// a provider that cannot read thinking blocks is downgraded to none
		{"no_reasoning_all_downgraded", RetainAll, none, nil},
		{"no_reasoning_whole_turn", RetainWholeTurn, none, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, preparedRetention(tc.policy, tc.caps))
		})
	}

	t.Run("input_is_not_mutated", func(t *testing.T) {
		m := Model{Provider: "p", ID: "m", Caps: openrouter}
		in := sameOrigin(m, retentionFixture())
		want := slices.Clone(in)
		for i := range want {
			want[i].Content = slices.Clone(want[i].Content)
		}
		Prepare(Request{Model: m, Messages: in, Reasoning: ReasoningConfig{Retain: RetainNone}})
		assert.Equal(t, retentionFixture(), restoreOriginNil(in))
	})
}

// restoreOriginNil clears the stamp so equality against the fixture holds.
func restoreOriginNil(msgs []Message) []Message {
	out := slices.Clone(msgs)
	for i := range out {
		out[i].Origin = nil
	}
	return out
}

func TestPrepareCrossModelDegradation(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "openai", ID: "gpt-5", Caps: Capabilities{
		Dialect: DialectOpenAIResponses, Reasoning: true,
	}}

	t.Run("foreign_thinking_flattens_to_text", func(t *testing.T) {
		in := []Message{
			Text(RoleUser, "q"),
			{Role: RoleAssistant, Content: BlockList{
				ThinkingBlock{Text: "reasoned", Signature: "sig"},
				TextBlock{Text: "answer"},
			}},
		}
		out := Prepare(Request{Model: m, Messages: foreignOrigin(m, in),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		require.Len(t, out, 2)
		assert.Equal(t, BlockList{
			TextBlock{Text: "reasoned"},
			TextBlock{Text: "answer"},
		}, out[1].Content)
	})

	t.Run("foreign_redacted_thinking_dropped", func(t *testing.T) {
		in := []Message{
			Text(RoleUser, "q"),
			{Role: RoleAssistant, Content: BlockList{
				ThinkingBlock{Redacted: "cmVk"},
				TextBlock{Text: "answer"},
			}},
		}
		out := Prepare(Request{Model: m, Messages: foreignOrigin(m, in),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, BlockList{TextBlock{Text: "answer"}}, out[1].Content)
	})

	t.Run("foreign_text_signature_dropped", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				TextBlock{Text: "a", Signature: encodeTextSignature("msg_9", "")},
			}},
		}
		out := Prepare(Request{Model: m, Messages: foreignOrigin(m, in),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, BlockList{TextBlock{Text: "a"}}, out[0].Content)
	})

	t.Run("same_model_replay_preserved", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ThinkingBlock{ItemID: "rs_1", Encrypted: "enc"},
				TextBlock{Text: "a", Signature: encodeTextSignature("msg_9", "")},
			}},
		}
		out := Prepare(Request{Model: m, Messages: sameOrigin(m, in),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, BlockList{
			ThinkingBlock{ItemID: "rs_1", Encrypted: "enc"},
			TextBlock{Text: "a", Signature: encodeTextSignature("msg_9", "")},
		}, out[0].Content)
	})

	t.Run("same_model_id_only_thinking_dropped", func(t *testing.T) {
		// store is pinned false, so an id with no encrypted payload cannot
		// resolve server-side and must never reach the wire whatever the policy
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ThinkingBlock{ItemID: "rs_1", Text: "reasoned"},
				TextBlock{Text: "a"},
			}},
		}
		out := Prepare(Request{Model: m, Messages: sameOrigin(m, in),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, BlockList{TextBlock{Text: "a"}}, out[0].Content)
	})

	t.Run("nil_origin_treated_as_foreign", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ThinkingBlock{Text: "t"}}},
		}
		out := Prepare(Request{Model: m, Messages: in,
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, BlockList{TextBlock{Text: "t"}}, out[0].Content)
	})

	t.Run("requires_thinking_as_text_same_model", func(t *testing.T) {
		mc := m
		mc.Caps.RequiresThinkingAsText = true
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ThinkingBlock{ItemID: "rs_1", Text: "reasoned"},
			}},
		}
		out := Prepare(Request{Model: mc, Messages: sameOrigin(mc, in),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, BlockList{TextBlock{Text: "reasoned"}}, out[0].Content)
	})

	t.Run("requires_thinking_as_text_wraps_in_declared_tags", func(t *testing.T) {
		// a model reasoning in inline tags reads its own earlier reasoning back
		// in the spelling it emitted, or the tag parser takes it as answer text
		mc := Model{Provider: "local", ID: "m1", Caps: Capabilities{
			Dialect: DialectOpenAICompletions, Reasoning: true,
			RequiresThinkingAsText: true,
			ThinkOpen:              ThinkOpenTag, ThinkClose: ThinkCloseTag,
		}}
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ThinkingBlock{ItemID: "rs_1", Text: "reasoned"},
			}},
		}
		out := Prepare(Request{Model: mc, Messages: sameOrigin(mc, in),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, BlockList{TextBlock{
			Text: ThinkOpenTag + "reasoned" + ThinkCloseTag,
		}}, out[0].Content)
	})

	t.Run("requires_thinking_as_text_is_idempotent", func(t *testing.T) {
		// the wrapped tags re-split back into a thinking block on the next pass,
		// so a harness that re-prepares a prepared request sends the same bytes
		mc := Model{Provider: "local", ID: "m1", Caps: Capabilities{
			Dialect: DialectOpenAICompletions, Reasoning: true,
			RequiresThinkingAsText: true,
			ThinkOpen:              ThinkOpenTag, ThinkClose: ThinkCloseTag,
		}}
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ThinkingBlock{ItemID: "rs_1", Text: "reasoned"},
			}},
		}
		req := Request{Model: mc, Messages: sameOrigin(mc, in),
			Reasoning: ReasoningConfig{Retain: RetainAll}}

		first := Prepare(req)
		second := Prepare(first)
		assert.Equal(t, first.Messages, second.Messages)
	})

	t.Run("requires_thinking_as_text_wraps_unstamped_messages", func(t *testing.T) {
		// a harness building history from its own transcript has no Origin stamp;
		// the reasoning still has to ride inside the tags or the model reads it as
		// answer text
		mc := Model{Provider: "local", ID: "m1", Caps: Capabilities{
			Dialect: DialectOpenAICompletions, Reasoning: true,
			RequiresThinkingAsText: true,
			ThinkOpen:              ThinkOpenTag, ThinkClose: ThinkCloseTag,
		}}
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ThinkingBlock{Text: "reasoned"},
			}},
		}
		out := Prepare(Request{Model: mc, Messages: in,
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, BlockList{TextBlock{
			Text: ThinkOpenTag + "reasoned" + ThinkCloseTag,
		}}, out[0].Content)
	})

	t.Run("requires_thinking_as_text_wraps_foreign_messages", func(t *testing.T) {
		// a model switch degrades the block to visible text, and visible for a
		// tag parser means inside its tags
		mc := Model{Provider: "local", ID: "m1", Caps: Capabilities{
			Dialect: DialectOpenAICompletions, Reasoning: true,
			RequiresThinkingAsText: true,
			ThinkOpen:              ThinkOpenTag, ThinkClose: ThinkCloseTag,
		}}
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ThinkingBlock{Text: "reasoned"},
			}},
		}
		out := Prepare(Request{Model: mc, Messages: foreignOrigin(mc, in),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, BlockList{TextBlock{
			Text: ThinkOpenTag + "reasoned" + ThinkCloseTag,
		}}, out[0].Content)
	})
}

func TestNormalizeCallID(t *testing.T) {
	t.Parallel()

	caps := func(d Dialect) Capabilities { return Capabilities{Dialect: d} }

	t.Run("anthropic_sanitizes_and_caps", func(t *testing.T) {
		// every non [a-zA-Z0-9_-] rune maps to an underscore, and a long id is capped
		assert.Equal(t, "a_b_1_", normalizeCallID("a+b/1=", caps(DialectAnthropic), "p", callForeignEndpoint))
		long := strings.Repeat("x", 100)
		out := normalizeCallID(long, caps(DialectAnthropic), "p", callForeignEndpoint)
		assert.Len(t, out, 64)
	})

	t.Run("invalid_utf8_one_for_one", func(t *testing.T) {
		// invalid UTF-8 decodes one underscore per bad byte: a rune-size assumption
		// here once skipped bytes and read past the end of the id
		assert.Equal(t, "_abc", normalizeCallID("\xffabc", caps(DialectAnthropic), "p", callForeignEndpoint))
		assert.Equal(t, "a_bc", normalizeCallID("a\xffbc", caps(DialectAnthropic), "p", callForeignEndpoint))
		assert.Equal(t, "_", normalizeCallID("\xc3", caps(DialectAnthropic), "p", callForeignEndpoint))
	})

	t.Run("chat_completions_pipe_joins_sanitized", func(t *testing.T) {
		assert.Equal(t, "call_a_fc_1", normalizeCallID("call.a|fc/1", caps(DialectOpenAICompletions), "p", callForeignEndpoint))
	})

	t.Run("chat_completions_overlong_pipe_hashes_suffix", func(t *testing.T) {
		long := strings.Repeat("a", 40)
		out := normalizeCallID(long+"|"+strings.Repeat("b", 30), caps(DialectOpenAICompletions), "p", callForeignEndpoint)
		assert.Len(t, out, 31+1+8)
	})

	t.Run("chat_completions_openai_bare_capped_at_40", func(t *testing.T) {
		long := strings.Repeat("y", 80)
		out := normalizeCallID(long, caps(DialectOpenAICompletions), "openai", callForeignEndpoint)
		assert.Len(t, out, maxCompatCallID)
	})

	t.Run("chat_completions_other_provider_bare_kept", func(t *testing.T) {
		long := strings.Repeat("y", 80)
		out := normalizeCallID(long, caps(DialectOpenAICompletions), "lmstudio", callForeignEndpoint)
		assert.Equal(t, long, out)
	})

	t.Run("responses_pipe_hashes_item_when_endpoint_foreign", func(t *testing.T) {
		id := "call.1|fc/9"
		out := normalizeCallID(id, caps(DialectOpenAIResponses), "p", callForeignEndpoint)
		assert.Equal(t, "call_1|fc_"+shortHash("fc/9"), out)
	})

	t.Run("responses_pipe_sanitizes_item_when_local", func(t *testing.T) {
		out := normalizeCallID("call.1|fc_9", caps(DialectOpenAIResponses), "p", callSameEndpoint)
		assert.Equal(t, "call_1|fc_9", out)
	})

	t.Run("responses_non_fc_item_dropped_when_local", func(t *testing.T) {
		out := normalizeCallID("call.1|rs_9", caps(DialectOpenAIResponses), "p", callSameEndpoint)
		assert.Equal(t, "call_1", out)
	})

	t.Run("responses_model_switch_drops_item_id", func(t *testing.T) {
		// same provider and dialect but a different model: the fc item is dropped so
		// openai pairing validation cannot reject it, instead of hashing like foreign
		out := normalizeCallID("call.1|fc_9", caps(DialectOpenAIResponses), "p", callForeignModel)
		assert.Equal(t, "call_1", out)
	})

	t.Run("mistral_nine_alphanumerics", func(t *testing.T) {
		// Mistral validates every tool call id against nine alphanumerics, so a
		// long foreign id hashes while a fitting one passes as its own letters
		out := normalizeCallID("call_abc|fc_1", caps(DialectMistralConversations), "p", callForeignEndpoint)
		assert.Equal(t, MistralCallID("call_abc|fc_1"), out)
		assert.Len(t, out, mistralCallIDLen)
		assert.Equal(t, "4wp65FJdM", normalizeCallID("4wp65FJdM", caps(DialectMistralConversations), "p", callForeignEndpoint))
	})
}

func TestMistralCallID(t *testing.T) {
	t.Parallel()

	t.Run("fitting_alphanumerics_pass_through", func(t *testing.T) {
		assert.Equal(t, "4wp65FJdM", MistralCallID("4wp65FJdM"))
		assert.Equal(t, "callabcde", MistralCallID("call-abcde")) // separators never count
	})

	t.Run("others_hash_to_nine", func(t *testing.T) {
		for _, id := range []string{"call_1", "", "toolu_01ABCDEF", "synth_1bhhnr0k2mk", "\xff"} {
			out := MistralCallID(id)
			assert.Regexp(t, `^[a-zA-Z0-9]{9}$`, out, "%q", id)
			assert.Equal(t, out, MistralCallID(id), "%q must be stable", id)
		}
		assert.NotEqual(t, MistralCallID("call_1"), MistralCallID("call_2"))
	})
}

func TestPrepareToolCallIDRewrite(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "openai", ID: "gpt-5", Caps: Capabilities{
		Dialect: DialectAnthropic, // target anthropic so ids are sanitized/capped
	}}
	in := []Message{
		{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "call.1|fc/9", Name: "read", Input: json.RawMessage(`{}`)},
		}},
		{Role: RoleUser, Content: BlockList{
			ToolResultBlock{CallID: "call.1|fc/9", Content: BlockList{TextBlock{Text: "out"}}},
		}},
	}
	out := Prepare(Request{Model: m, Messages: foreignOrigin(m, in),
		Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
	nid := normalizeCallID("call.1|fc/9", m.Caps, "", callForeignEndpoint)
	assert.Equal(t, nid, out[0].Content[0].(ToolCallBlock).ID)
	assert.Equal(t, nid, out[1].Content[0].(ToolResultBlock).CallID)
}

func TestPrepareSameOriginResultFollowsRename(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "openai", ID: "gpt-5", Caps: Capabilities{
		Dialect: DialectAnthropic, Reasoning: true,
	}}
	assistant := foreignOrigin(m, []Message{{Role: RoleAssistant, Content: BlockList{
		ThinkingBlock{Text: "t"},
		ToolCallBlock{ID: "call.1|fc/9", Name: "read", Input: json.RawMessage(`{}`)},
	}}})[0]
	result := sameOrigin(m, []Message{{Role: RoleUser, Content: BlockList{
		ToolResultBlock{CallID: "call.1|fc/9", Content: BlockList{TextBlock{Text: "out"}}},
	}}})[0] // the result is stamped as produced by the target

	out := Prepare(Request{Model: m, Messages: []Message{assistant, result},
		Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
	nid := normalizeCallID("call.1|fc/9", m.Caps, "openai", callForeignEndpoint)
	assert.Equal(t, nid, out[0].Content[1].(ToolCallBlock).ID)
	assert.Equal(t, nid, out[1].Content[0].(ToolResultBlock).CallID)
}

func TestPrepareDoesNotMutateInputBlocks(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{}}
	in := []Message{
		{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
		{Role: RoleUser, Content: BlockList{
			ToolResultBlock{CallID: "c1"}, // empty content triggers the placeholder ladder
		}},
	}
	wantContent := slices.Clone(in[1].Content)

	Prepare(Request{Model: m, Messages: in})
	assert.Equal(t, wantContent, in[1].Content) // caller's block slice untouched
}

func TestDowngradeImages(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{}}
	img := func() ImageBlock { return ImageBlock{MediaType: "image/png", Data: []byte{1}} }

	t.Run("user_image_becomes_placeholder", func(t *testing.T) {
		in := []Message{{Role: RoleUser, Content: BlockList{
			TextBlock{Text: "look"},
			img(),
		}}}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		assert.Equal(t, BlockList{
			TextBlock{Text: "look"},
			TextBlock{Text: imageOmitted},
		}, out[0].Content)
	})

	t.Run("run_of_images_collapses", func(t *testing.T) {
		in := []Message{{Role: RoleUser, Content: BlockList{img(), img(), TextBlock{Text: "x"}, img()}}}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		assert.Equal(t, BlockList{
			TextBlock{Text: imageOmitted},
			TextBlock{Text: "x"},
			TextBlock{Text: imageOmitted},
		}, out[0].Content)
	})

	t.Run("existing_placeholder_suppresses_next", func(t *testing.T) {
		in := []Message{{Role: RoleUser, Content: BlockList{
			TextBlock{Text: imageOmitted}, img(),
		}}}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		assert.Equal(t, BlockList{TextBlock{Text: imageOmitted}}, out[0].Content)
	})

	t.Run("tool_result_image_downgraded", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "c1", Content: BlockList{img()}},
			}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		assert.Equal(t, toolImageOmitted, out[1].Content[0].(ToolResultBlock).Content[0].(TextBlock).Text)
	})

	t.Run("assistant_image_becomes_placeholder", func(t *testing.T) {
		// every builder rejects a surviving image, so a resumed assistant image
		// downgrades like any other instead of failing the request
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "here"},
			img(),
		}}}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		assert.Equal(t, BlockList{
			TextBlock{Text: "here"},
			TextBlock{Text: imageOmitted},
		}, out[0].Content)
	})

	t.Run("clean_messages_survive_across_list", func(t *testing.T) {
		// an image anywhere rebuilds the message list, so messages before and after
		// it must survive that rebuild with their content intact
		in := []Message{
			{Role: RoleUser, Content: BlockList{TextBlock{Text: "head"}}},
			{Role: RoleUser, Content: BlockList{img()}},
			{Role: RoleAssistant, Content: BlockList{TextBlock{Text: "tail"}}},
		}
		out := downgradeImages(in, m.Caps, nil)
		assert.Len(t, out, len(in))
		assert.Equal(t, in[0].Content, out[0].Content)
		assert.Equal(t, BlockList{TextBlock{Text: imageOmitted}}, out[1].Content)
		assert.Equal(t, in[2].Content, out[2].Content)
	})

	t.Run("image_capable_model_untouched", func(t *testing.T) {
		mc := m
		mc.Caps.Images = true
		in := []Message{{Role: RoleUser, Content: BlockList{img()}}}
		out := Prepare(Request{Model: mc, Messages: in}).Messages
		assert.Equal(t, img(), out[0].Content[0])
	})
}

func TestRepairToolInputs(t *testing.T) {
	t.Parallel()

	t.Run("malformed_becomes_empty_object", func(t *testing.T) {
		in := Message{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "calling"},
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"pa`)},
		}}
		out := RepairToolInputs(in)
		assert.Equal(t, TextBlock{Text: "calling"}, out.Content[0])
		assert.JSONEq(t, "{}", string(out.Content[1].(ToolCallBlock).Input))
	})

	t.Run("nil_and_empty_repair", func(t *testing.T) {
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read"}, // nil input
			ToolCallBlock{ID: "c2", Name: "read", Input: json.RawMessage("")},
		}}
		out := RepairToolInputs(in)
		assert.JSONEq(t, "{}", string(out.Content[0].(ToolCallBlock).Input))
		assert.JSONEq(t, "{}", string(out.Content[1].(ToolCallBlock).Input))
	})

	t.Run("valid_input_untouched", func(t *testing.T) {
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":true}`)},
		}}
		assert.Equal(t, in, RepairToolInputs(in))
	})

	t.Run("clean_content_shares_backing", func(t *testing.T) {
		// the no-change path must not clone, so state keeps one backing array
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
		}}
		out := RepairToolInputs(in)
		assert.Same(t, &in.Content[0], &out.Content[0])
	})
}

func TestRepairToolCallIDs(t *testing.T) {
	t.Parallel()

	t.Run("clean_ids_untouched", func(t *testing.T) {
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
			ToolCallBlock{ID: "c2", Name: "read", Input: json.RawMessage(`{}`)},
		}}
		out, changed := RepairToolCallIDs(in, nil)
		assert.False(t, changed)
		assert.Same(t, &in.Content[0], &out.Content[0]) // clean path shares backing
	})

	t.Run("clean_ids_untouched_over_history", func(t *testing.T) {
		history := []Message{{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c9", Name: "read", Input: json.RawMessage(`{}`)},
		}}}
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
		}}
		out, changed := RepairToolCallIDs(in, history)
		assert.False(t, changed)
		assert.Same(t, &in.Content[0], &out.Content[0])
	})

	t.Run("no_calls_untouched", func(t *testing.T) {
		in := Message{Role: RoleAssistant, Content: BlockList{TextBlock{Text: "hi"}}}
		out, changed := RepairToolCallIDs(in, nil)
		assert.False(t, changed)
		assert.Equal(t, in, out)
	})

	t.Run("empty_id_synthesized", func(t *testing.T) {
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "", Name: "bash", Input: json.RawMessage(`{"a":1}`)},
		}}
		out, changed := RepairToolCallIDs(in, nil)
		assert.True(t, changed)
		tc := out.Content[0].(ToolCallBlock)
		assert.NotEmpty(t, tc.ID)
		assert.Contains(t, tc.ID, synthCallIDPrefix)
		assert.Equal(t, "bash", tc.Name) // only the id changed
	})

	t.Run("duplicate_keeps_first", func(t *testing.T) {
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "a", Input: json.RawMessage(`{}`)},
			ToolCallBlock{ID: "c1", Name: "b", Input: json.RawMessage(`{}`)},
		}}
		out, changed := RepairToolCallIDs(in, nil)
		assert.True(t, changed)
		first := out.Content[0].(ToolCallBlock)
		second := out.Content[1].(ToolCallBlock)
		assert.Equal(t, "c1", first.ID)
		assert.Equal(t, "c1_2", second.ID) // recognizable derivation, not a hash
		assert.Equal(t, "b", second.Name)
	})

	t.Run("multiple_empty_ids_distinct", func(t *testing.T) {
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "", Name: "bash", Input: json.RawMessage(`{}`)},
			ToolCallBlock{ID: "", Name: "bash", Input: json.RawMessage(`{}`)},
		}}
		out, changed := RepairToolCallIDs(in, nil)
		assert.True(t, changed)
		first := out.Content[0].(ToolCallBlock)
		second := out.Content[1].(ToolCallBlock)
		assert.NotEqual(t, first.ID, second.ID)
	})

	t.Run("synth_never_collides_with_sibling", func(t *testing.T) {
		// pre-compute what the empty call would synthesize to, then plant it as a
		// sibling id so the collision suffix path must engage
		taken := map[string]struct{}{}
		want := synthCallID(ToolCallBlock{Name: "bash", Input: json.RawMessage(`{}`)}, 1, taken)
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: want, Name: "read", Input: json.RawMessage(`{}`)},
			ToolCallBlock{ID: "", Name: "bash", Input: json.RawMessage(`{}`)},
		}}
		out, changed := RepairToolCallIDs(in, nil)
		assert.True(t, changed)
		second := out.Content[1].(ToolCallBlock)
		assert.NotEqual(t, want, second.ID)
		assert.NotEmpty(t, second.ID)
	})

	t.Run("history_collision_renamed", func(t *testing.T) {
		// an id an earlier turn already spent is a distinct exchange, not a
		// duplicate: both must ship, so the newcomer is renamed recognizably
		history := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1"}}},
		}
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "bash", Input: json.RawMessage(`{}`)},
		}}
		out, changed := RepairToolCallIDs(in, history)
		assert.True(t, changed)
		assert.Equal(t, "c1_2", out.Content[0].(ToolCallBlock).ID)
	})

	t.Run("history_suffix_probe_skips_taken", func(t *testing.T) {
		history := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1"}}},
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1_2"}}},
		}
		in := Message{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1"}}}
		out, changed := RepairToolCallIDs(in, history)
		assert.True(t, changed)
		assert.Equal(t, "c1_3", out.Content[0].(ToolCallBlock).ID)
	})

	t.Run("identical_empty_ids_across_turns_unique", func(t *testing.T) {
		// the exact regression the history set exists for: two turns, same
		// name/args/index, both empty ids must not hash to one shared id
		mk := func() Message {
			return Message{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "", Name: "bash", Input: json.RawMessage(`{"a":1}`)},
			}}
		}
		first, _ := RepairToolCallIDs(mk(), nil)
		second, _ := RepairToolCallIDs(mk(), []Message{first})
		id1 := first.Content[0].(ToolCallBlock).ID
		id2 := second.Content[0].(ToolCallBlock).ID
		assert.NotEqual(t, id1, id2)
		assert.Contains(t, id2, synthCallIDPrefix)
	})

	t.Run("synth_derivable_from_persisted_input", func(t *testing.T) {
		// the hash must run over {} (what the transcript stores after the input
		// repair), so an id stays derivable from what was persisted
		raw := ToolCallBlock{ID: "", Name: "bash", Input: json.RawMessage(`{"pa`)}
		fixed := ToolCallBlock{ID: "", Name: "bash", Input: json.RawMessage(`{}`)}
		taken := map[string]struct{}{}
		assert.Equal(t, synthCallID(raw, 0, taken), synthCallID(fixed, 0, taken))
	})

	t.Run("deterministic", func(t *testing.T) {
		mk := func() Message {
			return Message{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "a", Input: json.RawMessage(`{}`)},
				ToolCallBlock{ID: "c1", Name: "a", Input: json.RawMessage(`{}`)},
			}}
		}
		first, _ := RepairToolCallIDs(mk(), nil)
		second, _ := RepairToolCallIDs(mk(), nil)
		assert.Equal(t, first, second)
	})

	t.Run("repair_idempotent_over_history", func(t *testing.T) {
		history := []Message{{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read"},
		}}}
		in := Message{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "a", Input: json.RawMessage(`{}`)},
			ToolCallBlock{ID: "", Name: "b", Input: json.RawMessage(`{}`)},
		}}
		once, changed := RepairToolCallIDs(in, history)
		assert.True(t, changed)
		twice, changedAgain := RepairToolCallIDs(once, history)
		assert.False(t, changedAgain)
		assert.Equal(t, once, twice)
	})
}

func TestPrepareRepairsToolInputs(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{}}

	t.Run("malformed_repaired_in_list", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"pa`)},
			}},
			Text(RoleUser, "next"),
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		assert.JSONEq(t, "{}", string(out[0].Content[0].(ToolCallBlock).Input))
	})

	t.Run("caller_list_not_mutated", func(t *testing.T) {
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"pa`)},
		}}}
		Prepare(Request{Model: m, Messages: in})
		assert.Equal(t, `{"pa`, string(in[0].Content[0].(ToolCallBlock).Input))
	})

	t.Run("repair_idempotent", func(t *testing.T) {
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"pa`)},
		}}}
		once := Prepare(Request{Model: m, Messages: in})
		twice := Prepare(Prepare(Request{Model: m, Messages: in}))
		assert.Equal(t, once.Messages, twice.Messages)
	})
}

func TestNormalizeContent(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{Reasoning: true}}
	target := Origin{Provider: m.Provider, Dialect: m.Caps.Dialect, Model: m.ID}

	t.Run("same_origin_passthrough", func(t *testing.T) {
		msgs := []Message{
			Text(RoleUser, "q"),
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "c1", ToolName: "read", Content: BlockList{TextBlock{Text: "r"}}}}},
		}
		for i := range msgs {
			msgs[i].Origin = &target
		}
		out := normalizeContent(msgs, RetainAll, m.Caps, target, nil)
		assert.Equal(t, msgs, out)
		assert.Same(t, &msgs[0], &out[0]) // untouched messages share the caller's slice
	})

	t.Run("foreign_thinking_degrades_once", func(t *testing.T) {
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			ThinkingBlock{Text: "t"}, TextBlock{Text: "a"},
		}}}
		out := normalizeContent(in, RetainAll, m.Caps, target, nil)
		require.Len(t, out, 1)
		assert.Equal(t, BlockList{TextBlock{Text: "t"}, TextBlock{Text: "a"}}, out[0].Content)

		for i := range out {
			out[i].Origin = &target
		}
		passed := normalizeContent(out, RetainAll, m.Caps, target, nil)
		assert.Same(t, &out[0], &passed[0]) // the degraded shape is stable on re-run
	})
}

func TestDegradeForeignBlocks(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "openai", ID: "gpt-5"}
	target := Origin{Provider: m.Provider, Dialect: m.Caps.Dialect, Model: m.ID}

	t.Run("same_origin_shares_content", func(t *testing.T) {
		in := Message{Role: RoleUser, Content: BlockList{
			TextBlock{Text: "hello"},
			ToolResultBlock{CallID: "c1", ToolName: "read", Content: BlockList{TextBlock{Text: "r"}}},
		}}
		out, changed := degradeForeignBlocks(in, m.Caps, target, map[string]string{}, nil)
		assert.False(t, changed)
		assert.Same(t, &in.Content[0], &out.Content[0])
	})

	t.Run("foreign_clean_passthrough", func(t *testing.T) {
		// nil origin counts as foreign, but nothing here needs stripping
		in := Message{Role: RoleUser, Content: BlockList{TextBlock{Text: "hello"}}}
		out, changed := degradeForeignBlocks(in, m.Caps, target, map[string]string{}, nil)
		assert.False(t, changed)
		assert.Same(t, &in.Content[0], &out.Content[0])
	})

	t.Run("signature_stripped_copies", func(t *testing.T) {
		in := Message{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "a", Signature: "sig"},
		}}
		out, changed := degradeForeignBlocks(in, m.Caps, target, map[string]string{}, nil)
		assert.True(t, changed)
		assert.Equal(t, BlockList{TextBlock{Text: "a"}}, out.Content)
		assert.Equal(t, "sig", in.Content[0].(TextBlock).Signature) // caller keeps its own
	})

	t.Run("result_follows_rename", func(t *testing.T) {
		in := Message{Role: RoleUser, Content: BlockList{
			ToolResultBlock{CallID: "old", ToolName: "read", Content: BlockList{TextBlock{Text: "r"}}},
		}}
		out, changed := degradeForeignBlocks(in, m.Caps, target, map[string]string{"old": "new"}, nil)
		assert.True(t, changed)
		assert.Equal(t, "new", out.Content[0].(ToolResultBlock).CallID)
	})
}

func TestApplyLadderToResults(t *testing.T) {
	t.Parallel()

	t.Run("empty_result_padded", func(t *testing.T) {
		in := Message{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1"}}}
		out, changed := applyLadderToResults(in, map[string]string{}, nil)
		assert.True(t, changed)
		tr := out.Content[0].(ToolResultBlock)
		assert.Equal(t, "(no tool output)", tr.Content[0].(TextBlock).Text)
		assert.Empty(t, in.Content[0].(ToolResultBlock).Content) // caller untouched
	})

	t.Run("text_result_shares_backing", func(t *testing.T) {
		in := Message{Role: RoleUser, Content: BlockList{
			TextBlock{Text: "before"},
			ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "r"}}},
		}}
		out, changed := applyLadderToResults(in, map[string]string{}, nil)
		assert.False(t, changed)
		assert.Same(t, &in.Content[0], &out.Content[0])
	})

	t.Run("rename_follows_call_id", func(t *testing.T) {
		in := Message{Role: RoleUser, Content: BlockList{
			ToolResultBlock{CallID: "old", Content: BlockList{TextBlock{Text: "r"}}},
		}}
		out, changed := applyLadderToResults(in, map[string]string{"old": "new"}, nil)
		assert.True(t, changed)
		assert.Equal(t, "new", out.Content[0].(ToolResultBlock).CallID)
	})
}

func TestRepairTurns(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{}}

	t.Run("orphan_at_end_of_conversation", func(t *testing.T) {
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
		}}}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 2)
		assert.Equal(t, RoleUser, out[1].Role)
		tr := out[1].Content[0].(ToolResultBlock)
		assert.True(t, tr.IsError)
		assert.Equal(t, noResult, tr.Content[0].(TextBlock).Text)
	})

	t.Run("orphan_before_next_assistant", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleAssistant, Content: BlockList{TextBlock{Text: "done"}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		assert.Equal(t, RoleUser, out[1].Role)
		assert.Equal(t, RoleAssistant, out[2].Role)
	})

	t.Run("partially_answered_call_synthesized", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1"}, ToolCallBlock{ID: "c2"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "r"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 3) // assistant turn, answered result, synthesized error result
		tr, ok := out[2].Content[0].(ToolResultBlock)
		require.True(t, ok)
		assert.Equal(t, "c2", tr.CallID)
		assert.True(t, tr.IsError) // the unanswered call is a synthetic error
		assert.Equal(t, noResult, tr.Content[0].(TextBlock).Text)
	})

	t.Run("errored_turn_skipped_with_results", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Stop: StopError, Content: BlockList{ToolCallBlock{ID: "c1"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "x"}}}}},
			{Role: RoleAssistant, Content: BlockList{TextBlock{Text: "fine"}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, RoleAssistant, out[0].Role)
		assert.Equal(t, BlockList{TextBlock{Text: "fine"}}, out[0].Content)
	})

	t.Run("aborted_turn_kept", func(t *testing.T) {
		in := []Message{{Role: RoleAssistant, Stop: StopAborted, Content: BlockList{
			ToolCallBlock{ID: "c1"}, TextBlock{Text: "partial"},
		}}}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 2)
		// the partial assistant text survives and the orphaned call gets a synthetic error
		assert.Equal(t, TextBlock{Text: "partial"}, out[0].Content[1])
		tr := out[1].Content[0].(ToolResultBlock)
		assert.True(t, tr.IsError)
		assert.Equal(t, noResult, tr.Content[0].(TextBlock).Text)
	})

	t.Run("reused_id_across_exchanges_preserved", func(t *testing.T) {
		// the reported shape: a provider reusing one id every step. Both round
		// trips are distinct history, so the later one is renamed, not dropped
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{
				CallID: "c1", Content: BlockList{TextBlock{Text: "r1"}}}}},
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{
				CallID: "c1", Content: BlockList{TextBlock{Text: "r2"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 4) // nothing deleted from context
		assert.Equal(t, "c1", out[0].Content[0].(ToolCallBlock).ID)
		assert.Equal(t, "c1", out[1].Content[0].(ToolResultBlock).CallID)
		assert.Equal(t, "c1_2", out[2].Content[0].(ToolCallBlock).ID)       // renamed, recognizable
		assert.Equal(t, "c1_2", out[3].Content[0].(ToolResultBlock).CallID) // result follows its call
		assert.Equal(t, "r2", out[3].Content[0].(ToolResultBlock).Content[0].(TextBlock).Text)
	})

	t.Run("third_exchange_next_suffix", func(t *testing.T) {
		exchange := func() (Message, Message) {
			return Message{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1"}}},
				Message{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1"}}}
		}
		c1, r1 := exchange()
		c2, r2 := exchange()
		c3, r3 := exchange()
		in := []Message{c1, r1, c2, r2, c3, r3}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 6)
		assert.Equal(t, "c1", out[0].Content[0].(ToolCallBlock).ID)
		assert.Equal(t, "c1_2", out[2].Content[0].(ToolCallBlock).ID)
		assert.Equal(t, "c1_3", out[4].Content[0].(ToolCallBlock).ID)
	})

	t.Run("same_batch_duplicate_keeps_first", func(t *testing.T) {
		// two calls sharing one id inside one batch still cannot pair, so the
		// recorded single-request rule applies: first call, first result
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "a"}, ToolCallBlock{ID: "c1", Name: "b"}}},
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "ra"}}},
				ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "rb"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 2)
		assert.Len(t, out[0].Content, 1)
		assert.Len(t, out[1].Content, 1)
		assert.Equal(t, "ra", out[1].Content[0].(ToolResultBlock).Content[0].(TextBlock).Text)
	})

	t.Run("errored_id_reuse_keeps_later_results", func(t *testing.T) {
		// an errored turn and a later turn sharing an id: the skip must release
		// the id so the new exchange keeps its own result
		in := []Message{
			{Role: RoleAssistant, Stop: StopError, Content: BlockList{ToolCallBlock{ID: "c1"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{
				CallID: "c1", Content: BlockList{TextBlock{Text: "old"}}}}},
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{
				CallID: "c1", Content: BlockList{TextBlock{Text: "new"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 2) // the errored round trip dropped, the live one whole
		assert.Equal(t, "new", out[1].Content[0].(ToolResultBlock).Content[0].(TextBlock).Text)
	})

	t.Run("reused_id_prepare_idempotent", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{
				CallID: "c1", Content: BlockList{TextBlock{Text: "r1"}}}}},
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{
				CallID: "c1", Content: BlockList{TextBlock{Text: "r2"}}}}},
		}
		once := Prepare(Request{Model: m, Messages: in})
		twice := Prepare(Request{Model: m, Messages: once.Messages})
		assert.Equal(t, once.Messages, twice.Messages) // renamed ids are stable
	})

	t.Run("bridging_assistant_inserted", func(t *testing.T) {
		mc := Model{Provider: "p", ID: "m", Caps: Capabilities{
			RequiresAssistantAfterToolResult: true,
		}}
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "r"}}}}},
			{Role: RoleUser, Content: BlockList{TextBlock{Text: "next question"}}},
		}
		out := Prepare(Request{Model: mc, Messages: in}).Messages
		require.Len(t, out, 4)
		tb, ok := out[2].Content[0].(TextBlock) // the bridge sits between the result and the question
		assert.True(t, ok)
		assert.Equal(t, processedTools, tb.Text)
	})

	t.Run("user_after_user_no_bridge", func(t *testing.T) {
		mc := Model{Provider: "p", ID: "m", Caps: Capabilities{
			RequiresAssistantAfterToolResult: true,
		}}
		in := []Message{
			Text(RoleUser, "hello"),
			Text(RoleUser, "how are you"), // a plain user turn is not a tool-result follow on
		}
		out := Prepare(Request{Model: mc, Messages: in}).Messages
		// a plain user turn is not a tool-result follow on, so no bridge is inserted
		require.Len(t, out, 2)
		assert.Equal(t, RoleUser, out[1].Role)
	})

	t.Run("assistant_between_results_and_user_no_bridge", func(t *testing.T) {
		mc := Model{Provider: "p", ID: "m", Caps: Capabilities{
			RequiresAssistantAfterToolResult: true,
		}}
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "r"}}}}},
			Text(RoleAssistant, "processed"), // an assistant reply already separates the turns
			Text(RoleUser, "next question"),
		}
		out := Prepare(Request{Model: mc, Messages: in}).Messages
		require.Len(t, out, 4)
		assert.Equal(t, RoleAssistant, out[2].Role)
		// the assistant reply already separates the turns, so no bridge is added
		assert.NotEqual(t, processedTools, out[3].Content[0].(TextBlock).Text)
	})

	t.Run("clean_list_shares_backing", func(t *testing.T) {
		in := []Message{
			Text(RoleUser, "q"),
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "c1", ToolName: "read", Content: BlockList{TextBlock{Text: "r"}}}}},
		}
		out := repairTurns(in, m.Caps, nil)
		assert.Equal(t, in, out)
		assert.Same(t, &in[0], &out[0]) // untouched turns share the caller's slice
	})

	t.Run("empty_message_drops", func(t *testing.T) {
		in := []Message{Text(RoleUser, "q"), {Role: RoleAssistant}, Text(RoleAssistant, "after")}
		out := repairTurns(in, m.Caps, nil)
		require.Len(t, out, 2)
		assert.Equal(t, BlockList{TextBlock{Text: "q"}}, out[0].Content)
		assert.Equal(t, BlockList{TextBlock{Text: "after"}}, out[1].Content)
	})

	t.Run("echoed_result_drops", func(t *testing.T) {
		// a second result for an already-answered call is dropped, and the drop must
		// land even when the rest of its message passes through untouched
		in := []Message{
			Text(RoleUser, "q"),
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
				Content: BlockList{TextBlock{Text: "r"}}}}},
			{Role: RoleUser, Content: BlockList{
				TextBlock{Text: "note"},
				ToolResultBlock{CallID: "c1", ToolName: "read",
					Content: BlockList{TextBlock{Text: "echoed"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 4)
		assert.Equal(t, BlockList{TextBlock{Text: "note"}}, out[3].Content)
	})

	// history surgery that dropped the assistant turn but kept its results: every
	// dialect rejects a result no call in the request answers
	t.Run("orphan_result_dropped", func(t *testing.T) {
		in := []Message{
			Text(RoleUser, "q"),
			{Role: RoleUser, Content: BlockList{
				TextBlock{Text: "note"},
				ToolResultBlock{CallID: "gone", Content: BlockList{TextBlock{Text: "orphaned output"}}},
			}},
			Text(RoleUser, "next"),
		}
		out := repairTurns(in, m.Caps, nil)
		require.Len(t, out, 3)
		assert.Equal(t, BlockList{TextBlock{Text: "note"}}, out[1].Content)
	})

	t.Run("emptied_by_the_drop_message_gone", func(t *testing.T) {
		in := []Message{
			Text(RoleUser, "q"),
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "gone", Content: BlockList{TextBlock{Text: "orphaned output"}}},
			}},
			Text(RoleUser, "next"),
		}
		out := repairTurns(in, m.Caps, nil)
		require.Len(t, out, 2)
		assert.Equal(t, RoleUser, out[0].Role)
		assert.Equal(t, RoleUser, out[1].Role)
	})

	t.Run("result_before_its_call_dropped", func(t *testing.T) {
		// seenCalls only holds calls emitted so far, so an early result naming a
		// later call is an orphan too: no dialect accepts the order
		in := []Message{
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "early"}}}}},
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "late"}}}}},
		}
		out := repairTurns(in, m.Caps, nil)
		require.Len(t, out, 2)
		assert.Equal(t, "late", out[1].Content[0].(ToolResultBlock).Content[0].(TextBlock).Text)
	})

	t.Run("orphan_leaves_flush_pending_alone", func(t *testing.T) {
		// an orphan neither answers nor suppresses the synthetic result an
		// unanswered call still receives
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "ghost", Content: BlockList{TextBlock{Text: "orphaned output"}}}}},
			Text(RoleUser, "next"),
		}
		out := repairTurns(in, m.Caps, nil)
		require.Len(t, out, 3) // call, synthetic error result, then the next turn
		tr := out[1].Content[0].(ToolResultBlock)
		assert.Equal(t, "c1", tr.CallID)
		assert.True(t, tr.IsError)
		assert.Equal(t, noResult, tr.Content[0].(TextBlock).Text)
	})

	t.Run("orphan_drop_idempotent", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "paired"}}},
				ToolResultBlock{CallID: "gone", Content: BlockList{TextBlock{Text: "orphaned output"}}}}},
		}
		once := repairTurns(in, m.Caps, nil)
		assert.Equal(t, once, repairTurns(once, m.Caps, nil))
	})

	t.Run("orphan_after_tool_result_bridged", func(t *testing.T) {
		// an unanswered call flushed before a plain user turn synthesizes results.
		// Those still need the assistant bridge under RequiresAssistantAfterToolResult.
		mc := Model{Provider: "p", ID: "m", Caps: Capabilities{
			RequiresAssistantAfterToolResult: true,
		}}
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			Text(RoleUser, "next question"),
		}
		out := Prepare(Request{Model: mc, Messages: in}).Messages
		require.Len(t, out, 4)
		assert.Equal(t, RoleUser, out[1].Role) // synthesized error result for c1
		assert.True(t, out[1].Content[0].(ToolResultBlock).IsError)
		tb, ok := out[2].Content[0].(TextBlock) // the bridge separates results from text
		assert.True(t, ok)
		assert.Equal(t, processedTools, tb.Text)
		assert.Equal(t, RoleUser, out[3].Role) // then the plain user question
	})

	// a rebuilt turn carries every non-content field, Origin included: the message
	// a pass rebuilds must read exactly like the one it replaces, so no field
	// added later is lost by a pass that never heard of it
	t.Run("rebuilt_turn_carries_every_field", func(t *testing.T) {
		origin := &Origin{Provider: "p", Dialect: DialectOpenAICompletions, Model: "m"}
		in := []Message{
			Text(RoleUser, "q"),
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			// the missing tool name forces the result turn's rebuild
			{Role: RoleUser, Stop: StopEndTurn, Origin: origin,
				Meta: map[string]any{"turn": 1},
				Content: BlockList{
					ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "r"}}}}},
		}
		out := repairTurns(in, m.Caps, nil)
		require.Len(t, out, 3)
		rebuilt := out[2]
		assert.Equal(t, RoleUser, rebuilt.Role)
		assert.Equal(t, StopEndTurn, rebuilt.Stop)
		assert.Equal(t, origin, rebuilt.Origin)
		assert.Equal(t, map[string]any{"turn": 1}, rebuilt.Meta)
		assert.Equal(t, "read", rebuilt.Content[0].(ToolResultBlock).ToolName) // rebuilt, not passed through
	})

	t.Run("replay_keeps_id_two_passes", func(t *testing.T) {
		// a same-model replay keeps its provider-recognised id across passes: the
		// stamp each pass leaves and the origin a rebuild carries both read as
		// same-model on the next one, never as a model switch
		mc := Model{Provider: "p", ID: "m", Caps: Capabilities{Dialect: DialectOpenAIResponses}}
		in := []Message{
			Text(RoleUser, "q"),
			{Role: RoleAssistant,
				Origin: &Origin{Provider: "p", Dialect: DialectOpenAIResponses, Model: "m"},
				Content: BlockList{
					// the empty-id sibling makes repairTurns rebuild this turn
					ToolCallBlock{ID: "call_1|fc_item", Name: "read", Input: json.RawMessage(`{}`)},
					ToolCallBlock{Name: "broken", Input: json.RawMessage(`{}`)},
				}},
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "call_1|fc_item", ToolName: "read", Content: BlockList{TextBlock{Text: "r"}}}}},
		}
		once := Prepare(Request{Model: mc, Messages: in})
		require.Len(t, once.Messages[1].Content, 1) // rebuilt, not passed through
		twice := Prepare(once)
		require.Len(t, twice.Messages, 3)
		assert.Equal(t, "call_1|fc_item", twice.Messages[1].Content[0].(ToolCallBlock).ID)
	})
}

func TestPrepareUserOpener(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{
		Dialect: DialectOpenAICompletions, RequiresUserOpener: true,
	}}

	t.Run("assistant_head_gets_one_opener", func(t *testing.T) {
		in := []Message{Text(RoleAssistant, "hi"), Text(RoleUser, "q")}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 3)
		assert.Equal(t, RoleUser, out[0].Role)
		assert.Equal(t, BlockList{TextBlock{Text: userOpener}}, out[0].Content)
		assert.Equal(t, RoleAssistant, out[1].Role)
		assert.Equal(t, RoleUser, out[2].Role)
	})

	t.Run("user_head_untouched", func(t *testing.T) {
		in := []Message{Text(RoleUser, "q")}
		out := repairUserOpener(in, m.Caps, nil)
		assert.Same(t, &in[0], &out[0]) // clean lists share the caller's slice
	})

	t.Run("system_head_user_untouched", func(t *testing.T) {
		in := []Message{Text(RoleSystem, "rules"), Text(RoleUser, "q")}
		out := repairUserOpener(in, m.Caps, nil)
		assert.Equal(t, in, out)
	})

	t.Run("system_head_opener_after_system", func(t *testing.T) {
		in := []Message{Text(RoleSystem, "rules"), Text(RoleAssistant, "hi")}
		out := repairUserOpener(in, m.Caps, nil)
		require.Len(t, out, 3)
		assert.Equal(t, RoleSystem, out[0].Role)
		assert.Equal(t, RoleUser, out[1].Role)
		assert.Equal(t, BlockList{TextBlock{Text: userOpener}}, out[1].Content)
		assert.Equal(t, RoleAssistant, out[2].Role)
	})

	t.Run("system_only_untouched", func(t *testing.T) {
		in := []Message{Text(RoleSystem, "rules")}
		out := repairUserOpener(in, m.Caps, nil)
		assert.Equal(t, in, out)
	})

	t.Run("empty_list_untouched", func(t *testing.T) {
		out := Prepare(Request{Model: m}).Messages
		assert.Empty(t, out)
	})

	t.Run("opener_idempotent", func(t *testing.T) {
		req := Request{Model: m, Messages: []Message{Text(RoleAssistant, "hi")}}
		once := Prepare(req)
		twice := Prepare(Prepare(req))
		assert.Equal(t, once.Messages, twice.Messages)
	})

	t.Run("input_not_mutated", func(t *testing.T) {
		in := []Message{Text(RoleAssistant, "hi")}
		Prepare(Request{Model: m, Messages: in})
		assert.Equal(t, []Message{Text(RoleAssistant, "hi")}, restoreOriginNil(in))
	})

	t.Run("errored_head_drops_first", func(t *testing.T) {
		// the opener runs after repairTurns, so a history that repairs to nothing
		// sends nothing rather than a lone Continue
		in := []Message{{Role: RoleAssistant, Stop: StopError,
			Content: BlockList{TextBlock{Text: "lost"}}}}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		assert.Empty(t, out)
	})

	t.Run("opener_leads_surviving_turns", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Stop: StopError,
				Content: BlockList{TextBlock{Text: "lost"}}},
			Text(RoleAssistant, "kept"),
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 2)
		assert.Equal(t, userOpener, out[0].Content[0].(TextBlock).Text)
		assert.Equal(t, RoleAssistant, out[1].Role)
	})

	t.Run("emptied_assistant_head_reads_first", func(t *testing.T) {
		// retention drops the thinking-only assistant turn, so the list opens on a
		// real user message and the opener never fires
		in := sameOrigin(m, []Message{
			{Role: RoleAssistant, Content: BlockList{ThinkingBlock{Text: "thought"}}},
			Text(RoleUser, "q"),
		})
		out := Prepare(Request{Model: m, Messages: in,
			Reasoning: ReasoningConfig{Retain: RetainNone}}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, RoleUser, out[0].Role)
	})

	t.Run("opener_precedes_orphan_result", func(t *testing.T) {
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			ToolCallBlock{ID: "c1", Name: "read"},
		}}}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 3)
		assert.Equal(t, userOpener, out[0].Content[0].(TextBlock).Text)
		assert.Equal(t, RoleAssistant, out[1].Role)
		assert.Equal(t, RoleUser, out[2].Role) // the synthetic error result still follows
	})

	t.Run("off_by_default", func(t *testing.T) {
		plain := Model{Provider: "p", ID: "m"}
		in := []Message{Text(RoleAssistant, "hi")}
		out := Prepare(Request{Model: plain, Messages: in}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, RoleAssistant, out[0].Role)
	})
}

func TestPrepareUserTail(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{
		Dialect: DialectOpenAICompletions, RequiresUserTail: true,
	}}
	// a tool exchange whose results turn is the tail template servers reject
	exchange := func() []Message {
		return []Message{
			Text(RoleUser, "read it"),
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
				Content: BlockList{TextBlock{Text: "body"}}}}},
		}
	}

	t.Run("user_tail_injected", func(t *testing.T) {
		in := exchange()
		prepared, report := PrepareWithReport(Request{Model: m, Messages: in})
		out := prepared.Messages
		require.Len(t, out, 4)
		assert.Equal(t, RoleUser, out[3].Role)
		assert.Equal(t, BlockList{TextBlock{Text: userOpener}}, out[3].Content)
		assertChanges(t, report.Changes, []wantChange{{kind: ChangeUserTailInjected, text: userOpener}})
	})

	t.Run("user_tail_idempotent", func(t *testing.T) {
		req := Request{Model: m, Messages: exchange()}
		once := Prepare(req)
		twice, report := PrepareWithReport(once)
		assert.Equal(t, once.Messages, twice.Messages)
		assert.True(t, report.Empty()) // the appended text turn is a settled tail
	})

	t.Run("user_tail_after_tool_images", func(t *testing.T) {
		// the image split leaves a trailing user message carrying the lead text and
		// the image, a tail that must not be nudged
		img := m
		img.Caps.Images = true
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{
				ImageBlock{MediaType: "image/png", Data: []byte{1}},
			}}}},
		}
		out := Prepare(Request{Model: img, Messages: in}).Messages
		require.Len(t, out, 3)
		assert.Equal(t, toolImageLead, out[2].Content[0].(TextBlock).Text)
		_, has := out[2].Content[1].(ImageBlock)
		assert.True(t, has)
	})

	t.Run("user_tail_after_orphan_repair", func(t *testing.T) {
		// orphan repair synthesizes the results turn, which is then the tail
		in := []Message{{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}}}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 3)
		assert.Equal(t, userOpener, out[2].Content[0].(TextBlock).Text)
	})

	t.Run("user_tail_not_for_text_tail", func(t *testing.T) {
		in := append(exchange(), Text(RoleUser, "thanks"))
		_, report := PrepareWithReport(Request{Model: m, Messages: in})
		assert.False(t, report.Has(ChangeUserTailInjected))
		assert.Len(t, Prepare(Request{Model: m, Messages: in}).Messages, 4)
	})

	t.Run("user_tail_off_by_default", func(t *testing.T) {
		plain := Model{Provider: "p", ID: "m", Caps: Capabilities{Dialect: DialectOpenAICompletions}}
		in := exchange()
		out := Prepare(Request{Model: plain, Messages: in}).Messages
		assert.Len(t, out, 3)
		assert.Equal(t, RoleUser, out[2].Role)
		_, isResult := out[2].Content[0].(ToolResultBlock)
		assert.True(t, isResult)
	})

	t.Run("input_not_mutated", func(t *testing.T) {
		in := exchange()
		Prepare(Request{Model: m, Messages: in})
		assert.Len(t, in, 3)
		_, isResult := in[2].Content[0].(ToolResultBlock)
		assert.True(t, isResult)
	})
}

func TestLiftSystem(t *testing.T) {
	t.Parallel()

	anthropic := Model{Provider: "p", ID: "m", Caps: Capabilities{Dialect: DialectAnthropic}}
	// a leading run of two system messages, the second carrying several blocks
	leading := []Message{
		Text(RoleSystem, "first"),
		{Role: RoleSystem, Content: BlockList{TextBlock{Text: "second a"}, TextBlock{Text: "second b"}}},
		Text(RoleUser, "question"),
	}

	t.Run("leading_run_lifts_in_order", func(t *testing.T) {
		req := Request{Model: anthropic, System: BlockList{TextBlock{Text: "existing"}}, Messages: leading}
		out := liftSystem(req, anthropic.Caps, nil)
		// existing System blocks first, then the run in list order
		assert.Equal(t, BlockList{
			TextBlock{Text: "existing"}, TextBlock{Text: "first"},
			TextBlock{Text: "second a"}, TextBlock{Text: "second b"},
		}, out.System)
		assert.Equal(t, []Message{Text(RoleUser, "question")}, out.Messages)
	})

	t.Run("nothing_to_lift_returns_req", func(t *testing.T) {
		for name, req := range map[string]Request{
			"no_messages": {Model: anthropic, System: BlockList{TextBlock{Text: "s"}}},
			"user_head":   {Model: anthropic, Messages: []Message{Text(RoleUser, "q"), Text(RoleSystem, "late")}},
		} {
			t.Run(name, func(t *testing.T) {
				assert.Equal(t, req, liftSystem(req, anthropic.Caps, nil))
			})
		}
	})

	t.Run("system_role_dialect_untouched", func(t *testing.T) {
		// both openai dialects keep a system message as a message: a lift is not
		// wire-neutral there (top level instructions vs an input item)
		m := Model{Provider: "openai", ID: "gpt-5", Caps: Capabilities{
			Dialect: DialectOpenAIResponses, SystemAsRole: true,
		}}
		req := Request{Model: m, Messages: leading}
		assert.Equal(t, req, liftSystem(req, m.Caps, nil))
	})

	t.Run("prepare_twice_is_idempotent", func(t *testing.T) {
		req := Request{Model: anthropic, Messages: leading}
		once := Prepare(req)
		twice := Prepare(once)
		assert.Equal(t, once.System, twice.System)
		assert.Equal(t, once.Messages, twice.Messages)
	})

	t.Run("caller_arrays_untouched", func(t *testing.T) {
		system := BlockList{TextBlock{Text: "existing"}}
		msgs := slices.Clone(leading)
		out := liftSystem(Request{Model: anthropic, System: system, Messages: msgs}, anthropic.Caps, nil)
		out.System[0] = TextBlock{Text: "written through?"}
		assert.Equal(t, BlockList{TextBlock{Text: "existing"}}, system)
		assert.Equal(t, leading, msgs)
	})
}

func TestFoldSystem(t *testing.T) {
	t.Parallel()

	anthropic := Model{Provider: "p", ID: "m", Caps: Capabilities{Dialect: DialectAnthropic}}
	responses := Model{Provider: "openai", ID: "gpt-5", Caps: Capabilities{
		Dialect: DialectOpenAIResponses, SystemAsRole: true,
	}}
	later := []Message{
		Text(RoleUser, "first"),
		{Role: RoleSystem, Content: BlockList{TextBlock{Text: "rule a"}, TextBlock{Text: "rule b"}}},
		Text(RoleAssistant, "reply"),
		Text(RoleSystem, "rule c"),
		Text(RoleUser, "second"),
	}

	t.Run("mid_conversation_folds_into_system", func(t *testing.T) {
		req := Request{Model: anthropic, System: BlockList{TextBlock{Text: "be terse"}}, Messages: later}
		out := foldSystem(req, anthropic.Caps, nil)
		// existing System blocks, then the folded blocks in reading order
		assert.Equal(t, BlockList{
			TextBlock{Text: "be terse"}, TextBlock{Text: "rule a"}, TextBlock{Text: "rule b"}, TextBlock{Text: "rule c"},
		}, out.System)
		assert.Equal(t, []Message{Text(RoleUser, "first"), Text(RoleAssistant, "reply"), Text(RoleUser, "second")}, out.Messages)
	})

	t.Run("folds_into_leading_system_message", func(t *testing.T) {
		// folding into a leading system message would put a later rule ahead of it
		req := Request{Model: responses, System: BlockList{TextBlock{Text: "be terse"}},
			Messages: append([]Message{Text(RoleSystem, "head")}, later...)}
		out := foldSystem(req, responses.Caps, nil)
		assert.Equal(t, BlockList{TextBlock{Text: "be terse"}}, out.System)
		assert.Equal(t, BlockList{TextBlock{Text: "head"}, TextBlock{Text: "rule a"},
			TextBlock{Text: "rule b"}, TextBlock{Text: "rule c"}}, out.Messages[0].Content)
		assert.Equal(t, []Message{Text(RoleUser, "first"), Text(RoleAssistant, "reply"), Text(RoleUser, "second")}, out.Messages[1:])
	})

	t.Run("no_head_folds_into_system", func(t *testing.T) {
		out := foldSystem(Request{Model: responses, Messages: later}, responses.Caps, nil)
		assert.Equal(t, BlockList{TextBlock{Text: "rule a"}, TextBlock{Text: "rule b"}, TextBlock{Text: "rule c"}}, out.System)
		assert.Len(t, out.Messages, 3)
	})

	t.Run("leading_run_folds_into_last", func(t *testing.T) {
		req := Request{Model: responses, Messages: []Message{
			Text(RoleSystem, "one"), Text(RoleSystem, "two"), Text(RoleUser, "q"), Text(RoleSystem, "three"),
		}}
		out := foldSystem(req, responses.Caps, nil)
		assert.Nil(t, out.System)
		assert.Equal(t, Text(RoleSystem, "one"), out.Messages[0])
		assert.Equal(t, BlockList{TextBlock{Text: "two"}, TextBlock{Text: "three"}}, out.Messages[1].Content)
		assert.Equal(t, []Message{Text(RoleUser, "q")}, out.Messages[2:])
	})

	t.Run("supported_keeps_in_place", func(t *testing.T) {
		m := anthropic
		m.Caps.SupportsMidConvoSystemMessages = true
		req := Request{Model: m, Messages: later}
		assert.Equal(t, req, foldSystem(req, m.Caps, nil))
	})

	t.Run("nothing_to_fold_returns_req", func(t *testing.T) {
		for name, req := range map[string]Request{
			"no_messages":  {Model: anthropic, System: BlockList{TextBlock{Text: "s"}}},
			"head_only":    {Model: anthropic, Messages: []Message{Text(RoleSystem, "s"), Text(RoleUser, "q")}},
			"user_history": {Model: anthropic, Messages: []Message{Text(RoleUser, "q"), Text(RoleAssistant, "a")}},
		} {
			t.Run(name, func(t *testing.T) {
				assert.Equal(t, req, foldSystem(req, anthropic.Caps, nil))
			})
		}
	})

	t.Run("prepare_twice_is_idempotent", func(t *testing.T) {
		for _, m := range []Model{anthropic, responses} {
			once := Prepare(Request{Model: m, Messages: slices.Clone(later)})
			twice := Prepare(once)
			assert.Equal(t, once.System, twice.System)
			assert.Equal(t, once.Messages, twice.Messages, m.Caps.Dialect.String())
		}
	})

	t.Run("caller_arrays_untouched", func(t *testing.T) {
		system := BlockList{TextBlock{Text: "be terse"}}
		msgs := append([]Message{Text(RoleSystem, "head")}, later...)
		out := foldSystem(Request{Model: responses, System: system, Messages: msgs}, responses.Caps, nil)
		out.Messages[0].Content[1] = TextBlock{Text: "written through?"}
		assert.Equal(t, BlockList{TextBlock{Text: "be terse"}}, system)
		assert.Equal(t, Text(RoleSystem, "head"), msgs[0])
		assert.Len(t, msgs[2].Content, 2) // the folded-away message is intact too
	})
}

func TestToolResultPlaceholderLadder(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{}}
	call := Message{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}}
	result := func(content BlockList) []Message {
		return []Message{call, {Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: content}}}}
	}

	t.Run("empty_content_gets_no_output", func(t *testing.T) {
		out := Prepare(Request{Model: m, Messages: result(nil)}).Messages
		tr := out[1].Content[0].(ToolResultBlock)
		assert.Equal(t, "(no tool output)", tr.Content[0].(TextBlock).Text)
	})

	t.Run("image_only_gets_no_output", func(t *testing.T) {
		// image-only content downgrades to the placeholder text first, which is not
		// "attached" since images are unsupported here
		out := Prepare(Request{Model: m, Messages: result(BlockList{
			ImageBlock{MediaType: "image/png", Data: []byte{1}},
		})}).Messages
		tr := out[1].Content[0].(ToolResultBlock)
		assert.Equal(t, toolImageOmitted, tr.Content[0].(TextBlock).Text)
	})

	t.Run("text_content_unchanged", func(t *testing.T) {
		out := Prepare(Request{Model: m, Messages: result(BlockList{TextBlock{Text: "has text"}})}).Messages
		assert.Equal(t, BlockList{TextBlock{Text: "has text"}}, out[1].Content[0].(ToolResultBlock).Content)
	})
}

func TestPrepareStampsAreNotWrittenThrough(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m"}
	in := []Message{Text(RoleUser, "hello"), Text(RoleAssistant, "hi there")}

	out := Prepare(Request{Model: m, Messages: in}).Messages

	assert.Nil(t, in[0].Origin)     // the caller's slice carries no stamps
	assert.NotNil(t, out[0].Origin) // the output owns its own
	assert.NotSame(t, &in[0], &out[0])
}

func TestPrepareSettledPassSharesMessages(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "openai", ID: "gpt-5", Caps: Capabilities{
		Dialect: DialectOpenAIResponses, Reasoning: true,
	}}
	in := []Message{
		{Role: RoleAssistant, Content: BlockList{
			ThinkingBlock{Text: "t"},
			ToolCallBlock{ID: "call.1|fc/9", Name: "read"},
		}},
	}
	req := Request{Model: m, Messages: foreignOrigin(m, in), Reasoning: ReasoningConfig{Retain: RetainAll}}
	once := Prepare(req)
	twice := Prepare(Request{Model: m, Messages: once.Messages,
		Reasoning: ReasoningConfig{Retain: RetainAll}})

	assert.Equal(t, once.Messages, twice.Messages)        // values unchanged
	assert.Same(t, &once.Messages[0], &twice.Messages[0]) // the settled pass is a scan
}

func TestPrepareToolResultImageSplit(t *testing.T) {
	t.Parallel()

	imgMsg := func(dialect Dialect, images bool) Model {
		return Model{Provider: "p", ID: "m", Caps: Capabilities{Dialect: dialect, Images: images}}
	}
	toolImage := Message{Role: RoleUser, Content: BlockList{
		ToolResultBlock{CallID: "c1", Content: BlockList{
			ImageBlock{MediaType: "image/png", Data: []byte{1}},
		}},
	}}
	// the call the result answers: a result no call answers is dropped, not split
	call := Message{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}}
	exchange := func() []Message { return []Message{call, toolImage} }

	t.Run("compat_splits_images_into_user_message", func(t *testing.T) {
		out := Prepare(Request{Model: imgMsg(DialectOpenAICompletions, true),
			Messages: exchange()}).Messages
		require.Len(t, out, 3)
		// the result keeps its placeholder and no longer carries the image
		tr := out[1].Content[0].(ToolResultBlock)
		assert.Equal(t, "(see attached image)", tr.Content[0].(TextBlock).Text)
		require.Len(t, tr.Content, 1)
		// a following user message carries the images with the tool-result lead-in
		assert.Equal(t, RoleUser, out[2].Role)
		tb := out[2].Content[0].(TextBlock)
		assert.Equal(t, "Attached image(s) from tool result:", tb.Text)
		img, ok := out[2].Content[1].(ImageBlock)
		require.True(t, ok)
		assert.Equal(t, []byte{1}, img.Data)
	})

	t.Run("anthropic_keeps_images_in_result", func(t *testing.T) {
		out := Prepare(Request{Model: imgMsg(DialectAnthropic, true),
			Messages: exchange()}).Messages
		require.Len(t, out, 2)
		tr := out[1].Content[0].(ToolResultBlock)
		assert.True(t, HasImage(tr.Content)) // image stayed put for anthropic
	})

	t.Run("responses_keeps_images_in_result", func(t *testing.T) {
		out := Prepare(Request{Model: imgMsg(DialectOpenAIResponses, true),
			Messages: exchange()}).Messages
		require.Len(t, out, 2)
		tr := out[1].Content[0].(ToolResultBlock)
		assert.True(t, HasImage(tr.Content)) // image stayed put for responses
	})

	t.Run("responses_fallback_splits_like_compat", func(t *testing.T) {
		// the fallback body is chat-completions, so the split must run for it too
		m := imgMsg(DialectOpenAIResponses, true)
		m.Caps.MaxTokensField = FieldMaxCompletion
		out := Prepare(Request{Model: m, Messages: exchange()}).Messages
		require.Len(t, out, 3)
		assert.Equal(t, RoleUser, out[2].Role)
		_, ok := out[2].Content[1].(ImageBlock)
		assert.True(t, ok)
	})

	t.Run("no_split_without_image_capability", func(t *testing.T) {
		m := Model{Provider: "p", ID: "m", Caps: Capabilities{Dialect: DialectOpenAICompletions, Images: false}}
		out := Prepare(Request{Model: m, Messages: exchange()}).Messages
		require.Len(t, out, 2)
		tr := out[1].Content[0].(ToolResultBlock)
		assert.Equal(t, toolImageOmitted, tr.Content[0].(TextBlock).Text)
	})

	t.Run("split_is_idempotent", func(t *testing.T) {
		req := Request{Model: imgMsg(DialectOpenAICompletions, true), Messages: exchange()}
		once := Prepare(req)
		twice := Prepare(Prepare(req))
		assert.Equal(t, once.Messages, twice.Messages)
	})

	t.Run("does_not_mutate_input_blocks", func(t *testing.T) {
		m := imgMsg(DialectOpenAICompletions, true)
		in := exchange()
		Prepare(Request{Model: m, Messages: in})
		tr := in[1].Content[0].(ToolResultBlock)
		_, ok := tr.Content[0].(ImageBlock)
		assert.True(t, ok) // the caller's result still holds its image
	})
}

func TestPrepareToolImageBridgePlacement(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{
		Dialect: DialectOpenAICompletions, Images: true,
		RequiresAssistantAfterToolResult: true,
	}}
	in := []Message{
		{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read"}}},
		{Role: RoleUser, Content: BlockList{
			ToolResultBlock{CallID: "c1", ToolName: "read", Content: BlockList{
				ImageBlock{MediaType: "image/png", Data: []byte{1}},
			}},
		}},
		Text(RoleUser, "what do you see"),
	}
	out := Prepare(Request{Model: m, Messages: in}).Messages
	require.Len(t, out, 5)
	assert.Equal(t, RoleAssistant, out[2].Role) // the bridge sits after tool results...
	tb, ok := out[2].Content[0].(TextBlock)
	require.True(t, ok)
	assert.Equal(t, processedTools, tb.Text)
	// ...ahead of the image-attachment user message that follows
	assert.Equal(t, RoleUser, out[3].Role)
	assert.Contains(t, out[4].Content[0].(TextBlock).Text, "what do you see")
}

func TestSplitInlineThinking(t *testing.T) {
	t.Parallel()

	compat := Capabilities{Dialect: DialectOpenAICompletions, Reasoning: true}

	t.Run("stray_close_recovers_reasoning_region", func(t *testing.T) {
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "reasoning leaked</think>visible answer"},
		}}}
		out := splitInlineThinking(in, compat, nil)
		require.Len(t, out[0].Content, 2)
		assert.Equal(t, ThinkingBlock{Text: "reasoning leaked"}, out[0].Content[0])
		assert.Equal(t, TextBlock{Text: "visible answer"}, out[0].Content[1])
	})

	t.Run("paired_tags_split_in_order", func(t *testing.T) {
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "before<think>quiet</think>after"},
		}}}
		out := splitInlineThinking(in, compat, nil)
		require.Len(t, out[0].Content, 3)
		assert.Equal(t, TextBlock{Text: "before"}, out[0].Content[0])
		assert.Equal(t, ThinkingBlock{Text: "quiet"}, out[0].Content[1])
		assert.Equal(t, TextBlock{Text: "after"}, out[0].Content[2])
	})

	t.Run("field_rides_recovered_thinking", func(t *testing.T) {
		caps := Capabilities{Dialect: DialectOpenAICompletions, Reasoning: true,
			ReasoningField: "reasoning_content"}
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "leaked</think>answer"},
		}}}
		out := splitInlineThinking(in, caps, nil)
		assert.Equal(t, "reasoning_content", out[0].Content[0].(ThinkingBlock).Field)
	})

	t.Run("inherits_sibling_block_field", func(t *testing.T) {
		// a partial leak: the head arrived on a delta field and carries it, so the
		// recovered tail rejoins the same channel even with no configured field
		caps := Capabilities{Dialect: DialectOpenAICompletions, Reasoning: true}
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			ThinkingBlock{Text: "head", Field: "reasoning_content"},
			TextBlock{Text: "tail</think>answer"},
		}}}
		out := splitInlineThinking(in, caps, nil)
		require.Len(t, out[0].Content, 3)
		assert.Equal(t, "reasoning_content", out[0].Content[1].(ThinkingBlock).Field)
		assert.Equal(t, TextBlock{Text: "answer"}, out[0].Content[2])
	})

	t.Run("marker_only_text_drops_block", func(t *testing.T) {
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "</think>"},
			ToolCallBlock{ID: "c1", Name: "read"},
		}}}
		out := splitInlineThinking(in, compat, nil)
		require.Len(t, out[0].Content, 1)
		_, ok := out[0].Content[0].(ToolCallBlock)
		assert.True(t, ok)
	})

	t.Run("leaves_other_roles_and_dialects", func(t *testing.T) {
		user := Message{Role: RoleUser, Content: BlockList{TextBlock{Text: "what does </think> mean"}}}
		for _, tc := range []struct {
			name string
			caps Capabilities
		}{
			{"anthropic_dialect", Capabilities{Dialect: DialectAnthropic, Reasoning: true}},
			{"responses_dialect", Capabilities{Dialect: DialectOpenAIResponses, Reasoning: true}},
			{"non_reasoning_model", Capabilities{Dialect: DialectOpenAICompletions}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out := splitInlineThinking([]Message{user}, tc.caps, nil)
				assert.Equal(t, user, out[0])
			})
		}
	})

	t.Run("honors_configured_tags", func(t *testing.T) {
		caps := Capabilities{Dialect: DialectOpenAICompletions, Reasoning: true,
			ThinkOpen: "<reasoning>", ThinkClose: "</reasoning>"}
		in := []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "<reasoning>x</reasoning>y"},
		}}}
		out := splitInlineThinking(in, caps, nil)
		require.Len(t, out[0].Content, 2)
		assert.Equal(t, ThinkingBlock{Text: "x"}, out[0].Content[0])
		assert.Equal(t, TextBlock{Text: "y"}, out[0].Content[1])
	})

	t.Run("prepare_drops_recovered_thinking_per_retention", func(t *testing.T) {
		// a model that neither replays thinking nor accepts it inline: the
		// recovered region must leave the wire copy entirely
		m := Model{Provider: "sloth", ID: "glm", Caps: compat}
		in := sameOrigin(m, []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "part one</think>part two"},
		}}})
		out := Prepare(Request{Model: m, Messages: in, Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		require.Len(t, out, 1)
		require.Len(t, out[0].Content, 1)
		assert.Equal(t, TextBlock{Text: "part two"}, out[0].Content[0])
	})

	t.Run("prepare_replays_recovered_thinking_on_field", func(t *testing.T) {
		// a deepseek-style model that requires reasoning back on assistant
		// messages keeps the recovered region under its field
		m := Model{Provider: "deepseek", ID: "r1", Caps: Capabilities{
			Dialect: DialectOpenAICompletions, Reasoning: true, ReasoningReplay: true,
			ReasoningField: "reasoning_content",
		}}
		in := sameOrigin(m, []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "part one</think>part two"},
		}}})
		out := Prepare(Request{Model: m, Messages: in, Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		require.Len(t, out, 1)
		require.Len(t, out[0].Content, 2)
		assert.Equal(t, "part one", out[0].Content[0].(ThinkingBlock).Text)
		assert.Equal(t, "reasoning_content", out[0].Content[0].(ThinkingBlock).Field)
		assert.Equal(t, TextBlock{Text: "part two"}, out[0].Content[1])
	})

	t.Run("prepare_is_idempotent_and_input_kept", func(t *testing.T) {
		m := Model{Provider: "sloth", ID: "glm", Caps: compat}
		in := sameOrigin(m, []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "part one</think>part two"},
		}}})
		want := slices.Clone(in)
		want[0].Content = slices.Clone(want[0].Content)

		req := Request{Model: m, Messages: in, Reasoning: ReasoningConfig{Retain: RetainAll}}
		once := Prepare(req)
		twice := Prepare(Prepare(req))
		assert.Equal(t, once.Messages, twice.Messages)
		assert.Equal(t, want[0].Content, in[0].Content) // caller blocks untouched
	})
}

// encodeTextSignature renders the responses signature a text block carries,
// mirroring the wire encoder for fixtures.
func encodeTextSignature(id, phase string) string {
	b, _ := json.Marshal(struct {
		V     int    `json:"v"`
		ID    string `json:"id"`
		Phase string `json:"phase,omitempty"`
	}{V: 1, ID: id, Phase: phase})
	return string(b)
}

func TestStampOrigin(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{
		Dialect: DialectOpenAIResponses, Reasoning: true, Thinking: ThinkingOpenAI, ReasoningReplay: true}}

	t.Run("stamps_copies_not_input", func(t *testing.T) {
		in := retentionFixture()
		before := slices.Clone(in)
		for i := range before {
			before[i].Content = slices.Clone(before[i].Content)
		}

		out := StampOrigin(in, m)

		assert.Equal(t, before, in)
		assert.NotSame(t, &in[0], &out[0])
		target := Origin{Provider: "p", Dialect: DialectOpenAIResponses, Model: "m"}
		for _, msg := range out {
			if msg.Role == RoleAssistant {
				require.NotNil(t, msg.Origin)
				assert.Equal(t, target, *msg.Origin)
			} else {
				assert.Nil(t, msg.Origin)
			}
		}
	})

	t.Run("idempotent", func(t *testing.T) {
		stamped := StampOrigin(retentionFixture(), m)
		assert.Equal(t, stamped, StampOrigin(stamped, m))
	})

	t.Run("stamped_keeps_replay", func(t *testing.T) {
		// an unstamped rebuild reads as unknown provenance and degrades thinking,
		// so same-endpoint replay needs the stamp
		unstamped := Prepare(Request{Model: m, Messages: retentionFixture(),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Empty(t, thinkingTexts(unstamped))

		stamped := Prepare(Request{Model: m, Messages: StampOrigin(retentionFixture(), m),
			Reasoning: ReasoningConfig{Retain: RetainAll}}).Messages
		assert.Equal(t, []string{"old", "planning", "concluding"}, thinkingTexts(stamped))
	})
}

func TestPreparePullLateResults(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{Dialect: DialectOpenAICompletions}}

	t.Run("result_rides_back_to_its_call", func(t *testing.T) {
		// history surgery left the answer on the far side of a turn boundary
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			Text(RoleAssistant, "meanwhile"),
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
				Content: BlockList{TextBlock{Text: "body"}}}}},
		}
		prepared, report := PrepareWithReport(Request{Model: m, Messages: in})
		out := prepared.Messages
		require.Len(t, out, 3)
		assert.Equal(t, RoleAssistant, out[0].Role)
		assert.Equal(t, RoleUser, out[1].Role) // the result now follows its call
		assert.Equal(t, RoleAssistant, out[2].Role)
		assertChanges(t, report.Changes, []wantChange{
			{kind: ChangeToolResultMoved, callID: "c1"},
			{kind: ChangeMessageDropped, reasonSub: "emptied by repairs"},
		})
	})

	t.Run("mixed_message_keeps_its_text", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			{Role: RoleUser, Content: BlockList{TextBlock{Text: "a note"},
				ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "body"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 3)
		assert.Equal(t, RoleUser, out[1].Role) // the result rides back
		assert.Equal(t, BlockList{TextBlock{Text: "a note"}}, out[2].Content)
	})

	t.Run("adjacent_result_untouched", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
				Content: BlockList{TextBlock{Text: "body"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		assert.Equal(t, in, restoreOriginNil(out))
	})

	t.Run("batch_results_split_across_calls", func(t *testing.T) {
		// each answer lands directly after its own call's message
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)},
				ToolCallBlock{ID: "c2", Name: "read", Input: []byte(`{}`)},
			}},
			Text(RoleAssistant, "meanwhile"),
			{Role: RoleUser, Content: BlockList{
				ToolResultBlock{CallID: "c2", ToolName: "read", Content: BlockList{TextBlock{Text: "two"}}},
				ToolResultBlock{CallID: "c1", ToolName: "read", Content: BlockList{TextBlock{Text: "one"}}},
			}},
		}
		prepared, report := PrepareWithReport(Request{Model: m, Messages: in})
		out := prepared.Messages
		require.Len(t, out, 3)
		assert.Equal(t, RoleUser, out[1].Role)
		assert.Equal(t, "c1", out[1].Content[0].(ToolResultBlock).CallID)
		assert.Equal(t, "c2", out[1].Content[1].(ToolResultBlock).CallID)
		assert.Equal(t, RoleAssistant, out[2].Role)
		assertChanges(t, report.Changes, []wantChange{
			{kind: ChangeToolResultMoved, callID: "c2"},
			{kind: ChangeToolResultMoved, callID: "c1"},
			{kind: ChangeMessageDropped, reasonSub: "emptied by repairs"},
		})
	})

	t.Run("reused_id_left_to_repair_turns", func(t *testing.T) {
		// a result answering a renamed exchange follows repairTurns' rename map
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			Text(RoleUser, "again"),
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "body"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 5)
		// the synthetic answer for the first exchange rides where the boundary was
		assert.Equal(t, RoleUser, out[1].Role)
		assert.True(t, OnlyToolResults(out[1].Content))
		// the real result follows its renamed call
		assert.Equal(t, "c1_2", out[3].Content[0].(ToolCallBlock).ID)
		assert.Equal(t, "c1_2", out[4].Content[0].(ToolResultBlock).CallID)
	})

	t.Run("errored_call_results_untouched", func(t *testing.T) {
		// the errored turn drops with its results wherever they sit
		in := []Message{
			{Role: RoleAssistant, Stop: StopError,
				Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			Text(RoleUser, "note"),
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "late"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 1)
		assert.Equal(t, []Message{Text(RoleUser, "note")}, restoreOriginNil(out))
	})

	t.Run("reused_id_result_follows_latest_call", func(t *testing.T) {
		// the latest call with a reused id owns the results after it
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			Text(RoleUser, "q"),
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
				Content: BlockList{TextBlock{Text: "body"}}}}},
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 5)
		assert.Equal(t, "c1_2", out[2].Content[0].(ToolCallBlock).ID)
		assert.Equal(t, "c1_2", out[3].Content[0].(ToolResultBlock).CallID) // the real result, kept
		assert.Equal(t, "body", out[3].Content[0].(ToolResultBlock).Content[0].(TextBlock).Text)
	})

	t.Run("reused_id_across_exchanges", func(t *testing.T) {
		// both exchanges keep their real answers, each riding to its own call
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
				Content: BlockList{TextBlock{Text: "first"}}}}},
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			Text(RoleUser, "q"),
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
				Content: BlockList{TextBlock{Text: "second"}}}}},
		}
		prepared := Prepare(Request{Model: m, Messages: in})
		out := prepared.Messages
		require.Len(t, out, 5)
		assert.Equal(t, "first", out[1].Content[0].(ToolResultBlock).Content[0].(TextBlock).Text)
		assert.Equal(t, "second", out[3].Content[0].(ToolResultBlock).Content[0].(TextBlock).Text)
		assert.Equal(t, out, Prepare(prepared).Messages)
	})

	t.Run("idempotent", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			Text(RoleUser, "q"),
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "body"}}}}},
		}
		once := Prepare(Request{Model: m, Messages: in})
		twice := Prepare(once)
		assert.Equal(t, once.Messages, twice.Messages)
	})

	t.Run("input_not_mutated", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			Text(RoleUser, "q"),
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "body"}}}}},
		}
		before := slices.Clone(in)
		Prepare(Request{Model: m, Messages: in})
		assert.Equal(t, before, in)
	})
}

func TestPrepareBridgePlacement(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{
		Dialect:                          DialectOpenAICompletions,
		RequiresAssistantAfterToolResult: true,
	}}

	t.Run("no_bridge_between_result_turns", func(t *testing.T) {
		// parallel results join one tool-message run, never bridged
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)},
				ToolCallBlock{ID: "c2", Name: "read", Input: []byte(`{}`)},
			}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "one"}}}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c2", Content: BlockList{TextBlock{Text: "two"}}}}},
			Text(RoleUser, "summarize"),
		}
		out := Prepare(Request{Model: m, Messages: in}).Messages
		require.Len(t, out, 5)
		assert.Equal(t, RoleUser, out[2].Role)
		assert.True(t, OnlyToolResults(out[2].Content))
		assert.Equal(t, RoleAssistant, out[3].Role)
		assert.Equal(t, processedTools, out[3].Content[0].(TextBlock).Text)
		assert.Equal(t, RoleUser, out[4].Role)
		assert.Equal(t, "summarize", out[4].Content[0].(TextBlock).Text)
	})

	t.Run("idempotent", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)},
				ToolCallBlock{ID: "c2", Name: "read", Input: []byte(`{}`)},
			}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "one"}}}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c2", Content: BlockList{TextBlock{Text: "two"}}}}},
			Text(RoleUser, "summarize"),
		}
		once := Prepare(Request{Model: m, Messages: in})
		twice := Prepare(once)
		assert.Equal(t, once.Messages, twice.Messages)
	})
}

func TestPrepareUserTailBridge(t *testing.T) {
	t.Parallel()

	m := Model{Provider: "p", ID: "m", Caps: Capabilities{
		Dialect:                          DialectOpenAICompletions,
		RequiresUserTail:                 true,
		RequiresAssistantAfterToolResult: true,
	}}

	t.Run("bridge_precedes_tail", func(t *testing.T) {
		// the tail must not follow results directly on a bridge-requiring target
		in := []Message{
			Text(RoleUser, "read it"),
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
				Content: BlockList{TextBlock{Text: "body"}}}}},
		}
		prepared, report := PrepareWithReport(Request{Model: m, Messages: in})
		out := prepared.Messages
		require.Len(t, out, 5)
		assert.Equal(t, RoleUser, out[2].Role)
		assert.Equal(t, RoleAssistant, out[3].Role)
		assert.Equal(t, processedTools, out[3].Content[0].(TextBlock).Text)
		assert.Equal(t, RoleUser, out[4].Role)
		assert.Equal(t, userOpener, out[4].Content[0].(TextBlock).Text)
		assertChanges(t, report.Changes, []wantChange{
			{kind: ChangeAssistantBridgeInjected, text: processedTools},
			{kind: ChangeUserTailInjected, text: userOpener},
		})
	})

	t.Run("idempotent", func(t *testing.T) {
		in := []Message{
			Text(RoleUser, "read it"),
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: "c1", Name: "read", Input: []byte(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
				Content: BlockList{TextBlock{Text: "body"}}}}},
		}
		once := Prepare(Request{Model: m, Messages: in})
		twice := Prepare(once)
		assert.Equal(t, once.Messages, twice.Messages)
	})
}

func TestPreparePostRepairLift(t *testing.T) {
	t.Parallel()

	// a dialect keeping mid-convo system messages, where nothing folds them
	m := Model{Provider: "p", ID: "m", Caps: Capabilities{
		Dialect: DialectAnthropic, SupportsMidConvoSystemMessages: true,
	}}

	t.Run("orphan_results_expose_leading_system", func(t *testing.T) {
		// repairs expose a head the first lift ran past
		in := []Message{
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1",
				Content: BlockList{TextBlock{Text: "orphan"}}}}},
			Text(RoleSystem, "late rules"),
		}
		prepared := Prepare(Request{Model: m, Messages: in})
		assert.Empty(t, prepared.Messages)
		assert.Equal(t, "late rules", BlocksText(prepared.System))
		assert.Equal(t, prepared, Prepare(prepared))
	})

	t.Run("errored_head_exposes_leading_system", func(t *testing.T) {
		in := []Message{
			{Role: RoleAssistant, Stop: StopError, Content: BlockList{TextBlock{Text: "lost"}}},
			Text(RoleSystem, "late rules"),
			Text(RoleUser, "q"),
		}
		prepared := Prepare(Request{Model: m, Messages: in})
		require.Len(t, prepared.Messages, 1)
		assert.Equal(t, RoleUser, prepared.Messages[0].Role)
		assert.Equal(t, "late rules", BlocksText(prepared.System))
		assert.Equal(t, prepared, Prepare(prepared))
	})

	t.Run("stable_head_untouched", func(t *testing.T) {
		in := []Message{Text(RoleSystem, "rules"), Text(RoleUser, "q")}
		prepared := Prepare(Request{Model: m, Messages: in})
		require.Len(t, prepared.Messages, 1)
		assert.Equal(t, "rules", BlocksText(prepared.System))
	})
}
