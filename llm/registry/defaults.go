package registry

import (
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/internal/wire"
)

// Provider name spellings shared by detection and compat values.
const (
	providerAnthropic = "anthropic"
	providerOpenAI    = "openai"
)

// dur is the seconds literal helper for the compiled-in timeout defaults.
func dur(seconds time.Duration) *llm.Duration { d := llm.Duration(seconds); return &d }

// flavorsByName resolves a configuration key onto its compiled-in flavor,
// derived from the catalogue so the enum's names stay single-sourced.
var flavorsByName = func() map[string]llm.Flavor {
	out := make(map[string]llm.Flavor, len(flavorDefaults))
	for f := range flavorDefaults {
		if name := f.String(); name != "" {
			out[name] = f
		}
	}
	return out
}()

// flavorChoices lists the valid flavor configuration names, sorted.
func flavorChoices() []string {
	out := bulk.MapKeysSlice(flavorsByName)
	slices.Sort(out)
	return out
}

// flavorDefault is everything built in about a known provider. It carries no
// models: those come from configuration and discovery only.
type flavorDefault struct {
	dialect   llm.Dialect
	baseURL   string
	apiKeyEnv string
	timeouts  llm.Timeouts
	discover  bool
	caps      llm.Capabilities
	// dialectCaps holds the baselines for the other dialects the endpoint serves
	// natively, keyed by dialect. A model resolving to one takes its entry over caps
	dialectCaps map[llm.Dialect]llm.Capabilities
	// modelEndpoints: every model sits on its own protocol endpoint, so an entry
	// naming neither api nor baseUrl takes the provider's in their place
	modelEndpoints bool
}

// capsFor returns the baseline for a model resolving to dialect.
func (d flavorDefault) capsFor(dialect llm.Dialect) llm.Capabilities {
	if c, ok := d.dialectCaps[dialect]; ok {
		return c
	}
	return d.caps
}

// chatCaps is the generic chat-completions baseline shared by the hosted
// OpenAI-compatible flavors. Vendor detection layers quirks over it.
func chatCaps() llm.Capabilities {
	return llm.Capabilities{
		Dialect:        llm.DialectOpenAICompletions,
		Reasoning:      true, // hosted openai-completions families reason by default
		Tokenizer:      llm.TokenizerLocalEstimate,
		MaxTokensField: llm.FieldMaxTokens,
		SystemAsRole:   true,
		Temperature:    true,
		ToolChoice:     true,
		ParallelTools:  true, // hosted families accept multiple calls in one completion
		// requested optimistically, a refusing endpoint downgrades at runtime
		StreamUsage:             true,
		SupportsReasoningEffort: true,
		SupportsFinishReason:    true,
		SupportsStrict:          true,
	}
}

// zaiCaps is the GLM baseline: reasoning always on, reasoning_content replay
// and the zai thinking format, plus tool-call streaming.
func zaiCaps() llm.Capabilities {
	caps := chatCaps()
	caps.Reasoning = true
	caps.Thinking = llm.ThinkingZAI
	caps.ReasoningField = llm.FieldReasoningContent
	caps.ParallelTools = true
	caps.ZaiToolStream = true
	return caps
}

// anthropicCaps is the Messages-API baseline for anthropic-compatible hosted
// endpoints. They speak the wire shape but not anthropic's cache or tokenizer.
func anthropicCaps() llm.Capabilities {
	return llm.Capabilities{
		Dialect:         llm.DialectAnthropic,
		Reasoning:       true,
		Thinking:        llm.ThinkingAnthropic,
		ReasoningReplay: true,
		Tokenizer:       llm.TokenizerLocalEstimate,
		MaxTokensField:  llm.FieldMaxTokens,
		ParallelTools:   true,
		Temperature:     true,
		ToolChoice:      true,
	}
}

// mistralCaps is the mistral-conversations baseline: Mistral's own chat dialect,
// reasoning by effort and automatic prompt caching. Usage rides the final
// chunk unasked, and strict tools are opt-in since Mistral Large 4 can go silent
// for minutes before a strict tool call.
func mistralCaps() llm.Capabilities {
	caps := chatCaps()
	caps.Dialect = llm.DialectMistralConversations
	caps.StreamUsage = false
	caps.SupportsStrict = false
	caps.PromptCache = true
	caps.SupportsExplicitPromptCache = true
	return caps
}

