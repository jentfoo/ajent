package llm

// Dialect is the wire protocol a provider speaks.
type Dialect uint8

const (
	DialectUnset Dialect = iota
	DialectAnthropic
	DialectOpenAIResponses
	DialectOpenAICompletions
	// DialectMistralConversations is Mistral's native chat dialect: chat-completions
	// scalar keys over Mistral's own message chunks, thinking items and id rules.
	DialectMistralConversations
	// DialectUnknown is a configured api this build cannot speak. It disables its
	// provider rather than falling back, since a wrong dialect is a wrong protocol.
	DialectUnknown
)

var dialectNames = enumNames[Dialect]{
	DialectUnset:                "",
	DialectAnthropic:            "anthropic-messages",
	DialectOpenAIResponses:      "openai-responses",
	DialectOpenAICompletions:    "openai-completions",
	DialectMistralConversations: "mistral-conversations",
	DialectUnknown:              nameUnknown,
}

// dialectAliases maps legacy spellings once used by a model catalogue onto their
// canonical name, consulted after the enum lookup fails.
var dialectAliases = map[string]Dialect{
	providerAnthropic: DialectAnthropic,
}

// String returns the configuration name of the dialect.
func (d Dialect) String() string { return dialectNames.name(d) }

// MarshalText encodes the dialect as its configuration name.
func (d Dialect) MarshalText() ([]byte, error) { return dialectNames.marshalText(d) }

// ParseDialect resolves a configured dialect name to its enum, false when the
// name is unknown or unset. The legacy alias spelling decodes too.
func ParseDialect(s string) (Dialect, bool) {
	if v, ok := dialectNames.lookup(s); ok && v != DialectUnset && v != DialectUnknown {
		return v, true
	}
	v, ok := dialectAliases[s]
	return v, ok
}

// UnmarshalText decodes the configuration name. An unrecognized value decodes to
// DialectUnknown rather than failing, so one unsupported provider does not cost
// the user every other provider in the file.
func (d *Dialect) UnmarshalText(data []byte) error {
	if v, ok := dialectNames.lookup(string(data)); ok && v != DialectUnknown {
		*d = v
	} else if v, ok := dialectAliases[string(data)]; ok {
		*d = v
	} else {
		*d = DialectUnknown
	}
	return nil
}

// Flavor selects discovery and quirk defaults. It is separate from Dialect so an
// OpenAI compatible proxy in front of a known server still gets the right defaults.
type Flavor uint8

const (
	FlavorUnset Flavor = iota
	FlavorAnthropic
	FlavorOpenAI
	FlavorZAI
	FlavorZaiCodingCN
	FlavorOpenRouter
	FlavorDeepSeek
	FlavorTogether
	FlavorXAI
	FlavorGroq
	FlavorMistral
	FlavorMoonshotAI
	FlavorMoonshotCN
	FlavorKimi
	FlavorGoogle
	FlavorCerebras
	FlavorNVIDIA
	FlavorHuggingFace
	FlavorMiniMax
	FlavorMiniMaxCN
	FlavorBaseten
	FlavorAntLing
	FlavorFireworks
	FlavorQwenPlan
	FlavorQwenPlanCN
	FlavorXiaomi
	FlavorXiaomiCN
	FlavorXiaomiSGP
	FlavorXiaomiAMS
	FlavorOpenCode
	FlavorOpenCodeGo
	FlavorVercelGateway
	FlavorLMStudio
	FlavorLlamaCpp
	FlavorGeneric
	// FlavorUnknown is a configured flavor this build does not know. It degrades to
	// FlavorGeneric, since a flavor only picks defaults and never the protocol.
	FlavorUnknown
)

var flavorNames = enumNames[Flavor]{
	FlavorUnset:         "",
	FlavorAnthropic:     providerAnthropic,
	FlavorOpenAI:        providerOpenAI,
	FlavorZAI:           "zai",
	FlavorZaiCodingCN:   "zai-coding-cn",
	FlavorOpenRouter:    openRouterAffinityFormat,
	FlavorDeepSeek:      "deepseek",
	FlavorTogether:      "together",
	FlavorXAI:           "xai",
	FlavorGroq:          "groq",
	FlavorMistral:       "mistral",
	FlavorMoonshotAI:    "moonshotai",
	FlavorMoonshotCN:    "moonshotai-cn",
	FlavorKimi:          "kimi",
	FlavorGoogle:        "google",
	FlavorCerebras:      "cerebras",
	FlavorNVIDIA:        "nvidia",
	FlavorHuggingFace:   "huggingface",
	FlavorMiniMax:       "minimax",
	FlavorMiniMaxCN:     "minimax-cn",
	FlavorBaseten:       "baseten",
	FlavorAntLing:       "ant-ling",
	FlavorFireworks:     "fireworks",
	FlavorQwenPlan:      "qwen-token-plan",
	FlavorQwenPlanCN:    "qwen-token-plan-cn",
	FlavorXiaomi:        "xiaomi",
	FlavorXiaomiCN:      "xiaomi-token-plan-cn",
	FlavorXiaomiSGP:     "xiaomi-token-plan-sgp",
	FlavorXiaomiAMS:     "xiaomi-token-plan-ams",
	FlavorOpenCode:      "opencode",
	FlavorOpenCodeGo:    "opencode-go",
	FlavorVercelGateway: "vercel-ai-gateway",
	FlavorLMStudio:      "lmstudio",
	FlavorLlamaCpp:      "llamacpp",
	FlavorGeneric:       "generic",
	FlavorUnknown:       nameUnknown,
}

// String returns the configuration name of the flavor.
func (f Flavor) String() string { return flavorNames.name(f) }

// MarshalText encodes the flavor as its configuration name.
func (f Flavor) MarshalText() ([]byte, error) { return flavorNames.marshalText(f) }

// ParseFlavor resolves a configured flavor name to its enum, false when the
// name is unknown or unset.
func ParseFlavor(s string) (Flavor, bool) {
	v, ok := flavorNames.lookup(s)
	if !ok || v == FlavorUnset || v == FlavorUnknown {
		return FlavorUnset, false
	}
	return v, true
}

// UnmarshalText decodes the configuration name. An unrecognized value decodes to
// FlavorUnknown rather than failing the whole file.
func (f *Flavor) UnmarshalText(data []byte) error {
	if v, ok := flavorNames.lookup(string(data)); ok && v != FlavorUnknown {
		*f = v
	} else {
		*f = FlavorUnknown
	}
	return nil
}
