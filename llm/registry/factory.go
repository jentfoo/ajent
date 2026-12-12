package registry

import (
	"fmt"
	"maps"
	"net/http"
	"os"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/internal/wire"
)

// ProviderOptions configures provider construction.
type ProviderOptions struct {
	Env       func(string) string // defaults to os.Getenv
	Transport http.RoundTripper   // tests inject
	Log       func(llm.HTTPLogEvent)

	// Dialect and BaseURL are the model's resolved endpoint, overriding what the
	// provider entry and flavor would give. Callers holding a Model pass its
	// values so the adapter speaks exactly what the registry resolved.
	Dialect llm.Dialect
	BaseURL string
	// UserAgent is the product string requests carry; empty uses the package
	// default.
	UserAgent string
}

// NewProvider returns the streaming adapter serving one configured provider.
// The API key comes from cfg or the flavor's conventional environment variable.
// FlavorUnset and FlavorUnknown resolve from cfg.Flavor, then the provider
// name, then generic; pass an explicit flavor such as FlavorGeneric to force it.
//
// It fails when no base URL resolves, an expected API key is missing, or the
// dialect is unknown to this build.
func NewProvider(name string, cfg config.ProviderConfig, flavor llm.Flavor, opts ProviderOptions) (llm.Provider, error) {
	if flavor == llm.FlavorUnset || flavor == llm.FlavorUnknown {
		flavor = flavorFor(name, cfg)
	}
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}
	def := flavorDefaults[flavor]

	baseURL := opts.BaseURL
	if baseURL == "" {
		baseURL = cfg.BaseURL
		if baseURL == "" {
			baseURL = def.baseURL
		}
	}
	if baseURL == "" {
		return nil, fmt.Errorf("%w for provider %s", llm.ErrNoBaseURL, name)
	}

	dialect := opts.Dialect
	if dialect == llm.DialectUnset {
		dialect = dialectFor(cfg, def.dialect)
	}

	headers := maps.Clone(cfg.Headers)
	if headers == nil {
		headers = make(map[string]string)
	}
	if def.apiKeyEnv != "" || cfg.APIKey != "" || cfg.APIKeyEnv != "" {
		key, err := resolveKey(name, cfg.APIKey, cfg.APIKeyEnv, def.apiKeyEnv, env)
		if err != nil {
			return nil, err
		}
		applyAuthHeader(headers, flavor, key)
	}

	return wire.NewAdapter(wire.AdapterOptions{
		Name:      name,
		Flavor:    flavor,
		Dialect:   dialect,
		BaseURL:   baseURL,
		Headers:   headers,
		Timeouts:  mergeTimeouts(def.timeouts, cfg.Timeouts),
		Retry:     cfg.Retry,
		Routing:   cfg.Routing,
		Transport: opts.Transport,
		Log:       opts.Log,
		UserAgent: opts.UserAgent,
	})
}

// anthropicVersion is the Messages API version header value.
const anthropicVersion = "2023-06-01"

// applyAuthHeader sets the credential header a flavor expects.
//
// It keys on flavor rather than the resolved dialect. A per-model api setting
// api:"anthropic-messages" under a generic-flavor provider gets
// Authorization: Bearer instead of x-api-key, and no anthropic-version header.
func applyAuthHeader(headers map[string]string, flavor llm.Flavor, key string) {
	if key == "" {
		return
	}
	switch flavor {
	case llm.FlavorAnthropic:
		headers["x-api-key"] = key
		if _, ok := headers["anthropic-version"]; !ok {
			headers["anthropic-version"] = anthropicVersion
		}
	default:
		headers["Authorization"] = "Bearer " + key
	}
}

// mergeTimeouts overlays configured timeouts on the flavor defaults.
func mergeTimeouts(def, cfg llm.Timeouts) llm.Timeouts {
	out := def
	if cfg.Connect != nil {
		out.Connect = cfg.Connect
	}
	if cfg.TLS != nil {
		out.TLS = cfg.TLS
	}
	if cfg.Header != nil {
		out.Header = cfg.Header
	}
	if cfg.Idle != nil {
		out.Idle = cfg.Idle
	}
	if cfg.Total != nil {
		out.Total = cfg.Total
	}
	return out
}

// resolveKey returns the API key for a provider. The configured environment
// variable wins, then a literal key, then the dialect's conventional variable.
// With none set it returns an llm.ErrNoAPIKey naming the variable to set.
func resolveKey(provider, literal, envVar, defaultEnv string, env func(string) string) (string, error) {
	if envVar != "" {
		if v := env(envVar); v != "" {
			return v, nil
		}
	}
	if literal != "" {
		return literal, nil
	}
	if defaultEnv != "" {
		if v := env(defaultEnv); v != "" {
			return v, nil
		}
	}
	name := envVar
	if name == "" {
		name = defaultEnv
	}
	return "", &llm.ErrNoAPIKey{Provider: provider, EnvVar: name}
}