// responsesCaps is the OpenAI Responses baseline for a hosted responses
// endpoint in front of another vendor: the wire shape with local estimates,
// no developer role (OpenAI's own) and no strict key on tools, matching the
// openai flavor.
func responsesCaps() llm.Capabilities {
	caps := chatCaps()
	caps.Dialect = llm.DialectOpenAIResponses
	caps.Thinking = llm.ThinkingOpenAI
	caps.ReasoningReplay = true
	caps.PromptCache = true
	caps.MaxTokensField = llm.FieldMaxOutputTokens
	caps.SupportsStrict = false
	return caps
}

// openCodeCaps layers OpenCode's rules onto a dialect baseline: the session id
// rides x-opencode-session on every protocol it serves. Store stays off, as on
// every non-standard endpoint: the key is never sent.
func openCodeCaps(base llm.Capabilities) llm.Capabilities {
	base.SessionAffinity = true
	base.SessionAffinityFormat = llm.AffinityOpenCode
	return base
}

// openCodeDialectCaps is the baselines for the dialects OpenCode serves beside
// chat-completions: Claude models on anthropic-messages, where the endpoint
// honors the dialect's cache breakpoints, and OpenAI models on responses.
func openCodeDialectCaps() map[llm.Dialect]llm.Capabilities {
	anthropic := anthropicCaps()
	anthropic.PromptCache = true
	return map[llm.Dialect]llm.Capabilities{
		llm.DialectAnthropic:       openCodeCaps(anthropic),
		llm.DialectOpenAIResponses: openCodeCaps(responsesCaps()),
	}
}

