package config

import (
	"encoding/json"

	"github.com/jentfoo/ajent/llm"
)

// File is the models-file schema, the document a Registry builds over. A harness
// whose models file adds keys of its own embeds it, shadowing only the type that
// carries them.
type File struct {
	DefaultModel string                    `json:"defaultModel,omitempty"`
	Providers    map[string]ProviderConfig `json:"providers"`
}

// DiscoverAdd controls what discovery contributes to a provider that declares
// models: "loaded" adds entries the endpoint reports resident, "all" adds
// everything it listed. Empty keeps the declaration as the whole list.
type DiscoverAdd string

// CacheEntry is one provider's cached discovery result. The SDK defines the
// shape, and reading and writing the cache file behind it is the harness's.
type CacheEntry struct {
	Source       string        `json:"source,omitempty"`
	Models       []ModelConfig `json:"models"`
	CheckedAt    int64         `json:"checkedAt"` // unix milliseconds
	LastModified string        `json:"lastModified,omitempty"`
	ETag         string        `json:"etag,omitempty"`
}

const (
	DiscoverAddNone   DiscoverAdd = ""
	DiscoverAddLoaded DiscoverAdd = "loaded"
	DiscoverAddAll    DiscoverAdd = "all"
)

// ProviderConfig is one endpoint. Unset fields follow the flavor where a
// flavor default exists.
type ProviderConfig struct {
	API       llm.Dialect       `json:"api,omitempty"`
	Flavor    llm.Flavor        `json:"flavor,omitempty"`
	BaseURL   string            `json:"baseUrl,omitempty"`
	APIKey    string            `json:"apiKey,omitempty"`
	APIKeyEnv string            `json:"apiKeyEnv,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Timeouts  llm.Timeouts      `json:"timeouts,omitzero"`
	Retry     llm.RetryPolicy   `json:"retry,omitzero"`
	Discover  *bool             `json:"discover,omitempty"`
	Routing   *Routing          `json:"routing,omitempty"` // openrouter only
	Compat    *Compat           `json:"compat,omitempty"`  // defaults for every model here
	Models    []ModelConfig     `json:"models,omitempty"`
	// DiscoverAdd admits undeclared discovered entries to a declared list, per
	// its admitted set. Empty means the declaration is the whole list.
	DiscoverAdd DiscoverAdd `json:"discoverAdd,omitempty"`
	// ModelOverrides adjusts discovered models by id without restating them. An id
	// declared in Models is not a valid target: edit the declaration instead.
	ModelOverrides map[string]ModelOverride `json:"modelOverrides,omitempty"`
	Disabled       bool                     `json:"disabled,omitempty"`
}

// Routing is openrouter's upstream provider preference. The four camelCase
// fields are ajent's historical spellings, and the snake_case ones mirror
// OpenRouterRouting so a drop-in file loads unchanged.
//
// Precedence: a per-model raw Compat.OpenRouterRouting wins whenever it is set,
// since the adapter reads it first. This provider-level form is what applies
// otherwise, so declaring both is a per-model escape rather than an error.
type Routing struct {
	Order          []string `json:"order,omitempty"`
	AllowFallbacks *bool    `json:"allowFallbacks,omitempty"`
	DataCollection string   `json:"dataCollection,omitempty"`
	RequireParams  *bool    `json:"requireParameters,omitempty"`

	Only                []string        `json:"only,omitempty"`
	Ignore              []string        `json:"ignore,omitempty"`
	Zdr                 *bool           `json:"zdr,omitempty"`
	EnforceDistillable  *bool           `json:"enforce_distillable_text,omitempty"`
	Quantizations       []string        `json:"quantizations,omitempty"`
	Sort                json.RawMessage `json:"sort,omitempty"`      // string or {by,partition}
	MaxPrice            json.RawMessage `json:"max_price,omitempty"` // per million token caps
	PreferredThroughput json.RawMessage `json:"preferred_min_throughput,omitempty"`
	PreferredLatency    json.RawMessage `json:"preferred_max_latency,omitempty"`
}

// ModelConfig is a model entry, or a partial override of a discovered one.
// Pointer fields distinguish absent from explicitly zero, which is what makes
// field by field layering work.
type ModelConfig struct {
	ID             string                `json:"id"`
	Name           string                `json:"name,omitempty"`
	API            llm.Dialect           `json:"api,omitempty"`     // overrides the provider's
	BaseURL        string                `json:"baseUrl,omitempty"` // overrides the provider's
	Aliases        []string              `json:"aliases,omitempty"`
	Reasoning      *bool                 `json:"reasoning,omitempty"`
	Input          []llm.Modality        `json:"input,omitempty"`
	ContextWindow  *int                  `json:"contextWindow,omitempty"`
	MaxTokens      *int                  `json:"maxTokens,omitempty"`
	ContextReserve *float64              `json:"contextReserve,omitempty"` // fraction (<1) or absolute token count (>=1)
	Compat         *Compat               `json:"compat,omitempty"`
	LevelMap       map[llm.Level]*string `json:"thinkingLevelMap,omitempty"`

	ThinkingBudgets map[llm.Level]int `json:"thinkingBudgets,omitempty"` // per-level token budgets, override the ladder

	Headers        map[string]string `json:"headers,omitempty"`        // merged over the provider's per request
	SamplingParams map[string]any    `json:"samplingParams,omitempty"` // opaque additions to the request body

	// Loaded is discovery runtime state, set by parsers whose endpoint reports
	// the model resident. Never read from a declared entry. discoverAdd consults it.
	Loaded bool `json:"loaded,omitempty"`
}

// ModelOverride is a partial model applied over a discovered entry. It carries
// the documented override field set, which is narrower than ModelConfig: an
// override cannot introduce a model, rename its id or change its endpoint.
type ModelOverride struct {
	Name          string                `json:"name,omitempty"`
	Reasoning     *bool                 `json:"reasoning,omitempty"`
	Input         []llm.Modality        `json:"input,omitempty"`
	ContextWindow *int                  `json:"contextWindow,omitempty"`
	MaxTokens     *int                  `json:"maxTokens,omitempty"`
	Compat        *Compat               `json:"compat,omitempty"`
	LevelMap      map[llm.Level]*string `json:"thinkingLevelMap,omitempty"`

	Headers        map[string]string `json:"headers,omitempty"`        // merged per key
	SamplingParams map[string]any    `json:"samplingParams,omitempty"` // merged per key
}

// Compat is the per model quirk set: a flat union of the four dialect schemas,
// plus ajent extensions. Every scalar field is a pointer so an override turns
// one quirk on without restating the rest.
//
// The dialect tag lists which dialects read a field. Absent means every dialect
// honours it, which is where ajent's own extensions sit. The registry reports
// any set field whose dialect does not include the model's resolved dialect, and
// any knob turned on without the supportsMidConvoSystemMessages it needs.
type Compat struct {
	ThinkingFormat *string `json:"thinkingFormat,omitempty"`
	// MaxTokensField also selects the chat-completions fallback on a responses model
	// (see llm.UsesCompatBody), so both openai dialects read it.
	MaxTokensField        *string `json:"maxTokensField,omitempty" dialect:"openai-completions,openai-responses"`
	ReasoningContentField *string `json:"reasoningContentField,omitempty"`
	// RetainDefault is the policy a model falls back to when no layer sets one.
	// A nil pointer and RetainUnset both mean the module default.
	RetainDefault         *llm.RetainPolicy `json:"retainDefault,omitempty"`
	CacheControlFormat    *string           `json:"cacheControlFormat,omitempty"`
	Tokenizer             *string           `json:"tokenizer,omitempty"`
	ThinkTags             []string          `json:"thinkTags,omitempty"` // open then close
	SessionAffinityFormat *string           `json:"sessionAffinityFormat,omitempty" dialect:"anthropic-messages,openai-completions,openai-responses"`
	DeferredTools         *string           `json:"deferredToolsMode,omitempty" dialect:"openai-completions"`

	SupportsDeveloperRole    *bool `json:"supportsDeveloperRole,omitempty"`
	SupportsSystemRole       *bool `json:"supportsSystemRole,omitempty"`
	SupportsReasoningEffort  *bool `json:"supportsReasoningEffort,omitempty" dialect:"openai-completions"`
	SupportsTemperature      *bool `json:"supportsTemperature,omitempty"`
	SupportsParallelTools    *bool `json:"supportsParallelToolCalls,omitempty"`
	SupportsStreamUsage      *bool `json:"supportsStreamUsage,omitempty" dialect:"openai-completions"`
	SupportsUsageInStreaming *bool `json:"supportsUsageInStreaming,omitempty" dialect:"openai-completions"` // canonical field name
	SupportsToolChoice       *bool `json:"supportsToolChoice,omitempty"`
	SupportsStore            *bool `json:"supportsStore,omitempty" dialect:"openai-completions"`
	SupportsPromptCache      *bool `json:"supportsPromptCache,omitempty"`
	SupportsImages           *bool `json:"supportsImages,omitempty"`
	SupportsLongCache        *bool `json:"supportsLongCacheRetention,omitempty"`

	RequiresReasoningReplay  *bool `json:"requiresReasoningReplay,omitempty"`
	RequiresReasoningContent *bool `json:"requiresReasoningContentOnAssistantMessages,omitempty" dialect:"openai-completions"`

	SupportsFinishReason             *bool `json:"supportsFinishReason,omitempty" dialect:"openai-completions"`
	RequiresToolResultName           *bool `json:"requiresToolResultName,omitempty" dialect:"openai-completions"`
	RequiresAssistantAfterToolResult *bool `json:"requiresAssistantAfterToolResult,omitempty" dialect:"openai-completions"`
	RequiresUserOpener               *bool `json:"requiresUserOpener,omitempty" dialect:"openai-completions"`
	// RequiresUserTail appends a synthetic user turn under a tool-results-only tail,
	// the mirror of requiresUserOpener for template-rendering servers
	RequiresUserTail            *bool `json:"requiresUserTail,omitempty" dialect:"openai-completions"`
	SupportsStrictMode          *bool `json:"supportsStrictMode,omitempty" dialect:"openai-completions,openai-responses,mistral-conversations"`
	RequiresThinkingAsText      *bool `json:"requiresThinkingAsText,omitempty" dialect:"openai-completions"`
	SupportsOpenAIGrammarTools  *bool `json:"supportsOpenAIGrammarTools,omitempty" dialect:"openai-completions,openai-responses"`
	SupportsThinkingTokenBudget *bool `json:"supportsThinkingTokenBudget,omitempty" dialect:"openai-completions"`
	// ThinkingTokenBudgetField is the canonical spelling. SupportsThinkingTokenBudget
	// is the boolean alias for "thinking_token_budget".
	ThinkingTokenBudgetField *string `json:"thinkingTokenBudgetField,omitempty" dialect:"openai-completions"`
	ZaiToolStream            *bool   `json:"zaiToolStream,omitempty" dialect:"openai-completions"`
	// RequiresNonNullAssistantContent sends "" instead of omitted content on a
	// replayed assistant message carrying only tool calls.
	RequiresNonNullAssistantContent *bool `json:"requiresNonNullAssistantContent,omitempty" dialect:"openai-completions"`
	// RequiresToolsWithToolHistory sends "tools": [] when the history carries tool
	// calls or results and the request offers no tools.
	RequiresToolsWithToolHistory *bool `json:"requiresToolsWithToolHistory,omitempty" dialect:"openai-completions"`
	// SupportsMidConvoSystemMessages keeps later system messages in place. Unset,
	// Prepare folds each into the leading system prompt.
	SupportsMidConvoSystemMessages *bool `json:"supportsMidConvoSystemMessages,omitempty" dialect:"anthropic-messages,openai-completions,openai-responses,mistral-conversations"`
	// PromptCacheKeyMode is auto, enabled or disabled. An unknown value warns and
	// keeps auto.
	PromptCacheKeyMode *string `json:"promptCacheKeyMode,omitempty" dialect:"openai-completions,openai-responses"`

	ForceAdaptiveThinking       *bool `json:"forceAdaptiveThinking,omitempty" dialect:"anthropic-messages"`
	AllowEmptySignature         *bool `json:"allowEmptySignature,omitempty" dialect:"anthropic-messages"`
	SupportsStrictTools         *bool `json:"supportsStrictTools,omitempty" dialect:"anthropic-messages"`
	SupportsToolReferences      *bool `json:"supportsToolReferences,omitempty" dialect:"anthropic-messages"`
	SupportsCacheControlOnTools *bool `json:"supportsCacheControlOnTools,omitempty" dialect:"anthropic-messages"`
	EagerToolInputStreaming     *bool `json:"supportsEagerToolInputStreaming,omitempty" dialect:"anthropic-messages"`
	// SupportsMidConvoEffort sends effort changes as in-conversation markers, so a
	// level change keeps the prompt cache. Needs supportsMidConvoSystemMessages.
	SupportsMidConvoEffort *bool `json:"supportsMidConvoEffort,omitempty" dialect:"anthropic-messages"`
	// SupportsMidConvoToolChanges offers tools a result loaded as tool_addition
	// blocks on a system message, instead of references inside the result. Needs
	// supportsMidConvoSystemMessages.
	SupportsMidConvoToolChanges *bool `json:"supportsMidConvoToolChanges,omitempty" dialect:"anthropic-messages"`
	// AllowedFallbackModels are the server-side refusal fallback targets, at most
	// three sent. Empty omits the field, which Anthropic requires for a model
	// with none.
	AllowedFallbackModels []FallbackModel `json:"allowedFallbackModels,omitempty" dialect:"anthropic-messages"`

	SupportsAdditionalTools *bool `json:"supportsAdditionalTools,omitempty" dialect:"openai-responses"`
	SupportsToolSearch      *bool `json:"supportsToolSearch,omitempty" dialect:"openai-responses"`
	// SupportsExplicitPromptCache opts non-openai (in practice completions) endpoints into
	// prompt_cache_key, and both openai body builders read it.
	SupportsExplicitPromptCache *bool `json:"supportsExplicitPromptCacheMode,omitempty" dialect:"openai-completions,openai-responses"`

	SendSessionAffinityHeaders *bool                      `json:"sendSessionAffinityHeaders,omitempty"`
	ChatTemplateKwargs         map[string]json.RawMessage `json:"chatTemplateKwargs,omitempty" dialect:"openai-completions"`
	ChatTemplateArgs           map[string]json.RawMessage `json:"chatTemplateArgs,omitempty" dialect:"openai-completions"`
	OpenRouterRouting          json.RawMessage            `json:"openRouterRouting,omitempty"` // pass through, wins over Routing
	VercelGatewayRouting       json.RawMessage            `json:"vercelGatewayRouting,omitempty"`

	ExtraBody map[string]json.RawMessage `json:"extraBody,omitempty"`
}

// FallbackModel is one anthropic server-side refusal fallback target as a models
// file spells it. Only Model reaches the wire. Provider and Cost are carried so
// a drop-in file loads without a warning, and are otherwise unread.
type FallbackModel struct {
	Provider string          `json:"provider,omitempty"`
	Model    string          `json:"model"`
	Cost     json.RawMessage `json:"cost,omitempty"`
}
