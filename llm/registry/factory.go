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

	// Dialect and BaseURL force what every request through the adapter speaks,
	// over the provider entry, its model entries and the flavor default. Pass a
	// resolved Model's values to speak exactly what the registry resolved.
	Dialect llm.Dialect
	BaseURL string
	// UserAgent is the product string requests carry; empty uses the package
	// default.
	UserAgent string
}

// NewProvider returns the streaming adapter for one configured provider beside
// the model to carry on every request through it: cfg's first declared entry,
// resolved as the registry would, or the flavor defaults with an empty ID when
// cfg declares none (set the ID before the first request). It fails on no
// base URL, a missing key or an unknown dialect.
//
// The endpoint is opts.BaseURL, else the model entry's baseUrl, else the
// provider's, else the flavor default. The dialect follows the same order
// through opts.Dialect, the entry's api and the provider's api.
func NewProvider(name string, cfg config.ProviderConfig, flavor llm.Flavor, opts ProviderOptions) (llm.Provider, llm.Model, error) {
	if flavor == llm.FlavorUnset || flavor == llm.FlavorUnknown {
		flavor = flavorFor(name, cfg)
	}
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}
	def := flavorDefaults[flavor]

	// the provider's endpoint is the fallback: resolveModel lets a model entry's
	// own baseUrl override it
	providerBase := resolveBaseURL(cfg.BaseURL, def.baseURL)
	dialect := dialectFor(cfg, def.dialect)
	if opts.Dialect != llm.DialectUnset {
		dialect = opts.Dialect
	}

	ctx := modelContext{provider: name, dialect: dialect, baseURL: providerBase}
	mc := firstModel(cfg, opts.Dialect, opts.BaseURL)
	modelDialect, _ := modelEndpoint(ctx, mc)
	model := resolveModel(ctx, def.capsFor(modelDialect), cfg.Compat, mc)
	if model.BaseURL == "" {
		return nil, llm.Model{}, fmt.Errorf("%w for provider %s", llm.ErrNoBaseURL, name)
	}

	headers := maps.Clone(cfg.Headers)
	if headers == nil {
		headers = make(map[string]string)
	}
	if def.apiKeyEnv != "" || cfg.APIKey != "" || cfg.APIKeyEnv != "" {
		key, err := resolveKey(name, cfg.APIKey, cfg.APIKeyEnv, def.apiKeyEnv, env)
		if err != nil {
			return nil, llm.Model{}, err
		}
		applyAuthHeader(headers, flavor, key)
	}

	p, err := wire.NewAdapter(wire.AdapterOptions{
		Name:      name,
		Flavor:    flavor,
		Dialect:   model.Caps.Dialect,
		BaseURL:   model.BaseURL,
		Headers:   headers,
		Timeouts:  mergeTimeouts(def.timeouts, cfg.Timeouts),
		Retry:     cfg.Retry,
		Routing:   cfg.Routing,
		Transport: opts.Transport,
		Log:       opts.Log,
		UserAgent: opts.UserAgent,
	})
	if err != nil {
		return nil, llm.Model{}, err
	}
	return p, model, nil
}

// firstModel returns cfg's first declared entry, or a bare one carrying the
// forced values. A forced dialect or base URL replaces the entry's own, and an
// unset base URL leaves the entry's for resolveModel to honour.
func firstModel(cfg config.ProviderConfig, forced llm.Dialect, baseURL string) config.ModelConfig {
	if len(cfg.Models) == 0 {
		return config.ModelConfig{API: forced, BaseURL: baseURL}
	}
	mc := cfg.Models[0].Clone()
	if forced != llm.DialectUnset {
		mc.API = forced
	}
	if baseURL != "" {
		mc.BaseURL = baseURL
	}
	return mc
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
