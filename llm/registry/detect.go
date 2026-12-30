package registry

import (
	"strings"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/internal/endpoint"
	"github.com/jentfoo/ajent/llm/internal/wire"
)

// detectCompat derives the quirks it auto-detects for a chat-completions
// provider from its name and base URL, returning a sparse config.Compat that layers
// under configured compat blocks. It returns a zero config.Compat when no vendor family
// matches, so generic endpoints keep their flavor defaults.
//
// Detection never inspects a model id except openrouter's anthropic/ and openai/
// prefixes, and it never sets Reasoning (that comes from the model entry).
func detectCompat(provider, baseURL, modelID string) config.Compat {
	var c config.Compat

	// normalized once so no family check can drift on configured casing
	provider = strings.ToLower(provider)
	baseURL = strings.ToLower(baseURL)

	isZai := provider == "zai" || provider == "zai-coding-cn" ||
		strings.Contains(baseURL, "api.z.ai") || strings.Contains(baseURL, "open.bigmodel.cn")
	isTogether := provider == "together" ||
		strings.Contains(baseURL, "api.together.ai") || strings.Contains(baseURL, "api.together.xyz")
	isMoonshot := provider == "moonshotai" || provider == "moonshotai-cn" ||
		strings.Contains(baseURL, "api.moonshot.")
	isOpenRouter := endpoint.OpenRouter(provider, baseURL)
	isCFWorkersAI := provider == "cloudflare-workers-ai" || strings.Contains(baseURL, "api.cloudflare.com")
	isCFGateway := provider == "cloudflare-ai-gateway" || strings.Contains(baseURL, "gateway.ai.cloudflare.com")
	isNvidia := provider == "nvidia" || strings.Contains(baseURL, "integrate.api.nvidia.com")
	isAntLing := provider == "ant-ling" || strings.Contains(baseURL, "api.ant-ling.com")
	isDeepSeek := provider == "deepseek" || strings.Contains(baseURL, "deepseek.com")
	isOpenCode := provider == "opencode" || provider == "opencode-go" ||
		strings.Contains(baseURL, "opencode.ai")
	isOpenAI := provider == "openai" || strings.Contains(baseURL, "api.openai.com")
	isCerebras := provider == "cerebras" || strings.Contains(baseURL, "cerebras.ai")
	isGrok := provider == "xai" || strings.Contains(baseURL, "api.x.ai")
	isChutes := strings.Contains(baseURL, "chutes.ai")

	matched := isZai || isTogether || isMoonshot || isOpenRouter || isCFWorkersAI ||
		isCFGateway || isNvidia || isAntLing || isDeepSeek || isOpenAI ||
		isCerebras || isGrok || isChutes || isOpenCode
	if !matched {
		return c
	}

	isNonStandard := isNvidia || isCerebras || isGrok || isTogether || isChutes ||
		isDeepSeek || isZai || isMoonshot || isOpenCode || isCFWorkersAI ||
		isCFGateway || isAntLing

	useMaxTokens := isChutes || isDeepSeek || isMoonshot ||
		isCFGateway || isTogether || isNvidia || isAntLing || isZai || isOpenCode

	openRouterDevRoleModel := isOpenRouter &&
		(strings.HasPrefix(modelID, "anthropic/") || strings.HasPrefix(modelID, "openai/"))
	// cache-control format keys on the literal provider name, not the base URL
	var cacheControlFormat string
	if provider == llm.AffinityOpenRouter && strings.HasPrefix(modelID, "anthropic/") {
		cacheControlFormat = providerAnthropic
	}

	c.SupportsStore = wire.PtrOf(!isNonStandard)
	c.SupportsDeveloperRole = wire.PtrOf(openRouterDevRoleModel || (!isNonStandard && !isOpenRouter))
	c.SupportsReasoningEffort = wire.PtrOf(!isGrok && !isZai && !isMoonshot && !isTogether &&
		!isCFGateway && !isNvidia && !isAntLing)
	c.SupportsFinishReason = wire.PtrOf(true)
	c.SupportsStrictMode = wire.PtrOf(!isMoonshot && !isTogether && !isCFGateway && !isNvidia)

	maxTokensField := "max_completion_tokens"
	if useMaxTokens {
		maxTokensField = llm.FieldMaxTokens
	}
	c.MaxTokensField = &maxTokensField

	c.RequiresToolResultName = wire.PtrOf(false)
	c.RequiresAssistantAfterToolResult = wire.PtrOf(false)
	c.RequiresThinkingAsText = wire.PtrOf(false)
	c.RequiresReasoningContent = wire.PtrOf(isDeepSeek)
	if isOpenCode {
		// opencode-go reasoning maps onto the reasoning_content field
		reasoningField := llm.FieldReasoningContent
		c.ReasoningContentField = &reasoningField
		// the gateway refuses a request carrying no conversation header
		sendAffinity := true
		c.SendSessionAffinityHeaders = &sendAffinity
	}

	switch {
	case isDeepSeek:
		c.ThinkingFormat = wire.PtrOf("deepseek")
	case isZai:
		c.ThinkingFormat = wire.PtrOf("zai")
	case isTogether:
		c.ThinkingFormat = wire.PtrOf("together")
	case isAntLing:
		c.ThinkingFormat = wire.PtrOf("ant-ling")
	case isOpenRouter:
		c.ThinkingFormat = wire.PtrOf(llm.AffinityOpenRouter)
	default:
		c.ThinkingFormat = wire.PtrOf(providerOpenAI)
	}

	if cacheControlFormat != "" {
		c.CacheControlFormat = &cacheControlFormat
	}
	sessionAffinity := providerOpenAI
	switch {
	case isOpenRouter:
		sessionAffinity = llm.AffinityOpenRouter
	case isOpenCode:
		sessionAffinity = llm.AffinityOpenCode
	}
	c.SessionAffinityFormat = &sessionAffinity

	longCache := !isTogether && !isCFWorkersAI && !isCFGateway && !isNvidia && !isAntLing
	c.SupportsLongCache = wire.PtrOf(longCache)

	// the routing key is verified on api.openai.com only
	c.SupportsExplicitPromptCache = wire.PtrOf(false)

	return c
}
