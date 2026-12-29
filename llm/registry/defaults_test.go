package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

func TestFlavorFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		key      string
		cfg      config.ProviderConfig
		expected llm.Flavor
	}{
		{"key_names_a_known_flavor", "lmstudio", config.ProviderConfig{}, llm.FlavorLMStudio},
		{"anthropic_key", "anthropic", config.ProviderConfig{}, llm.FlavorAnthropic},
		{"llamacpp_key", "llamacpp", config.ProviderConfig{}, llm.FlavorLlamaCpp},
		{"zai_key", "zai", config.ProviderConfig{}, llm.FlavorZAI},
		{"deepseek_key", "deepseek", config.ProviderConfig{}, llm.FlavorDeepSeek},
		{"unknown_key_is_generic", "myproxy", config.ProviderConfig{}, llm.FlavorGeneric},
		{"explicit_flavor_wins", "myproxy", config.ProviderConfig{Flavor: llm.FlavorOpenRouter}, llm.FlavorOpenRouter},
		{"explicit_beats_a_matching_key", "lmstudio", config.ProviderConfig{Flavor: llm.FlavorGeneric}, llm.FlavorGeneric},
		{"vercel_gateway_key", "vercel-ai-gateway", config.ProviderConfig{}, llm.FlavorVercelGateway},
		{"opencode_go_key", "opencode-go", config.ProviderConfig{}, llm.FlavorOpenCodeGo},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, flavorFor(tc.key, tc.cfg))
		})
	}
}

