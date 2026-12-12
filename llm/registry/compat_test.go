package registry

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

func TestMergeCompat(t *testing.T) {
	t.Parallel()

	base := &config.Compat{SupportsStore: ptr(true), SupportsImages: ptr(true), MaxTokensField: ptr("max_tokens")}

	t.Run("nil_over_returns_base", func(t *testing.T) {
		assert.Equal(t, base, mergeCompat(base, nil))
	})

	t.Run("nil_base_returns_over", func(t *testing.T) {
		over := &config.Compat{SupportsStore: ptr(false)}
		assert.Equal(t, over, mergeCompat(nil, over))
	})

	t.Run("set_fields_win_field_by_field", func(t *testing.T) {
		got := mergeCompat(base, &config.Compat{SupportsImages: ptr(false), SupportsToolChoice: ptr(true)})
		require.NotNil(t, got)
		assert.True(t, *got.SupportsStore)                 // untouched
		assert.False(t, *got.SupportsImages)               // explicit false wins over true
		assert.True(t, *got.SupportsToolChoice)            // added
		assert.Equal(t, "max_tokens", *got.MaxTokensField) // untouched string
	})

	t.Run("does_not_mutate_either_side", func(t *testing.T) {
		over := &config.Compat{SupportsStore: ptr(false)}
		_ = mergeCompat(base, over)
		assert.True(t, *base.SupportsStore)
		assert.Nil(t, over.SupportsUsageInStreaming) // promotion works on a copy
	})

	t.Run("alias_write_beats_base_canonical", func(t *testing.T) {
		// the bug: a later layer's opt-out lost to the base's canonical true
		got := mergeCompat(&config.Compat{SupportsUsageInStreaming: ptr(true)},
			&config.Compat{SupportsStreamUsage: ptr(false)})
		require.NotNil(t, got)
		assert.False(t, *got.SupportsUsageInStreaming)
	})

	t.Run("canonical_write_beats_base_alias", func(t *testing.T) {
		got := mergeCompat(&config.Compat{SupportsStreamUsage: ptr(true)},
			&config.Compat{SupportsUsageInStreaming: ptr(false)})
		require.NotNil(t, got)
		assert.False(t, *got.SupportsUsageInStreaming)
	})

	t.Run("result_carries_one_spelling", func(t *testing.T) {
		got := mergeCompat(&config.Compat{SupportsStreamUsage: ptr(true)},
			&config.Compat{SupportsStreamUsage: ptr(false)})
		require.NotNil(t, got)
		assert.Nil(t, got.SupportsStreamUsage)
		assert.False(t, *got.SupportsUsageInStreaming)
	})

	t.Run("block_with_both_spellings_keeps_canonical", func(t *testing.T) {
		got := mergeCompat(&config.Compat{SupportsStore: ptr(true)},
			&config.Compat{SupportsStreamUsage: ptr(true), SupportsUsageInStreaming: ptr(false)})
		require.NotNil(t, got)
		assert.False(t, *got.SupportsUsageInStreaming)
		assert.Nil(t, got.SupportsStreamUsage)
	})

	t.Run("budget_alias_promotes_and_collapses", func(t *testing.T) {
		got := mergeCompat(&config.Compat{ThinkingTokenBudgetField: ptr("other")},
			&config.Compat{SupportsThinkingTokenBudget: ptr(true)})
		require.NotNil(t, got)
		assert.Nil(t, got.SupportsThinkingTokenBudget)
		assert.Equal(t, llm.FieldThinkingTokenBudget, *got.ThinkingTokenBudgetField)

		cleared := mergeCompat(&config.Compat{ThinkingTokenBudgetField: ptr("other")},
			&config.Compat{SupportsThinkingTokenBudget: ptr(false)})
		require.NotNil(t, cleared)
		assert.Empty(t, *cleared.ThinkingTokenBudgetField) // an explicit off
	})
}

