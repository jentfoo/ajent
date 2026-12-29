package registry

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

var testNow = time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)

// roundTripperFunc adapts a function to http.RoundTripper for transport injection.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// statusResponse builds an HTTP response whose body carries the given message,
// standing in for a real server that answered.
func statusResponse(status int, msg string, r *http.Request) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(msg)),
		Request:    r,
	}
}

func TestFresh(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		entry    config.CacheEntry
		ttl      time.Duration
		expected bool
	}{
		{"within_ttl", config.CacheEntry{Models: []config.ModelConfig{{ID: "m"}},
			CheckedAt: testNow.Add(-time.Minute).UnixMilli()}, time.Hour, true},
		{"past_ttl", config.CacheEntry{Models: []config.ModelConfig{{ID: "m"}},
			CheckedAt: testNow.Add(-2 * time.Hour).UnixMilli()}, time.Hour, false},
		{"never_checked", config.CacheEntry{Models: []config.ModelConfig{{ID: "m"}}}, time.Hour, false},
		{"no_models", config.CacheEntry{CheckedAt: testNow.UnixMilli()}, time.Hour, false},
		{"zero_entry", config.CacheEntry{}, time.Hour, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, fresh(tc.entry, tc.ttl, testNow))
		})
	}
}

// discoveryServer serves a fixture at the given path and counts the requests.
func discoveryServer(t *testing.T, path, fixture string, hits *int) *httptest.Server {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", "testdata", fixture))
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		*hits++
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDiscover(t *testing.T) {
	t.Parallel()

	opts := func() DiscoverOptions {
		return DiscoverOptions{
			Env: func(string) string { return "" },
			Now: func() time.Time { return testNow },
		}
	}

	t.Run("populates_an_undeclared_provider", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"openrouter": {BaseURL: srv.URL},
		}}

		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, warnings)
		assert.Equal(t, 1, hits)
		require.Contains(t, cache, "openrouter")
		assert.Len(t, cache["openrouter"].Models, 2)
	})

	t.Run("each_flavor_uses_its_own_endpoint", func(t *testing.T) {
		tests := []struct {
			flavor  string
			path    string
			fixture string
			models  int
		}{
			{"anthropic", "/v1/models", "anthropic/models.json", 2},
			{"openai", "/v1/models", "openaimodels/models.json", 3},
			{"zai", "/models", "openaimodels/models.json", 3},
			{"deepseek", "/models", "openaimodels/models.json", 3},
			{"google", "/models", "openaimodels/models.json", 3},
			{"openrouter", "/models", "openrouter/models.json", 2},
			{"vercel-ai-gateway", "/v1/models", "vercel/models.json", 3},
			{"lmstudio", "/api/v1/models", "lmstudio/models-v1.json", 2},
			{"llamacpp", "/props", "llamacpp/props.json", 1},
		}
		for _, tc := range tests {
			t.Run(tc.flavor, func(t *testing.T) {
				var hits int
				srv := discoveryServer(t, tc.path, tc.fixture, &hits)
				f := config.File{Providers: map[string]config.ProviderConfig{
					tc.flavor: {BaseURL: srv.URL},
				}}

				cache, warnings := Discover(t.Context(), f, nil, opts())
				assert.Empty(t, warnings)
				assert.Equal(t, 1, hits)
				assert.Len(t, cache[tc.flavor].Models, tc.models)
			})
		}
	})

	t.Run("generic_provider_discovers_via_openai_list", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/v1/models", "openaimodels/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"lutra": {BaseURL: srv.URL, Discover: ptr(true)},
		}}

		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, warnings)
		require.Contains(t, cache, "lutra")
		assert.Len(t, cache["lutra"].Models, 3)
	})

	t.Run("opencode_list_needs_opt_in", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/v1/models", "opencode/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{"opencode": {BaseURL: srv.URL + "/v1"}}}

		_, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, warnings)
		assert.Zero(t, hits) // off by default, so nothing is asked

		optedIn := f.Providers["opencode"]
		optedIn.Discover = ptr(true)
		f.Providers["opencode"] = optedIn
		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, warnings)
		require.Contains(t, cache, "opencode")
		require.Len(t, cache["opencode"].Models, 3)
		assert.Equal(t, 1, hits) // asked at /v1/models once, under the base's own /v1
		// every entry carries the protocol endpoint it is served on
		assert.Equal(t, llm.DialectAnthropic, cache["opencode"].Models[1].API)
		assert.Equal(t, "https://opencode.ai/inference/anthropic", cache["opencode"].Models[1].BaseURL)
	})

	t.Run("generic_base_ending_in_v1_drops_the_prefix", func(t *testing.T) {
		// a base URL that already carries /v1 must not be asked for /v1/v1/models
		var hits int
		srv := discoveryServer(t, "/v1/models", "openaimodels/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"lutra": {BaseURL: srv.URL + "/v1", Discover: ptr(true)},
		}}

		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, warnings)
		require.Contains(t, cache, "lutra")
		// a plain OpenAI server reports no status, every listed model stays available
		assert.Len(t, cache["lutra"].Models, 3)
		assert.Equal(t, 1, hits) // served at /v1/models once, not /v1/v1/models
	})

	t.Run("lmstudio_native_list_anchors_at_the_server_root", func(t *testing.T) {
		// the native list lives outside the /v1 prefix, so a base carrying /v1 must
		// not be asked for /v1/api/v1/models and lose the loaded context length
		var hits int
		srv := discoveryServer(t, "/api/v1/models", "lmstudio/models-v1.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"lmstudio": {BaseURL: srv.URL + "/v1"},
		}}

		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, warnings)
		require.Contains(t, cache, "lmstudio")
		models := cache["lmstudio"].Models
		require.Len(t, models, 2)
		require.NotNil(t, models[0].ContextWindow)
		assert.Equal(t, 4096, *models[0].ContextWindow) // the native metadata survived
		assert.Equal(t, 1, hits)
	})

	t.Run("llamacpp_props_anchors_at_the_server_root", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/props", "llamacpp/props.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"llamacpp": {BaseURL: srv.URL + "/v1"},
		}}

		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, warnings)
		require.Contains(t, cache, "llamacpp")
		assert.Len(t, cache["llamacpp"].Models, 1)
		assert.Equal(t, 1, hits)
	})

	t.Run("generic_without_opt_in_is_skipped", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"lutra": {BaseURL: "http://127.0.0.1:1"},
		}}
		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, cache)
		assert.Empty(t, warnings)
	})

	t.Run("llamacpp_router_falls_back_to_openai_list", func(t *testing.T) {
		var propsHits, modelsHits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/props":
				propsHits++
				data, _ := os.ReadFile(filepath.Join("..", "testdata", "llamacpp", "props_router.json"))
				_, _ = w.Write(data)
			case "/v1/models":
				modelsHits++
				data, _ := os.ReadFile(filepath.Join("..", "testdata", "openaimodels", "models_router.json"))
				_, _ = w.Write(data)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		f := config.File{Providers: map[string]config.ProviderConfig{
			"llamacpp": {BaseURL: srv.URL},
		}}
		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, warnings)
		require.Contains(t, cache, "llamacpp")
		// only the loaded model surfaces, and unloaded router entries are dropped
		models := cache["llamacpp"].Models
		require.Len(t, models, 1)
		assert.Equal(t, "unsloth/GLM-5.3-Flash-GGUF:Q6_K_XL", models[0].ID)
		require.NotNil(t, models[0].ContextWindow)
		assert.Equal(t, 667392, *models[0].ContextWindow) // meta.n_ctx
		assert.Equal(t, 1, propsHits)                     // consulted first
		assert.Equal(t, 1, modelsHits)                    // then the fallback won
	})

	t.Run("unreachable_server_skips_the_fallback", func(t *testing.T) {
		if testing.Short() {
			t.Skip("-short mode")
		}
		// a dead server fails every endpoint. Only the primary is tried once its own
		// retry ladder is spent, rather than doubling it on /v1/models
		var trips atomic.Int32
		tr := roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			trips.Add(1)
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		})
		o := opts()
		o.Transport = tr
		f := config.File{Providers: map[string]config.ProviderConfig{
			"llamacpp": {BaseURL: "http://127.0.0.1:9", Retry: llm.RetryPolicy{Attempts: 1}},
		}}

		_, warnings := Discover(t.Context(), f, nil, o)
		require.Len(t, warnings, 1)
		assert.Equal(t, 1, int(trips.Load())) // primary tried once, no fallback
	})

	t.Run("http_failure_retries_the_next_candidate", func(t *testing.T) {
		// a reachable server that answers unhelpfully still falls through. The first
		// failure is the one reported when neither candidate yields models.
		var trips atomic.Int32
		tr := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			trips.Add(1)
			if strings.HasSuffix(r.URL.Path, "/v1/models") {
				return statusResponse(http.StatusForbidden, "forbidden models", r), nil
			}
			return statusResponse(http.StatusBadRequest, "bad props", r), nil
		})
		o := opts()
		o.Transport = tr
		f := config.File{Providers: map[string]config.ProviderConfig{
			"llamacpp": {BaseURL: "http://127.0.0.1:9", Retry: llm.RetryPolicy{Attempts: 1}},
		}}
		prev := map[string]config.CacheEntry{"llamacpp": {Models: []config.ModelConfig{{ID: "cached"}}}}

		cache, warnings := Discover(t.Context(), f, prev, o)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "bad props")      // the first failure is reported
		assert.Equal(t, 2, int(trips.Load()))                     // both candidates tried once each
		assert.Equal(t, "cached", cache["llamacpp"].Models[0].ID) // stale entry kept
	})

	t.Run("fresh_cache_skips_the_network", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{"openrouter": {BaseURL: srv.URL}}}
		prev := map[string]config.CacheEntry{"openrouter": {
			Models:    []config.ModelConfig{{ID: "cached"}},
			CheckedAt: testNow.Add(-time.Minute).UnixMilli(),
		}}

		cache, _ := Discover(t.Context(), f, prev, opts())
		assert.Zero(t, hits)
		assert.Equal(t, "cached", cache["openrouter"].Models[0].ID)
	})

	t.Run("force_ignores_the_time_to_live", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{"openrouter": {BaseURL: srv.URL}}}
		prev := map[string]config.CacheEntry{"openrouter": {
			Models:    []config.ModelConfig{{ID: "cached"}},
			CheckedAt: testNow.UnixMilli(),
		}}

		o := opts()
		o.Force = true
		_, _ = Discover(t.Context(), f, prev, o)
		assert.Equal(t, 1, hits)
	})

	t.Run("local_providers_expire_sooner", func(t *testing.T) {
		// a loaded model changes far more often than a hosted catalogue
		var hits int
		srv := discoveryServer(t, "/props", "llamacpp/props.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{"llamacpp": {BaseURL: srv.URL}}}
		prev := map[string]config.CacheEntry{"llamacpp": {
			Models:    []config.ModelConfig{{ID: "cached"}},
			CheckedAt: testNow.Add(-5 * time.Minute).UnixMilli(), // fresh for hosted, stale here
		}}

		_, _ = Discover(t.Context(), f, prev, opts())
		assert.Equal(t, 1, hits)
	})

	t.Run("opt_out_is_honoured", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"openrouter": {BaseURL: srv.URL, Discover: ptr(false)},
		}}

		_, warnings := Discover(t.Context(), f, nil, opts())
		assert.Zero(t, hits)
		assert.Empty(t, warnings)
	})

	t.Run("providers_without_discovery_are_skipped", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"kimi": {BaseURL: "http://127.0.0.1:1"},
		}}
		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.Empty(t, cache)
		assert.Empty(t, warnings)
	})

	t.Run("disabled_provider_is_skipped", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{
			"openrouter": {BaseURL: srv.URL, Disabled: true},
		}}

		_, _ = Discover(t.Context(), f, nil, opts())
		assert.Zero(t, hits)
	})

	t.Run("failure_warns_and_keeps_the_stale_entry", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		f := config.File{Providers: map[string]config.ProviderConfig{
			"openrouter": {BaseURL: srv.URL, Retry: llm.RetryPolicy{Attempts: 1}},
		}}
		prev := map[string]config.CacheEntry{"openrouter": {Models: []config.ModelConfig{{ID: "cached"}}}}

		cache, warnings := Discover(t.Context(), f, prev, opts())
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "openrouter")
		assert.Equal(t, "cached", cache["openrouter"].Models[0].ID)
	})

	t.Run("offline_with_no_cache_yields_nothing", func(t *testing.T) {
		f := config.File{Providers: map[string]config.ProviderConfig{
			"lmstudio": {BaseURL: "http://127.0.0.1:1", Retry: llm.RetryPolicy{Attempts: 1}},
		}}
		cache, warnings := Discover(t.Context(), f, nil, opts())
		assert.NotEmpty(t, warnings)
		assert.Empty(t, cache["lmstudio"].Models)
	})

	t.Run("source_cache_is_not_mutated", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openrouter/models.json", &hits)
		f := config.File{Providers: map[string]config.ProviderConfig{"openrouter": {BaseURL: srv.URL}}}
		prev := map[string]config.CacheEntry{"openrouter": {Models: []config.ModelConfig{{ID: "cached"}}}}

		_, _ = Discover(t.Context(), f, prev, opts())
		assert.Equal(t, "cached", prev["openrouter"].Models[0].ID)
	})
}