// flavorDefaults is the entire compiled in catalogue. Adding a model here would
// be a staleness bug waiting to happen, so it holds endpoints and quirks only.
var flavorDefaults = map[llm.Flavor]flavorDefault{
	llm.FlavorAnthropic: {
		dialect:   llm.DialectAnthropic,
		baseURL:   "https://api.anthropic.com",
		apiKeyEnv: "ANTHROPIC_API_KEY",
		discover:  true,
		caps: llm.Capabilities{
			Dialect:         llm.DialectAnthropic,
			Reasoning:       true,
			Thinking:        llm.ThinkingAnthropic,
			ReasoningReplay: true,
			PromptCache:     true,
			CacheFormat:     providerAnthropic,
			Tokenizer:       llm.TokenizerRemoteCount,
			MaxTokensField:  llm.FieldMaxTokens,
			ParallelTools:   true,
			Images:          true,
			Temperature:     true,
			ToolChoice:      true,
			// both default on so a bare anthropic entry gets them
			EagerToolInputStreaming: true,
			CacheControlOnTools:     true,
		},
	},
	llm.FlavorOpenAI: {
		dialect:   llm.DialectOpenAIResponses,
		baseURL:   "https://api.openai.com/v1",
		apiKeyEnv: "OPENAI_API_KEY",
		discover:  true,
		caps: llm.Capabilities{
			Dialect:         llm.DialectOpenAIResponses,
			Reasoning:       true,
			Thinking:        llm.ThinkingOpenAI,
			ReasoningReplay: true,
			PromptCache:     true,
			// api.openai.com accepts the routing key, while generic openai-compatible
			// endpoints opt in via supportsExplicitPromptCacheMode
			SupportsExplicitPromptCache: true,
			Tokenizer:                   llm.TokenizerLocalEstimate,
			MaxTokensField:              llm.FieldMaxOutputTokens,
			SystemAsRole:                true,
			DeveloperRole:               true,
			ParallelTools:               true,
			// read by the chat-completions fallback, since responses reports usage anyway
			StreamUsage: true,
			Images:      true,
			Temperature: true,
			ToolChoice:  true,
		},
	},
	// z.ai serves GLM over chat-completions. The coding-plan endpoints share the
	// wire format of the general one, so only the base URL differs.
	llm.FlavorZAI: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://api.z.ai/api/coding/paas/v4",
		apiKeyEnv: "ZAI_API_KEY",
		discover:  true,
		caps:      zaiCaps(),
	},
	llm.FlavorZaiCodingCN: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://open.bigmodel.cn/api/coding/paas/v4",
		apiKeyEnv: "ZAI_CODING_CN_API_KEY",
		discover:  true,
		caps:      zaiCaps(),
	},
	llm.FlavorOpenRouter: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://openrouter.ai/api/v1",
		apiKeyEnv: "OPENROUTER_API_KEY",
		discover:  true,
		caps: llm.Capabilities{
			Dialect:        llm.DialectOpenAICompletions,
			Reasoning:      true,
			Thinking:       llm.ThinkingOpenRouter,
			ReasoningField: llm.FieldReasoning,
			// replaying reasoning_details keeps signatures on models routed to anthropic
			ReasoningReplay: true,
			// the openrouter default emits reasoning_effort for generic levels
			SupportsReasoningEffort: true,
			SupportsFinishReason:    true,
			SupportsStrict:          true,
			PromptCache:             true,
			Tokenizer:               llm.TokenizerLocalEstimate,
			MaxTokensField:          llm.FieldMaxTokens,
			SystemAsRole:            true,
			ParallelTools:           true,
			StreamUsage:             true,
			Images:                  true,
			Temperature:             true,
			ToolChoice:              true,
		},
	},
	// Hosted chat-completions providers. Each matches a vendor detection family
	// by name or base URL, so the shared baseline plus detection carries the quirks.
	llm.FlavorDeepSeek: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://api.deepseek.com",
		apiKeyEnv: "DEEPSEEK_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorTogether: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://api.together.ai/v1",
		apiKeyEnv: "TOGETHER_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorXAI: {
		dialect:   llm.DialectOpenAIResponses,
		baseURL:   "https://api.x.ai/v1",
		apiKeyEnv: "XAI_API_KEY",
		discover:  true,
		caps: llm.Capabilities{
			Dialect:         llm.DialectOpenAIResponses,
			Reasoning:       true,
			Thinking:        llm.ThinkingOpenAI,
			ReasoningReplay: true,
			Tokenizer:       llm.TokenizerLocalEstimate,
			MaxTokensField:  llm.FieldMaxOutputTokens,
			SystemAsRole:    true,
			ParallelTools:   true,
			// read by the chat-completions fallback, since responses reports usage anyway
			StreamUsage: true,
			Temperature: true,
			ToolChoice:  true,
		},
	},
	llm.FlavorGroq: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://api.groq.com/openai/v1",
		apiKeyEnv: "GROQ_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorMistral: {
		dialect:   llm.DialectMistralConversations,
		baseURL:   "https://api.mistral.ai/v1",
		apiKeyEnv: "MISTRAL_API_KEY",
		discover:  true,
		caps:      mistralCaps(),
	},
	llm.FlavorMoonshotAI: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://api.moonshot.ai/v1",
		apiKeyEnv: "MOONSHOT_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorMoonshotCN: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://api.moonshot.cn/v1",
		apiKeyEnv: "MOONSHOT_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	// Google's OpenAI-compatible surface in front of Gemini.
	llm.FlavorGoogle: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://generativelanguage.googleapis.com/v1beta/openai",
		apiKeyEnv: "GEMINI_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorCerebras: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://api.cerebras.ai/v1",
		apiKeyEnv: "CEREBRAS_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorNVIDIA: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://integrate.api.nvidia.com/v1",
		apiKeyEnv: "NVIDIA_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorHuggingFace: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://router.huggingface.co/v1",
		apiKeyEnv: "HF_TOKEN",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorBaseten: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://inference.baseten.co/v1",
		apiKeyEnv: "BASETEN_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorAntLing: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://api.ant-ling.com/v1",
		apiKeyEnv: "ANT_LING_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorQwenPlan: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1",
		apiKeyEnv: "QWEN_TOKEN_PLAN_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorQwenPlanCN: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1",
		apiKeyEnv: "QWEN_TOKEN_PLAN_CN_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorXiaomi: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://api.xiaomimimo.com/v1",
		apiKeyEnv: "XIAOMI_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorXiaomiCN: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://token-plan-cn.xiaomimimo.com/v1",
		apiKeyEnv: "XIAOMI_TOKEN_PLAN_CN_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorXiaomiSGP: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://token-plan-sgp.xiaomimimo.com/v1",
		apiKeyEnv: "XIAOMI_TOKEN_PLAN_SGP_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	llm.FlavorXiaomiAMS: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://token-plan-ams.xiaomimimo.com/v1",
		apiKeyEnv: "XIAOMI_TOKEN_PLAN_AMS_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	// The Vercel AI Gateway routes every vendor over OpenAI-compatible chat.
	// Store stays off: the gateway classifies its traffic as non-standard, so
	// the key is never sent.
	llm.FlavorVercelGateway: {
		dialect:   llm.DialectOpenAICompletions,
		baseURL:   "https://ai-gateway.vercel.sh/v1",
		apiKeyEnv: "AI_GATEWAY_API_KEY",
		discover:  true,
		caps:      chatCaps(),
	},
	// OpenCode serves each model on its own protocol endpoint, so a model entry
	// names its api and baseUrl, which an opted-in discovery fills from the
	// server's list. The provider default is the generic chat-completions gateway.
	// Store stays off like every non-standard endpoint.
	llm.FlavorOpenCode: {
		dialect:        llm.DialectOpenAICompletions,
		baseURL:        "https://opencode.ai/inference/openai/v1",
		apiKeyEnv:      "OPENCODE_API_KEY",
		caps:           openCodeCaps(chatCaps()),
		dialectCaps:    openCodeDialectCaps(),
		modelEndpoints: true,
	},
	llm.FlavorOpenCodeGo: {
		dialect:        llm.DialectOpenAICompletions,
		baseURL:        "https://opencode.ai/inference/go/openai/v1",
		apiKeyEnv:      "OPENCODE_API_KEY",
		caps:           openCodeCaps(chatCaps()),
		dialectCaps:    openCodeDialectCaps(),
		modelEndpoints: true,
	},
	// Anthropic-protocol endpoints served by other vendors. None offer a model
	// list, so the wizard asks for one id and config declares the rest.
	llm.FlavorKimi: {
		dialect:   llm.DialectAnthropic,
		baseURL:   "https://api.kimi.com/coding",
		apiKeyEnv: "KIMI_API_KEY",
		caps:      anthropicCaps(),
	},
	llm.FlavorMiniMax: {
		dialect:   llm.DialectAnthropic,
		baseURL:   "https://api.minimax.io/anthropic",
		apiKeyEnv: "MINIMAX_API_KEY",
		caps:      anthropicCaps(),
	},
	llm.FlavorMiniMaxCN: {
		dialect:   llm.DialectAnthropic,
		baseURL:   "https://api.minimaxi.com/anthropic",
		apiKeyEnv: "MINIMAX_CN_API_KEY",
		caps:      anthropicCaps(),
	},
	llm.FlavorFireworks: {
		dialect:   llm.DialectAnthropic,
		baseURL:   "https://api.fireworks.ai/inference",
		apiKeyEnv: "FIREWORKS_API_KEY",
		caps:      anthropicCaps(),
	},
	llm.FlavorLMStudio: {
		dialect:  llm.DialectOpenAICompletions,
		baseURL:  "http://localhost:1234/v1",
		discover: true,
		// a just in time model load holds the headers and then the stream for
		// minutes, so neither bound applies
		timeouts: llm.Timeouts{Header: dur(0), Idle: dur(0), Connect: dur(5 * time.Second)},
		caps: llm.Capabilities{
			Dialect:        llm.DialectOpenAICompletions,
			Reasoning:      true,
			Thinking:       llm.ThinkingThinkTags,
			ReasoningField: llm.FieldReasoningContent,
			ThinkOpen:      llm.ThinkOpenTag,
			ThinkClose:     llm.ThinkCloseTag,
			Tokenizer:      llm.TokenizerLocalEstimate,
			MaxTokensField: llm.FieldMaxTokens,
			SystemAsRole:   true,
			StreamUsage:    true,
			Temperature:    true,
			ToolChoice:     true,
			// keeps reasoning so replay matches the engine's KV cache
			RetainDefault: llm.RetainAll,
			// qwen-class chat templates raise on an assistant-first history, which
			// /init's survey produces; a synthetic user turn leads every request
			RequiresUserOpener: true,
			// the chat-completions default emits reasoning_effort
			SupportsReasoningEffort: true,
			SupportsFinishReason:    true,
			SupportsStrict:          true,
		},
	},
	llm.FlavorLlamaCpp: {
		dialect:  llm.DialectOpenAICompletions,
		baseURL:  "http://localhost:8080",
		discover: true,
		timeouts: llm.Timeouts{Idle: dur(0), Connect: dur(5 * time.Second)},
		caps: llm.Capabilities{
			Dialect:        llm.DialectOpenAICompletions,
			Reasoning:      true,
			Thinking:       llm.ThinkingThinkTags,
			ReasoningField: llm.FieldReasoningContent,
			ThinkOpen:      llm.ThinkOpenTag,
			ThinkClose:     llm.ThinkCloseTag,
			Tokenizer:      llm.TokenizerRemoteTokenize,
			MaxTokensField: llm.FieldMaxTokens,
			SystemAsRole:   true,
			// keeps reasoning so replay matches the engine's KV cache
			RetainDefault: llm.RetainAll,
			// renders model-embedded templates like lmstudio, so the same opener
			// rule applies whether or not a given template raises
			RequiresUserOpener: true,
			// the chat-completions default emits reasoning_effort
			SupportsReasoningEffort: true,
			// builds before upstream b6508 ignore the key and report usage anyway;
			// a build that rejects it takes the shared runtime downgrade
			StreamUsage:          true,
			Temperature:          true,
			ToolChoice:           true,
			SupportsFinishReason: true,
			SupportsStrict:       true,
		},
	},
	llm.FlavorGeneric: {
		dialect: llm.DialectOpenAICompletions,
		caps: llm.Capabilities{
			Tokenizer:      llm.TokenizerLocalEstimate,
			MaxTokensField: llm.FieldMaxTokens,
			SystemAsRole:   true,
			// requested optimistically, a refusing endpoint downgrades at runtime
			StreamUsage: true,
			Temperature: true,
			ToolChoice:  true,
			// the chat-completions default emits reasoning_effort
			SupportsReasoningEffort: true,
			SupportsFinishReason:    true,
			SupportsStrict:          true,
		},
	},
}