func TestCompatWarnings(t *testing.T) {
	t.Parallel()

	t.Run("nil_compat_warns_nothing", func(t *testing.T) {
		assert.Empty(t, compatWarnings(nil, llm.DialectOpenAICompletions, llm.ThinkingNone))
	})

	t.Run("unknown_thinking_format_names_the_value", func(t *testing.T) {
		w := compatWarnings(&config.Compat{ThinkingFormat: ptr("bogus")}, llm.DialectOpenAICompletions, llm.ThinkingNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], "thinkingFormat \"bogus\" is not supported")
	})

	t.Run("known_thinking_format_does_not_warn", func(t *testing.T) {
		w := compatWarnings(&config.Compat{ThinkingFormat: ptr("deepseek")}, llm.DialectOpenAICompletions, llm.ThinkingNone)
		assert.Empty(t, w)
	})

	t.Run("anthropic_tagged_field_ignored_by_compat_dialect", func(t *testing.T) {
		w := compatWarnings(&config.Compat{ForceAdaptiveThinking: ptr(true)}, llm.DialectOpenAICompletions, llm.ThinkingNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], "forceAdaptiveThinking")
	})

	t.Run("anthropic_tagged_field_accepted_by_anthropic_messages", func(t *testing.T) {
		w := compatWarnings(&config.Compat{ForceAdaptiveThinking: ptr(true)}, llm.DialectAnthropic, llm.ThinkingNone)
		assert.Empty(t, w)
	})

	// max_completion_tokens is what routes a responses model onto the chat-completions
	// fallback (usesCompatBody), so both openai dialects must accept it
	t.Run("responses_honors_the_fallback_selector", func(t *testing.T) {
		c := &config.Compat{MaxTokensField: ptr(llm.FieldMaxCompletion)}
		assert.Empty(t, compatWarnings(c, llm.DialectOpenAICompletions, llm.ThinkingNone))
		assert.Empty(t, compatWarnings(c, llm.DialectOpenAIResponses, llm.ThinkingNone))
	})

	t.Run("responses_non_fallback_value_warns", func(t *testing.T) {
		w := compatWarnings(&config.Compat{MaxTokensField: ptr(llm.FieldMaxTokens)}, llm.DialectOpenAIResponses, llm.ThinkingNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], `unless set to "max_completion_tokens"`)
	})

	t.Run("completions_prompt_cache_opt_in", func(t *testing.T) {
		w := compatWarnings(&config.Compat{SupportsExplicitPromptCache: ptr(true)}, llm.DialectOpenAICompletions, llm.ThinkingNone)
		assert.Empty(t, w)
	})

	t.Run("anthropic_still_warns_on_openai_fields", func(t *testing.T) {
		w := compatWarnings(&config.Compat{MaxTokensField: ptr(llm.FieldMaxCompletion),
			SupportsExplicitPromptCache: ptr(true)}, llm.DialectAnthropic, llm.ThinkingNone)
		require.Len(t, w, 2)
		assert.Contains(t, w[0], `"maxTokensField" is ignored by dialect anthropic-messages`)
		assert.Contains(t, w[1], `"supportsExplicitPromptCacheMode" is ignored by dialect anthropic-messages`)
	})

	t.Run("both_stream_usage_spellings_warn", func(t *testing.T) {
		w := compatWarnings(&config.Compat{SupportsStreamUsage: ptr(true), SupportsUsageInStreaming: ptr(false)},
			llm.DialectOpenAICompletions, llm.ThinkingNone)
		assert.Len(t, w, 1)
		assert.Contains(t, w[0], "supportsUsageInStreaming wins")
	})

	t.Run("both_budget_spellings_warn", func(t *testing.T) {
		w := compatWarnings(&config.Compat{SupportsThinkingTokenBudget: ptr(true),
			ThinkingTokenBudgetField: ptr(llm.FieldThinkingTokenBudget)}, llm.DialectOpenAICompletions, llm.ThinkingNone)
		assert.Len(t, w, 1)
		assert.Contains(t, w[0], "thinkingTokenBudgetField wins")
	})

	t.Run("single_spelling_does_not_warn", func(t *testing.T) {
		w := compatWarnings(&config.Compat{SupportsStreamUsage: ptr(true)}, llm.DialectOpenAICompletions, llm.ThinkingNone)
		assert.Empty(t, w)
	})

	t.Run("kwargs_on_anthropic_warn_and_send_nothing", func(t *testing.T) {
		// the dialect tag covers it: nothing reaches any anthropic body
		w := compatWarnings(&config.Compat{
			ChatTemplateKwargs: map[string]json.RawMessage{"enable_thinking": json.RawMessage(`true`)},
		}, llm.DialectAnthropic, llm.ThinkingNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], `"chatTemplateKwargs" is ignored by dialect anthropic-messages`)
	})

	t.Run("args_outside_baseten_warn", func(t *testing.T) {
		// baseten is the only thinking format that reads chat_template_args
		w := compatWarnings(&config.Compat{
			ThinkingFormat:   ptr("deepseek"),
			ChatTemplateArgs: map[string]json.RawMessage{"depth": json.RawMessage(`2`)},
		}, llm.DialectOpenAICompletions, llm.ThinkingDeepSeek)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], `"chatTemplateArgs" is ignored unless thinkingFormat is baseten`)
	})

	t.Run("args_under_baseten_do_not_warn", func(t *testing.T) {
		w := compatWarnings(&config.Compat{
			ThinkingFormat:   ptr("baseten"),
			ChatTemplateArgs: map[string]json.RawMessage{"depth": json.RawMessage(`2`)},
		}, llm.DialectOpenAICompletions, llm.ThinkingBaseten)
		assert.Empty(t, w)
	})
}
