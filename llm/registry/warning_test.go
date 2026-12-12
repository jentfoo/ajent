package registry

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

func TestWarningSites(t *testing.T) {
	t.Parallel()

	models := func(ids ...string) []config.ModelConfig {
		out := make([]config.ModelConfig, 0, len(ids))
		for _, id := range ids {
			out = append(out, config.ModelConfig{ID: id})
		}
		return out
	}

	tests := []struct {
		name     string
		file     config.File
		cache    map[string]config.CacheEntry
		kind     WarningKind
		provider string
		model    string
		message  string
	}{
		{
			name: "default_model_unknown",
			file: config.File{DefaultModel: "nope", Providers: map[string]config.ProviderConfig{
				"p": {Flavor: llm.FlavorAnthropic, Models: models("m")}}},
			kind: DefaultModelUnknown, model: "nope",
			message: "defaultModel nope not found",
		},
		{
			name: "unknown_flavor",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"lmstudio": {Flavor: llm.FlavorUnknown, Models: models("m")}}},
			kind: UnknownFlavor, provider: "lmstudio",
			message: "provider lmstudio: unknown flavor ignored, using lmstudio; want one of " +
				joinFlavors(),
		},
		{
			name: "unsupported_api_provider",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"p": {API: llm.DialectUnknown, Models: models("m")}}},
			kind: UnsupportedAPI, provider: "p",
			message: "provider p: unsupported api, provider disabled; want one of " + dialectChoices(),
		},
		{
			name: "unsupported_api_model",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"p": {Models: []config.ModelConfig{{ID: "m", API: llm.DialectUnknown}}}}},
			kind: UnsupportedAPI, provider: "p", model: "m",
			message: "provider p model m: unsupported api, model skipped; want one of " + dialectChoices(),
		},
		{
			name: "compat_provider_scope",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"p": {Models: models("m"), Compat: &config.Compat{ForceAdaptiveThinking: ptr(true)}}}},
			kind: Compat, provider: "p",
			message: `provider p: compat field "forceAdaptiveThinking" is ignored by dialect openai-completions`,
		},
		{
			name: "compat_model_scope",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"p": {Models: []config.ModelConfig{{ID: "m",
					Compat: &config.Compat{ForceAdaptiveThinking: ptr(true)}}}}}},
			kind: Compat, provider: "p", model: "m",
			message: `provider p model m: compat field "forceAdaptiveThinking" is ignored by dialect openai-completions`,
		},
		{
			name: "compat_collapsed_alias",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"p": {Models: []config.ModelConfig{{ID: "a", Compat: &config.Compat{
					SupportsStreamUsage: ptr(true), SupportsUsageInStreaming: ptr(false)}}}}}},
			cache: map[string]config.CacheEntry{"p": {Models: []config.ModelConfig{
				{ID: "a", Compat: &config.Compat{SupportsStore: ptr(true)}},
			}}},
			kind: Compat, provider: "p", model: "a",
			message: "provider p: model a: compat sets both supportsUsageInStreaming and " +
				"supportsStreamUsage; supportsUsageInStreaming wins",
		},
		{
			name: "unknown_discover_add",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"p": {Models: models("m"), DiscoverAdd: "resident"}}},
			kind: UnknownDiscoverAdd, provider: "p",
			message: `provider p: unknown discoverAdd "resident"; want "loaded" or "all"`,
		},
		{
			name: "no_models",
			file: config.File{Providers: map[string]config.ProviderConfig{"p": {}}},
			kind: NoModels, provider: "p",
			message: `provider p has no models; add a "models" array or set "discover": true`,
		},
		{
			name: "empty_model_id",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"p": {Models: models("")}}},
			kind: EmptyModelID, provider: "p",
			message: "provider p: empty model id skipped",
		},
		{
			name: "duplicate_alias",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"p": {Models: []config.ModelConfig{
					{ID: "one", Aliases: []string{"shared"}},
					{ID: "two", Aliases: []string{"shared"}},
				}}}},
			kind: DuplicateAlias, provider: "p", model: "shared",
			message: `model alias "shared" is claimed by both p/one and p/two; ` +
				"resolving it reports the ambiguity",
		},
		{
			name: "duplicate_model_id",
			file: config.File{Providers: map[string]config.ProviderConfig{
				"p": {Models: models("m", "m")}}},
			kind: Other, provider: "p", model: "m",
			message: "model p/m is listed more than once; the last entry wins",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, warnings := NewRegistry(tc.file, tc.cache, RegistryOptions{})
			require.NotEmpty(t, warnings)
			w := warnings[0]
			assert.Equal(t, tc.kind, w.Kind)
			assert.Equal(t, tc.provider, w.Provider)
			assert.Equal(t, tc.model, w.Model)
			assert.Equal(t, tc.message, w.Message)
			assert.Equal(t, w.Message, w.String())
		})
	}
}

