package llm

// Wire field names shared by configuration, adapters and event accounting.
const (
	FieldMaxTokens        = "max_tokens"
	FieldMaxCompletion    = "max_completion_tokens"
	FieldMaxOutputTokens  = "max_output_tokens"
	FieldReasoning        = "reasoning"
	FieldReasoningContent = "reasoning_content"
	// FieldThinkingTokenBudget is vLLM's spelling, selected by the
	// supportsThinkingTokenBudget alias.
	FieldThinkingTokenBudget = "thinking_token_budget"
	ThinkOpenTag             = "<think>"
	ThinkCloseTag            = "</think>"
)
