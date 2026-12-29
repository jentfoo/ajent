package llm

import "encoding/json"

// Capabilities is the fully resolved quirk set for one model: dialect defaults
// overlaid with detection, then provider and model compat blocks from
// configuration. Adapter config, not a harness API: harnesses use Features.
type Capabilities struct {
	Dialect    Dialect
	Reasoning  bool           // whether the model reasons at all
	Thinking   ThinkingFormat // request encoding for chat-completions
	ThinkOpen  string         // inline reasoning tags, empty when unused
	ThinkClose string
	Budgets    map[Level]int // per-level token budgets from the compiled in ladder

	ReasoningReplay bool   // prior thinking blocks must be sent back
	ReasoningField  string // delta field carrying reasoning text, compat dialect
	ReplayReasoning bool   // echo reasoning_content on assistant messages
	// RetainDefault is the policy an unset request follows. Zero means the module
	// default (whole turn), so a flavor can declare none without ambiguity.
	RetainDefault RetainPolicy

	// per-level override of the provider's effort value. Nil omits it, absent uses the default.
	LevelMap map[Level]*string

	PromptCache bool
	CacheFormat string // breakpoint encoding, empty when automatic
	LongCache   bool   // the extended cache retention tier is available

	Tokenizer TokenizerKind

	MaxTokensField string // max_tokens | max_completion_tokens | max_output_tokens
	SystemAsRole   bool   // system as a message rather than a top level field
	DeveloperRole  bool   // system messages use the developer role
	Temperature    bool
	ToolChoice     bool
	ParallelTools  bool
	// StreamUsage asks for stream_options.include_usage. A refusing endpoint is
	// downgraded at runtime, so only an explicit opt-out keeps the key off
	StreamUsage bool
	Store       bool
	Images      bool

	ExtraBody map[string]json.RawMessage // verbatim body additions, under Request.ExtraBody

	// Compat-derived gates: unset and explicitly false land identically here.
	SupportsReasoningEffort          bool
	SupportsFinishReason             bool
	SupportsStrict                   bool // strict key on tools: completions pins it false, mistral sends the value
	SupportsStrictTools              bool // anthropic strict tool schemas
	SupportsGrammarTools             bool // openai custom Lark/regex grammar tools
	ForceAdaptiveThinking            bool // anthropic adaptive thinking regardless of id
	AllowEmptySignature              bool // replay empty signatures instead of text conversion
	RequiresThinkingAsText           bool
	RequiresToolResultName           bool
	RequiresAssistantAfterToolResult bool
	RequiresUserOpener               bool // first request message must be a user turn
	RequiresUserTail                 bool // last request message must not carry only tool results
	RequiresNonNullAssistantContent  bool // tool-call-only assistant replay sends "" not omitted content
	RequiresToolsWithToolHistory     bool // "tools": [] once the history carries tool calls or results
	SupportsMidConvoSystemMessages   bool // system messages may follow the opening turn
	SupportsMidConvoEffort           bool // anthropic effort markers in the conversation, needs mid-convo system
	SupportsMidConvoToolChanges      bool // anthropic tool_addition blocks on system messages, needs mid-convo system
	EagerToolInputStreaming          bool
	CacheControlOnTools              bool
	ToolReferences                   bool
	SupportsAdditionalTools          bool // responses message-anchored additional_tools
	SupportsToolSearch               bool // client-executed tool search for deferred tools
	SupportsExplicitPromptCache      bool // supportsExplicitPromptCacheMode, gates openai prompt_cache_key
	ZaiToolStream                    bool
	SessionAffinity                  bool // send session-affinity headers

	SessionAffinityFormat string // header format when SessionAffinity is set
	DeferredTools         string // deferred tool serialization mode
	ThinkingBudgetField   string // request key capping reasoning tokens, empty disables
	// PromptCacheKeyMode decides when prompt_cache_key rides a cached request with a
	// session. The zero defers to SupportsExplicitPromptCache.
	PromptCacheKeyMode PromptCacheKeyMode
	// FallbackModels are the anthropic server-side refusal fallback targets, at most
	// three sent.
	FallbackModels       []string
	ChatTemplateKwargs   map[string]json.RawMessage // chat_template_kwargs additions
	ChatTemplateArgs     map[string]json.RawMessage // baseten chat_template_args additions
	OpenRouterRouting    json.RawMessage            // verbatim openrouter provider routing
	VercelGatewayRouting json.RawMessage            // {only,order} gateway routing for vercel ai gateway
}

// openRouterAffinityFormat is the compat session-affinity header format value.
const openRouterAffinityFormat = "openrouter"

// AffinityOpenRouter is the SessionAffinityFormat value routing providers use.
const AffinityOpenRouter = openRouterAffinityFormat

// openCodeAffinityFormat is the opencode session-affinity header format value.
const openCodeAffinityFormat = "opencode"

// AffinityOpenCode is the SessionAffinityFormat value OpenCode endpoints read:
// the session id rides x-opencode-session on every protocol they serve.
const AffinityOpenCode = openCodeAffinityFormat

// ValueNone is the effort spelling that disables adaptive thinking.
const ValueNone = valueNone

