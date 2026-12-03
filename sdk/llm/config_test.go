package llm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeCompat(t *testing.T) {
	t.Parallel()

	base := &Compat{SupportsStore: ptr(true), SupportsImages: ptr(true), MaxTokensField: ptr("max_tokens")}

	t.Run("nil_over_returns_base", func(t *testing.T) {
		assert.Equal(t, base, mergeCompat(base, nil))
	})

	t.Run("nil_base_returns_over", func(t *testing.T) {
		over := &Compat{SupportsStore: ptr(false)}
		assert.Equal(t, over, mergeCompat(nil, over))
	})

	t.Run("set_fields_win_field_by_field", func(t *testing.T) {
		got := mergeCompat(base, &Compat{SupportsImages: ptr(false), SupportsToolChoice: ptr(true)})
		require.NotNil(t, got)
		assert.True(t, *got.SupportsStore)                 // untouched
		assert.False(t, *got.SupportsImages)               // explicit false wins over true
		assert.True(t, *got.SupportsToolChoice)            // added
		assert.Equal(t, "max_tokens", *got.MaxTokensField) // untouched string
	})

	t.Run("does_not_mutate_either_side", func(t *testing.T) {
		over := &Compat{SupportsStore: ptr(false)}
		_ = mergeCompat(base, over)
		assert.True(t, *base.SupportsStore)
		assert.Nil(t, over.SupportsUsageInStreaming) // promotion works on a copy
	})

	t.Run("alias_write_beats_base_canonical", func(t *testing.T) {
		// the bug: a later layer's opt-out lost to the base's canonical true
		got := mergeCompat(&Compat{SupportsUsageInStreaming: ptr(true)},
			&Compat{SupportsStreamUsage: ptr(false)})
		require.NotNil(t, got)
		assert.False(t, *got.SupportsUsageInStreaming)
	})

	t.Run("canonical_write_beats_base_alias", func(t *testing.T) {
		got := mergeCompat(&Compat{SupportsStreamUsage: ptr(true)},
			&Compat{SupportsUsageInStreaming: ptr(false)})
		require.NotNil(t, got)
		assert.False(t, *got.SupportsUsageInStreaming)
	})

	t.Run("result_carries_one_spelling", func(t *testing.T) {
		got := mergeCompat(&Compat{SupportsStreamUsage: ptr(true)},
			&Compat{SupportsStreamUsage: ptr(false)})
		require.NotNil(t, got)
		assert.Nil(t, got.SupportsStreamUsage)
		assert.False(t, *got.SupportsUsageInStreaming)
	})

	t.Run("block_with_both_spellings_keeps_canonical", func(t *testing.T) {
		got := mergeCompat(&Compat{SupportsStore: ptr(true)},
			&Compat{SupportsStreamUsage: ptr(true), SupportsUsageInStreaming: ptr(false)})
		require.NotNil(t, got)
		assert.False(t, *got.SupportsUsageInStreaming)
		assert.Nil(t, got.SupportsStreamUsage)
	})

	t.Run("budget_alias_promotes_and_collapses", func(t *testing.T) {
		got := mergeCompat(&Compat{ThinkingTokenBudgetField: ptr("other")},
			&Compat{SupportsThinkingTokenBudget: ptr(true)})
		require.NotNil(t, got)
		assert.Nil(t, got.SupportsThinkingTokenBudget)
		assert.Equal(t, fieldThinkingTokenBudget, *got.ThinkingTokenBudgetField)

		cleared := mergeCompat(&Compat{ThinkingTokenBudgetField: ptr("other")},
			&Compat{SupportsThinkingTokenBudget: ptr(false)})
		require.NotNil(t, cleared)
		assert.Empty(t, *cleared.ThinkingTokenBudgetField) // an explicit off
	})
}

func TestDialectUnmarshalText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected Dialect
	}{
		{"anthropic_messages", "anthropic-messages", DialectAnthropic},
		{"openai_responses", "openai-responses", DialectOpenAIResponses},
		{"openai_completions", "openai-completions", DialectOpenAICompletions},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got Dialect
			require.NoError(t, got.UnmarshalText([]byte(tc.input)))
			assert.Equal(t, tc.expected, got)
			assert.Equal(t, tc.input, got.String())
		})
	}

	t.Run("anthropic_alias_resolves", func(t *testing.T) {
		var got Dialect
		require.NoError(t, got.UnmarshalText([]byte("anthropic")))
		assert.Equal(t, DialectAnthropic, got)
	})

	t.Run("unsupported_is_not_an_error", func(t *testing.T) {
		// some configs name protocols ajent cannot speak. Failing on one would cost
		// the user every other provider in the file.
		var got Dialect
		require.NoError(t, got.UnmarshalText([]byte("google-generative-ai")))
		assert.Equal(t, DialectUnknown, got)
	})
}

