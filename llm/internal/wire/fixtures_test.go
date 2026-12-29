package wire

import (
	"slices"

	"github.com/jentfoo/ajent/llm"
)

// The flavor baselines below mirror what the registry resolves for a bare
// provider entry, spelled out as explicit test inputs: these tests exercise the
// translation from capabilities to wire shapes, so they pin their own inputs
// rather than depending on the resolver.

// Provider name spellings shared by detection and compat values.
const (
	providerAnthropic = "anthropic"
	providerOpenAI    = "openai"
)

func anthropicCaps() llm.Capabilities {
	return llm.Capabilities{
		Dialect:                 llm.DialectAnthropic,
		Reasoning:               true,
		Thinking:                llm.ThinkingAnthropic,
		ReasoningReplay:         true,
		PromptCache:             true,
		CacheFormat:             providerAnthropic,
		Tokenizer:               llm.TokenizerRemoteCount,
		MaxTokensField:          llm.FieldMaxTokens,
		ParallelTools:           true,
		Images:                  true,
		Temperature:             true,
		ToolChoice:              true,
		EagerToolInputStreaming: true,
		CacheControlOnTools:     true,
	}
}

func responsesCaps() llm.Capabilities {
	return llm.Capabilities{
		Dialect:                     llm.DialectOpenAIResponses,
		Reasoning:                   true,
		Thinking:                    llm.ThinkingOpenAI,
		ReasoningReplay:             true,
		PromptCache:                 true,
		SupportsExplicitPromptCache: true,
		Tokenizer:                   llm.TokenizerLocalEstimate,
		MaxTokensField:              llm.FieldMaxOutputTokens,
		SystemAsRole:                true,
		DeveloperRole:               true,
		ParallelTools:               true,
		StreamUsage:                 true,
		Images:                      true,
		Temperature:                 true,
		ToolChoice:                  true,
	}
}

func chatCaps() llm.Capabilities {
	return llm.Capabilities{
		Dialect:                 llm.DialectOpenAICompletions,
		Reasoning:               true,
		Tokenizer:               llm.TokenizerLocalEstimate,
		MaxTokensField:          llm.FieldMaxTokens,
		SystemAsRole:            true,
		Temperature:             true,
		ToolChoice:              true,
		ParallelTools:           true,
		StreamUsage:             true,
		SupportsReasoningEffort: true,
		SupportsFinishReason:    true,
		SupportsStrict:          true,
	}
}

// llamaCppCaps is the llama.cpp baseline, with baseURL as its flavor default.
func llamaCppCaps() (llm.Capabilities, string) {
	caps := llm.Capabilities{
		Dialect:                 llm.DialectOpenAICompletions,
		Reasoning:               true,
		Thinking:                llm.ThinkingThinkTags,
		ReasoningField:          llm.FieldReasoningContent,
		ThinkOpen:               llm.ThinkOpenTag,
		ThinkClose:              llm.ThinkCloseTag,
		Tokenizer:               llm.TokenizerRemoteTokenize,
		MaxTokensField:          llm.FieldMaxTokens,
		SystemAsRole:            true,
		RetainDefault:           llm.RetainAll,
		RequiresUserOpener:      true,
		SupportsReasoningEffort: true,
		StreamUsage:             true,
		Temperature:             true,
		ToolChoice:              true,
		SupportsFinishReason:    true,
		SupportsStrict:          true,
	}
	return caps, "http://localhost:8080"
}

// mustLlamaCaps is llamaCppCaps for callers that do not need the base URL.
func mustLlamaCaps() llm.Capabilities {
	caps, _ := llamaCppCaps()
	return caps
}

// accumulate drains s and returns the assembled assistant message. Test helper:
// production drives an Accumulator directly when it also needs each event.
func Accumulate(s llm.Stream) (llm.Message, llm.Usage, error) {
	var a llm.Accumulator
	for ev, ok := s.Next(); ok; ev, ok = s.Next() {
		a.Add(ev)
	}
	err := s.Err()
	if err == nil {
		err = a.Err()
	}
	return a.Message(), a.Usage(), err
}

// sameOrigin stamps every message as produced by m so Prepare treats them as
// same-model rather than degrading or flattening their blocks.
func sameOrigin(m llm.Model, msgs []llm.Message) []llm.Message {
	o := &llm.Origin{Provider: m.Provider, Dialect: m.Caps.Dialect, Model: m.ID}
	out := slices.Clone(msgs)
	for i := range out {
		out[i].Origin = o
	}
	return out
}

// foreignOrigin stamps every message as produced by another model (same dialect,
// different id), which is the cross-model switch.
func foreignOrigin(m llm.Model, msgs []llm.Message) []llm.Message {
	o := &llm.Origin{Provider: m.Provider, Dialect: m.Caps.Dialect, Model: "other-model"}
	out := slices.Clone(msgs)
	for i := range out {
		out[i].Origin = o
	}
	return out
}

func lmStudioCaps() llm.Capabilities {
	return llm.Capabilities{
		Dialect:                 llm.DialectOpenAICompletions,
		Reasoning:               true,
		Thinking:                llm.ThinkingThinkTags,
		ReasoningField:          llm.FieldReasoningContent,
		ThinkOpen:               llm.ThinkOpenTag,
		ThinkClose:              llm.ThinkCloseTag,
		Tokenizer:               llm.TokenizerLocalEstimate,
		MaxTokensField:          llm.FieldMaxTokens,
		SystemAsRole:            true,
		StreamUsage:             true,
		Temperature:             true,
		ToolChoice:              true,
		RetainDefault:           llm.RetainAll,
		RequiresUserOpener:      true,
		SupportsReasoningEffort: true,
		SupportsFinishReason:    true,
		SupportsStrict:          true,
	}
}

func openRouterCaps() llm.Capabilities {
	return llm.Capabilities{
		Dialect:                 llm.DialectOpenAICompletions,
		Reasoning:               true,
		Thinking:                llm.ThinkingOpenRouter,
		ReasoningField:          llm.FieldReasoning,
		ReasoningReplay:         true,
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
	}
}

// ptr is the test pointer helper.
func ptr[T any](v T) *T { return &v }
