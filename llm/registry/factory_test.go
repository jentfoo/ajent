package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

func TestNewProviderLocalChatPath(t *testing.T) {
	t.Parallel()

	t.Run("llamacpp_v1_base_never_doubles", func(t *testing.T) {
		// a user-typed /v1 is stripped then the chat path pins the prefix, so both
		// spellings of the server URL hit /v1/chat/completions exactly once
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		p, m, err := NewProvider("llamacpp", config.ProviderConfig{Flavor: llm.FlavorLlamaCpp},
			llm.FlavorLlamaCpp, ProviderOptions{
				Dialect: llm.DialectOpenAICompletions, BaseURL: srv.URL + "/v1",
			})
		require.NoError(t, err)
		m.ID = "m1"

		s, err := p.Stream(t.Context(), llm.Request{Model: m})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		assert.Equal(t, "/v1/chat/completions", sent()[0].Path)
	})

	t.Run("llamacpp_bare_host_pins_v1", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		p, m, err := NewProvider("llamacpp", config.ProviderConfig{Flavor: llm.FlavorLlamaCpp},
			llm.FlavorLlamaCpp, ProviderOptions{
				Dialect: llm.DialectOpenAICompletions, BaseURL: srv.URL,
			})
		require.NoError(t, err)
		m.ID = "m1"

		s, err := p.Stream(t.Context(), llm.Request{Model: m})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		assert.Equal(t, "/v1/chat/completions", sent()[0].Path)
	})

	t.Run("generic_bare_host_appends_default", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		p, m, err := NewProvider("myserver", config.ProviderConfig{}, llm.FlavorGeneric, ProviderOptions{
			Dialect: llm.DialectOpenAICompletions, BaseURL: srv.URL,
		})
		require.NoError(t, err)
		m.ID = "m1"

		s, err := p.Stream(t.Context(), llm.Request{Model: m})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		assert.Equal(t, "/chat/completions", sent()[0].Path)
	})
}

func TestNewProviderFlavorFallback(t *testing.T) {
	t.Parallel()

	// streamAnthropic binds p and asserts the wire hit Messages with its auth.
	streamAnthropic := func(t *testing.T, name string, cfg config.ProviderConfig,
		flavor llm.Flavor) []recordedRequest {
		t.Helper()

		srv, sent := recordServer(t, "anthropic/text.sse", "text/event-stream")
		cfg.BaseURL = srv.URL
		p, m, err := NewProvider(name, cfg, flavor, ProviderOptions{})
		require.NoError(t, err)
		m.ID = "m1"

		s, err := p.Stream(t.Context(), llm.Request{Model: m})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		return sent()
	}

	t.Run("unset_uses_the_configured_flavor", func(t *testing.T) {
		requests := streamAnthropic(t, "custom",
			config.ProviderConfig{Flavor: llm.FlavorAnthropic, APIKey: "k"}, llm.FlavorUnset)

		require.Len(t, requests, 1)
		assert.Equal(t, "/v1/messages", requests[0].Path) // the flavor's dialect
		assert.Equal(t, "k", requests[0].Header.Get("x-api-key"))
	})

	t.Run("unset_resolves_a_named_provider", func(t *testing.T) {
		requests := streamAnthropic(t, "anthropic",
			config.ProviderConfig{APIKey: "k"}, llm.FlavorUnset)

		require.Len(t, requests, 1)
		assert.Equal(t, "/v1/messages", requests[0].Path)
	})

	t.Run("unset_unknown_name_is_generic", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		p, m, err := NewProvider("mybox",
			config.ProviderConfig{BaseURL: srv.URL, APIKey: "k"}, llm.FlavorUnset, ProviderOptions{})
		require.NoError(t, err)
		m.ID = "m1"

		s, err := p.Stream(t.Context(), llm.Request{Model: m})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		requests := sent()
		require.Len(t, requests, 1)
		assert.Equal(t, "/chat/completions", requests[0].Path) // the generic dialect
		assert.Equal(t, "Bearer k", requests[0].Header.Get("Authorization"))
	})

	t.Run("explicit_generic_stays_generic_for_a_named_provider", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		p, m, err := NewProvider("anthropic",
			config.ProviderConfig{BaseURL: srv.URL, APIKey: "k"}, llm.FlavorGeneric, ProviderOptions{})
		require.NoError(t, err)
		m.ID = "m1"

		s, err := p.Stream(t.Context(), llm.Request{Model: m})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		requests := sent()
		require.Len(t, requests, 1)
		assert.Equal(t, "/chat/completions", requests[0].Path)
		assert.Equal(t, "Bearer k", requests[0].Header.Get("Authorization")) // never x-api-key
	})

	t.Run("explicit_anthropic_keeps_its_auth", func(t *testing.T) {
		requests := streamAnthropic(t, "custom",
			config.ProviderConfig{APIKey: "k"}, llm.FlavorAnthropic)

		require.Len(t, requests, 1)
		assert.Equal(t, "k", requests[0].Header.Get("x-api-key"))
		assert.NotEmpty(t, requests[0].Header.Get("anthropic-version"))
	})
}