func TestResolveCaps(t *testing.T) {
	t.Parallel()

	base := flavorDefaults[llm.FlavorLMStudio].caps

	t.Run("defaults_pass_through_untouched", func(t *testing.T) {
		assert.Equal(t, base, resolveCaps(base, nil, nil))
	})

	t.Run("provider_layer_applies", func(t *testing.T) {
		got := resolveCaps(base, &config.Compat{SupportsToolChoice: ptr(false)}, nil)
		assert.False(t, got.ToolChoice)
		assert.True(t, got.Temperature) // untouched
	})

	t.Run("model_layer_beats_provider", func(t *testing.T) {
		got := resolveCaps(base,
			&config.Compat{MaxTokensField: ptr(llm.FieldMaxCompletion)},
			&config.Compat{MaxTokensField: ptr(llm.FieldMaxTokens)})
		assert.Equal(t, llm.FieldMaxTokens, got.MaxTokensField)
	})

	t.Run("explicit_false_is_distinct_from_unset", func(t *testing.T) {
		unset := resolveCaps(base, &config.Compat{}, nil)
		assert.True(t, unset.Temperature)

		explicit := resolveCaps(base, &config.Compat{SupportsTemperature: ptr(false)}, nil)
		assert.False(t, explicit.Temperature)
	})

	t.Run("thinking_format_selects_the_encoding", func(t *testing.T) {
		tests := []struct {
			format   string
			expected llm.ThinkingFormat
		}{
			{"anthropic", llm.ThinkingAnthropic},
			{"openai", llm.ThinkingOpenAI},
			{"reasoning_effort", llm.ThinkingOpenAI},
			{"openrouter", llm.ThinkingOpenRouter},
			{"qwen-chat-template", llm.ThinkingQwenChatTemplate},
			{"together", llm.ThinkingTogether},
			{"deepseek", llm.ThinkingDeepSeek},
			{"none", llm.ThinkingNone},
		}
		for _, tc := range tests {
			t.Run(tc.format, func(t *testing.T) {
				got := resolveCaps(base, nil, &config.Compat{ThinkingFormat: ptr(tc.format)})
				assert.Equal(t, tc.expected, got.Thinking)
			})
		}
	})

	t.Run("unknown_thinking_format_leaves_the_encoding", func(t *testing.T) {
		got := resolveCaps(base, nil, &config.Compat{ThinkingFormat: ptr("invented")})
		assert.Equal(t, base.Thinking, got.Thinking)
	})

	t.Run("supports_reasoning_effort_is_a_gate_not_a_clobber", func(t *testing.T) {
		// the clobber bug: supportsReasoningEffort must not overwrite thinkingFormat
		got := resolveCaps(base, nil, &config.Compat{
			ThinkingFormat:          ptr("deepseek"),
			SupportsReasoningEffort: ptr(true),
		})
		assert.Equal(t, llm.ThinkingDeepSeek, got.Thinking)
		assert.True(t, got.SupportsReasoningEffort)
	})

	t.Run("custom_think_tags", func(t *testing.T) {
		got := resolveCaps(base, nil, &config.Compat{ThinkTags: []string{"<reasoning>", "</reasoning>"}})
		assert.Equal(t, "<reasoning>", got.ThinkOpen)
		assert.Equal(t, "</reasoning>", got.ThinkClose)
	})

	t.Run("malformed_think_tags_ignored", func(t *testing.T) {
		got := resolveCaps(base, nil, &config.Compat{ThinkTags: []string{"<only>"}})
		assert.Equal(t, llm.ThinkOpenTag, got.ThinkOpen)
	})

	t.Run("tokenizer_override", func(t *testing.T) {
		got := resolveCaps(base, nil, &config.Compat{Tokenizer: ptr("remote_tokenize")})
		assert.Equal(t, llm.TokenizerRemoteTokenize, got.Tokenizer)
	})

	t.Run("long_cache_retention_flag", func(t *testing.T) {
		// an existing models.json carries this, so it must be recognized not warned about
		got := resolveCaps(base, nil, &config.Compat{SupportsLongCache: ptr(true)})
		assert.True(t, got.LongCache)
	})

	t.Run("reasoning_content_replay_flag", func(t *testing.T) {
		got := resolveCaps(base, nil, &config.Compat{RequiresReasoningContent: ptr(true)})
		assert.True(t, got.ReplayReasoning)
	})

	t.Run("requires_user_opener_overrides", func(t *testing.T) {
		on := resolveCaps(flavorDefaults[llm.FlavorGeneric].caps, nil, &config.Compat{RequiresUserOpener: ptr(true)})
		assert.True(t, on.RequiresUserOpener)
		off := resolveCaps(base, nil, &config.Compat{RequiresUserOpener: ptr(false)})
		assert.False(t, off.RequiresUserOpener) // explicit false clears the flavor default
	})

	t.Run("requires_user_tail_lifts", func(t *testing.T) {
		// off on every flavor by default, since the nudge is a turn the model sees
		assert.False(t, resolveCaps(base, nil, &config.Compat{}).RequiresUserTail)
		assert.True(t, resolveCaps(base, nil, &config.Compat{RequiresUserTail: ptr(true)}).RequiresUserTail)
	})

	t.Run("stream_usage_resolution", func(t *testing.T) {
		// blocks arrive canonical: the edge collapsed the alias spellings, so
		// resolveCaps reads the canonical field alone
		tests := []struct {
			name      string
			canonical *bool // supportsUsageInStreaming
			expected  bool
		}{
			{"unset_keeps_base", nil, base.StreamUsage},
			{"true_sets", ptr(true), true},
			{"false_clears", ptr(false), false},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got := resolveCaps(base, nil, &config.Compat{SupportsUsageInStreaming: tc.canonical})
				assert.Equal(t, tc.expected, got.StreamUsage)
			})
		}
	})

	t.Run("completions_body_knobs_lift", func(t *testing.T) {
		// off on every flavor by default
		got := resolveCaps(base, nil, &config.Compat{})
		assert.False(t, got.RequiresNonNullAssistantContent)
		assert.False(t, got.RequiresToolsWithToolHistory)

		got = resolveCaps(base, nil, &config.Compat{RequiresNonNullAssistantContent: ptr(true),
			RequiresToolsWithToolHistory: ptr(true)})
		assert.True(t, got.RequiresNonNullAssistantContent)
		assert.True(t, got.RequiresToolsWithToolHistory)
	})

	t.Run("prompt_cache_key_mode_resolution", func(t *testing.T) {
		assert.Equal(t, llm.PromptCacheKeyAuto, resolveCaps(base, nil, &config.Compat{}).PromptCacheKeyMode)
		for name, mode := range map[string]llm.PromptCacheKeyMode{
			"auto": llm.PromptCacheKeyAuto, "enabled": llm.PromptCacheKeyEnabled, "disabled": llm.PromptCacheKeyDisabled,
		} {
			got := resolveCaps(base, nil, &config.Compat{PromptCacheKeyMode: ptr(name)}).PromptCacheKeyMode
			assert.Equal(t, mode, got, name)
		}
		// an unknown spelling keeps the default, compatWarnings reports it
		assert.Equal(t, llm.PromptCacheKeyAuto, resolveCaps(base, nil, &config.Compat{PromptCacheKeyMode: ptr("sometimes")}).PromptCacheKeyMode)
	})

	t.Run("anthropic_knobs_lift", func(t *testing.T) {
		got := resolveCaps(base, nil, &config.Compat{})
		assert.False(t, got.SupportsMidConvoEffort)
		assert.False(t, got.SupportsMidConvoToolChanges)
		assert.Nil(t, got.FallbackModels)

		fallbacks := []config.FallbackModel{{Model: "a"}, {}, {Model: "b"}, {Model: "c"}, {Model: "d"}}
		got = resolveCaps(base, nil, &config.Compat{SupportsMidConvoEffort: ptr(true),
			SupportsMidConvoToolChanges: ptr(true),
			AllowedFallbackModels:       fallbacks})
		assert.True(t, got.SupportsMidConvoEffort)
		assert.True(t, got.SupportsMidConvoToolChanges)
		// unnamed entries drop and the API's cap of three applies, in order
		assert.Equal(t, []string{"a", "b", "c"}, got.FallbackModels)

		// an empty list leaves the base alone, like every other unset field
		withFallbacks := base
		withFallbacks.FallbackModels = []string{"kept"}
		got = resolveCaps(withFallbacks, nil, &config.Compat{AllowedFallbackModels: nil})
		assert.Equal(t, []string{"kept"}, got.FallbackModels)
	})
}

