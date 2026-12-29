package llm

// ThinkingFormat values name the wire encoding a provider expects.
type ThinkingFormat uint8

const (
	ThinkingNone ThinkingFormat = iota
	ThinkingOpenAI
	ThinkingOpenRouter
	ThinkingDeepSeek
	ThinkingTogether
	ThinkingBaseten
	ThinkingZAI
	ThinkingQwen
	ThinkingChatTemplate
	ThinkingQwenChatTemplate
	ThinkingStringThinking
	ThinkingAntLing
	// ThinkingAnthropic is the Messages budget shape, an ajent extension.
	ThinkingAnthropic
	// ThinkingThinkTags sends no request parameter, since reasoning is parsed back
	// out of content with inline tags. An ajent extension for local models.
	ThinkingThinkTags
	// ThinkingMistral asks for reasoning with Mistral's prompt_mode key, for its
	// models that take no effort. An ajent extension.
	ThinkingMistral
)

var thinkingNames = enumNames[ThinkingFormat]{
	ThinkingNone:             valueNone,
	ThinkingOpenAI:           providerOpenAI,
	ThinkingOpenRouter:       openRouterAffinityFormat,
	ThinkingDeepSeek:         "deepseek",
	ThinkingTogether:         "together",
	ThinkingBaseten:          "baseten",
	ThinkingZAI:              "zai",
	ThinkingQwen:             "qwen",
	ThinkingChatTemplate:     "chat-template",
	ThinkingQwenChatTemplate: "qwen-chat-template",
	ThinkingStringThinking:   "string-thinking",
	ThinkingAntLing:          "ant-ling",
	ThinkingAnthropic:        providerAnthropic,
	ThinkingThinkTags:        "think-tags",
	ThinkingMistral:          "mistral",
}

// thinkingAliases maps legacy spellings once used by a model catalogue onto their
// canonical format, consulted after the enum lookup fails.
var thinkingAliases = map[string]ThinkingFormat{
	"reasoning_effort":  ThinkingOpenAI,
	"openai-responses":  ThinkingOpenAI,
	"reasoning_content": ThinkingDeepSeek,
}

// ParseThinkingFormat resolves a configured name to its format, accepting the
// canonical enum names and legacy aliases. Unknown values report false so a
// caller can warn rather than silently pick a default.
func ParseThinkingFormat(s string) (ThinkingFormat, bool) {
	if v, ok := thinkingNames.lookup(s); ok {
		return v, true
	}
	v, ok := thinkingAliases[s]
	return v, ok
}

// String returns the configuration name of the format.
func (f ThinkingFormat) String() string { return thinkingNames.name(f) }

// MarshalText encodes the format as its configuration name.
func (f ThinkingFormat) MarshalText() ([]byte, error) { return thinkingNames.marshalText(f) }

// UnmarshalText decodes the configuration name.
func (f *ThinkingFormat) UnmarshalText(data []byte) error {
	return thinkingNames.unmarshalText(data, f, "thinking format")
}