// flavorFor returns the flavor for a provider entry, defaulting to the one its
// configuration key names so a provider called "lmstudio" needs no flavor field.
func flavorFor(name string, cfg config.ProviderConfig) llm.Flavor {
	if cfg.Flavor != llm.FlavorUnset && cfg.Flavor != llm.FlavorUnknown {
		return cfg.Flavor
	} else if f, ok := flavorsByName[name]; ok {
		return f
	}
	return llm.FlavorGeneric
}

// FlavorProfile is a flavor's compiled-in endpoint and credential defaults.
type FlavorProfile struct {
	BaseURL   string
	APIKeyEnv string
	// Discover is whether discovery runs without opting in, Discoverable
	// whether a list endpoint exists at all to opt into.
	Discover     bool
	Discoverable bool
}

// LookupFlavor returns the profile for a flavor name.
func LookupFlavor(name string) (FlavorProfile, bool) {
	f, ok := flavorsByName[name]
	if !ok {
		return FlavorProfile{}, false
	}
	def := flavorDefaults[f]
	return FlavorProfile{BaseURL: def.baseURL, APIKeyEnv: def.apiKeyEnv,
		Discover: def.discover, Discoverable: wire.Discoverable(f)}, true
}

// dialectFor returns the wire dialect a provider speaks: its configured api,
// or the flavor default when unset.
func dialectFor(cfg config.ProviderConfig, defDialect llm.Dialect) llm.Dialect {
	if cfg.API != llm.DialectUnset {
		return cfg.API
	}
	return defDialect
}

