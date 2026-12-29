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
		assert.Nil(t, over.SupportsUsageInStreaming) // the merge works on a copy
	})

	t.Run("later_layer_wins_field_by_field", func(t *testing.T) {
		// blocks arrive canonical, so whichever layer speaks last wins regardless
		// of which spelling it used: the edge collapsed the alias already
		got := mergeCompat(&config.Compat{SupportsUsageInStreaming: ptr(true)},
			&config.Compat{SupportsUsageInStreaming: ptr(false)})
		require.NotNil(t, got)
		assert.False(t, *got.SupportsUsageInStreaming)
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

	t.Run("user_tail_is_completions_only", func(t *testing.T) {
		// the pass is the opener's mirror, so it carries the same dialect scope
		c := &config.Compat{RequiresUserTail: ptr(true)}
		assert.Empty(t, compatWarnings(c, llm.DialectOpenAICompletions, llm.ThinkingNone))
		w := compatWarnings(c, llm.DialectAnthropic, llm.ThinkingNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], `"requiresUserTail" is ignored by dialect anthropic-messages`)
	})

	t.Run("both_stream_usage_spellings_warn", func(t *testing.T) {
		w := compatWarnings(&config.Compat{SupportsStreamUsage: ptr(true), SupportsUsageInStreaming: ptr(false)},
			llm.DialectOpenAICompletions, llm.ThinkingNone)
		assert.Empty(t, w) // the conflict is the edge canonicalisation's to report
	})

	t.Run("both_budget_spellings_warn", func(t *testing.T) {
		w := compatWarnings(&config.Compat{SupportsThinkingTokenBudget: ptr(true),
			ThinkingTokenBudgetField: ptr(llm.FieldThinkingTokenBudget)}, llm.DialectOpenAICompletions, llm.ThinkingNone)
		assert.Empty(t, w) // the conflict is the edge canonicalisation's to report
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

	t.Run("mistral_knobs_scope_to_their_dialect", func(t *testing.T) {
		// supportsMidConvoSystemMessages folds on every dialect
		system := &config.Compat{SupportsMidConvoSystemMessages: ptr(true)}
		for _, d := range []llm.Dialect{llm.DialectMistralConversations, llm.DialectOpenAICompletions,
			llm.DialectOpenAIResponses, llm.DialectAnthropic} {
			assert.Empty(t, compatWarnings(system, d, llm.ThinkingNone), d.String())
		}
		// the strict knob reaches mistral beside the two openai dialects
		strict := &config.Compat{SupportsStrictMode: ptr(true)}
		assert.Empty(t, compatWarnings(strict, llm.DialectMistralConversations, llm.ThinkingNone))
		w := compatWarnings(strict, llm.DialectAnthropic, llm.ThinkingNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], `"supportsStrictMode" is ignored by dialect anthropic-messages`)

		// struct order
		c := &config.Compat{SupportsMidConvoEffort: ptr(true), SupportsMidConvoToolChanges: ptr(true),
			PromptCacheKeyMode: ptr("disabled"), RequiresToolsWithToolHistory: ptr(true),
			RequiresNonNullAssistantContent: ptr(true),
			AllowedFallbackModels:           []config.FallbackModel{{Model: "a"}}}
		w = compatWarnings(c, llm.DialectMistralConversations, llm.ThinkingNone)
		require.Len(t, w, 6)
		assert.Contains(t, w[0], `"requiresNonNullAssistantContent" is ignored by dialect mistral-conversations`)
		assert.Contains(t, w[1], `"requiresToolsWithToolHistory" is ignored by dialect mistral-conversations`)
		assert.Contains(t, w[2], `"promptCacheKeyMode" is ignored by dialect mistral-conversations`)
		assert.Contains(t, w[3], `"supportsMidConvoEffort" is ignored by dialect mistral-conversations`)
		assert.Contains(t, w[4], `"supportsMidConvoToolChanges" is ignored by dialect mistral-conversations`)
		assert.Contains(t, w[5], `"allowedFallbackModels" is ignored by dialect mistral-conversations`)
		// each dialect accepts the block that names it
		assert.Empty(t, compatWarnings(&config.Compat{RequiresNonNullAssistantContent: ptr(true),
			RequiresToolsWithToolHistory: ptr(true),
			PromptCacheKeyMode:           ptr("disabled")},
			llm.DialectOpenAICompletions, llm.ThinkingNone))
		assert.Empty(t, compatWarnings(&config.Compat{PromptCacheKeyMode: ptr("auto")},
			llm.DialectOpenAIResponses, llm.ThinkingNone))
		assert.Empty(t, compatWarnings(&config.Compat{SupportsMidConvoEffort: ptr(true),
			SupportsMidConvoToolChanges: ptr(true),
			AllowedFallbackModels:       []config.FallbackModel{{Model: "a"}}},
			llm.DialectAnthropic, llm.ThinkingNone))
	})

	t.Run("unknown_prompt_cache_key_mode", func(t *testing.T) {
		w := compatWarnings(&config.Compat{PromptCacheKeyMode: ptr("sometimes")}, llm.DialectOpenAICompletions, llm.ThinkingNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], `promptCacheKeyMode "sometimes" is not supported, auto is used`)
	})

	t.Run("fallbacks_over_cap_or_unnamed", func(t *testing.T) {
		// only named targets reach the wire, so three named and one blank is under the cap
		c := &config.Compat{AllowedFallbackModels: []config.FallbackModel{
			{Model: "a"}, {Model: "b"}, {Model: "c"}, {},
		}}
		w := compatWarnings(c, llm.DialectAnthropic, llm.ThinkingNone)
		require.Len(t, w, 1)
		assert.Contains(t, w[0], "allowedFallbackModels has an entry without a model")

		c = &config.Compat{AllowedFallbackModels: []config.FallbackModel{
			{Model: "a"}, {Model: "b"}, {Model: "c"}, {Model: "d"}, {},
		}}
		w = compatWarnings(c, llm.DialectAnthropic, llm.ThinkingNone)
		require.Len(t, w, 2)
		assert.Contains(t, w[0], "allowedFallbackModels lists 4 models, anthropic accepts 3")
		assert.Contains(t, w[1], "allowedFallbackModels has an entry without a model")
		assert.Empty(t, compatWarnings(&config.Compat{AllowedFallbackModels: []config.FallbackModel{{Model: "a"}}},
			llm.DialectAnthropic, llm.ThinkingNone))
	})

	t.Run("mid_convo_knobs_need_system_messages", func(t *testing.T) {
		// the two anthropic knobs ride system messages the model must accept in place
		base := &config.Compat{SupportsMidConvoSystemMessages: ptr(true)}
		model := &config.Compat{SupportsMidConvoEffort: ptr(true),
			SupportsMidConvoToolChanges: ptr(true)}
		assert.Empty(t, midConvoNeedsWarnings(mergeCompat(base, model))) // the provider layer satisfies it
		w := midConvoNeedsWarnings(model)
		require.Len(t, w, 2)
		assert.Contains(t, w[0], "supportsMidConvoEffort needs supportsMidConvoSystemMessages")
		assert.Contains(t, w[1], "supportsMidConvoToolChanges needs supportsMidConvoSystemMessages")
		// a provider-level yes does not survive a model-level no
		w = midConvoNeedsWarnings(mergeCompat(base, mergeCompat(model,
			&config.Compat{SupportsMidConvoSystemMessages: ptr(false)})))
		require.Len(t, w, 2)
		assert.Nil(t, midConvoNeedsWarnings(nil))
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