func TestNewProviderModel(t *testing.T) {
	t.Parallel()

	t.Run("declared_entry_resolved", func(t *testing.T) {
		window, maxTokens := 32000, 4096
		var noTemp bool
		_, m, err := NewProvider("local", config.ProviderConfig{
			BaseURL: "http://localhost:8080/v1",
			Compat:  &config.Compat{SupportsTemperature: &noTemp},
			Models: []config.ModelConfig{
				{ID: "first", ContextWindow: &window, MaxTokens: &maxTokens, Aliases: []string{"a"}},
				{ID: "second"},
			},
		}, llm.FlavorLMStudio, ProviderOptions{})
		require.NoError(t, err)
		assert.Equal(t, "local", m.Provider)
		assert.Equal(t, "first", m.ID)
		assert.Equal(t, 32000, m.ContextWindow)
		assert.Equal(t, 4096, m.MaxOutput)
		assert.Equal(t, "http://localhost:8080/v1", m.BaseURL)
		assert.Equal(t, llm.DialectOpenAICompletions, m.Caps.Dialect)
		assert.True(t, m.Caps.RequiresUserOpener, "flavor defaults reach caps")
		assert.False(t, m.Caps.Temperature, "provider compat reaches caps")
	})

	t.Run("no_models_empty_id", func(t *testing.T) {
		p, m, err := NewProvider("local", config.ProviderConfig{BaseURL: "http://localhost:8080"},
			llm.FlavorLMStudio, ProviderOptions{})
		require.NoError(t, err)
		assert.NotNil(t, p)
		assert.Empty(t, m.ID)
		assert.Equal(t, llm.DialectOpenAICompletions, m.Caps.Dialect)
	})

	t.Run("forced_endpoint_wins", func(t *testing.T) {
		p, m, err := NewProvider("local", config.ProviderConfig{
			BaseURL: "http://ignored.example",
			Models:  []config.ModelConfig{{ID: "m", API: llm.DialectAnthropic}},
		}, llm.FlavorGeneric, ProviderOptions{
			Dialect: llm.DialectOpenAICompletions, BaseURL: "http://forced.example/v1",
		})
		require.NoError(t, err)
		assert.NotNil(t, p)
		assert.Equal(t, llm.DialectOpenAICompletions, m.Caps.Dialect)
		assert.Equal(t, "http://forced.example/v1", m.BaseURL)
	})

	t.Run("per_model_api_flows_through", func(t *testing.T) {
		// nothing forced: a declared per-model api names the model's dialect
		_, m, err := NewProvider("local", config.ProviderConfig{
			BaseURL: "http://localhost:8080",
			Models:  []config.ModelConfig{{ID: "m", API: llm.DialectAnthropic}},
		}, llm.FlavorGeneric, ProviderOptions{})
		require.NoError(t, err)
		assert.Equal(t, llm.DialectAnthropic, m.Caps.Dialect)
	})

	t.Run("per_model_dialect_takes_its_baseline", func(t *testing.T) {
		// a multi-dialect flavor owes a model on another of its dialects that
		// dialect's defaults, not the provider default's quirks
		_, m, err := NewProvider("opencode", config.ProviderConfig{
			APIKey: "k",
			Models: []config.ModelConfig{{ID: "claude-opus-4-7", API: llm.DialectAnthropic,
				BaseURL: "https://opencode.ai/inference/anthropic"}},
		}, llm.FlavorOpenCode, ProviderOptions{})
		require.NoError(t, err)
		assert.Equal(t, llm.DialectAnthropic, m.Caps.Dialect)
		assert.True(t, m.Caps.ReasoningReplay)
		assert.True(t, m.Caps.PromptCache)
		assert.Equal(t, llm.AffinityOpenCode, m.Caps.SessionAffinityFormat)
	})

	t.Run("per_model_base_url_flows_through", func(t *testing.T) {
		// a declared per-model baseUrl overrides the provider's, as the registry resolves it
		_, m, err := NewProvider("local", config.ProviderConfig{
			BaseURL: "http://provider.example/v1",
			Models:  []config.ModelConfig{{ID: "m", BaseURL: "http://model.example/v1"}},
		}, llm.FlavorGeneric, ProviderOptions{})
		require.NoError(t, err)
		assert.Equal(t, "http://model.example/v1", m.BaseURL)
	})

	t.Run("forced_base_url_wins_over_model", func(t *testing.T) {
		_, m, err := NewProvider("local", config.ProviderConfig{
			BaseURL: "http://provider.example/v1",
			Models:  []config.ModelConfig{{ID: "m", BaseURL: "http://model.example/v1"}},
		}, llm.FlavorGeneric, ProviderOptions{BaseURL: "http://forced.example/v1"})
		require.NoError(t, err)
		assert.Equal(t, "http://forced.example/v1", m.BaseURL)
	})

	t.Run("model_base_url_without_provider_one", func(t *testing.T) {
		// no provider baseUrl and no flavor default: the entry's own keeps ErrNoBaseURL away
		_, m, err := NewProvider("local", config.ProviderConfig{
			Models: []config.ModelConfig{{ID: "m", BaseURL: "http://model.example/v1"}},
		}, llm.FlavorGeneric, ProviderOptions{})
		require.NoError(t, err)
		assert.Equal(t, "http://model.example/v1", m.BaseURL)
	})

	t.Run("missing_base_url", func(t *testing.T) {
		p, m, err := NewProvider("local", config.ProviderConfig{}, llm.FlavorGeneric, ProviderOptions{})
		require.ErrorIs(t, err, llm.ErrNoBaseURL)
		assert.Nil(t, p)
		assert.Zero(t, m)
	})
}