// resolveBaseURL returns the endpoint a provider talks to: its configured base,
// or the flavor default when unset.
func resolveBaseURL(cfg, def string) string {
	if cfg != "" {
		return cfg
	}
	return def
}

// modelEndpoint returns the dialect and base URL one model talks over: its own
// when set, otherwise the provider's.
func modelEndpoint(ctx modelContext, mc config.ModelConfig) (llm.Dialect, string) {
	dialect, baseURL := ctx.dialect, ctx.baseURL
	if mc.API != llm.DialectUnset {
		dialect = mc.API
	}
	if mc.BaseURL != "" {
		baseURL = mc.BaseURL
	}
	return dialect, baseURL
}

// resolveCaps layers detection and compat blocks over the flavor defaults in
// order, later winning field by field.
func resolveCaps(base llm.Capabilities, layers ...*config.Compat) llm.Capabilities {
	for _, l := range layers {
		base = applyCompat(base, l)
	}
	return base
}

// applyCompat overlays one compat block, leaving unset fields alone. llm.ThinkingFormat
// resolves through the enum lookup and is left unchanged on an unknown value,
// which compatWarnings reports separately.
func applyCompat(c llm.Capabilities, o *config.Compat) llm.Capabilities {
	if o == nil {
		return c
	}
	if o.ThinkingFormat != nil {
		if f, ok := llm.ParseThinkingFormat(*o.ThinkingFormat); ok {
			c.Thinking = f
		}
	}
	if o.Tokenizer != nil {
		if k, ok := llm.ParseTokenizer(*o.Tokenizer); ok {
			c.Tokenizer = k
		}
	}
	if o.PromptCacheKeyMode != nil {
		if m, ok := llm.ParsePromptCacheKeyMode(*o.PromptCacheKeyMode); ok {
			c.PromptCacheKeyMode = m
		}
	}
	if len(o.ThinkTags) == 2 {
		c.ThinkOpen, c.ThinkClose = o.ThinkTags[0], o.ThinkTags[1]
	}
	c.MaxTokensField = orStr(c.MaxTokensField, o.MaxTokensField)
	c.ReasoningField = orStr(c.ReasoningField, o.ReasoningContentField)
	c.CacheFormat = orStr(c.CacheFormat, o.CacheControlFormat)
	c.SessionAffinityFormat = orStr(c.SessionAffinityFormat, o.SessionAffinityFormat)
	c.DeferredTools = orStr(c.DeferredTools, o.DeferredTools)

	c.DeveloperRole = orBool(c.DeveloperRole, o.SupportsDeveloperRole)
	c.SystemAsRole = orBool(c.SystemAsRole, o.SupportsSystemRole)
	c.Temperature = orBool(c.Temperature, o.SupportsTemperature)
	c.ParallelTools = orBool(c.ParallelTools, o.SupportsParallelTools)
	// blocks arrive canonical (canonicalFile), so the alias spellings never
	// reach here and there is no within-block precedence to decide
	c.StreamUsage = orBool(c.StreamUsage, o.SupportsUsageInStreaming)
	c.ToolChoice = orBool(c.ToolChoice, o.SupportsToolChoice)
	c.Store = orBool(c.Store, o.SupportsStore)
	c.PromptCache = orBool(c.PromptCache, o.SupportsPromptCache)
	c.LongCache = orBool(c.LongCache, o.SupportsLongCache)
	c.Images = orBool(c.Images, o.SupportsImages)
	c.ReasoningReplay = orBool(c.ReasoningReplay, o.RequiresReasoningReplay)
	c.ReplayReasoning = orBool(c.ReplayReasoning, o.RequiresReasoningContent)
	c.RetainDefault = orRetain(c.RetainDefault, o.RetainDefault)

	// supportsReasoningEffort is a pure gate, it never picks the encoding
	c.SupportsReasoningEffort = orBool(c.SupportsReasoningEffort, o.SupportsReasoningEffort)
	c.SupportsFinishReason = orBool(c.SupportsFinishReason, o.SupportsFinishReason)
	c.SupportsStrict = orBool(c.SupportsStrict, o.SupportsStrictMode)
	c.SupportsStrictTools = orBool(c.SupportsStrictTools, o.SupportsStrictTools)
	c.SupportsGrammarTools = orBool(c.SupportsGrammarTools, o.SupportsOpenAIGrammarTools)
	c.ThinkingBudgetField = orStr(c.ThinkingBudgetField, o.ThinkingTokenBudgetField)
	c.ForceAdaptiveThinking = orBool(c.ForceAdaptiveThinking, o.ForceAdaptiveThinking)
	c.AllowEmptySignature = orBool(c.AllowEmptySignature, o.AllowEmptySignature)
	c.RequiresThinkingAsText = orBool(c.RequiresThinkingAsText, o.RequiresThinkingAsText)
	c.RequiresToolResultName = orBool(c.RequiresToolResultName, o.RequiresToolResultName)
	c.RequiresAssistantAfterToolResult = orBool(c.RequiresAssistantAfterToolResult, o.RequiresAssistantAfterToolResult)
	c.SupportsMidConvoSystemMessages = orBool(c.SupportsMidConvoSystemMessages, o.SupportsMidConvoSystemMessages)
	c.RequiresUserOpener = orBool(c.RequiresUserOpener, o.RequiresUserOpener)
	c.RequiresUserTail = orBool(c.RequiresUserTail, o.RequiresUserTail)
	c.EagerToolInputStreaming = orBool(c.EagerToolInputStreaming, o.EagerToolInputStreaming)
	c.CacheControlOnTools = orBool(c.CacheControlOnTools, o.SupportsCacheControlOnTools)
	c.ToolReferences = orBool(c.ToolReferences, o.SupportsToolReferences)
	c.SupportsAdditionalTools = orBool(c.SupportsAdditionalTools, o.SupportsAdditionalTools)
	c.SupportsToolSearch = orBool(c.SupportsToolSearch, o.SupportsToolSearch)
	c.SupportsExplicitPromptCache = orBool(c.SupportsExplicitPromptCache, o.SupportsExplicitPromptCache)
	c.ZaiToolStream = orBool(c.ZaiToolStream, o.ZaiToolStream)
	c.SessionAffinity = orBool(c.SessionAffinity, o.SendSessionAffinityHeaders)
	c.RequiresNonNullAssistantContent = orBool(c.RequiresNonNullAssistantContent, o.RequiresNonNullAssistantContent)
	c.RequiresToolsWithToolHistory = orBool(c.RequiresToolsWithToolHistory, o.RequiresToolsWithToolHistory)
	c.SupportsMidConvoEffort = orBool(c.SupportsMidConvoEffort, o.SupportsMidConvoEffort)
	c.SupportsMidConvoToolChanges = orBool(c.SupportsMidConvoToolChanges, o.SupportsMidConvoToolChanges)
	if len(o.AllowedFallbackModels) > 0 {
		c.FallbackModels = fallbackTargets(o.AllowedFallbackModels)
	}

	if len(o.ChatTemplateKwargs) > 0 {
		c.ChatTemplateKwargs = maps.Clone(o.ChatTemplateKwargs)
	}
	if len(o.ChatTemplateArgs) > 0 {
		c.ChatTemplateArgs = maps.Clone(o.ChatTemplateArgs)
	}
	if len(o.ExtraBody) > 0 {
		c.ExtraBody = maps.Clone(o.ExtraBody)
	}
	if len(o.OpenRouterRouting) > 0 {
		c.OpenRouterRouting = o.OpenRouterRouting
	}
	if len(o.VercelGatewayRouting) > 0 {
		c.VercelGatewayRouting = o.VercelGatewayRouting
	}
	return c
}