func TestProbeProvider(t *testing.T) {
	t.Parallel()

	envOff := func(string) string { return "" }

	t.Run("asks_the_flavors_endpoint", func(t *testing.T) {
		var hits int
		srv := discoveryServer(t, "/models", "openaimodels/models.json", &hits)
		entry, err := ProbeProvider(t.Context(), "zai",
			config.ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "ZAI_API_KEY"},
			DiscoverOptions{Env: envOff})
		require.NoError(t, err)
		assert.Equal(t, 1, hits)
		assert.Len(t, entry.Models, 3)
		assert.Contains(t, entry.Source, "/models")
	})

	t.Run("anthropic_list_is_parsed", func(t *testing.T) {
		srv := discoveryServer(t, "/v1/models", "anthropic/models.json", new(int))
		entry, err := ProbeProvider(t.Context(), "anthropic",
			config.ProviderConfig{BaseURL: srv.URL},
			DiscoverOptions{Env: envOff})
		require.NoError(t, err)
		require.Len(t, entry.Models, 2)
		assert.Equal(t, "claude-sonnet-4-5", entry.Models[0].ID)
		assert.Equal(t, "Claude Sonnet 4.5", entry.Models[0].Name)
	})

	t.Run("flavor_without_a_spec_is_not_an_error", func(t *testing.T) {
		entry, err := ProbeProvider(t.Context(), "kimi", config.ProviderConfig{}, DiscoverOptions{Env: envOff})
		require.NoError(t, err)
		assert.Empty(t, entry.Models)
	})

	t.Run("probe_all_prefers_the_native_local_list", func(t *testing.T) {
		var hits []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits = append(hits, r.URL.Path)
			switch r.URL.Path {
			case "/api/v1/models":
				data, err := os.ReadFile(filepath.Join("..", "testdata", "lmstudio", "models-v1.json"))
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				_, _ = w.Write(data)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		entry, err := ProbeAll(t.Context(), config.ProviderConfig{BaseURL: srv.URL}, DiscoverOptions{Env: envOff})
		require.NoError(t, err)
		require.Len(t, entry.Models, 2)
		// the native list carries the loaded context length the OpenAI list lacks
		require.NotNil(t, entry.Models[0].ContextWindow)
		assert.Equal(t, 4096, *entry.Models[0].ContextWindow)
		assert.Equal(t, []string{"/api/v1/models"}, hits)
	})

	t.Run("probe_all_roots_native_lists_under_a_v1_base", func(t *testing.T) {
		var hits []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits = append(hits, r.URL.Path)
			if r.URL.Path == "/api/v1/models" {
				data, err := os.ReadFile(filepath.Join("..", "testdata", "lmstudio", "models-v1.json"))
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				_, _ = w.Write(data)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)

		entry, err := ProbeAll(t.Context(),
			config.ProviderConfig{BaseURL: srv.URL + "/v1"}, DiscoverOptions{Env: envOff})
		require.NoError(t, err)
		assert.Len(t, entry.Models, 2)
		assert.Equal(t, []string{"/api/v1/models"}, hits)
	})

	t.Run("probe_all_falls_through_to_the_openai_list", func(t *testing.T) {
		srv := discoveryServer(t, "/v1/models", "openaimodels/models.json", new(int))

		entry, err := ProbeAll(t.Context(),
			config.ProviderConfig{BaseURL: srv.URL, Discover: ptr(true)}, DiscoverOptions{Env: envOff})
		require.NoError(t, err)
		assert.Len(t, entry.Models, 3)
	})

	t.Run("probe_all_names_the_custom_provider_on_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)

		_, err := ProbeAll(t.Context(), config.ProviderConfig{BaseURL: srv.URL}, DiscoverOptions{Env: envOff})
		require.Error(t, err)
		assert.Contains(t, err.Error(), probeAllName)
	})

	t.Run("failure_names_the_provider", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// 401 classifies as permanent, so the retry ladder never runs
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)

		_, err := ProbeProvider(t.Context(), "zai",
			config.ProviderConfig{BaseURL: srv.URL}, DiscoverOptions{Env: envOff})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "zai")
	})
}
