// Package endpoint holds the endpoint predicates every layer shares, so
// capability detection and the wire's compat profile cannot drift apart.
package endpoint

import (
	"strings"

	"github.com/jentfoo/ajent/llm"
)

// OpenRouter reports whether an endpoint is openrouter, keyed on the provider
// name or base URL case-insensitively. Registry capability detection and the
// wire's compat profile both route through this one classifier.
func OpenRouter(provider, baseURL string) bool {
	return strings.EqualFold(provider, llm.AffinityOpenRouter) ||
		strings.Contains(strings.ToLower(baseURL), "openrouter.ai")
}