func orBool(dst bool, p *bool) bool {
	if p != nil {
		return *p
	}
	return dst
}

// fallbackTargets names the fallback models a request can send, in order and
// capped at the API's limit. An entry without a model is dropped.
func fallbackTargets(models []config.FallbackModel) []string {
	var names []string
	for _, f := range models {
		if f.Model != "" && len(names) < llm.MaxFallbackModels {
			names = append(names, f.Model)
		}
	}
	return names
}

func orRetain(dst llm.RetainPolicy, p *llm.RetainPolicy) llm.RetainPolicy {
	if p != nil {
		return *p
	}
	return dst
}

// mergeExtra overlays src keys onto a clone of base as verbatim request body
// additions. Neither input map is modified.
func mergeExtra(base, src map[string]json.RawMessage) map[string]json.RawMessage {
	out := maps.Clone(base)
	if out == nil {
		out = make(map[string]json.RawMessage, len(src))
	}
	maps.Copy(out, src)
	return out
}

// rawSamplingParams re-encodes opaque sampling params as verbatim request body
// keys. Empty input returns nil, and a value json cannot encode is dropped
// rather than failing the model.
func rawSamplingParams(params map[string]any) map[string]json.RawMessage {
	if len(params) == 0 {
		return nil
	}
	out := make(map[string]json.RawMessage, len(params))
	for k, v := range params {
		b, err := json.Marshal(v)
		if err != nil {
			continue // a value that cannot marshal is dropped rather than failing the model
		}
		out[k] = b
	}
	return out
}