func TestResolveModel(t *testing.T) {
	t.Parallel()

	base := flavorDefaults[llm.FlavorLMStudio].caps
	tagCtx := modelContext{
		provider: "lmstudio", dialect: llm.DialectOpenAICompletions,
		baseURL: resolveBaseURL("http://192.168.1.100:1111/v1", flavorDefaults[llm.FlavorLMStudio].baseURL),
	}

	t.Run("copies_declared_fields", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{
			ID: "m1", Name: "llm.Model One", Aliases: []string{"m"},
			ContextWindow: ptr(1000), MaxTokens: ptr(200),
		})
		assert.Equal(t, "lmstudio", got.Provider)
		assert.Equal(t, "m1", got.ID)
		assert.Equal(t, "llm.Model One", got.Name)
		assert.Equal(t, []string{"m"}, got.Aliases)
		assert.Equal(t, 1000, got.ContextWindow)
		assert.Equal(t, 200, got.MaxOutput)
	})

	t.Run("reasoning_true_keeps_the_dialect_default", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil,
			config.ModelConfig{ID: "m1", Reasoning: ptr(true)})
		assert.True(t, got.Caps.Reasoning)
	})

	t.Run("reasoning_false_disables_replay", func(t *testing.T) {
		got := resolveModel(modelContext{provider: "anthropic", dialect: llm.DialectAnthropic},
			flavorDefaults[llm.FlavorAnthropic].caps, nil,
			config.ModelConfig{ID: "m1", Reasoning: ptr(false)})
		assert.False(t, got.Caps.Reasoning)
		assert.False(t, got.Caps.ReasoningReplay)
	})

	t.Run("level_map_carried_onto_caps", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{
			ID: "m1", LevelMap: map[llm.Level]*string{llm.LevelMax: ptr("high"), llm.LevelOff: nil},
		})
		require.NotNil(t, got.Caps.LevelMap[llm.LevelMax])
		assert.Equal(t, "high", *got.Caps.LevelMap[llm.LevelMax])
		assert.Contains(t, got.Caps.LevelMap, llm.LevelOff)
		assert.Nil(t, got.Caps.LevelMap[llm.LevelOff])
	})

	t.Run("thinking_budgets_overlay_the_ladder", func(t *testing.T) {
		reasoning := true
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{
			ID: "m1", Reasoning: &reasoning,
			ThinkingBudgets: map[llm.Level]int{llm.LevelHigh: 5000},
		})
		// the configured rung wins and the rest of the ladder survives
		assert.Equal(t, 5000, got.Caps.Budgets[llm.LevelHigh])
		assert.Contains(t, got.Caps.Budgets, llm.LevelLow) // untouched rungs remain
	})

	t.Run("input_defaults_to_text", func(t *testing.T) {
		got := resolveModel(tagCtx, llm.Capabilities{}, nil, config.ModelConfig{ID: "m1"})
		assert.Equal(t, []llm.Modality{llm.ModalityText}, got.Input)
	})

	t.Run("input_includes_image_when_supported", func(t *testing.T) {
		got := resolveModel(tagCtx, llm.Capabilities{Images: true}, nil, config.ModelConfig{ID: "m1"})
		assert.Equal(t, []llm.Modality{llm.ModalityText, llm.ModalityImage}, got.Input)
	})

	t.Run("declared_input_wins", func(t *testing.T) {
		got := resolveModel(tagCtx, llm.Capabilities{Images: true}, nil,
			config.ModelConfig{ID: "m1", Input: []llm.Modality{llm.ModalityText}})
		assert.Equal(t, []llm.Modality{llm.ModalityText}, got.Input)
	})

	t.Run("declared_image_input_enables_caps", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil,
			config.ModelConfig{ID: "m1", Input: []llm.Modality{llm.ModalityText, llm.ModalityImage}})
		assert.True(t, got.Caps.Images)
	})

	t.Run("declared_text_only_overrides_flavor", func(t *testing.T) {
		got := resolveModel(tagCtx, flavorDefaults[llm.FlavorOpenAI].caps, nil,
			config.ModelConfig{ID: "m1", Input: []llm.Modality{llm.ModalityText}})
		assert.False(t, got.Caps.Images)
	})

	t.Run("declaration_beats_provider_compat", func(t *testing.T) {
		got := resolveModel(tagCtx, base, &config.Compat{SupportsImages: ptr(true)}, config.ModelConfig{
			ID: "m1", Input: []llm.Modality{llm.ModalityText},
		})
		assert.False(t, got.Caps.Images)
	})

	t.Run("per_model_compat_beats_declaration", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{
			ID: "m1", Input: []llm.Modality{llm.ModalityText},
			Compat: &config.Compat{SupportsImages: ptr(true)},
		})
		assert.True(t, got.Caps.Images)
	})

	t.Run("per_model_compat_disables_declaration", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{
			ID: "m1", Input: []llm.Modality{llm.ModalityText, llm.ModalityImage},
			Compat: &config.Compat{SupportsImages: ptr(false)},
		})
		assert.False(t, got.Caps.Images)
		// the declaration still reports what the endpoint accepts
		assert.Equal(t, []llm.Modality{llm.ModalityText, llm.ModalityImage}, got.Input)
	})

	t.Run("per_model_headers_carried_onto_the_model", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{
			ID: "m1", Headers: map[string]string{"X-Org": "acme"},
		})
		assert.Equal(t, map[string]string{"X-Org": "acme"}, got.Headers)
	})

	t.Run("per_model_api_overrides_the_provider", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{ID: "m1", API: llm.DialectAnthropic})
		assert.Equal(t, llm.DialectAnthropic, got.Caps.Dialect)
	})

	t.Run("per_model_base_url_overrides_the_provider", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{ID: "m1", BaseURL: "http://other:9/v1"})
		assert.Equal(t, "http://other:9/v1", got.BaseURL)
	})

	t.Run("base_url_falls_back_to_the_provider", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{ID: "m1"})
		assert.Equal(t, "http://192.168.1.100:1111/v1", got.BaseURL)
	})

	t.Run("sampling_params_fold_into_the_body_escape_hatch", func(t *testing.T) {
		got := resolveModel(tagCtx, base, nil, config.ModelConfig{
			ID: "m1", SamplingParams: map[string]any{"temperature": 0.2, "seed": 7},
		})
		require.NotNil(t, got.Caps.ExtraBody)
		assert.JSONEq(t, `0.2`, string(got.Caps.ExtraBody["temperature"]))
		assert.JSONEq(t, `7`, string(got.Caps.ExtraBody["seed"]))
	})
}

