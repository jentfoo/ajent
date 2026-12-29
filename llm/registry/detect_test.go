package registry

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

func TestDetectCompat(t *testing.T) {
	t.Parallel()

	type want struct {
		thinking       string // expected llm.ThinkingFormat, "" means don't care
		maxTokensField string // expected MaxTokensField, "" means don't care
		supportsStore  bool   // every matched provider gets a non-nil SupportsStore
		reasonsContent bool   // deepseek maps reasoning onto the dedicated content field
	}
	tests := []struct {
		name     string
		provider string
		baseURL  string
		want     want
	}{
		{"deepseek", "deepseek", "", want{thinking: "deepseek",
			maxTokensField: llm.FieldMaxTokens, reasonsContent: true}},
		{"deepseek_base_url", "custom", "https://api.deepseek.com",
			want{thinking: "deepseek", reasonsContent: true}},
		{"zai", "zai", "", want{thinking: "zai", maxTokensField: llm.FieldMaxTokens}},
		{"together", "together", "", want{thinking: "together",
			maxTokensField: llm.FieldMaxTokens}},
		{"ant_ling", "ant-ling", "", want{maxTokensField: llm.FieldMaxTokens}},
		{"openrouter", "openrouter", "", want{thinking: "openrouter", maxTokensField: llm.FieldMaxCompletion,
			supportsStore: true}},
		{"openai", "openai", "", want{thinking: "openai", maxTokensField: llm.FieldMaxCompletion,
			supportsStore: true}},
		{"moonshot", "moonshotai", "", want{maxTokensField: llm.FieldMaxTokens}},
		{"nvidia", "nvidia", "", want{maxTokensField: llm.FieldMaxTokens}},
		{"cerebras", "cerebras", "", want{}},
		{"grok", "xai", "", want{}},
		{"chutes_base_url", "custom", "https://api.chutes.ai/v1",
			want{maxTokensField: llm.FieldMaxTokens}},
		{"opencode", "opencode", "", want{maxTokensField: llm.FieldMaxTokens}},
	}
	t.Run("opencode_sets_reasoning_content_field", func(t *testing.T) {
		got := detectCompat("opencode", "https://api.opencode.ai/v1", "")
		require.NotNil(t, got.ReasoningContentField)
		assert.Equal(t, llm.FieldReasoningContent, *got.ReasoningContentField)

		// and the base-URL spelling agrees with the provider name
		byBase := detectCompat("custom", "https://opencode.ai", "")
		require.NotNil(t, byBase.ReasoningContentField)
		assert.Equal(t, llm.FieldReasoningContent, *byBase.ReasoningContentField)
	})

	t.Run("opencode_requires_its_session_header", func(t *testing.T) {
		// the gateway refuses a request without x-opencode-session, so detection
		// turns the header on under the spelling the wire reads on every dialect
		for _, provider := range []string{"opencode", "opencode-go"} {
			got := detectCompat(provider, "", "")
			require.NotNil(t, got.SendSessionAffinityHeaders, provider)
			assert.True(t, *got.SendSessionAffinityHeaders, provider)
			require.NotNil(t, got.SessionAffinityFormat, provider)
			assert.Equal(t, llm.AffinityOpenCode, *got.SessionAffinityFormat, provider)
		}
		byBase := detectCompat("custom", "https://opencode.ai/inference/go/openai/v1", "")
		assert.Equal(t, llm.AffinityOpenCode, *byBase.SessionAffinityFormat)

		// every other family leaves the header to the flavor
		assert.Nil(t, detectCompat("deepseek", "", "").SendSessionAffinityHeaders)
	})

	t.Run("cache_format_keys_on_literal_provider_not_base_url", func(t *testing.T) {
		// an openrouter base URL alone must not imply the anthropic cache format
		got := detectCompat("custom", "https://openrouter.ai/api/v1", "anthropic/claude-opus-4")
		assert.Nil(t, got.CacheControlFormat)

		named := detectCompat("openrouter", "", "anthropic/claude-opus-4")
		require.NotNil(t, named.CacheControlFormat)
		assert.Equal(t, "anthropic", *named.CacheControlFormat)
	})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := detectCompat(tc.provider, tc.baseURL, "")

			// nils here would be a regression
			require.NotNil(t, got.ThinkingFormat)
			if tc.want.thinking != "" {
				assert.Equal(t, tc.want.thinking, *got.ThinkingFormat)
			}
			require.NotNil(t, got.MaxTokensField)
			if tc.want.maxTokensField != "" {
				assert.Equal(t, tc.want.maxTokensField, *got.MaxTokensField)
			}
			require.NotNil(t, got.SupportsStore)
			assert.Equal(t, tc.want.supportsStore, *got.SupportsStore)

			// only deepseek maps reasoning onto the dedicated content field
			assert.Equal(t, tc.want.reasonsContent, *got.RequiresReasoningContent)
		})
	}

	t.Run("mixed_case_matches_lowercase_spelling", func(t *testing.T) {
		for _, tc := range []struct{ name, provider, baseURL string }{
			{"deepseek_url", "custom", "https://Api.DeepSeek.Com/v1"},
			{"together_url", "custom", "https://API.Together.XYZ/v1"},
			{"openrouter_url", "custom", "https://OpenRouter.AI/api/v1"},
			{"chutes_url", "custom", "https://Chutes.Ai/v1"},
			{"grok_name", "XAI", ""},
			{"deepseek_name", "DeepSeek", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := detectCompat(tc.provider, tc.baseURL, "")
				lower := detectCompat(strings.ToLower(tc.provider), strings.ToLower(tc.baseURL), "")
				assert.Equal(t, lower, got)
				assert.NotEqual(t, config.Compat{}, got)
			})
		}
	})

	t.Run("unmatched_provider_is_sparse", func(t *testing.T) {
		var zero config.Compat
		assert.Equal(t, zero, detectCompat("lmstudio", "http://localhost:1234/v1", ""))
		assert.Equal(t, zero, detectCompat("myproxy", "", ""))
	})

	t.Run("detection_never_enables_reasoning", func(t *testing.T) {
		// a deepseek provider still needs "reasoning": true to actually reason
		base := flavorDefaults[llm.FlavorGeneric].caps
		detected := detectCompat("deepseek", "https://api.deepseek.com", "")
		assert.False(t, applyCompat(base, &detected).Reasoning)
	})

	t.Run("stream_usage_left_to_the_flavor_baseline", func(t *testing.T) {
		// usage is baseline-on everywhere, so detection has nothing to say about it
		got := detectCompat("deepseek", "https://api.deepseek.com", "")
		assert.Nil(t, got.SupportsStreamUsage)
		assert.Nil(t, got.SupportsUsageInStreaming)
	})
}
