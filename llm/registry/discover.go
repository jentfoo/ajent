package registry

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/internal/wire"
)

const (
	// hosted catalogues change rarely, a local server's loaded model does not
	hostedTTL = 24 * time.Hour
	localTTL  = time.Minute
)

// fresh reports whether an entry is still within its time to live.
func fresh(e config.CacheEntry, ttl time.Duration, now time.Time) bool {
	if e.CheckedAt == 0 || len(e.Models) == 0 {
		return false
	}
	return now.Sub(time.UnixMilli(e.CheckedAt)) < ttl
}

// DiscoverOptions configures a discovery pass.
type DiscoverOptions struct {
	Env       func(string) string
	Transport http.RoundTripper // tests inject
	Log       func(llm.HTTPLogEvent)
	Now       func() time.Time // defaults to time.Now
	UserAgent string           // empty uses the package default
	Force     bool             // ignore the time to live
	// OnWarning receives every Warning the discovery pass produces, in addition
	// to the returned slice. It runs synchronously and may be called
	// concurrently, so keep it cheap and safe.
	OnWarning func(Warning)
}

// probeOptions fills a wire probe's endpoint, credentials and identity from one
// provider entry.
func probeOptions(name string, cfg config.ProviderConfig, def flavorDefault, env func(string) string,
	transport http.RoundTripper, log func(llm.HTTPLogEvent), userAgent string,
) (wire.ProbeOptions, bool) {
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = def.baseURL
	}
	if baseURL == "" {
		return wire.ProbeOptions{}, false
	}
	headers := maps.Clone(cfg.Headers)
	if headers == nil {
		headers = make(map[string]string)
	}
	// a missing key is not fatal here, some endpoints list models unauthenticated
	if key, err := resolveKey(name, cfg.APIKey, cfg.APIKeyEnv, def.apiKeyEnv, env); err == nil {
		applyAuthHeader(headers, flavorOf(name, cfg), key)
	}
	return wire.ProbeOptions{
		Name:      name,
		BaseURL:   baseURL,
		Headers:   headers,
		Timeouts:  mergeTimeouts(def.timeouts, cfg.Timeouts),
		Retry:     cfg.Retry,
		Transport: transport,
		Log:       log,
		UserAgent: userAgent,
	}, true
}

// flavorOf resolves the flavor for one entry. It is a tiny alias keeping
// probeOptions readable at its call site.
func flavorOf(name string, cfg config.ProviderConfig) llm.Flavor {
	return flavorFor(name, cfg)
}

// ProbeProvider returns one provider's discovery result, bypassing the cache.
// An empty entry with a nil error means the flavor has no discovery endpoint.
func ProbeProvider(ctx context.Context, name string, cfg config.ProviderConfig, opts DiscoverOptions) (config.CacheEntry, error) {
	flavor := flavorFor(name, cfg)
	def := flavorDefaults[flavor]
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}
	popts, ok := probeOptions(name, cfg, def, env, opts.Transport, opts.Log, opts.UserAgent)
	if !ok {
		return config.CacheEntry{}, nil
	}
	return wire.ProbeFlavor(ctx, flavor, popts, config.CacheEntry{})
}

// ProbeAll returns the first usable discovery result across every known list
// endpoint, for a server URL of unknown family.
func ProbeAll(ctx context.Context, cfg config.ProviderConfig, opts DiscoverOptions) (config.CacheEntry, error) {
	def := flavorDefaults[llm.FlavorGeneric]
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}
	popts, ok := probeOptions(probeAllName, cfg, def, env, opts.Transport, opts.Log, opts.UserAgent)
	if !ok {
		return config.CacheEntry{}, errors.New("no baseUrl")
	}
	return wire.ProbeAny(ctx, popts, config.CacheEntry{})
}

// probeAllName labels the ProbeAll client and its errors.
const probeAllName = "custom"

// Discover refreshes the cached model list for every provider that supports it
// and has not opted out, returning the updated cache and any warnings.
//
// It is never fatal: a provider that fails keeps whatever was cached before, so
// starting offline still works.
func Discover(ctx context.Context, f config.File, cache map[string]config.CacheEntry, opts DiscoverOptions) (map[string]config.CacheEntry, []Warning) {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	out := maps.Clone(cache)
	if out == nil {
		out = make(map[string]config.CacheEntry)
	}

	var warnings []Warning
	names := bulk.MapKeysSlice(f.Providers)
	slices.Sort(names) // deterministic warning order regardless of map iteration
	for _, name := range names {
		cfg := f.Providers[name]
		if cfg.Disabled {
			continue
		}
		flavor := flavorFor(name, cfg)
		def := flavorDefaults[flavor]
		if !orBool(def.discover, cfg.Discover) {
			continue // explicitly opted out
		}
		prev := out[name]
		ttl := hostedTTL // a flavor's discovery result stays fresh per its kind
		if flavor == llm.FlavorLMStudio || flavor == llm.FlavorLlamaCpp {
			ttl = localTTL
		}
		if !opts.Force && fresh(prev, ttl, now()) {
			continue
		}

		env := opts.Env
		if env == nil {
			env = os.Getenv
		}
		popts, ok := probeOptions(name, cfg, def, env, opts.Transport, opts.Log, opts.UserAgent)
		if !ok {
			warnings = append(warnings, Warning{Kind: WarningDiscoveryFailed, Provider: name,
				Message: "discovery for " + name + " failed: no baseUrl"})
			continue
		}

		entry, err := wire.ProbeFlavor(ctx, flavor, popts, prev)
		if err != nil {
			warnings = append(warnings, Warning{Kind: WarningDiscoveryFailed, Provider: name,
				Message: "discovery for " + name + " failed: " + err.Error()})
			continue // the stale entry stays in place
		}
		out[name] = entry
	}
	if opts.OnWarning != nil {
		for _, w := range warnings {
			opts.OnWarning(w)
		}
	}
	return out, warnings
}