func orStr(dst string, p *string) string {
	if p != nil {
		return *p
	}
	return dst
}

// defaultContextWindow and defaultMaxTokens fill what a model entry omits, so
// an id-only line is a complete one.
const (
	defaultContextWindow = 128000
	defaultMaxTokens     = 16384
)

// modelContext carries the provider level fallbacks a model resolves against.
type modelContext struct {
	provider string
	dialect  llm.Dialect // the provider's, which config.ModelConfig.API overrides
	baseURL  string      // the provider's, which config.ModelConfig.BaseURL overrides
}

// applyModelDefaults fills what a model entry left unset with the schema defaults. It
// runs after configuration and discovery have merged, so a discovered value wins.
func applyModelDefaults(mc config.ModelConfig) config.ModelConfig {
	if mc.Name == "" {
		mc.Name = mc.ID
	}
	if mc.ContextWindow == nil {
		mc.ContextWindow = ptrOf(defaultContextWindow)
	}
	if mc.MaxTokens == nil {
		mc.MaxTokens = ptrOf(defaultMaxTokens)
	}
	return mc
}

// resolveModel builds a llm.Model from a config entry against a provider's defaults, layering
// flavor caps then detection then the compat blocks, and finally the schema defaults.
// Detection runs only for chat-completions and never overrides configured compat.
func resolveModel(ctx modelContext, base llm.Capabilities, providerCompat *config.Compat, mc config.ModelConfig) llm.Model {
	mc = applyModelDefaults(mc)
	dialect, baseURL := modelEndpoint(ctx, mc)

	layers := []*config.Compat{providerCompat, mc.Compat}
	if dialect == llm.DialectOpenAICompletions {
		d := detectCompat(ctx.provider, baseURL, mc.ID)
		layers = append([]*config.Compat{&d}, layers...)
	}
	caps := resolveCaps(base, layers...)
	caps.Dialect = dialect

	// declared modalities outrank flavor and provider defaults, while an explicit
	// per-model compat.supportsImages stays the most specific override
	switch {
	case mc.Compat != nil && mc.Compat.SupportsImages != nil:
		caps.Images = *mc.Compat.SupportsImages
	case len(mc.Input) > 0:
		caps.Images = slices.Contains(mc.Input, llm.ModalityImage)
	}

	if mc.Reasoning != nil {
		caps.Reasoning = *mc.Reasoning
	}
	var maxOut int
	if mc.MaxTokens != nil {
		maxOut = *mc.MaxTokens
	}
	if len(mc.LevelMap) > 0 {
		caps.LevelMap = maps.Clone(mc.LevelMap)
	}
	// sampling params ride the same verbatim body escape hatch as extraBody, so
	// every adapter that folds one in picks up both without a new code path.
	if len(mc.SamplingParams) > 0 {
		caps.ExtraBody = mergeExtra(caps.ExtraBody, rawSamplingParams(mc.SamplingParams))
	}
	if !caps.Reasoning {
		caps.ReasoningReplay = false
	} else {
		// start from the ladder, then overlay configured rungs so a partial map keeps the rest of it
		caps.Budgets = llm.DefaultBudgets(maxOut)
		maps.Copy(caps.Budgets, mc.ThinkingBudgets)
	}

	m := llm.Model{
		Provider: ctx.provider,
		ID:       mc.ID,
		Name:     mc.Name,
		BaseURL:  baseURL,
		Aliases:  slices.Clone(mc.Aliases),
		Input:    slices.Clone(mc.Input),
		Caps:     caps,
		Headers:  maps.Clone(mc.Headers),
	}
	if maxOut > 0 {
		m.MaxOutput = maxOut
	}
	if mc.ContextWindow != nil {
		m.ContextWindow = *mc.ContextWindow
	}
	if mc.ContextReserve != nil {
		m.ContextReserve = *mc.ContextReserve
	}
	if len(m.Input) == 0 {
		m.Input = []llm.Modality{llm.ModalityText}
		if caps.Images {
			m.Input = append(m.Input, llm.ModalityImage)
		}
	}
	return m
}

// ptrOf returns a pointer to v.
func ptrOf[T any](v T) *T { return &v }