func TestFlavorUnmarshalText(t *testing.T) {
	t.Parallel()

	t.Run("known_name", func(t *testing.T) {
		var got Flavor
		require.NoError(t, got.UnmarshalText([]byte("lmstudio")))
		assert.Equal(t, FlavorLMStudio, got)
		assert.Equal(t, "lmstudio", got.String())
	})

	t.Run("unknown_is_not_an_error", func(t *testing.T) {
		var got Flavor
		require.NoError(t, got.UnmarshalText([]byte("bogus")))
		assert.Equal(t, FlavorUnknown, got)
	})
}

func TestCompatWarnings(t *testing.T) {
	t.Parallel()

	t.Run("nil_compat_warns_nothing", func(t *testing.T) {
		assert.Empty(t, compatWarnings(nil, DialectOpenAICompletions))
	})

	t.Run("unknown_thinking_format_names_the_value", func(t *testing.T) {
		w := compatWarnings(&Compat{ThinkingFormat: ptr("bogus")}, DialectOpenAICompletions)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], "thinkingFormat \"bogus\" is not supported")
	})

	t.Run("known_thinking_format_does_not_warn", func(t *testing.T) {
		w := compatWarnings(&Compat{ThinkingFormat: ptr("deepseek")}, DialectOpenAICompletions)
		assert.Empty(t, w)
	})

	t.Run("anthropic_tagged_field_ignored_by_compat_dialect", func(t *testing.T) {
		w := compatWarnings(&Compat{ForceAdaptiveThinking: ptr(true)}, DialectOpenAICompletions)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], "forceAdaptiveThinking")
	})

	t.Run("anthropic_tagged_field_accepted_by_anthropic_messages", func(t *testing.T) {
		w := compatWarnings(&Compat{ForceAdaptiveThinking: ptr(true)}, DialectAnthropic)
		assert.Empty(t, w)
	})

	// max_completion_tokens is what routes a responses model onto the chat-completions
	// fallback (usesCompatBody), so both openai dialects must accept it
	t.Run("responses_honors_the_fallback_selector", func(t *testing.T) {
		c := &Compat{MaxTokensField: ptr(fieldMaxCompletion)}
		assert.Empty(t, compatWarnings(c, DialectOpenAICompletions))
		assert.Empty(t, compatWarnings(c, DialectOpenAIResponses))
	})

	t.Run("responses_non_fallback_value_warns", func(t *testing.T) {
		w := compatWarnings(&Compat{MaxTokensField: ptr(fieldMaxTokens)}, DialectOpenAIResponses)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], `unless set to "max_completion_tokens"`)
	})

	t.Run("completions_prompt_cache_opt_in", func(t *testing.T) {
		w := compatWarnings(&Compat{SupportsExplicitPromptCache: ptr(true)}, DialectOpenAICompletions)
		assert.Empty(t, w)
	})

	t.Run("anthropic_still_warns_on_openai_fields", func(t *testing.T) {
		w := compatWarnings(&Compat{MaxTokensField: ptr(fieldMaxCompletion),
			SupportsExplicitPromptCache: ptr(true)}, DialectAnthropic)
		require.Len(t, w, 2)
		assert.Contains(t, w[0], `"maxTokensField" is ignored by dialect anthropic-messages`)
		assert.Contains(t, w[1], `"supportsExplicitPromptCacheMode" is ignored by dialect anthropic-messages`)
	})

	t.Run("both_stream_usage_spellings_warn", func(t *testing.T) {
		w := compatWarnings(&Compat{SupportsStreamUsage: ptr(true), SupportsUsageInStreaming: ptr(false)},
			DialectOpenAICompletions)
		assert.Len(t, w, 1)
		assert.Contains(t, w[0], "supportsUsageInStreaming wins")
	})

	t.Run("both_budget_spellings_warn", func(t *testing.T) {
		w := compatWarnings(&Compat{SupportsThinkingTokenBudget: ptr(true),
			ThinkingTokenBudgetField: ptr(fieldThinkingTokenBudget)}, DialectOpenAICompletions)
		assert.Len(t, w, 1)
		assert.Contains(t, w[0], "thinkingTokenBudgetField wins")
	})

	t.Run("single_spelling_does_not_warn", func(t *testing.T) {
		w := compatWarnings(&Compat{SupportsStreamUsage: ptr(true)}, DialectOpenAICompletions)
		assert.Empty(t, w)
	})
}