func TestApplyModelDefaults(t *testing.T) {
	t.Parallel()

	base := flavorDefaults[llm.FlavorLMStudio].caps
	ctx := modelContext{provider: "lmstudio", dialect: llm.DialectOpenAICompletions}

	t.Run("id_only_entry_is_complete", func(t *testing.T) {
		got := resolveModel(ctx, base, nil, config.ModelConfig{ID: "llama3.1:8b"})
		assert.Equal(t, "llama3.1:8b", got.Name)
		assert.Equal(t, defaultContextWindow, got.ContextWindow)
		assert.Equal(t, defaultMaxTokens, got.MaxOutput)
		assert.Equal(t, []llm.Modality{llm.ModalityText}, got.Input)
	})

	t.Run("reasoning_defaults_off", func(t *testing.T) {
		// unset reasoning takes the flavor's opinion, which is false when it has none
		got := resolveModel(ctx, llm.Capabilities{}, nil, config.ModelConfig{ID: "m1"})
		assert.False(t, got.Caps.Reasoning)
	})

	t.Run("configured_values_win", func(t *testing.T) {
		got := resolveModel(ctx, base, nil, config.ModelConfig{
			ID: "m1", Name: "llm.Model One", ContextWindow: ptr(400000), MaxTokens: ptr(40000),
		})
		assert.Equal(t, "llm.Model One", got.Name)
		assert.Equal(t, 400000, got.ContextWindow)
		assert.Equal(t, 40000, got.MaxOutput)
	})

	t.Run("discovered_window_beats_the_default", func(t *testing.T) {
		// defaults run after the merge, so a real loaded window is never replaced
		merged, _ := mergeModels(nil, []config.ModelConfig{{ID: "m1", ContextWindow: ptr(8192)}}, nil, config.DiscoverAddNone)
		got := resolveModel(ctx, base, nil, merged[0])
		assert.Equal(t, 8192, got.ContextWindow)
	})

	t.Run("defaulted_max_tokens_caps_the_ladder", func(t *testing.T) {
		got := resolveModel(ctx, base, nil, config.ModelConfig{ID: "m1", Reasoning: ptr(true)})
		assert.Equal(t, defaultMaxTokens-1, got.Caps.Budgets[llm.LevelMax])
	})
}