// PromptCacheKeyMode is when the openai prompt_cache_key rides a request with
// caching active and a session id.
type PromptCacheKeyMode uint8

const (
	PromptCacheKeyAuto     PromptCacheKeyMode = iota // SupportsExplicitPromptCache decides
	PromptCacheKeyEnabled                            // whenever caching is active
	PromptCacheKeyDisabled                           // never
)

var promptCacheKeyModeNames = enumNames[PromptCacheKeyMode]{
	PromptCacheKeyAuto:     "auto",
	PromptCacheKeyEnabled:  "enabled",
	PromptCacheKeyDisabled: "disabled",
}

// String returns the configuration name of the mode.
func (m PromptCacheKeyMode) String() string { return promptCacheKeyModeNames.name(m) }

// MarshalText encodes the mode as its configuration name.
func (m PromptCacheKeyMode) MarshalText() ([]byte, error) {
	return promptCacheKeyModeNames.marshalText(m)
}

// UnmarshalText decodes the configuration name.
func (m *PromptCacheKeyMode) UnmarshalText(data []byte) error {
	return promptCacheKeyModeNames.unmarshalText(data, m, "prompt cache key mode")
}

// ParsePromptCacheKeyMode resolves a configured name to its mode, false when unknown.
func ParsePromptCacheKeyMode(s string) (PromptCacheKeyMode, bool) {
	return promptCacheKeyModeNames.lookup(s)
}

// PromptCacheKeyWanted reports whether prompt_cache_key rides a cached request.
func (c Capabilities) PromptCacheKeyWanted() bool {
	switch c.PromptCacheKeyMode {
	case PromptCacheKeyEnabled:
		return true
	case PromptCacheKeyDisabled:
		return false
	}
	return c.SupportsExplicitPromptCache
}

// MaxFallbackModels is the API's cap on fallback targets per request.
const MaxFallbackModels = 3

// Shared provider and wire-value literals reused across providers. Single
// definitions keep goconst quiet and make a rename one-line.
const (
	providerAnthropic = "anthropic"
	providerOpenAI    = "openai"
	valueNone         = "none"
	nameUnknown       = "unknown"
)

// TokenizerKind is how exact input token counts are obtained.
type TokenizerKind uint8

const (
	TokenizerNone TokenizerKind = iota
	TokenizerRemoteCount
	TokenizerRemoteTokenize
	TokenizerLocalEstimate
)

var tokenizerNames = enumNames[TokenizerKind]{
	TokenizerNone:           valueNone,
	TokenizerRemoteCount:    "remote_count",
	TokenizerRemoteTokenize: "remote_tokenize",
	TokenizerLocalEstimate:  "local_estimate",
}

// String returns the configuration name of the kind.
func (k TokenizerKind) String() string { return tokenizerNames.name(k) }

// ParseTokenizer resolves a configured name to its kind, false when unknown.
func ParseTokenizer(s string) (TokenizerKind, bool) {
	k, ok := tokenizerNames.lookup(s)
	return k, ok
}

// MarshalText encodes the kind as its configuration name.
func (k TokenizerKind) MarshalText() ([]byte, error) { return tokenizerNames.marshalText(k) }

// UnmarshalText decodes the configuration name.
func (k *TokenizerKind) UnmarshalText(data []byte) error {
	return tokenizerNames.unmarshalText(data, k, "tokenizer kind")
}

// DefaultBudgets builds the per-level thinking budget ladder from the compiled
// in rungs scaled to one model's output limit, omitting levels that get nothing.
// It seeds caps.Budgets before configured ThinkingBudgets overlay their entries.
func DefaultBudgets(maxOutput int) map[Level]int {
	out := make(map[Level]int, 7)
	for _, l := range []Level{LevelMinimal, LevelLow, LevelMedium, LevelHigh, LevelXHigh, LevelMax} {
		if b := levelBudget(l, maxOutput); b > 0 {
			out[l] = b
		}
	}
	return out
}

// levelBudget returns the default thinking token budget for a level, zero when
// the level is off or unknown. Clamped under maxOutput so reasoning keeps an
// answer window.
func levelBudget(l Level, maxOutput int) int {
	var budget int
	switch l {
	case LevelMinimal:
		budget = 1024
	case LevelLow:
		budget = 2048
	case LevelMedium:
		budget = 8192
	case LevelHigh:
		budget = 16384
	case LevelXHigh:
		budget = 32768
	case LevelMax:
		budget = 64000
	default:
		return 0
	}
	if maxOutput > 0 && budget >= maxOutput {
		budget = maxOutput - 1
	}
	return budget
}

// UsesCompatBody reports whether caps build through the shared chat-completions
// body: the dialect itself, or a responses model riding the max_completion_tokens
// fallback. Adapter plumbing rather than a harness API: the split pass and the
// estimator gate on it together, so tool-result images reach the wire exactly
// when they are counted.
func UsesCompatBody(caps Capabilities) bool {
	if caps.Dialect == DialectOpenAICompletions {
		return true
	}
	return caps.Dialect == DialectOpenAIResponses && caps.MaxTokensField == FieldMaxCompletion
}
