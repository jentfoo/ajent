package wire

import (
	"net/http"
	"strings"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// AdapterOptions carries everything the adapter needs, resolved: the caller
// owns key resolution, auth headers, base URL and dialect selection.
type AdapterOptions struct {
	Name    string
	Flavor  llm.Flavor  // selects the compat profile's decorators
	Dialect llm.Dialect // which wire protocol to speak

	// BaseURL is the final endpoint; Headers carry auth already applied.
	BaseURL string
	Headers map[string]string

	Timeouts  llm.Timeouts
	Retry     llm.RetryPolicy
	Routing   *config.Routing // openrouter routing preferences, verbatim from config
	Transport http.RoundTripper
	Log       func(llm.HTTPLogEvent)
	UserAgent string
}

// NewAdapter returns the streaming adapter serving one resolved provider.
func NewAdapter(opts AdapterOptions) (llm.Provider, error) {
	baseURL := opts.BaseURL
	// local servers pin the OpenAI tree under /v1, so a base carrying the prefix
	// is normalized away before the chat path spells it out
	if opts.Dialect == llm.DialectOpenAICompletions && localChatBase(opts.Name, opts.Flavor, baseURL) {
		baseURL = stripV1Suffix(baseURL)
	}
	client, err := newHTTPClient(clientOptions{
		provider:  opts.Name,
		baseURL:   baseURL,
		headers:   opts.Headers,
		timeouts:  opts.Timeouts,
		retry:     opts.Retry,
		transport: opts.Transport,
		log:       opts.Log,
		userAgent: opts.UserAgent,
	})
	if err != nil {
		return nil, err
	}

	switch opts.Dialect {
	case llm.DialectAnthropic:
		return newAnthropicProvider(opts.Name, client), nil
	case llm.DialectOpenAIResponses:
		return newResponsesProvider(opts.Name, client), nil
	case llm.DialectOpenAICompletions:
		return &compatProvider{client: client, profile: profileFor(opts.Name, opts.Flavor, opts.BaseURL, opts.Routing)}, nil
	default:
		return nil, llm.ErrNoDialect
	}
}

// localChatPath is the chat endpoint of a local server's pinned /v1 tree.
const localChatPath = "/v1/chat/completions"

// profileFor returns the chat-completions profile for an endpoint. Detection
// wins over the configured flavor, so an entry keyed arbitrarily still gets the
// decorators, delta hooks and classifier its endpoint implies, and its base
// appends the default path verbatim. Only the local server flavors pin their
// chat path.
func profileFor(name string, flavor llm.Flavor, baseURL string, routing *config.Routing) compatProfile {
	p := compatProfile{name: name}
	if isOpenRouterEndpoint(name, baseURL) {
		return compatProfile{
			name:     name,
			classify: compatClassifier(name, llm.FlavorOpenRouter),
			decorate: decorateOpenRouter(routing),
			extra:    openRouterExtra,
		}
	}
	if localChatBase(name, flavor, baseURL) {
		p.path = localChatPath
	}
	p.classify = compatClassifier(name, flavor)
	switch flavor {
	case llm.FlavorLlamaCpp:
		p.decorate = decorateLlamaCpp
	case llm.FlavorOpenRouter:
		p.decorate = decorateOpenRouter(routing)
		p.extra = openRouterExtra
	case llm.FlavorLMStudio:
		p.decorate = decorateLMStudio
	}
	return p
}

// isOpenRouterEndpoint reports whether an endpoint is openrouter, keyed on the
// provider name or base URL case-insensitively.
func isOpenRouterEndpoint(provider, baseURL string) bool {
	return strings.EqualFold(provider, llm.AffinityOpenRouter) ||
		strings.Contains(strings.ToLower(baseURL), "openrouter.ai")
}

// localChatBase reports whether the chat path pins the /v1 prefix, so the base
// must drop its own trailing /v1 first. Local servers whose OpenAI tree sits
// under a fixed /v1 however the base was written.
func localChatBase(name string, flavor llm.Flavor, baseURL string) bool {
	return (flavor == llm.FlavorLlamaCpp || flavor == llm.FlavorLMStudio) && !isOpenRouterEndpoint(name, baseURL)
}

// stripV1Suffix drops a trailing /v1 from a base URL, so a path that spells the
// prefix out never doubles up.
func stripV1Suffix(baseURL string) string {
	return strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
}
