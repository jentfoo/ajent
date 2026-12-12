package registry

import (
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

func TestProvidersProviderFor(t *testing.T) {
	t.Parallel()

	// one gateway serving two dialects, which is what per-model api is for
	f := config.File{Providers: map[string]config.ProviderConfig{
		"gateway": {
			BaseURL: "https://gw.example.com/v1",
			APIKey:  "k",
			Models: []config.ModelConfig{
				{ID: "chat", API: llm.DialectOpenAICompletions},
				{ID: "claude", API: llm.DialectAnthropic},
				{ID: "elsewhere", API: llm.DialectOpenAICompletions, BaseURL: "https://other.example.com/v1"},
			},
		},
	}}
	reg, warnings := NewRegistry(f, nil, RegistryOptions{})
	require.Empty(t, warnings)
	cache := NewProviders(reg)

	get := func(id string) llm.Provider {
		m, err := reg.Resolve("gateway/" + id)
		require.NoError(t, err)
		p, err := cache.ProviderFor(m)
		require.NoError(t, err)
		return p
	}

	t.Run("same_model_is_cached", func(t *testing.T) {
		first := get("chat")
		assert.Same(t, first, get("chat"))
	})

	t.Run("differing_dialect_gets_its_own_adapter", func(t *testing.T) {
		// the concrete types are wire-internal; pointer inequality is what the
		// cache contract needs
		assert.NotSame(t, get("chat"), get("claude"))
	})

	t.Run("differing_base_url_gets_its_own_adapter", func(t *testing.T) {
		assert.NotSame(t, get("chat"), get("elsewhere"))
	})

	// an edited apiKey reaches the next request, so the adapter must rebuild
	t.Run("credential_edit_rebuilds_adapter", func(t *testing.T) {
		first := get("chat")
		p := f.Providers["gateway"]
		p.APIKey = "rotated"
		edited := f
		edited.Providers = map[string]config.ProviderConfig{"gateway": p}
		require.Empty(t, cache.reg.SetFile(edited))
		assert.NotSame(t, first, get("chat"))
	})

	t.Run("identical_file_keeps_adapter", func(t *testing.T) {
		require.Empty(t, cache.reg.SetFile(f)) // an unchanged re-read keeps the era
		first := get("chat")
		require.Empty(t, cache.reg.SetFile(f))
		assert.Same(t, first, get("chat"))
	})

	// the registry is the one place a harness sets these, and every adapter it
	// builds carries them through to the request
	t.Run("registry_env_keys_chat", func(t *testing.T) {
		srv, sent := recordServer(t, "anthropic/text.sse", "text/event-stream")
		reg, _ := NewRegistry(config.File{Providers: map[string]config.ProviderConfig{"anthropic": {
			BaseURL: srv.URL, APIKeyEnv: "LLM_TEST_PROVIDER_KEY",
			Models: []config.ModelConfig{{ID: "m1"}},
		}}}, nil, RegistryOptions{Env: func(k string) string {
			if k == "LLM_TEST_PROVIDER_KEY" {
				return "sk-from-env" // the real environment never holds it
			}
			return ""
		}})
		m, err := reg.Resolve("anthropic/m1")
		require.NoError(t, err)
		p, err := NewProviders(reg).ProviderFor(m)
		require.NoError(t, err)

		_, err = llm.Complete(t.Context(), p, llm.Request{Model: m, Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)
		assert.Equal(t, "sk-from-env", sent()[0].Header.Get("x-api-key"))
	})

	t.Run("registry_transport_refresh_and_chat", func(t *testing.T) {
		// one RoundTripper answers the discovery list and the chat stream, so a
		// harness testing through a fake never needs a socket
		models, err := os.ReadFile(filepath.Join("..", "testdata", "anthropic", "models.json"))
		require.NoError(t, err)
		text, err := os.ReadFile(filepath.Join("..", "testdata", "anthropic", "text.sse"))
		require.NoError(t, err)
		var paths []string
		tr := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			paths = append(paths, r.URL.Path)
			switch r.URL.Path {
			case "/v1/models":
				return statusResponse(http.StatusOK, string(models), r), nil
			case "/v1/messages":
				return statusResponse(http.StatusOK, string(text), r), nil
			}
			return statusResponse(http.StatusNotFound, "no such path", r), nil
		})
		optIn := true
		reg, _ := NewRegistry(config.File{Providers: map[string]config.ProviderConfig{"anthropic": {
			BaseURL: "http://registry.test", APIKey: "k", Discover: &optIn,
		}}}, nil, RegistryOptions{Transport: tr, Env: func(string) string { return "" }})

		cache, warnings := reg.Refresh(t.Context(), DiscoverOptions{Now: func() time.Time { return testNow }})
		assert.Empty(t, warnings)
		assert.Len(t, cache["anthropic"].Models, 2)

		m, err := reg.Resolve("anthropic/claude-opus-4-1")
		require.NoError(t, err)
		p, err := NewProviders(reg).ProviderFor(m)
		require.NoError(t, err)
		_, err = llm.Complete(t.Context(), p, llm.Request{Model: m, Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)

		assert.Equal(t, []string{"/v1/models", "/v1/messages"}, paths)
	})

	t.Run("registry_log_sees_each_attempt", func(t *testing.T) {
		text, err := os.ReadFile(filepath.Join("..", "testdata", "anthropic", "text.sse"))
		require.NoError(t, err)
		var hits atomic.Int32
		tr := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if hits.Add(1) == 1 {
				return statusResponse(http.StatusTooManyRequests, "slow down", r), nil
			}
			return statusResponse(http.StatusOK, string(text), r), nil
		})
		var events []llm.HTTPLogEvent
		reg, _ := NewRegistry(config.File{Providers: map[string]config.ProviderConfig{"anthropic": {
			BaseURL: "http://registry.test", APIKey: "sk-log-secret",
			Models: []config.ModelConfig{{ID: "m1"}},
			Retry:  llm.RetryPolicy{Attempts: 2, Base: llm.Duration(time.Millisecond)},
		}}}, nil, RegistryOptions{
			Transport: tr,
			Log:       func(ev llm.HTTPLogEvent) { events = append(events, ev) },
		})
		m, err := reg.Resolve("anthropic/m1")
		require.NoError(t, err)
		p, err := NewProviders(reg).ProviderFor(m)
		require.NoError(t, err)

		_, err = llm.Complete(t.Context(), p, llm.Request{Model: m, Messages: []llm.Message{llm.Text(llm.RoleUser, "hi")}})
		require.NoError(t, err)

		require.Len(t, events, 2) // one per attempt, each with its own outcome
		assert.Equal(t, http.StatusTooManyRequests, events[0].Status)
		assert.Equal(t, http.StatusOK, events[1].Status)
		assert.Equal(t, 1, events[0].Attempt)
		assert.Equal(t, 2, events[1].Attempt)
		for _, ev := range events {
			assert.Equal(t, "[redacted]", ev.Header.Get("x-api-key"))
			assert.NotContains(t, ev.URL, "sk-log-secret")
		}
	})
}

// Concurrent ProviderFor for one model must hand back the same cached adapter,
// with no race on the map or the era key.
func TestProvidersProviderForConcurrent(t *testing.T) {
	t.Parallel()

	f := config.File{Providers: map[string]config.ProviderConfig{
		"local": {API: llm.DialectOpenAICompletions, BaseURL: "http://x/v1",
			Models: []config.ModelConfig{{ID: "m1"}}},
	}}
	reg, warnings := NewRegistry(f, nil, RegistryOptions{})
	require.Empty(t, warnings)
	cache := NewProviders(reg)
	m, err := reg.Resolve("local/m1")
	require.NoError(t, err)

	first, err := cache.ProviderFor(m)
	require.NoError(t, err)

	const goroutines = 8
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, perr := cache.ProviderFor(m)
			if perr != nil {
				t.Error(perr)
				return
			}
			if p != first { // the adapter is built once and shared
				t.Error("concurrent ProviderFor returned distinct adapters")
			}
		}()
	}
	wg.Wait()
}
