package llm

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReplayable(t *testing.T) {
	t.Parallel()

	anthropic := Capabilities{Dialect: DialectAnthropic}
	responses := Capabilities{Dialect: DialectOpenAIResponses}
	openrouter := Capabilities{Dialect: DialectOpenAICompletions, Thinking: ThinkingOpenRouter}
	mistral := Capabilities{Dialect: DialectMistralConversations}

	tests := []struct {
		name     string
		block    ThinkingBlock
		caps     Capabilities
		expected bool
	}{
		{"anthropic_signature", ThinkingBlock{Signature: "sig"}, anthropic, true},
		{"anthropic_redacted", ThinkingBlock{Redacted: "cmVk"}, anthropic, true},
		{"anthropic_empty_allowed", ThinkingBlock{Text: "t"}, Capabilities{
			Dialect: DialectAnthropic, AllowEmptySignature: true}, true},
		{"anthropic_unsigned_dropped", ThinkingBlock{Text: "t"}, anthropic, false},

		{"responses_verbatim_item", ThinkingBlock{Item: json.RawMessage(`{}`)}, responses, true},
		{"responses_id_and_encrypted", ThinkingBlock{ItemID: "rs_1", Encrypted: "enc"}, responses, true},
		// store is pinned false, so an id alone references nothing server-side
		{"responses_id_only_dropped", ThinkingBlock{ItemID: "rs_1"}, responses, false},
		{"responses_encrypted_without_id_dropped", ThinkingBlock{Encrypted: "enc"}, responses, false},
		{"responses_plain_text_dropped", ThinkingBlock{Text: "t"}, responses, false},

		{"openrouter_details", ThinkingBlock{ReasoningDetails: []byte(`[{}]`)}, openrouter, true},
		{"openrouter_plain_text_dropped", ThinkingBlock{Text: "t"}, openrouter, false},
		{"compat_source_field", ThinkingBlock{Field: FieldReasoning}, openrouter, true},

		// thinking replays as a content chunk on mistral, so its text is the token
		{"mistral_text", ThinkingBlock{Text: "t"}, mistral, true},
		{"mistral_blank_dropped", ThinkingBlock{Text: "  ", Signature: "sig"}, mistral, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, replayable(tc.block, tc.caps))
		})
	}
}

func TestResolveRetain(t *testing.T) {
	t.Parallel()

	reasoning := Capabilities{Reasoning: true}
	tests := []struct {
		name   string
		policy RetainPolicy
		caps   Capabilities
		want   RetainPolicy
	}{
		{"unset_takes_module_default", RetainUnset, reasoning, RetainWholeTurn},
		{"unset_takes_flavor_default", RetainUnset,
			Capabilities{Reasoning: true, RetainDefault: RetainAll}, RetainAll},
		{"unset_takes_declared_none", RetainUnset,
			Capabilities{Reasoning: true, RetainDefault: RetainNone}, RetainNone},
		{"explicit_none_kept", RetainNone, reasoning, RetainNone},
		{"explicit_last_turn_kept", RetainLastTurn, reasoning, RetainLastTurn},
		{"none_upgraded_for_replay", RetainNone,
			Capabilities{Reasoning: true, ReasoningReplay: true}, RetainWholeTurn},
		{"unset_upgraded_for_replay", RetainUnset,
			Capabilities{Reasoning: true, ReasoningReplay: true, RetainDefault: RetainNone}, RetainWholeTurn},
		{"no_reasoning_strips", RetainAll, Capabilities{}, RetainNone},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ResolveRetain(tc.policy, tc.caps))
		})
	}
}