// joinFlavors spells the flavor list the unknown-flavor warning names, so the
// expected message does not duplicate the catalogue.
func joinFlavors() string { return strings.Join(flavorChoices(), ", ") }

func TestWarningKindString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind WarningKind
		want string
	}{
		{Other, "other"},
		{DefaultModelUnknown, "default_model_unknown"},
		{UnknownFlavor, "unknown_flavor"},
		{UnsupportedAPI, "unsupported_api"},
		{Compat, "compat"},
		{UnknownDiscoverAdd, "unknown_discover_add"},
		{NoModels, "no_models"},
		{EmptyModelID, "empty_model_id"},
		{DuplicateAlias, "duplicate_alias"},
		{DiscoveryFailed, "discovery_failed"},
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.kind.String())
		})
	}
}

func TestWarningDiscoveryFailed(t *testing.T) {
	t.Parallel()

	tr := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return statusResponse(http.StatusInternalServerError, "boom", r), nil
	})
	f := config.File{Providers: map[string]config.ProviderConfig{
		"llamacpp": {BaseURL: "http://127.0.0.1:9", Retry: llm.RetryPolicy{Attempts: 1}},
	}}
	o := DiscoverOptions{Transport: tr, Force: true}

	_, warnings := Discover(t.Context(), f, nil, o)
	require.Len(t, warnings, 1)
	w := warnings[0]
	assert.Equal(t, DiscoveryFailed, w.Kind)
	assert.Equal(t, "llamacpp", w.Provider)
	assert.Empty(t, w.Model)
	assert.Contains(t, w.Message, "discovery for llamacpp failed")
}

func TestOnWarning(t *testing.T) {
	t.Parallel()

	// warningFile is three providers each listing no models, so a rebuild warns
	// once per provider and the order follows the sorted names.
	warningFile := func() config.File {
		return config.File{Providers: map[string]config.ProviderConfig{
			"zeta": {}, "alpha": {}, "mid": {},
		}}
	}

	t.Run("new_registry_emits_the_returned_slice", func(t *testing.T) {
		var seen []Warning
		_, warnings := NewRegistry(warningFile(), nil,
			RegistryOptions{OnWarning: func(w Warning) { seen = append(seen, w) }})

		require.NotEmpty(t, warnings)
		assert.Equal(t, warnings, seen)
	})

	t.Run("nil_callback_is_a_noop", func(t *testing.T) {
		_, warnings := NewRegistry(warningFile(), nil, RegistryOptions{})
		assert.NotEmpty(t, warnings)
	})

	t.Run("order_follows_sorted_providers", func(t *testing.T) {
		var providers []string
		NewRegistry(warningFile(), nil, RegistryOptions{
			OnWarning: func(w Warning) { providers = append(providers, w.Provider) }})

		assert.Equal(t, []string{"alpha", "mid", "zeta"}, providers)
	})

	t.Run("load_and_set_file_emit", func(t *testing.T) {
		var seen []Warning
		reg, _ := NewRegistry(config.File{}, nil,
			RegistryOptions{OnWarning: func(w Warning) { seen = append(seen, w) }})

		warnings := reg.Load(warningFile(), nil)
		require.NotEmpty(t, warnings)
		assert.Equal(t, warnings, seen)

		seen = nil
		warnings = reg.SetFile(warningFile())
		require.NotEmpty(t, warnings)
		assert.Equal(t, warnings, seen)
	})

	t.Run("refresh_emits_the_combined_slice_once", func(t *testing.T) {
		// discovery here warns about nothing, so the only warning is the rebuild's;
		// a double emission through both channels would report it twice
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"p":          {},
			"openrouter": {BaseURL: srv.URL}, // discovers and fills in
		}}
		var seen []Warning
		reg, warnings := NewRegistry(f, nil,
			RegistryOptions{OnWarning: func(w Warning) { seen = append(seen, w) }})
		require.Len(t, warnings, 2) // both providers warn before discovery has run

		opts := DiscoverOptions{Now: func() time.Time { return testNow }, Force: true}
		_, refreshed := reg.Refresh(t.Context(), opts)
		require.Len(t, refreshed, 1)
		combined := append(slices.Clone(warnings), refreshed...)
		assert.Equal(t, combined, seen) // one emission per warning
	})

	t.Run("discover_emits", func(t *testing.T) {
		tr := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return statusResponse(http.StatusInternalServerError, "boom", r), nil
		})
		f := config.File{Providers: map[string]config.ProviderConfig{
			"llamacpp": {BaseURL: "http://127.0.0.1:9", Retry: llm.RetryPolicy{Attempts: 1}},
		}}
		var seen []Warning
		_, warnings := Discover(t.Context(), f, nil, DiscoverOptions{
			Transport: tr, Force: true,
			OnWarning: func(w Warning) { seen = append(seen, w) }})

		require.Len(t, warnings, 1)
		assert.Equal(t, warnings, seen)
	})
}