func TestModelLayering(t *testing.T) {
	t.Parallel()

	providerCompat := &config.Compat{SupportsToolChoice: ptr(true), SupportsStore: ptr(true)}
	discovered := []config.ModelConfig{{
		ID: "m1", Name: "Discovered", ContextWindow: ptr(1000), MaxTokens: ptr(100),
		Compat: &config.Compat{SupportsStore: ptr(false), SupportsImages: ptr(true)},
	}}
	overrides := map[string]config.ModelOverride{"m1": {
		Name: "Overridden", ContextWindow: ptr(2000),
		Compat: &config.Compat{SupportsImages: ptr(false), SupportsPromptCache: ptr(true)},
	}}

	merged, warnings := mergeModels(nil, discovered, overrides, config.DiscoverAddNone)
	require.Len(t, merged, 1)
	assert.Empty(t, warnings)
	got := resolveModel(modelContext{provider: "p", dialect: llm.DialectOpenAICompletions},
		flavorDefaults[llm.FlavorGeneric].caps, providerCompat, merged[0])

	assert.Equal(t, "Overridden", got.Name)  // override beats discovery
	assert.Equal(t, 2000, got.ContextWindow) // override beats discovery
	assert.Equal(t, 100, got.MaxOutput)      // discovery beats the schema default
	assert.True(t, got.Caps.ToolChoice)      // provider compat survives
	assert.False(t, got.Caps.Store)          // discovered compat beats provider compat
	assert.False(t, got.Caps.Images)         // override compat beats discovered compat
	assert.True(t, got.Caps.PromptCache)     // override adds what nothing below set
}

