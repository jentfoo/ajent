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
		p, err := NewProvider("llamacpp", config.ProviderConfig{Flavor: llm.FlavorLlamaCpp},
			llm.FlavorLlamaCpp, ProviderOptions{
				Dialect: llm.DialectOpenAICompletions, BaseURL: srv.URL + "/v1",
			})
		require.NoError(t, err)

		s, err := p.Stream(t.Context(), llm.Request{Model: llm.Model{ID: "m1", Caps: chatCaps()}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		assert.Equal(t, "/v1/chat/completions", sent()[0].Path)
	})

	t.Run("llamacpp_bare_host_pins_v1", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		p, err := NewProvider("llamacpp", config.ProviderConfig{Flavor: llm.FlavorLlamaCpp},
			llm.FlavorLlamaCpp, ProviderOptions{
				Dialect: llm.DialectOpenAICompletions, BaseURL: srv.URL,
			})
		require.NoError(t, err)

		s, err := p.Stream(t.Context(), llm.Request{Model: llm.Model{ID: "m1", Caps: chatCaps()}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		assert.Equal(t, "/v1/chat/completions", sent()[0].Path)
	})

	t.Run("generic_bare_host_appends_default", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		p, err := NewProvider("myserver", config.ProviderConfig{}, llm.FlavorGeneric, ProviderOptions{
			Dialect: llm.DialectOpenAICompletions, BaseURL: srv.URL,
		})
		require.NoError(t, err)

		s, err := p.Stream(t.Context(), llm.Request{Model: llm.Model{ID: "m1", Caps: chatCaps()}})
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
		p, err := NewProvider(name, cfg, flavor, ProviderOptions{})
		require.NoError(t, err)

		s, err := p.Stream(t.Context(), llm.Request{Model: llm.Model{ID: "m1", Caps: anthropicCaps()}})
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
		p, err := NewProvider("mybox",
			config.ProviderConfig{BaseURL: srv.URL, APIKey: "k"}, llm.FlavorUnset, ProviderOptions{})
		require.NoError(t, err)

		s, err := p.Stream(t.Context(), llm.Request{Model: llm.Model{ID: "m1", Caps: chatCaps()}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		requests := sent()
		require.Len(t, requests, 1)
		assert.Equal(t, "/chat/completions", requests[0].Path) // the generic dialect
		assert.Equal(t, "Bearer k", requests[0].Header.Get("Authorization"))
	})

	t.Run("explicit_generic_stays_generic_for_a_named_provider", func(t *testing.T) {
		srv, sent := recordServer(t, "compat/text.sse", "text/event-stream")
		p, err := NewProvider("anthropic",
			config.ProviderConfig{BaseURL: srv.URL, APIKey: "k"}, llm.FlavorGeneric, ProviderOptions{})
		require.NoError(t, err)

		s, err := p.Stream(t.Context(), llm.Request{Model: llm.Model{ID: "m1", Caps: chatCaps()}})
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