func TestFlavorDefaults(t *testing.T) {
	t.Parallel()

	t.Run("every_flavor_names_a_dialect", func(t *testing.T) {
		// compiled-in model lists rot
		for f, d := range flavorDefaults {
			assert.NotEmpty(t, d.dialect.String(), f.String())
		}
	})

	t.Run("local_flavors_disable_the_idle_timeout", func(t *testing.T) {
		for _, f := range []llm.Flavor{llm.FlavorLMStudio, llm.FlavorLlamaCpp} {
			d := flavorDefaults[f]
			require.NotNil(t, d.timeouts.Idle, f.String())
			assert.Zero(t, *d.timeouts.Idle, f.String()) // explicit zero, not merely unset
		}
	})

	t.Run("lmstudio_disables_the_header_timeout", func(t *testing.T) {
		// a just in time model load holds the headers for minutes
		d := flavorDefaults[llm.FlavorLMStudio]
		require.NotNil(t, d.timeouts.Header)
		assert.Zero(t, *d.timeouts.Header)
	})

	t.Run("anthropic_requires_reasoning_replay", func(t *testing.T) {
		assert.True(t, flavorDefaults[llm.FlavorAnthropic].caps.ReasoningReplay)
		assert.True(t, flavorDefaults[llm.FlavorOpenAI].caps.ReasoningReplay)
	})

	t.Run("chat_completions_flavors_enable_parallel_tools", func(t *testing.T) {
		// hosted chat-completions families accept multiple calls per completion
		for _, f := range []llm.Flavor{llm.FlavorDeepSeek, llm.FlavorTogether, llm.FlavorGroq, llm.FlavorMistral,
			llm.FlavorMoonshotAI, llm.FlavorGoogle, llm.FlavorCerebras, llm.FlavorNVIDIA, llm.FlavorHuggingFace} {
			assert.True(t, flavorDefaults[f].caps.ParallelTools, f.String())
		}
	})

	t.Run("openrouter_replays_reasoning_details", func(t *testing.T) {
		// details replay keeps signatures on models routed to anthropic
		assert.True(t, flavorDefaults[llm.FlavorOpenRouter].caps.ReasoningReplay)
	})

	t.Run("anthropic_defaults_eager_streaming_and_tool_cache", func(t *testing.T) {
		// both default on, an unset entry must behave the same
		caps := flavorDefaults[llm.FlavorAnthropic].caps
		assert.True(t, caps.EagerToolInputStreaming)
		assert.True(t, caps.CacheControlOnTools)
	})

	t.Run("explicit_false_overrides_the_anthropic_defaults", func(t *testing.T) {
		caps := resolveCaps(flavorDefaults[llm.FlavorAnthropic].caps, &config.Compat{
			EagerToolInputStreaming:     ptr(false),
			SupportsCacheControlOnTools: ptr(false),
		})
		assert.False(t, caps.EagerToolInputStreaming)
		assert.False(t, caps.CacheControlOnTools)
	})

	t.Run("local_flavors_require_a_user_opener", func(t *testing.T) {
		// qwen-class chat templates raise on an assistant-first history, so both
		// local template-rendering servers lead requests with a user turn
		for _, f := range []llm.Flavor{llm.FlavorLMStudio, llm.FlavorLlamaCpp} {
			assert.True(t, flavorDefaults[f].caps.RequiresUserOpener, f.String())
		}
	})

	t.Run("completions_flavors_ask_for_stream_usage", func(t *testing.T) {
		// usage is asked for rather than configured, and a refusing endpoint
		// downgrades at runtime
		for f, def := range flavorDefaults {
			if def.dialect == llm.DialectOpenAICompletions {
				assert.True(t, def.caps.StreamUsage, f.String())
			}
		}
	})

	t.Run("hosted_flavors_carry_a_key_variable", func(t *testing.T) {
		for _, f := range []llm.Flavor{
			llm.FlavorAnthropic, llm.FlavorOpenAI, llm.FlavorOpenRouter, llm.FlavorVercelGateway, llm.FlavorZAI, llm.FlavorZaiCodingCN,
			llm.FlavorDeepSeek, llm.FlavorGroq, llm.FlavorTogether, llm.FlavorXAI, llm.FlavorKimi, llm.FlavorMiniMax,
			llm.FlavorOpenCode, llm.FlavorOpenCodeGo,
		} {
			assert.NotEmpty(t, flavorDefaults[f].apiKeyEnv, f.String())
		}
	})

	t.Run("local_flavors_need_no_key", func(t *testing.T) {
		for _, f := range []llm.Flavor{llm.FlavorLMStudio, llm.FlavorLlamaCpp} {
			assert.Empty(t, flavorDefaults[f].apiKeyEnv, f.String())
		}
	})

	t.Run("chat_completions_flavors_default_finish_reason_and_strict", func(t *testing.T) {
		// the chat-completions default emits strict:false on tools and treats a
		// stream that ends without finish_reason as truncated, so every flavor that
		// can reach the compat builder carries both gates.
		for _, f := range []llm.Flavor{llm.FlavorGeneric, llm.FlavorOpenRouter, llm.FlavorLMStudio, llm.FlavorLlamaCpp} {
			assert.True(t, flavorDefaults[f].caps.SupportsFinishReason, f.String())
			assert.True(t, flavorDefaults[f].caps.SupportsStrict, f.String())
		}
	})

	t.Run("hosted_chat_completions_flavors_reason_by_default", func(t *testing.T) {
		// a hosted openai-completions family's models reason by default, since discovery
		// cannot say so from the /v1/models list. The flavor baseline carries it.
		for _, f := range []llm.Flavor{
			llm.FlavorDeepSeek, llm.FlavorTogether, llm.FlavorGroq, llm.FlavorMistral,
			llm.FlavorMoonshotAI, llm.FlavorGoogle, llm.FlavorCerebras, llm.FlavorNVIDIA,
			llm.FlavorHuggingFace, llm.FlavorBaseten, llm.FlavorAntLing,
		} {
			assert.True(t, flavorDefaults[f].caps.Reasoning, f.String())
		}
	})

	t.Run("zai_defaults", func(t *testing.T) {
		caps := flavorDefaults[llm.FlavorZAI].caps
		assert.True(t, caps.Reasoning)
		assert.Equal(t, llm.ThinkingZAI, caps.Thinking)
		assert.Equal(t, llm.FieldReasoningContent, caps.ReasoningField)
		assert.True(t, caps.ZaiToolStream)
	})

	t.Run("mistral_native_dialect", func(t *testing.T) {
		// the native dialect: effort levels, opt-in prompt_mode, usage on the final chunk
		def := flavorDefaults[llm.FlavorMistral]
		assert.Equal(t, llm.DialectMistralConversations, def.dialect)
		assert.Equal(t, llm.DialectMistralConversations, def.caps.Dialect)
		assert.Equal(t, llm.ThinkingNone, def.caps.Thinking) // effort levels, prompt_mode is opt-in
		assert.False(t, def.caps.SupportsStrict)
		assert.False(t, def.caps.StreamUsage)
		assert.True(t, def.caps.SupportsExplicitPromptCache)
		assert.True(t, def.caps.SupportsReasoningEffort) // Mistral's efforts are the level names
		assert.True(t, def.caps.SupportsFinishReason)
	})

	t.Run("zai_coding_cn_discovers", func(t *testing.T) {
		assert.True(t, flavorDefaults[llm.FlavorZaiCodingCN].discover)
		assert.Equal(t, "zai-coding-cn", llm.FlavorZaiCodingCN.String())
	})

	t.Run("vercel_gateway_defaults", func(t *testing.T) {
		// the gateway routes every vendor over OpenAI-compatible chat, and store
		// stays off since its traffic is non-standard: the key is never sent
		def := flavorDefaults[llm.FlavorVercelGateway]
		assert.Equal(t, "https://ai-gateway.vercel.sh/v1", def.baseURL)
		assert.Equal(t, "AI_GATEWAY_API_KEY", def.apiKeyEnv)
		assert.Equal(t, llm.DialectOpenAICompletions, def.dialect)
		assert.True(t, def.discover)
		assert.False(t, def.caps.Store)
		assert.Equal(t, def.caps, def.capsFor(llm.DialectOpenAICompletions))
	})

	t.Run("opencode_affinity_defaults", func(t *testing.T) {
		// the gateway rejects a request without its conversation header, so every
		// dialect carries the session id
		for _, f := range []llm.Flavor{llm.FlavorOpenCode, llm.FlavorOpenCodeGo} {
			def := flavorDefaults[f]
			assert.Equal(t, "OPENCODE_API_KEY", def.apiKeyEnv, f.String())
			assert.Equal(t, llm.DialectOpenAICompletions, def.dialect, f.String())
			assert.False(t, def.discover, f.String()) // the model list is opt-in
			assert.True(t, def.modelEndpoints, f.String())
			for _, dialect := range []llm.Dialect{llm.DialectOpenAICompletions, llm.DialectAnthropic, llm.DialectOpenAIResponses} {
				caps := def.capsFor(dialect)
				assert.Equal(t, dialect, caps.Dialect, f.String())
				assert.True(t, caps.SessionAffinity, f.String())
				assert.Equal(t, llm.AffinityOpenCode, caps.SessionAffinityFormat, f.String())
				assert.False(t, caps.Store, f.String())
			}
		}
		assert.Equal(t, "https://opencode.ai/inference/openai/v1", flavorDefaults[llm.FlavorOpenCode].baseURL)
		assert.Equal(t, "https://opencode.ai/inference/go/openai/v1", flavorDefaults[llm.FlavorOpenCodeGo].baseURL)
	})

	t.Run("opencode_native_dialect_baselines", func(t *testing.T) {
		// Claude rides anthropic-messages with thinking replay and cache
		// breakpoints; GPT rides responses
		def := flavorDefaults[llm.FlavorOpenCode]
		claude := def.capsFor(llm.DialectAnthropic)
		assert.True(t, claude.ReasoningReplay)
		assert.True(t, claude.PromptCache)
		assert.Equal(t, llm.FieldMaxTokens, claude.MaxTokensField)

		gpt := def.capsFor(llm.DialectOpenAIResponses)
		assert.True(t, gpt.ReasoningReplay)
		assert.Equal(t, llm.FieldMaxOutputTokens, gpt.MaxTokensField)
		assert.False(t, gpt.DeveloperRole)
		assert.False(t, gpt.SupportsStrict)

		qwen := def.capsFor(llm.DialectOpenAICompletions)
		assert.Equal(t, llm.FieldMaxTokens, qwen.MaxTokensField)
		assert.True(t, qwen.SupportsStrict)
	})

	t.Run("dialect_caps_name_their_dialect", func(t *testing.T) {
		// a baseline keyed under one dialect must not declare another
		for f, def := range flavorDefaults {
			for dialect, caps := range def.dialectCaps {
				assert.Equal(t, dialect, caps.Dialect, "%s %s", f.String(), dialect)
			}
		}
	})
}

func TestLookupFlavor(t *testing.T) {
	t.Parallel()

	t.Run("hosted_flavor", func(t *testing.T) {
		prof, ok := LookupFlavor("anthropic")
		require.True(t, ok)
		assert.Equal(t, "https://api.anthropic.com", prof.BaseURL)
		assert.Equal(t, "ANTHROPIC_API_KEY", prof.APIKeyEnv)
		assert.True(t, prof.Discover)
		assert.True(t, prof.Discoverable)
	})

	t.Run("local_flavor_has_no_key_variable", func(t *testing.T) {
		prof, ok := LookupFlavor("llamacpp")
		require.True(t, ok)
		assert.Equal(t, "http://localhost:8080", prof.BaseURL)
		assert.Empty(t, prof.APIKeyEnv)
		assert.True(t, prof.Discover)
	})

	t.Run("flavor_without_discovery", func(t *testing.T) {
		prof, ok := LookupFlavor("kimi")
		require.True(t, ok)
		assert.False(t, prof.Discover)
		assert.False(t, prof.Discoverable)
	})

	t.Run("vercel_gateway_discovers", func(t *testing.T) {
		prof, ok := LookupFlavor("vercel-ai-gateway")
		require.True(t, ok)
		assert.Equal(t, "https://ai-gateway.vercel.sh/v1", prof.BaseURL)
		assert.Equal(t, "AI_GATEWAY_API_KEY", prof.APIKeyEnv)
		assert.True(t, prof.Discover)
		assert.True(t, prof.Discoverable)
	})

	t.Run("opencode_list_is_opt_in", func(t *testing.T) {
		prof, ok := LookupFlavor("opencode-go")
		require.True(t, ok)
		assert.Equal(t, "https://opencode.ai/inference/go/openai/v1", prof.BaseURL)
		assert.Equal(t, "OPENCODE_API_KEY", prof.APIKeyEnv)
		assert.False(t, prof.Discover)
		assert.True(t, prof.Discoverable) // the probe exists for an explicit opt-in
	})

	t.Run("unknown_and_unset_names", func(t *testing.T) {
		for _, name := range []string{"bogus", ""} {
			_, ok := LookupFlavor(name)
			assert.False(t, ok, name)
		}
	})
}
